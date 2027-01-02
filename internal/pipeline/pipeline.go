// Package pipeline takes the head of a pull request through the checks that its
// repository requires: a pod runs each, and a check run says what came out. One
// more check run sums them up, so that a ruleset asks for that one alone. Every
// job ends with it, failed when a check could not run, unless a newer head made
// the job pointless.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/google/go-github/v93/github"

	"github.com/depthmark/ci-check/internal/check"
	"github.com/depthmark/ci-check/internal/ghclient"
	"github.com/depthmark/ci-check/internal/pool"
	"github.com/depthmark/ci-check/internal/task"
	"github.com/depthmark/ci-check/internal/telemetry"
	"github.com/depthmark/ci-check/internal/verdict"
)

// maxJobs bounds the heads that run or wait. Past it, GitHub marks the delivery
// as failed, and webhook.Resend asks for it again.
const maxJobs = 1000

// reportAtMost is how long a check run may take to be written.
const reportAtMost = 2 * time.Minute

var (
	// ErrFull is a delivery that would go past maxJobs.
	ErrFull = errors.New("too many jobs are waiting")
	// ErrStopping is one that comes while the service stops.
	ErrStopping = errors.New("the service is stopping")

	errNewerHead = errors.New("the pull request has a newer head")
)

// Job is the head of a pull request to check.
type Job struct {
	ghclient.Head
	TraceID string

	// WebURL is the repository's page, for the links to its files.
	WebURL string

	// Received is when its delivery came.
	Received time.Time

	// Properties are the custom properties of the repository, as GitHub sends
	// them.
	Properties map[string]any

	// Again says that somebody asked for the checks of this head once more.
	//
	// shortcut: it runs all of them, run the one asked for when they take minutes
	Again bool

	// Updated is when the pull request got this head. Deliveries can overtake
	// each other.
	Updated time.Time
}

// Hub is what a job needs of GitHub.
type Hub interface {
	OptIns(ctx context.Context, h ghclient.Head) (head, base []byte, err error)
	Files(ctx context.Context, h ghclient.Head, in check.Inputs) (map[string][]byte, error)
	Report(ctx context.Context, h ghclient.Head, run github.CreateCheckRunOptions) error
}

// Sandbox is what it needs of the check pods.
type Sandbox interface {
	Checks() []pool.Check
	Do(ctx context.Context, c pool.Check, job string, prepare func(context.Context) (task.Task, error)) ([]task.Result, pool.Pod, error)
}

// Pipeline runs jobs. It is safe for concurrent use.
//
// shortcut: jobs are in memory, so one replica only, move them out when it cannot keep up
type Pipeline struct {
	hub      Hub
	sandbox  Sandbox
	required string // the name of the check run that sums up the others
	logger   *slog.Logger
	tracer   *telemetry.Tracer
	ctx      context.Context // of every job
	cancel   context.CancelFunc
	wg       sync.WaitGroup

	mu       sync.Mutex
	stopping bool                // guarded by mu
	running  map[string]*running // guarded by mu, by pull request
}

type running struct {
	sha     string
	updated time.Time
	cancel  context.CancelCauseFunc
}

// New returns a Pipeline without a job. It sums up the checks of a head in the
// check run called required.
func New(hub Hub, sandbox Sandbox, required string, logger *slog.Logger, tracer *telemetry.Tracer) *Pipeline {
	ctx, cancel := context.WithCancel(context.Background())
	return &Pipeline{hub: hub, sandbox: sandbox, required: required, logger: logger, tracer: tracer, ctx: ctx, cancel: cancel, running: map[string]*running{}}
}

