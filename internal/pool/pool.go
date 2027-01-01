// Package pool gives each job a check pod that no other job has used. The pool
// operator keeps warm pods ready; this package claims one, sends it one task
// and deletes it, whatever happened.
package pool

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/depthmark/ci-check/internal/check"
	"github.com/depthmark/ci-check/internal/kube"
	"github.com/depthmark/ci-check/internal/sandbox"
	"github.com/depthmark/ci-check/internal/task"
	"github.com/depthmark/ci-check/internal/telemetry"
)

const (
	refreshEvery = 10 * time.Second

	// waitAtMost is how long a job may wait for a pod, and then for a turn.
	waitAtMost = 10 * time.Minute

	// pollEvery is how often a pool without a warm pod is looked at again.
	pollEvery = 500 * time.Millisecond

	// answerMargin is what checkd gets on top of the task's own timeout, to
	// write its files and answer.
	answerMargin   = 30 * time.Second
	maxAnswerBytes = 48 << 20

	// memoryBudget is what the jobs that read files and send them may hold at
	// once, and jobBytes what one of them may hold at most: the files it reads
	// (ghclient's maxReadBytes) and its answer. The container has headroom
	// above the budget for the copies made while encoding and decoding. The
	// budget, not a count, bounds the jobs, so that a few large ones cannot
	// take the service down.
	memoryBudget = 1 << 30
	jobBytes     = 5<<20 + maxAnswerBytes
	maxActive    = memoryBudget / jobBytes
)

// Check is a check type that has a program to run.
type Check struct {
	check.Type
	Name       string
	Pool       string        // empty when none runs it
	Timeout    time.Duration // of all its steps together
	Generation int64         // of the check type: a pod is only for the one it was made for
}

// Pod is the one a job had, as the Kubernetes API names it.
type Pod struct {
	Name string
	UID  string
	Node string

	// Started is when it started the first step, as far as its answer tells.
	Started time.Time

	ip string
}

// Pools claims the pods of one sandbox namespace. It is safe for concurrent
// use.
type Pools struct {
	api    *kube.Client
	pods   string // the API path of the namespace's pods
	custom string // and the one its check types and pools are under
	port   int
	taken  string // the name of a check run that no check may report in
	logger *slog.Logger
	active chan struct{}

	mu      sync.Mutex
	checks  []Check            // guarded by mu
	demands map[string]*demand // guarded by mu, by pool
}

// demand is what the pool operator reads of one pool.
type demand struct {
	turn            chan struct{} // held by the one job that looks for a pod
	waiting, claims int           // guarded by Pools.mu
}

// object is a Kubernetes object, as far as this package reads it.
type object[Spec any] struct {
	Metadata struct {
		Name       string `json:"name"`
		UID        string `json:"uid"`
		Generation int64  `json:"generation"`
	} `json:"metadata"`
	Spec   Spec `json:"spec"`
	Status struct {
		PodIP      string      `json:"podIP"`
		Conditions []condition `json:"conditions"`
	} `json:"status"`
}

type condition struct {
	Type   string `json:"type"`
	Status string `json:"status"`
}

type list[Spec any] struct {
	Items []object[Spec] `json:"items"`
}

// New reads the checks once, so a service that may not read them does not
// start. None of them may report in the check run called taken.
func New(ctx context.Context, api *kube.Client, namespace, taken string, logger *slog.Logger) (*Pools, error) {
	p := &Pools{
		api:     api,
		pods:    "/api/v1/namespaces/" + namespace + "/pods",
		custom:  "/apis/checks.depthmark.dev/v1alpha1/namespaces/" + namespace,
		port:    sandbox.AgentPort,
		taken:   taken,
		logger:  logger,
		active:  make(chan struct{}, maxActive),
		demands: map[string]*demand{},
	}
	if err := p.refresh(ctx); err != nil {
		return nil, err
	}
	return p, nil
}

// Run follows the changes of the checks until ctx ends.
func (p *Pools) Run(ctx context.Context) {
	for tick := time.Tick(refreshEvery); ; {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			if err := p.refresh(ctx); err != nil && ctx.Err() == nil {
				p.logger.Error("checks not read again, so the last ones stay", "error", err)
			}
		}
	}
}

// Checks returns those that a pull request can be checked for: each check type
// that has a program to run. One without a pool is there too, because a check
// that is required must not go missing.
func (p *Pools) Checks() []Check {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.checks
}

