package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-github/v93/github"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/depthmark/ci-check/internal/check"
	"github.com/depthmark/ci-check/internal/ghclient"
	"github.com/depthmark/ci-check/internal/pool"
	"github.com/depthmark/ci-check/internal/task"
	"github.com/depthmark/ci-check/internal/telemetry"
)

var (
	first  = strings.Repeat("1", 40)
	second = strings.Repeat("2", 40)

	everywhere = []check.Rule{{Repos: []string{"*"}}}

	hello = pool.Check{Name: "hello", Type: check.Type{ReportsIn: "d/hello", Mandatory: everywhere, Steps: []check.Step{{Name: "h", Cmd: []string{"hello"}}}}}
	scan  = pool.Check{Name: "scan", Type: check.Type{ReportsIn: "d/scan", Mandatory: everywhere, Inputs: check.Inputs{Include: []string{"*.yml"}}, Steps: []check.Step{
		{Name: "a", Cmd: []string{"a"}, When: []string{"ci.yml"}, Env: map[string]string{"X": "1"}},
		{Name: "b", Cmd: []string{"b"}, When: []string{"action.yml"}},
	}}}
)

// fake is both GitHub and the check pods. A step answers after a second, with
// its own name and environment.
type fake struct {
	checks                       []pool.Check
	files                        map[string][]byte
	optInsErr, filesErr, sandbox error
	result                       task.Result
	mu                           sync.Mutex
	tasks                        []task.Task // guarded by mu, as what follows
	reports                      []string
	summaries                    []string
}

func (f *fake) OptIns(context.Context, ghclient.Head) (head, base []byte, err error) {
	return nil, nil, f.optInsErr
}

func (f *fake) Files(context.Context, ghclient.Head, check.Inputs) (map[string][]byte, error) {
	return f.files, f.filesErr
}

func (f *fake) Report(ctx context.Context, h ghclient.Head, run github.CreateCheckRunOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.reports = append(f.reports, fmt.Sprintf("%s@%s %s %s: %s", run.Name, h.SHA[:1], run.GetStatus(), run.GetConclusion(), run.Output.GetTitle()))
	f.summaries = append(f.summaries, run.Output.GetSummary()+run.Output.GetText())
	return nil
}

func (f *fake) Checks() []pool.Check { return f.checks }

func (f *fake) Do(ctx context.Context, _ pool.Check, _ string, prepare func(context.Context) (task.Task, error)) ([]task.Result, pool.Pod, error) {
	t, err := prepare(ctx)
	if err != nil || len(t.Steps) == 0 {
		return nil, pool.Pod{}, err
	}
	f.mu.Lock()
	f.tasks = append(f.tasks, t)
	f.mu.Unlock()
	select {
	case <-time.After(time.Second):
	case <-ctx.Done():
		return nil, pool.Pod{}, ctx.Err()
	}
	if f.sandbox != nil {
		return nil, pool.Pod{}, f.sandbox
	}
	took := time.Duration(f.result.Millis) * time.Millisecond * time.Duration(len(t.Steps))
	return slices.Repeat([]task.Result{f.result}, len(t.Steps)), pool.Pod{Started: time.Now().Add(-took)}, nil
}

func job(sha string, updated time.Time) Job {
	return Job{Head: ghclient.Head{Owner: "o", Repo: "r", Number: 1, SHA: sha}, TraceID: "TRACE", Updated: updated}
}

// after runs do on a pipeline over f, lets every job end, and returns the
// check runs written, in order of their names.
func after(t *testing.T, f *fake, do func(*Pipeline)) []string {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		p := New(f, f, "d/required", slog.New(slog.DiscardHandler), telemetry.NoTracer())
		do(p)
		p.Stop(context.Background())
		if len(p.running) != 0 {
			t.Errorf("%d jobs left", len(p.running))
		}
	})
	slices.Sort(f.reports)
	return f.reports
}

func enqueue(t *testing.T, p *Pipeline, j Job) {
	t.Helper()
	if err := p.Enqueue(j); err != nil {
		t.Error(err)
	}
}

