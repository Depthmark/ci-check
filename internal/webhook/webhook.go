// Package webhook is POST /webhook, where GitHub delivers the events of the
// App. go-ghkit checks each signature before anything reads the body; this
// package then takes from the payload what a job needs, checks it, and queues
// the job well inside GitHub's 10 seconds.
package webhook

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	ghwebhook "github.com/depthmark/go-ghkit/webhook"
	"github.com/google/go-github/v93/github"

	"github.com/depthmark/ci-check/internal/pipeline"
	"github.com/depthmark/ci-check/internal/telemetry"
)

// These go into the path of an API call, which go-github does not escape.
var (
	ownerPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,99}$`)
	repoPattern  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	shaPattern   = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

// errIgnored is a delivery that asks for no check.
var errIgnored = errors.New("ignored")

// asks says whether an event can ask for a check, from what GitHub's log of the
// deliveries keeps of it.
func asks(event, action string) bool {
	switch event {
	case "pull_request":
		return action == "opened" || action == "synchronize" || action == "reopened" || action == "edited"
	case "check_run", "check_suite":
		return action == "rerequested"
	}
	return false
}

type endpoint struct {
	appID   int64
	enqueue func(pipeline.Job) error
	logger  *slog.Logger
}

// New returns the handler of the deliveries of App appID. It answers any
// method but POST with 405 itself.
func New(verifier *ghwebhook.Verifier, appID int64, enqueue func(pipeline.Job) error, logger *slog.Logger) (http.Handler, error) {
	e := &endpoint{appID: appID, enqueue: enqueue, logger: logger}
	return ghwebhook.NewHandler(verifier, e.deliver, e.refuse)
}

func (e *endpoint) deliver(w http.ResponseWriter, r *http.Request, d ghwebhook.Delivery) {
	received := time.Now()
	job, err := e.job(d)
	job.TraceID, job.Received = telemetry.NewTraceID(), received
	log := e.logger.With("trace_id", job.TraceID, "delivery_id", d.ID, "event", d.Event, "secret", d.Secret.String())
	if errors.Is(err, errIgnored) {
		log.DebugContext(r.Context(), "delivery ignored")
		answer(w, http.StatusAccepted, "ignored", job.TraceID)
		return
	}
	if err != nil {
		log.WarnContext(r.Context(), "delivery refused", "error", err)
		answer(w, http.StatusBadRequest, err.Error(), job.TraceID)
		return
	}
	if err := e.enqueue(job); err != nil {
		// GitHub marks the delivery as failed, and Resend asks for it again.
		log.ErrorContext(r.Context(), "head not queued", "error", err)
		answer(w, http.StatusServiceUnavailable, err.Error(), job.TraceID)
		return
	}
	log.InfoContext(r.Context(), "head queued", "repo", job.Owner+"/"+job.Repo, "pull_request", job.Number, "head_sha", job.SHA, "again", job.Again)
	answer(w, http.StatusAccepted, "queued", job.TraceID)
}

// refuse answers a delivery whose payload go-ghkit did not hand over.
func (e *endpoint) refuse(w http.ResponseWriter, r *http.Request, status int, err error) {
	traceID := telemetry.NewTraceID()
	e.logger.WarnContext(r.Context(), "delivery refused", "trace_id", traceID, "status", status, "error", err)
	answer(w, status, http.StatusText(status), traceID)
}

// job reads what a pull request or a request to run again asks for.
func (e *endpoint) job(d ghwebhook.Delivery) (pipeline.Job, error) {
	if d.Event != "pull_request" && d.Event != "check_run" && d.Event != "check_suite" {
		return pipeline.Job{}, errIgnored
	}
	event, err := github.ParseWebHook(d.Event, d.Payload)
	if err != nil {
		return pipeline.Job{}, errors.New("the payload cannot be read")
	}
	if e, ok := event.(interface{ GetAction() string }); !ok || !asks(d.Event, e.GetAction()) {
		return pipeline.Job{}, errIgnored
	}
	var j pipeline.Job
	var repo *github.Repository
	switch event := event.(type) {
	case *github.PullRequestEvent:
		repo = event.GetRepo()
		pr := event.GetPullRequest()
		// Only a change of base asks for a check, and only one onto the default branch.
		if event.GetAction() == "edited" && event.GetChanges().GetBase() == nil {
			return j, errIgnored
		}
		if pr.GetBase().GetRef() != repo.GetDefaultBranch() {
			return j, errIgnored
		}
		j.InstallationID = event.GetInstallation().GetID()
		j.Number, j.SHA, j.Updated = pr.GetNumber(), pr.GetHead().GetSHA(), pr.GetUpdatedAt().Time
		// A fork that was deleted has no repository left.
		j.Fork = pr.GetHead().GetRepo().GetID() != repo.GetID()
	case *github.CheckRunEvent:
		repo = event.GetRepo()
		run := event.GetCheckRun()
		if run.GetApp().GetID() != e.appID {
			return j, errIgnored
		}
		if err := j.SetExternalID(run.GetExternalID()); err != nil {
			return j, fmt.Errorf("check_run.external_id: %w", err)
		}
		j.InstallationID = event.GetInstallation().GetID()
		j.Again, j.SHA, j.Updated = true, run.GetHeadSHA(), time.Now()
	case *github.CheckSuiteEvent:
		repo = event.GetRepo()
		suite := event.GetCheckSuite()
		if suite.GetApp().GetID() != e.appID || len(suite.PullRequests) != 1 {
			return j, errIgnored
		}
		pr := suite.PullRequests[0]
		if pr.GetBase().GetRef() != repo.GetDefaultBranch() {
			return j, errIgnored
		}
		j.InstallationID = event.GetInstallation().GetID()
		j.Number, j.SHA, j.Again, j.Updated = pr.GetNumber(), suite.GetHeadSHA(), true, time.Now()
		// Without its head repository, a pull request counts as a fork: its ignore files do not.
		j.Fork = pr.GetHead().GetRepo().GetID() != repo.GetID()
	}
	j.Owner, j.Repo, j.DefaultBranch = repo.GetOwner().GetLogin(), repo.GetName(), repo.GetDefaultBranch()
	j.Properties, j.WebURL = repo.GetCustomProperties(), repo.GetHTMLURL()
	switch {
	case j.InstallationID <= 0:
		return j, errors.New("installation.id is missing")
	case j.Number <= 0:
		return j, errors.New("pull_request.number is missing")
	case j.DefaultBranch == "":
		return j, errors.New("repository.default_branch is missing")
	case !ownerPattern.MatchString(j.Owner):
		return j, fmt.Errorf("repository.owner.login must match %s", ownerPattern)
	case !repoPattern.MatchString(j.Repo) || j.Repo == "." || j.Repo == "..":
		return j, fmt.Errorf("repository.name must match %s", repoPattern)
	case !shaPattern.MatchString(j.SHA):
		return j, fmt.Errorf("the head SHA must match %s", shaPattern)
	}
	return j, nil
}

func answer(w http.ResponseWriter, status int, message, traceID string) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, struct {
		Message string `json:"message"`
		TraceID string `json:"trace_id"`
	}{message, traceID}) // the status is sent: a client that hung up changes nothing
}