func (p *Pools) refresh(ctx context.Context) error {
	var types list[check.Type]
	var pools list[struct {
		CheckType          string `json:"checkType"`
		TaskTimeoutSeconds int    `json:"taskTimeoutSeconds"`
	}]
	if err := p.api.Do(ctx, http.MethodGet, p.custom+"/checktypes", "", nil, &types); err != nil {
		return fmt.Errorf("listing the check types: %w", err)
	}
	if err := p.api.Do(ctx, http.MethodGet, p.custom+"/sandboxpools", "", nil, &pools); err != nil {
		return fmt.Errorf("listing the pools: %w", err)
	}
	var checks []Check
	for _, t := range types.Items {
		if len(t.Spec.Steps) == 0 {
			continue
		}
		// Of two check runs with one name GitHub keeps the last, so one that
		// passes could hide one that fails.
		if t.Spec.ReportsIn == p.taken {
			return fmt.Errorf("check type %s reports in %q, which sums up the others", t.Metadata.Name, p.taken)
		}
		if i := slices.IndexFunc(checks, func(c Check) bool { return c.ReportsIn == t.Spec.ReportsIn }); i >= 0 {
			return fmt.Errorf("check types %s and %s both report in %q", checks[i].Name, t.Metadata.Name, t.Spec.ReportsIn)
		}
		c := Check{Type: t.Spec, Name: t.Metadata.Name, Generation: t.Metadata.Generation}
		for _, pool := range pools.Items {
			// shortcut: the first pool of a type runs all its jobs, choose by repository when a type needs two
			if pool.Spec.CheckType == c.Name {
				c.Pool, c.Timeout = pool.Metadata.Name, time.Duration(pool.Spec.TaskTimeoutSeconds)*time.Second
				break
			}
		}
		checks = append(checks, c)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.checks = checks
	for _, c := range checks {
		if c.Pool != "" && p.demands[c.Pool] == nil {
			p.demands[c.Pool] = &demand{turn: make(chan struct{}, 1)}
		}
	}
	return nil
}

// ServeHTTP answers the pool operator, which grows each pool by its demand.
func (p *Pools) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	for name, d := range p.demands {
		_, _ = fmt.Fprintf(w, "depthmark_checks_pool_waiting{pool=%q} %d\ndepthmark_checks_pool_claims_total{pool=%q} %d\n", name, d.waiting, name, d.claims)
	}
}

// Do runs the task that prepare returns in a pod of its own. A task without a
// step needs no pod and gets no result. A pod that is lost is replaced once.
func (p *Pools) Do(ctx context.Context, c Check, job string, prepare func(context.Context) (task.Task, error)) ([]task.Result, Pod, error) {
	p.mu.Lock()
	d := p.demands[c.Pool]
	p.mu.Unlock()
	if d == nil {
		d = &demand{} // no pool runs it, and none reads this
	}
	counted := 0
	wants := func(pods int) { // what this job adds to the demand
		p.mu.Lock()
		defer p.mu.Unlock()
		d.waiting += pods - counted
		counted = pods
	}
	defer wants(0)

	var results []task.Result
	var pod Pod
	var err error
	for range 2 {
		var lost bool
		results, pod, lost, err = p.attempt(ctx, c, d, job, prepare, wants)
		if !lost {
			break
		}
		p.logger.Warn("check pod lost", "pool", c.Pool, "pod", pod.Name, "job", job, "error", err)
	}
	return results, pod, err
}

