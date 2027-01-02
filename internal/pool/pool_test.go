package pool

import (
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/depthmark/ci-check/internal/checkd"
	"github.com/depthmark/ci-check/internal/kube"
	"github.com/depthmark/ci-check/internal/task"
	"github.com/depthmark/ci-check/internal/telemetry"
)

const (
	helloType = `{"metadata": {"name": "hello"}, "spec": {"grants": [], "reportsIn": "d/hello", "steps": [{"name": "h", "cmd": ["echo"]}]}}`
	helloPool = `{"metadata": {"name": "hello-pool"}, "spec": {"checkType": "hello", "taskTimeoutSeconds": 20}}`
)

// cluster is an API server with one pool of one warm pod at a time, which it
// replaces as soon as a job claims it. Every pod is a real checkd at the same
// address, so a pod is known by the agent that answers.
type cluster struct {
	t            *testing.T
	types, pools string
	log          string // what the pods log, their certificate if empty
	last         bool   // no pod replaces the first one

	mu      sync.Mutex
	made    int // guarded by mu, as what follows
	state   map[string]string
	deleted []string
	agents  map[string]*checkd.Agent
	current string // the pod that answers at the address
}

func (c *cluster) add() {
	c.made++
	name := fmt.Sprint("pod-", c.made)
	c.state[name], c.agents[name] = "warm", checkd.New(c.t.TempDir())
}

func (c *cluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	name := strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/box/pods/")
	switch {
	case strings.HasSuffix(r.URL.Path, "/checktypes"):
		_, _ = io.WriteString(w, `{"items": [`+c.types+`]}`)
	case strings.HasSuffix(r.URL.Path, "/sandboxpools"):
		_, _ = io.WriteString(w, `{"items": [`+c.pools+`]}`)
	case strings.HasSuffix(name, "/log"):
		_, _ = io.WriteString(w, c.log+"\n")
	case r.Method == http.MethodPatch:
		data, _ := io.ReadAll(r.Body)
		if strings.Contains(string(data), `"value":"claimed"},{"op":"replace"`) { // given back, unsent
			if c.state[name] != "claimed" {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			c.state[name] = "warm"
			return
		}
		if c.state[name] != "warm" || !strings.HasPrefix(string(data), `[{"op":"test","path":"/metadata/labels/checks.depthmark.dev~1state","value":"warm"},`) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		c.state[name], c.current = "claimed", name
		if !strings.Contains(string(data), `{"op":"add","path":"/metadata/annotations/checks.depthmark.dev~1claim","value":"job-`) {
			c.t.Errorf("the claim names no job: %s", data)
		}
	case r.Method == http.MethodDelete:
		c.deleted = append(c.deleted, name)
		delete(c.state, name)
		if !c.last {
			c.add()
		}
	case r.URL.Query().Get("labelSelector") == "checks.depthmark.dev/pool=hello-pool,checks.depthmark.dev/state=warm,checks.depthmark.dev/check-type-generation=0":
		var items []string
		for name, state := range c.state {
			if state == "warm" {
				items = append(items, `{"metadata": {"name": "`+name+`"}, "status": {"podIP": "127.0.0.1", "conditions": [{"type": "Ready", "status": "True"}]}}`)
			}
		}
		_, _ = io.WriteString(w, `{"items": [{"metadata": {"name": "booting"}, "status": {"podIP": "127.0.0.1"}}`+strings.Join(append([]string{""}, items...), ",")+`]}`)
	default:
		c.t.Errorf("unexpected call: %s %s", r.Method, r.URL)
	}
}

func start(t *testing.T, c *cluster) (*Pools, error) {
	t.Helper()
	c.t, c.state, c.agents = t, map[string]string{}, map[string]*checkd.Agent{}
	c.add()

	cert, public, err := checkd.Certificate()
	if err != nil {
		t.Fatal(err)
	}
	if c.log == "" {
		c.log = string(public)
	}
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	pod := &http.Server{ReadHeaderTimeout: time.Second, ErrorLog: slog.NewLogLogger(slog.DiscardHandler, 0),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c.mu.Lock()
			agent := c.agents[c.current]
			c.mu.Unlock()
			agent.ServeHTTP(w, r)
		})}
	go func() { _ = pod.Serve(l) }()
	t.Cleanup(func() { _ = pod.Close() })

	api := httptest.NewTLSServer(c)
	t.Cleanup(api.Close)
	ca, token := filepath.Join(t.TempDir(), "ca"), filepath.Join(t.TempDir(), "token")
	block := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw})
	if err := errors.Join(os.WriteFile(ca, block, 0o600), os.WriteFile(token, []byte("t"), 0o600)); err != nil {
		t.Fatal(err)
	}
	client, err := kube.New(api.URL, ca, token)
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(t.Context(), client, "box", "d/required", slog.New(slog.DiscardHandler))
	if p != nil {
		p.port = l.Addr().(*net.TCPAddr).Port
	}
	return p, err
}

