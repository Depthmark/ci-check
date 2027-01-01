package webhook

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ghwebhook "github.com/depthmark/go-ghkit/webhook"

	"github.com/depthmark/ci-check/internal/pipeline"
)

const (
	head = "1111111111111111111111111111111111111111"
	repo = `"repository": {"id": 5, "name": "r", "default_branch": "main", "owner": {"login": "o"}, "custom_properties": {"tier": "low"}}, "installation": {"id": 7}`

	pullRequest = `{"action": "opened", "number": 12, "pull_request": {"number": 12, "updated_at": "2026-12-27T10:00:00Z",
		"base": {"ref": "main"}, "head": {"sha": "` + head + `", "repo": {"id": 5}}}, ` + repo + `}`
	checkRun = `{"action": "rerequested", "check_run": {"name": "d/hello", "head_sha": "` + head + `", "external_id": "12/fork", "app": {"id": 9}}, ` + repo + `}`
)

func sign(name string, h func() hash.Hash, secret, body string) string {
	mac := hmac.New(h, []byte(secret))
	mac.Write([]byte(body))
	return name + "=" + hex.EncodeToString(mac.Sum(nil))
}

// deliver sends body under event and returns the status, the answer and the
// jobs it queued.
func deliver(t *testing.T, event, body, signature string, err error) (int, string, []pipeline.Job) {
	t.Helper()
	verifier, verr := ghwebhook.NewVerifier(1<<20, []byte("current"), []byte("next"))
	if verr != nil {
		t.Fatal(verr)
	}
	var jobs []pipeline.Job
	h, herr := New(verifier, 9, func(j pipeline.Job) error {
		if err == nil {
			jobs = append(jobs, j)
		}
		return err
	}, slog.New(slog.DiscardHandler))
	if herr != nil {
		t.Fatal(herr)
	}
	r := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-GitHub-Event", event)
	r.Header.Set("X-GitHub-Delivery", "d-1")
	if signature != "" {
		r.Header.Set("X-Hub-Signature-256", signature)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code, w.Body.String(), jobs
}

func signed(body string) string { return sign("sha256", sha256.New, "current", body) }

func TestADeliveryQueuesItsHead(t *testing.T) {
	status, body, jobs := deliver(t, "pull_request", pullRequest, signed(pullRequest), nil)
	if status != http.StatusAccepted || len(jobs) != 1 || !strings.Contains(body, `"queued"`) {
		t.Fatalf("got %d %s, %d jobs", status, body, len(jobs))
	}
	j := jobs[0]
	if j.Owner != "o" || j.Repo != "r" || j.DefaultBranch != "main" || j.Number != 12 || j.SHA != head || j.InstallationID != 7 || j.Fork ||
		j.Again || j.Properties["tier"] != "low" || j.Updated.IsZero() || j.Received.IsZero() || len(j.TraceID) != 32 || !strings.Contains(body, j.TraceID) {
		t.Errorf("got %+v", j)
	}
	for name, from := range map[string]string{"another repository": `"repo": {"id": 6}`, "a deleted one": `"repo": null`} {
		body := strings.Replace(pullRequest, `"repo": {"id": 5}`, from, 1)
		if _, _, jobs := deliver(t, "pull_request", body, signed(body), nil); len(jobs) != 1 || !jobs[0].Fork {
			t.Errorf("a head from %s is not a fork's: %+v", name, jobs)
		}
	}
	_, _, jobs = deliver(t, "check_run", checkRun, signed(checkRun), nil)
	if len(jobs) != 1 || !jobs[0].Again || jobs[0].Properties["tier"] != "low" || jobs[0].Number != 12 || !jobs[0].Fork || jobs[0].SHA != head || jobs[0].InstallationID != 7 {
		t.Errorf("a check to run again gave %+v", jobs)
	}
}

func TestADeliveryThatQueuesNothing(t *testing.T) {
	edit := func(body, from, to string) string {
		if !strings.Contains(body, from) {
			t.Fatalf("%q is not in the payload", from)
		}
		return strings.Replace(body, from, to, 1)
	}
	for name, c := range map[string]struct {
		event, body, signature string
		err                    error
		status                 int
	}{
		"another event":               {"push", `{}`, "", nil, http.StatusAccepted},
		"another action":              {"pull_request", edit(pullRequest, "opened", "closed"), "", nil, http.StatusAccepted},
		"another base branch":         {"pull_request", edit(pullRequest, `"ref": "main"`, `"ref": "dev"`), "", nil, http.StatusAccepted},
		"the check run of an App":     {"check_run", edit(checkRun, `"id": 9`, `"id": 8`), "", nil, http.StatusAccepted},
		"a check run that ended":      {"check_run", edit(checkRun, "rerequested", "completed"), "", nil, http.StatusAccepted},
		"a check run without number":  {"check_run", edit(checkRun, "12/fork", "x"), "", nil, http.StatusBadRequest},
		"a ping":                      {"ping", `{}`, "", nil, http.StatusOK},
		"not JSON":                    {"pull_request", "oops", "", nil, http.StatusBadRequest},
		"a head that is no SHA":       {"pull_request", edit(pullRequest, head, "main"), "", nil, http.StatusBadRequest},
		"a repository above":          {"pull_request", edit(pullRequest, `"name": "r"`, `"name": ".."`), "", nil, http.StatusBadRequest},
		"an owner with a slash":       {"pull_request", edit(pullRequest, `"login": "o"`, `"login": "o/x"`), "", nil, http.StatusBadRequest},
		"no installation":             {"pull_request", edit(pullRequest, `"id": 7`, `"id": 0`), "", nil, http.StatusBadRequest},
		"a full queue":                {"pull_request", pullRequest, "", pipeline.ErrFull, http.StatusServiceUnavailable},
		"a stopping service":          {"pull_request", pullRequest, "", errors.New("x"), http.StatusServiceUnavailable},
		"no signature":                {"pull_request", pullRequest, "none", nil, http.StatusUnauthorized},
		"another secret's signature":  {"pull_request", pullRequest, sign("sha256", sha256.New, "x", pullRequest), nil, http.StatusUnauthorized},
		"a SHA-1 signature":           {"pull_request", pullRequest, sign("sha1", sha1.New, "current", pullRequest), nil, http.StatusUnauthorized},
		"a body over the limit":       {"pull_request", strings.Repeat(" ", 1<<20+1), "", nil, http.StatusRequestEntityTooLarge},
		"the signature of other text": {"pull_request", pullRequest, signed("x"), nil, http.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			signature := c.signature
			switch signature {
			case "":
				signature = signed(c.body)
			case "none":
				signature = ""
			}
			if status, body, jobs := deliver(t, c.event, c.body, signature, c.err); status != c.status || len(jobs) != 0 {
				t.Errorf("got %d %s, %d jobs, want %d and none", status, body, len(jobs), c.status)
			}
		})
	}
	if _, _, jobs := deliver(t, "pull_request", pullRequest, sign("sha256", sha256.New, "next", pullRequest), nil); len(jobs) != 1 {
		t.Error("the next secret is refused")
	}
}