// attempt is one try of Do, with a wait of its own. It claims a pod before it
// takes a turn: a job waiting for a pod holds no turn that another pool could
// use, and holds no files either. lost says that the pod failed before it
// answered.
func (p *Pools) attempt(ctx context.Context, c Check, d *demand, job string, prepare func(context.Context) (task.Task, error), wants func(int)) (results []task.Result, pod Pod, lost bool, err error) {
	waiting, cancel := context.WithTimeoutCause(ctx, waitAtMost, fmt.Errorf("nothing for %s", waitAtMost))
	defer cancel()
	if c.Pool != "" {
		wants(1)
		_, claiming := telemetry.Step(ctx, telemetry.Queue, "pod")
		pod, err = p.claim(waiting, c.Pool, c.Generation, d, job)
		claiming.End(err)
		wants(0)
		if err != nil {
			return nil, Pod{}, false, err
		}
	}
	claimed := time.Now()
	_, turn := telemetry.Step(ctx, telemetry.Queue, "turn")
	select {
	case p.active <- struct{}{}:
		defer func() { <-p.active }()
		turn.End(nil)
	case <-waiting.Done():
		err := fmt.Errorf("waiting for a turn: %w", context.Cause(waiting))
		turn.End(err)
		p.release(ctx, pod)
		return nil, Pod{}, false, err
	}
	t, err := prepare(waiting)
	if err != nil || len(t.Steps) == 0 {
		p.release(ctx, pod)
		return nil, Pod{}, false, err
	}
	if c.Pool == "" {
		return nil, Pod{}, false, errors.New("no pool runs this check")
	}
	t.TimeoutSeconds = int(c.Timeout / time.Second)

	results, err = p.send(ctx, pod, c.Timeout+answerMargin, t)
	answered := time.Now()
	scans, changed := credible(results, answered.Sub(claimed))
	if changed {
		p.logger.Warn("check pod sent times that cannot be", "pool", c.Pool, "pod", pod.Name, "pod_uid", pod.UID, "job", job)
	}
	pod.Started = answered.Add(-scans)
	telemetry.Record(ctx, telemetry.Setup, "send", claimed, pod.Started, err)
	_, deleting := telemetry.Step(ctx, telemetry.Cleanup, "pod")
	p.delete(ctx, pod)
	deleting.End(nil)
	return results, pod, err != nil && ctx.Err() == nil, err
}

// release gives back a pod that was claimed but never sent a task, so that it
// is warm again and the pool does not replace it. A pod that cannot be given
// back is deleted.
func (p *Pools) release(ctx context.Context, pod Pod) {
	if pod.Name == "" { // none was claimed
		return
	}
	path := func(key string) string { return "/metadata/labels/" + strings.ReplaceAll(key, "/", "~1") }
	annotation := func(key string) string { return "/metadata/annotations/" + strings.ReplaceAll(key, "/", "~1") }
	type op struct {
		Op    string  `json:"op"`
		Path  string  `json:"path"`
		Value *string `json:"value,omitzero"`
	}
	value := func(s string) *string { return &s }
	ops := []op{
		{Op: "test", Path: path(sandbox.LabelState), Value: value(sandbox.StateClaimed)},
		{Op: "replace", Path: path(sandbox.LabelState), Value: value(sandbox.StateWarm)},
		{Op: "remove", Path: annotation(sandbox.AnnotationClaim)},
		{Op: "replace", Path: annotation(sandbox.AnnotationClaimedAt), Value: value("")},
	}
	if err := p.api.Do(context.WithoutCancel(ctx), http.MethodPatch, p.pods+"/"+pod.Name, "application/json-patch+json", ops, nil); err != nil {
		p.logger.Warn("check pod not given back, so deleted", "pod", pod.Name, "error", err)
		p.delete(ctx, pod)
	}
}

// credible makes the times in results fit in the time their pod took, and says
// how long the steps took together, and whether it had to change something.
func credible(results []task.Result, took time.Duration) (steps time.Duration, changed bool) {
	left := took.Milliseconds()
	for i := range results {
		r := &results[i]
		was := *r
		r.Millis = min(max(r.Millis, 0), left)
		r.CPUMillis, r.MaxRSSKiB = max(r.CPUMillis, 0), max(r.MaxRSSKiB, 0)
		changed = changed || r.Millis != was.Millis || r.CPUMillis != was.CPUMillis || r.MaxRSSKiB != was.MaxRSSKiB
		left -= r.Millis
		steps += time.Duration(r.Millis) * time.Millisecond
	}
	return steps, changed
}

// claim takes a warm pod out of its pool for good. The pod must be one made for
// generation of its check type: one made for an older spec may lack the steps.
func (p *Pools) claim(ctx context.Context, pool string, generation int64, d *demand, job string) (Pod, error) {
	select {
	case d.turn <- struct{}{}:
		defer func() { <-d.turn }()
	case <-ctx.Done():
		return Pod{}, fmt.Errorf("waiting for a pod of %s: %w", pool, context.Cause(ctx))
	}
	for {
		pod, err := p.tryClaim(ctx, pool, generation, job)
		if pod.Name != "" {
			p.mu.Lock()
			defer p.mu.Unlock()
			d.claims++
			return pod, nil
		}
		select {
		case <-ctx.Done():
			return Pod{}, fmt.Errorf("waiting for a pod of %s: %w", pool, errors.Join(context.Cause(ctx), err))
		case <-time.After(pollEvery):
		}
	}
}