func hello(context.Context) (task.Task, error) {
	return task.Task{Steps: []task.Step{{Cmd: []string{"echo", "hi"}}}}, nil
}

func metrics(p *Pools) string {
	w := httptest.NewRecorder()
	p.ServeHTTP(w, nil)
	return w.Body.String()
}

func TestEachJobHasAPodOfItsOwn(t *testing.T) {
	c := &cluster{types: helloType, pools: helloPool}
	p, err := start(t, c)
	if err != nil {
		t.Fatal(err)
	}
	const jobs = 8
	var wg sync.WaitGroup
	pods := make([]string, jobs)
	for i := range jobs {
		wg.Go(func() {
			results, pod, err := p.Do(t.Context(), p.Checks()[0], fmt.Sprint("job-", i), hello)
			if err != nil || len(results) != 1 || string(results[0].Stdout) != "hi\n" {
				t.Errorf("job %d: %v, %+v", i, err, results)
			}
			pods[i] = pod.Name
		})
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, name := range pods {
		if seen[name] {
			t.Errorf("%s ran two jobs", name)
		}
		seen[name] = true
	}
	if len(c.deleted) != jobs || len(c.state) != 1 {
		t.Errorf("%d pods deleted and %d left, want %d and 1", len(c.deleted), len(c.state), jobs)
	}
	want := "depthmark_checks_pool_waiting{pool=\"hello-pool\"} 0\ndepthmark_checks_pool_claims_total{pool=\"hello-pool\"} 8\n"
	if got := metrics(p); got != want {
		t.Errorf("metrics\n%swant\n%s", got, want)
	}
}

func TestAJobTellsWhereItsTimeWent(t *testing.T) {
	p, err := start(t, &cluster{types: helloType, pools: helloPool})
	if err != nil {
		t.Fatal(err)
	}
	spans := tracetest.NewInMemoryExporter()
	began := time.Now()
	ctx, run := telemetry.NewTracer(sdktrace.NewSimpleSpanProcessor(spans)).Run(t.Context(), telemetry.NewTraceID(), began)
	results, pod, err := p.Do(ctx, p.Checks()[0], "job-1", hello)
	run.End(err)
	if err != nil || len(results) != 1 {
		t.Fatalf("%+v, %v", results, err)
	}
	if pod.Started.Before(began) || pod.Started.Add(time.Duration(results[0].Millis)*time.Millisecond).After(time.Now()) {
		t.Errorf("the first step started at %s, and the job at %s", pod.Started, began)
	}
	var got []string
	for _, s := range spans.GetSpans() {
		got = append(got, s.Name)
	}
	if want := []string{"queue pod", "queue turn", "setup send", "cleanup pod", "run ci-check"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// The times come from a pod that ran a scanner on someone's files.
func TestTheTimesOfAPodFitInWhatItTook(t *testing.T) {
	for name, c := range map[string]struct {
		millis  []int64
		cpu     int64
		want    []int64
		changed bool
	}{
		"credible": {[]int64{300, 700}, 5, []int64{300, 700}, false},
		"too long": {[]int64{300, 1 << 62, 5}, 5, []int64{300, 700, 0}, true},
		"negative": {[]int64{-5, 300}, 5, []int64{0, 300}, true},
		"used":     {[]int64{300}, -1, []int64{300}, true},
	} {
		t.Run(name, func(t *testing.T) {
			var results []task.Result
			for _, ms := range c.millis {
				results = append(results, task.Result{Millis: ms, CPUMillis: c.cpu, MaxRSSKiB: c.cpu})
			}
			steps, changed := credible(results, time.Second)
			var total int64
			for i, r := range results {
				total += r.Millis
				if r.Millis != c.want[i] || r.CPUMillis < 0 || r.MaxRSSKiB < 0 {
					t.Errorf("step %d: %+v, want %d ms", i, r, c.want[i])
				}
			}
			if changed != c.changed || steps != time.Duration(total)*time.Millisecond || steps > time.Second {
				t.Errorf("got %s, changed: %t", steps, changed)
			}
		})
	}
}

func TestAPodWithAnotherCertificateGetsNothing(t *testing.T) {
	_, another, err := checkd.Certificate()
	if err != nil {
		t.Fatal(err)
	}
	for name, log := range map[string]string{"another": string(another), "none": "panic: x"} {
		want := "its log holds no certificate"
		if log == string(another) {
			want = "certificate signed by unknown authority"
		}
		t.Run(name, func(t *testing.T) {
			c := &cluster{types: helloType, pools: helloPool, log: log}
			p, err := start(t, c)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := p.Do(t.Context(), p.Checks()[0], "job-1", hello); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("got %v", err)
			}
			for name, agent := range c.agents {
				w := httptest.NewRecorder()
				agent.ServeHTTP(w, httptest.NewRequest(http.MethodPost, task.Path, strings.NewReader("{}")))
				if w.Code != http.StatusOK {
					t.Errorf("%s had been sent a task", name)
				}
			}
			if len(c.deleted) != 2 {
				t.Errorf("%d pods deleted, want the first and the one that replaced it", len(c.deleted))
			}
		})
	}
}

// A pool that may shrink to no pod makes one for waiting jobs only.
func TestAJobThatLostItsPodIsDemandAgain(t *testing.T) {
	c := &cluster{types: helloType, pools: helloPool, log: "panic: x", last: true}
	p, err := start(t, c)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = p.Do(ctx, p.Checks()[0], "job-1", hello)
	}()
	lost := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.deleted) == 1
	}
	for end := time.Now().Add(5 * time.Second); !lost() || !strings.HasPrefix(metrics(p), `depthmark_checks_pool_waiting{pool="hello-pool"} 1`); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("its pod is lost: %t, and the demand\n%s", lost(), metrics(p))
		}
	}
	cancel()
	<-done
	if got := metrics(p); !strings.HasPrefix(got, `depthmark_checks_pool_waiting{pool="hello-pool"} 0`) {
		t.Errorf("after it gave up:\n%s", got)
	}
}