// Enqueue starts j. A newer head cancels the one before; the same head twice is
// one job.
func (p *Pipeline) Enqueue(j Job) error {
	key := fmt.Sprintf("%s/%s#%d", j.Owner, j.Repo, j.Number)
	if j.Again {
		key += "@" + j.SHA // asked for an old head, it must not cancel the newest
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopping {
		return ErrStopping
	}
	if len(p.running) >= maxJobs {
		return ErrFull
	}
	if old := p.running[key]; old != nil {
		if old.sha == j.SHA || j.Updated.Before(old.updated) {
			return nil
		}
		old.cancel(errNewerHead)
	}
	ctx, cancel := context.WithCancelCause(p.ctx)
	this := &running{sha: j.SHA, updated: j.Updated, cancel: cancel}
	p.running[key] = this
	p.wg.Go(func() {
		defer cancel(nil)
		p.run(ctx, j)
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.running[key] == this {
			delete(p.running, key)
		}
	})
	return nil
}

// Stop refuses new jobs and waits for the others until ctx ends. Those that
// are left are cut short, and say so in their check run.
func (p *Pipeline) Stop(ctx context.Context) {
	p.mu.Lock()
	p.stopping = true
	p.mu.Unlock()
	defer context.AfterFunc(ctx, p.cancel)()
	p.wg.Wait()
	p.cancel()
}

// The classes of a check that could not run, for the log and the check run.
const (
	classFetch   = "fetch"
	classSandbox = "sandbox"
	classStopped = "stopped"
	classTimeout = "timeout"
	classCrash   = "scanner_crash"
)

var explained = map[string]string{
	classFetch:   "This commit could not be read: GitHub did not answer, it has too many files, or one that this check reads is a symbolic link.",
	classSandbox: "No sandbox could run it.",
	classStopped: "The service was restarted meanwhile.",
}

// again tells a developer what to do about a class.
func again(class string, j Job) string {
	return fmt.Sprintf("\nIt failed for that reason (`%s`) and can be run again. Its trace ID is `%s`.\n", class, j.TraceID)
}

// run takes j through its checks, all at once, and sums them up.
func (p *Pipeline) run(ctx context.Context, j Job) {
	log := p.logger.With("trace_id", j.TraceID, "repo", j.Owner+"/"+j.Repo, "pull_request", j.Number, "head_sha", j.SHA)
	start := time.Now()
	ctx, span := p.tracer.Run(ctx, j.TraceID, j.Received, "vcs.repository.name", j.Repo, "vcs.ref.head.revision", j.SHA, "pull_request", j.Number)
	reading, optIns := telemetry.Step(ctx, telemetry.Setup, "opt-ins")
	head, base, err := p.hub.OptIns(reading, j.Head)
	optIns.End(err)
	checks, results, optional, problem := choose(p.sandbox.Checks(), j, head, base)
	if err != nil {
		problem = check.OptInFile + " could not be read"
	}
	var wg sync.WaitGroup
	for i, c := range checks {
		wg.Go(func() { results[i].Conclusion = p.check(ctx, log.With("check", c.Name), j, c) })
	}
	wg.Wait()
	if errors.Is(context.Cause(ctx), errNewerHead) {
		log.Info("head dropped for a newer one")
		span.End(errNewerHead)
		return
	}
	v := verdict.Required(results, optional, problem)
	if err != nil {
		class := classFetch
		if p.ctx.Err() != nil {
			class = classStopped
		}
		log.Error("required checks not known", "class", class, "error", err)
		v.Summary += again(class, j)
	}
	p.report(ctx, log.With("required", len(results)), j, p.required, start, v)
	span.End(err, "conclusion", v.Conclusion)
}

// choose returns those of all that j needs, with who requires each, and the names
// of the others. The files are the check.OptInFile of the head and of the default
// branch, and problem is what is wrong with the first.
func choose(all []pool.Check, j Job, head, base []byte) (checks []pool.Check, results []verdict.Result, optional []string, problem string) {
	asked, err := check.OptIns(head)
	if err != nil {
		problem = check.OptInFile + ": " + err.Error()
	}
	for _, name := range asked {
		if !slices.ContainsFunc(all, func(c pool.Check) bool { return c.Name == name }) {
			problem = fmt.Sprintf("%s asks for %q, and there is no such check", check.OptInFile, name)
		}
	}
	// The default branch counts too: a pull request must not leave out a check
	// that judges it. What is wrong there does not, or nothing could repair it.
	before, _ := check.OptIns(base)
	for _, c := range all {
		rule := c.MandatoryFor(j.Owner+"/"+j.Repo, j.Properties)
		if rule == "" && !slices.Contains(asked, c.Name) && !slices.Contains(before, c.Name) {
			optional = append(optional, c.Name)
			continue
		}
		checks = append(checks, c)
		results = append(results, verdict.Result{Check: c.ReportsIn, Rule: rule})
	}
	return checks, results, optional, problem
}

// check runs c on j, reports it, and returns its conclusion.
func (p *Pipeline) check(ctx context.Context, log *slog.Logger, j Job, c pool.Check) string {
	start := time.Now()
	ctx, span := telemetry.Job(ctx, c.Name)
	var steps []check.Step
	var sent task.Task
	class := classSandbox
	results, pod, err := p.sandbox.Do(ctx, c, j.TraceID, func(ctx context.Context) (task.Task, error) {
		ctx, reading := telemetry.Step(ctx, telemetry.Setup, "files")
		files, err := p.hub.Files(ctx, j.Head, c.Inputs)
		reading.End(err)
		if err != nil {
			class = classFetch
			return task.Task{}, err
		}
		steps, sent = plan(c, j.Head, files)
		return sent, nil
	})
	var v verdict.Verdict
	switch {
	case errors.Is(context.Cause(ctx), errNewerHead):
		span.End(errNewerHead)
		return ""
	case err != nil:
		if p.ctx.Err() != nil {
			class = classStopped
		}
		v = verdict.Verdict{Conclusion: verdict.Failure, Title: "This check could not run", Summary: explained[class] + "\n"}
	case len(steps) == 0:
		class = ""
		v = verdict.Verdict{Conclusion: verdict.Success, Title: "Nothing to check", Summary: "This commit has none of the files that this check reads.\n"}
	default:
		class = ""
		_, judging := telemetry.Step(ctx, telemetry.Report, "verdict")
		files := ""
		if j.WebURL != "" {
			files = j.WebURL + "/blob/" + j.SHA + "/"
		}
		v = verdict.Of(steps, results, files)
		v.Text = verdict.Evidence(steps, sent, results, pod.Name, j.TraceID)
		judging.End(nil)
	}
	began := pod.Started
	for i, s := range v.Steps {
		if s.Err != nil && class != classTimeout {
			class = classCrash
			if s.Err.Error() == task.Timeout {
				class = classTimeout
			}
		}
		// Written before the check run, so that no result goes unrecorded.
		log.Info("depthmark.checks.scan", "step", s.Name, "version", s.Version, "findings", s.Findings, "blocking", s.Blocking,
			"exit_code", results[i].ExitCode, "duration_ms", results[i].Millis, "cpu_ms", results[i].CPUMillis, "max_rss_kib", results[i].MaxRSSKiB,
			"error", s.Err, "pod", pod.Name, "pod_uid", pod.UID, "node", pod.Node)
		ended := began.Add(time.Duration(results[i].Millis) * time.Millisecond)
		about := []any{"version", s.Version, "exit_code", results[i].ExitCode, "timed_out", results[i].Error == task.Timeout, "findings", s.Findings}
		if results[i].MaxRSSKiB > 0 { // else it did not start, or its checkd does not measure
			about = append(about, "cpu_ms", results[i].CPUMillis, "max_rss_kib", results[i].MaxRSSKiB)
		}
		telemetry.Record(ctx, telemetry.Scan, s.Name, began, ended, s.Err, about...)
		began = ended
	}
	var failed error
	if class != "" {
		failed = errors.New(class)
		log.Error("check could not run", "class", class, "error", err)
		v.Summary += again(class, j)
	}
	p.report(ctx, log, j, c.ReportsIn, start, v)
	span.End(failed, "conclusion", v.Conclusion, "class", class)
	return v.Conclusion
}

// report writes v in the check run called name. A job that was cut short still
// reports.
func (p *Pipeline) report(ctx context.Context, log *slog.Logger, j Job, name string, start time.Time, v verdict.Verdict) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reportAtMost)
	defer cancel()
	log = log.With("check_run", name, "conclusion", v.Conclusion)
	ctx, writing := telemetry.Step(ctx, telemetry.Report, "check-run")
	output := &github.CheckRunOutput{Title: &v.Title, Summary: &v.Summary, Annotations: v.Annotations}
	if v.Text != "" {
		output.Text = &v.Text
	}
	err := p.hub.Report(ctx, j.Head, github.CreateCheckRunOptions{
		Name:        name,
		Status:      new("completed"),
		Conclusion:  &v.Conclusion,
		StartedAt:   &github.Timestamp{Time: start},
		CompletedAt: &github.Timestamp{Time: time.Now()},
		Output:      output,
	})
	writing.End(err)
	if err != nil {
		log.Error("check run not written", "error", err)
		return
	}
	log.Info("check run written", "duration_ms", time.Since(start).Milliseconds())
}

// plan returns the steps of c that have something to read in files, and the
// task that runs them.
func plan(c pool.Check, h ghclient.Head, files map[string][]byte) ([]check.Step, task.Task) {
	var steps []check.Step
	t := task.Task{Files: files}
	// has says whether the commit has one of the files, or none are asked for.
	has := func(patterns []string) bool {
		match := check.Matcher(patterns)
		for file := range files {
			if match(file) {
				return true
			}
		}
		return len(patterns) == 0
	}
	if !has(c.Inputs.Include) {
		return nil, t
	}
	for _, s := range c.Steps {
		if !has(s.When) {
			continue
		}
		env := map[string]string{"CHECK_REPOSITORY": h.Owner + "/" + h.Repo}
		maps.Copy(env, s.Env)
		steps = append(steps, s)
		t.Steps = append(t.Steps, task.Step{Cmd: s.Cmd, Env: env})
	}
	return steps, t
}