// tryClaim returns no pod when the pool has none free, and the last error it
// met on the way.
func (p *Pools) tryClaim(ctx context.Context, pool string, generation int64, job string) (Pod, error) {
	selector := url.Values{"labelSelector": {sandbox.LabelPool + "=" + pool + "," + sandbox.LabelState + "=" + sandbox.StateWarm +
		"," + sandbox.LabelGeneration + "=" + strconv.FormatInt(generation, 10)}}
	var pods list[struct {
		NodeName string `json:"nodeName"`
	}]
	if err := p.api.Do(ctx, http.MethodGet, p.pods+"?"+selector.Encode(), "", nil, &pods); err != nil {
		return Pod{}, fmt.Errorf("listing the warm pods: %w", err)
	}
	label := func(name string) string { return "/metadata/labels/" + strings.ReplaceAll(name, "/", "~1") }
	annotation := func(name string) string { return "/metadata/annotations/" + strings.ReplaceAll(name, "/", "~1") }
	type op struct {
		Op    string `json:"op"`
		Path  string `json:"path"`
		Value string `json:"value"`
	}
	claim := []op{
		// The API server refuses the whole patch when another job was first.
		{"test", label(sandbox.LabelState), sandbox.StateWarm},
		{"replace", label(sandbox.LabelState), sandbox.StateClaimed},
		{"add", annotation(sandbox.AnnotationClaim), job},
		{"add", annotation(sandbox.AnnotationClaimedAt), time.Now().UTC().Format(time.RFC3339)},
	}
	var last error
	for _, i := range rand.Perm(len(pods.Items)) {
		pod := pods.Items[i]
		if !slices.Contains(pod.Status.Conditions, condition{"Ready", "True"}) || pod.Status.PodIP == "" {
			continue
		}
		err := p.api.Do(ctx, http.MethodPatch, p.pods+"/"+pod.Metadata.Name, "application/json-patch+json", claim, nil)
		if err == nil {
			return Pod{Name: pod.Metadata.Name, UID: pod.Metadata.UID, Node: pod.Spec.NodeName, ip: pod.Status.PodIP}, nil
		}
		last = fmt.Errorf("claiming %s: %w", pod.Metadata.Name, err)
	}
	return Pod{}, last
}

// send gives pod its task. It trusts the certificate that the pod wrote in its
// log, and no other.
func (p *Pools) send(ctx context.Context, pod Pod, timeout time.Duration, t task.Task) ([]task.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var log []byte
	if err := p.api.Do(ctx, http.MethodGet, p.pods+"/"+pod.Name+"/log?limitBytes=4096", "", nil, &log); err != nil {
		return nil, fmt.Errorf("reading its log: %w", err)
	}
	trusted := x509.NewCertPool()
	if !trusted.AppendCertsFromPEM(log) {
		return nil, errors.New("its log holds no certificate")
	}
	body, err := json.Marshal(t)
	if err != nil {
		return nil, fmt.Errorf("encoding the task: %w", err)
	}
	address := "https://" + net.JoinHostPort(pod.ip, strconv.Itoa(p.port)) + task.Path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("building the request: %w", err)
	}
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: trusted, ServerName: task.ServerName},
	}}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sending the task: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		why, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return nil, fmt.Errorf("checkd answered %s: %s", resp.Status, why)
	}
	var results []task.Result
	if err := json.UnmarshalRead(io.LimitReader(resp.Body, maxAnswerBytes), &results); err != nil {
		return nil, fmt.Errorf("reading the results: %w", err)
	}
	if len(results) != len(t.Steps) {
		return nil, fmt.Errorf("%d results for %d steps", len(results), len(t.Steps))
	}
	return results, nil
}

// delete also runs when the job was cancelled. The pool operator deletes the
// pods this misses, some minutes later.
func (p *Pools) delete(ctx context.Context, pod Pod) {
	if pod.Name == "" { // none was claimed: the path would be the whole collection
		return
	}
	err := p.api.Do(context.WithoutCancel(ctx), http.MethodDelete, p.pods+"/"+pod.Name, "", nil, nil)
	if err != nil && !kube.NotFound(err) {
		p.logger.Error("check pod not deleted", "pod", pod.Name, "error", err)
	}
}