func TestAJobThatNeedsNoPodGivesBackTheOneItClaimed(t *testing.T) {
	c := &cluster{types: helloType, pools: helloPool}
	p, err := start(t, c)
	if err != nil {
		t.Fatal(err)
	}
	broken := errors.New("no files")
	for want, prepare := range map[error]func(context.Context) (task.Task, error){
		nil:    func(context.Context) (task.Task, error) { return task.Task{}, nil },
		broken: func(context.Context) (task.Task, error) { return task.Task{}, broken },
	} {
		if results, _, err := p.Do(t.Context(), p.Checks()[0], "job-1", prepare); !errors.Is(err, want) || results != nil {
			t.Errorf("got %v, %v, want %v", results, err, want)
		}
	}
	if len(c.deleted) != 0 || c.state["pod-1"] != "warm" {
		t.Errorf("a pod was deleted or left claimed: %v %v", c.deleted, c.state)
	}
}

func TestAWaitingJobCountsAsDemandUntilItGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// No server here: the clock of this test only moves without one.
		turn := make(chan struct{}, 1)
		turn <- struct{}{} // another job holds the turn for the pod of p
		p := &Pools{active: make(chan struct{}, 1), demands: map[string]*demand{"p": {turn: turn}}}
		p.active <- struct{}{}
		done := make(chan error)
		go func() {
			_, _, err := p.Do(t.Context(), Check{Pool: "p"}, "job-1", hello)
			done <- err
		}()
		synctest.Wait()
		if got := metrics(p); !strings.HasPrefix(got, `depthmark_checks_pool_waiting{pool="p"} 1`) {
			t.Errorf("while it waits:\n%s", got)
		}
		if err := <-done; err == nil || !strings.Contains(err.Error(), "nothing for 10m") {
			t.Errorf("got %v", err)
		}
		if got := metrics(p); !strings.HasPrefix(got, `depthmark_checks_pool_waiting{pool="p"} 0`) {
			t.Errorf("after it gave up:\n%s", got)
		}
	})
}

func TestChecksAreTheTypesWithAProgram(t *testing.T) {
	c := &cluster{pools: helloPool, types: helloType +
		`, {"metadata": {"name": "no-pool"}, "spec": {"reportsIn": "d/no-pool", "steps": [{"name": "h", "cmd": ["echo"]}]}}` +
		`, {"metadata": {"name": "no-step"}, "spec": {"grants": []}}`}
	p, err := start(t, c)
	if err != nil {
		t.Fatal(err)
	}
	checks := p.Checks()
	if got, _ := json.Marshal(checks); len(checks) != 2 || checks[0].Name != "hello" || checks[0].Pool != "hello-pool" || checks[0].Timeout != 20*time.Second || checks[0].ReportsIn != "d/hello" ||
		checks[1].Name != "no-pool" || checks[1].Pool != "" {
		t.Fatalf("got %s", got)
	}
	// It must not pass, and where it has nothing to do it needs no pool.
	if results, _, err := p.Do(t.Context(), checks[1], "job-1", hello); err == nil || results != nil {
		t.Errorf("without a pool: got %v, %v", results, err)
	}
	if _, _, err := p.Do(t.Context(), checks[1], "job-1", func(context.Context) (task.Task, error) { return task.Task{}, nil }); err != nil {
		t.Errorf("without a pool and nothing to do: %v", err)
	}
	good := c.types
	for from, to := range map[string]string{`"name": "hello"`: `"name": "other"`, `"d/hello"`: `"d/required"`} {
		c.types = good + strings.Replace(","+helloType, from, to, 1)
		if err := p.refresh(t.Context()); err == nil || !strings.Contains(err.Error(), "report") {
			t.Errorf("a second check with %s: %v", to, err)
		}
	}
	if len(p.Checks()) != 2 {
		t.Error("the last good checks are gone")
	}
}