func TestEveryCheckReports(t *testing.T) {
	const failed = "d/required@1 completed failure: 1 of 1 required checks failed"
	ok := task.Result{Stdout: []byte("Hello World\n")}
	for name, c := range map[string]struct {
		fake *fake
		want []string
		in   string // in one of the summaries
	}{
		"both checks": {&fake{checks: []pool.Check{hello, scan}, files: map[string][]byte{"ci.yml": nil}, result: ok},
			[]string{"d/hello@1 completed success: Hello World", "d/required@1 completed success: 2 of 2 required checks passed", "d/scan@1 completed success: Hello World"}, "How it ran"},
		"nothing to scan": {&fake{checks: []pool.Check{scan}, files: map[string][]byte{"README.md": nil}},
			[]string{"d/required@1 completed success: 1 of 1 required checks passed", "d/scan@1 completed success: Nothing to check"}, "none of the files"},
		"no files": {&fake{checks: []pool.Check{scan}, filesErr: errors.New("GET https://api.internal: 502")},
			[]string{failed, "d/scan@1 completed failure: This check could not run"}, "(`fetch`) and can be run again. Its trace ID is `TRACE`"},
		"no pod": {&fake{checks: []pool.Check{hello}, sandbox: errors.New("10.0.0.1 is gone")},
			[]string{"d/hello@1 completed failure: This check could not run", failed}, "(`sandbox`)"},
		"a timeout": {&fake{checks: []pool.Check{hello}, result: task.Result{Error: task.Timeout}},
			[]string{"d/hello@1 completed failure: h could not finish", failed}, "(`timeout`)"},
		"a crash": {&fake{checks: []pool.Check{hello}, result: task.Result{Error: "signal: killed"}},
			[]string{"d/hello@1 completed failure: h could not finish", failed}, "(`scanner_crash`)"},
		"no check": {&fake{},
			[]string{"d/required@1 completed success: No check is required here"}, "No check is required here"},
		"no telling what the repository asks for": {&fake{checks: []pool.Check{hello}, optInsErr: errors.New("GET https://api.internal: 502"), result: ok},
			[]string{"d/hello@1 completed success: Hello World", "d/required@1 completed failure: The required checks are not all known"}, "(`fetch`) and can be run again"},
	} {
		t.Run(name, func(t *testing.T) {
			got := after(t, c.fake, func(p *Pipeline) { enqueue(t, p, job(first, time.Now())) })
			if !slices.Equal(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
			all := strings.Join(c.fake.summaries, "\n")
			if !strings.Contains(all, c.in) || strings.Contains(all, "internal") || strings.Contains(all, "10.0.0.1") {
				t.Errorf("the summaries say %q", all)
			}
		})
	}
}

func TestAHeadIsOneTrace(t *testing.T) {
	const id = "4bf92f3577b34da6a3ce929d0e0e4736"
	spans := tracetest.NewInMemoryExporter()
	f := &fake{checks: []pool.Check{hello, scan}, files: map[string][]byte{"ci.yml": nil}, optInsErr: errors.New("GET https://api.internal: 502"),
		result: task.Result{Stdout: []byte("Hi"), Millis: 400, CPUMillis: 700, MaxRSSKiB: 2048}}
	var received time.Time
	synctest.Test(t, func(t *testing.T) {
		p := New(f, f, "d/required", slog.New(slog.DiscardHandler), telemetry.NewTracer(sdktrace.NewSimpleSpanProcessor(spans)))
		j := job(first, time.Now())
		j.TraceID, j.Received = id, time.Now()
		received = j.Received
		time.Sleep(time.Second) // before its turn
		enqueue(t, p, j)
		p.Stop(context.Background())
	})
	names := map[trace.SpanID]string{}
	for _, s := range spans.GetSpans() {
		names[s.SpanContext.SpanID()] = s.Name
	}
	var got []string
	for _, s := range spans.GetSpans() {
		got = append(got, names[s.Parent.SpanID()]+" > "+s.Name)
		if s.SpanContext.TraceID().String() != id || strings.Contains(fmt.Sprint(s.Status, s.Attributes, s.Events), "internal") {
			t.Errorf("%s: trace %s, %v %v", s.Name, s.SpanContext.TraceID(), s.Status, s.Attributes)
		}
		switch s.Name {
		case "run ci-check":
			if !s.StartTime.Equal(received) || !slices.Contains(s.Attributes, attribute.String("vcs.ref.head.revision", first)) || s.Status.Code != codes.Error {
				t.Errorf("the run: from %s, %v, %v", s.StartTime, s.Attributes, s.Status)
			}
		case "scan a":
			if s.EndTime.Sub(s.StartTime) != 400*time.Millisecond || !slices.Contains(s.Attributes, attribute.Int64("cpu_ms", 700)) || !slices.Contains(s.Attributes, attribute.Int64("max_rss_kib", 2048)) {
				t.Errorf("the scan: %s, %v", s.EndTime.Sub(s.StartTime), s.Attributes)
			}
		}
	}
	slices.Sort(got)
	want := []string{" > run ci-check",
		"job hello > report check-run", "job hello > report verdict", "job hello > scan h", "job hello > setup files",
		"job scan > report check-run", "job scan > report verdict", "job scan > scan a", "job scan > setup files",
		"run ci-check > job hello", "run ci-check > job scan", "run ci-check > report check-run", "run ci-check > setup opt-ins"}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestWhichChecksAHeadGets(t *testing.T) {
	critical := pool.Check{Name: "critical", Type: check.Type{Mandatory: []check.Rule{{CustomProperties: map[string][]string{"tier": {"critical"}}}}}}
	extra, other := pool.Check{Name: "extra"}, pool.Check{Name: "other"}
	const extraFile = "_version: 1\nopt_in: [extra]"
	for name, c := range map[string]struct {
		head, base string
		tier       string
		want       string // each check with what requires it, then the optional ones
		problem    string
	}{
		"the mandatory ones":          {"", "", "low", "hello(repos: *) | critical extra other", ""},
		"one more by a property":      {"", "", "critical", "hello(repos: *) critical(tier: critical) | extra other", ""},
		"one more that it adds":       {extraFile, "", "low", "hello(repos: *) extra() | critical other", ""},
		"one that it takes away":      {"", extraFile, "low", "hello(repos: *) extra() | critical other", ""},
		"a mandatory one it asks for": {"_version: 1\nopt_in: [hello]", "", "low", "hello(repos: *) | critical extra other", ""},
		"one that does not exist":     {"_version: 1\nopt_in: [xtra, other]", "", "low", "hello(repos: *) other() | critical extra", `asks for "xtra"`},
		"a file with a mistake":       {"_version: 1\nopt-in: [extra]", extraFile, "low", "hello(repos: *) extra() | critical other", "opt-in"},
		"the repair of a mistake":     {extraFile, "_version: 1\nopt_in: [gone]", "low", "hello(repos: *) extra() | critical other", ""},
	} {
		t.Run(name, func(t *testing.T) {
			file := func(content string) []byte {
				if content == "" {
					return nil
				}
				return []byte(content)
			}
			j := job(first, time.Time{})
			j.Properties = map[string]any{"tier": c.tier}
			checks, results, optional, problem := choose([]pool.Check{hello, critical, extra, other}, j, file(c.head), file(c.base))
			var got strings.Builder
			for i := range checks {
				got.WriteString(checks[i].Name + "(" + results[i].Rule + ") ")
			}
			got.WriteString("| " + strings.Join(optional, " "))
			if got.String() != c.want || (problem == "") != (c.problem == "") || !strings.Contains(problem, c.problem) {
				t.Errorf("got %s, %q, want %s, %q", got.String(), problem, c.want, c.problem)
			}
		})
	}
}

func TestACheckRunsWhereItsFilesAre(t *testing.T) {
	step := check.Step{Name: "s"}
	for _, c := range []struct {
		include, when []string
		file          string
		want          int
	}{
		{nil, nil, "README.md", 1},
		{[]string{"*.tf"}, nil, "infra/main.tf", 1},
		{[]string{"*.tf"}, nil, "README.md", 0},
		{[]string{"*.tf", "go.mod"}, []string{"go.mod"}, "main.tf", 0},
		{[]string{"*.tf", "go.mod"}, []string{"go.mod"}, "go.mod", 1},
	} {
		step.When = c.when
		of := pool.Check{Type: check.Type{Inputs: check.Inputs{Include: c.include}, Steps: []check.Step{step}}}
		if steps, _ := plan(of, ghclient.Head{}, map[string][]byte{c.file: nil}); len(steps) != c.want {
			t.Errorf("include %q and when %q run %d steps on %s, want %d", c.include, c.when, len(steps), c.file, c.want)
		}
	}
}

func TestAStepRunsWhenItHasSomethingToRead(t *testing.T) {
	f := &fake{checks: []pool.Check{scan}, files: map[string][]byte{"ci.yml": []byte("on: push")}, result: task.Result{}}
	after(t, f, func(p *Pipeline) { enqueue(t, p, job(first, time.Now())) })
	if len(f.tasks) != 1 || len(f.tasks[0].Steps) != 1 {
		t.Fatalf("got %+v", f.tasks)
	}
	step := f.tasks[0].Steps[0]
	if step.Cmd[0] != "a" || !maps.Equal(step.Env, map[string]string{"X": "1", "CHECK_REPOSITORY": "o/r"}) || string(f.tasks[0].Files["ci.yml"]) != "on: push" {
		t.Errorf("got %+v", f.tasks[0])
	}
}

func TestOnlyTheNewestHeadIsChecked(t *testing.T) {
	const passed, one = "d/required@", " completed success: 1 of 1 required checks passed"
	ok := task.Result{Stdout: []byte("Hi")}
	for name, c := range map[string]struct {
		do   func(*testing.T, *Pipeline, time.Time)
		want []string
	}{
		"a newer head replaces the one before": {func(t *testing.T, p *Pipeline, now time.Time) {
			enqueue(t, p, job(first, now))
			enqueue(t, p, job(second, now.Add(time.Second)))
		}, []string{"d/hello@2 completed success: Hi", passed + "2" + one}},
		"an older head that comes late does not": {func(t *testing.T, p *Pipeline, now time.Time) {
			enqueue(t, p, job(second, now.Add(time.Second)))
			enqueue(t, p, job(first, now))
		}, []string{"d/hello@2 completed success: Hi", passed + "2" + one}},
		"the same delivery twice is one job": {func(t *testing.T, p *Pipeline, now time.Time) {
			enqueue(t, p, job(first, now))
			enqueue(t, p, job(first, now))
		}, []string{"d/hello@1 completed success: Hi", passed + "1" + one}},
		"an old head run again leaves the newest alone": {func(t *testing.T, p *Pipeline, now time.Time) {
			enqueue(t, p, job(second, now))
			again := job(first, now.Add(time.Minute))
			again.Again = true
			enqueue(t, p, again)
			enqueue(t, p, again) // of another of its check runs
		}, []string{"d/hello@1 completed success: Hi", "d/hello@2 completed success: Hi", passed + "1" + one, passed + "2" + one}},
	} {
		t.Run(name, func(t *testing.T) {
			got := after(t, &fake{checks: []pool.Check{hello}, result: ok}, func(p *Pipeline) { c.do(t, p, time.Now()) })
			if !slices.Equal(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestAStopTellsThoseItCutsShort(t *testing.T) {
	f := &fake{checks: []pool.Check{hello}}
	synctest.Test(t, func(t *testing.T) {
		p := New(f, f, "d/required", slog.New(slog.DiscardHandler), telemetry.NoTracer())
		enqueue(t, p, job(first, time.Now()))
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		p.Stop(ctx)
		if err := p.Enqueue(job(second, time.Now())); !errors.Is(err, ErrStopping) {
			t.Errorf("a job after the stop: %v", err)
		}
	})
	want := []string{"d/hello@1 completed failure: This check could not run", "d/required@1 completed failure: 1 of 1 required checks failed"}
	if !slices.Equal(f.reports, want) || !strings.Contains(f.summaries[0], "(`stopped`)") {
		t.Errorf("got %q, %q", f.reports, f.summaries)
	}
}

func TestAFullQueueRefuses(t *testing.T) {
	f := &fake{checks: []pool.Check{hello}, result: task.Result{}}
	synctest.Test(t, func(t *testing.T) {
		p := New(f, f, "d/required", slog.New(slog.DiscardHandler), telemetry.NoTracer())
		for i := range maxJobs + 1 {
			j := job(first, time.Now())
			j.Number = i
			if err := p.Enqueue(j); (err != nil) != (i == maxJobs) || err != nil && !errors.Is(err, ErrFull) {
				t.Fatalf("job %d: %v", i, err)
			}
		}
		p.Stop(t.Context())
	})
	if len(f.reports) != 2*maxJobs {
		t.Errorf("%d check runs for %d jobs", len(f.reports), maxJobs)
	}
}
