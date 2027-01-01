package operator

import (
	"cmp"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/depthmark/ci-check/internal/kube"
)

// cluster is an API server that holds the lists it is given and records what
// it is asked to change.
type cluster struct {
	types, pools, pods []string // JSON objects; without types, one named scan
	refuse             string   // path to answer 500 to
	deployment         string   // the answer to an applied Deployment, as JSON
	writes             []string // method and path, in order
	bodies             map[string]object
}

func (c *cluster) operator(t *testing.T, cfg Config) *Operator {
	t.Helper()
	c.bodies = map[string]object{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Path[strings.LastIndex(r.URL.Path, "/namespaces/")+len("/namespaces/"):]
		if r.Method != http.MethodGet {
			c.writes = append(c.writes, r.Method+" "+name)
		}
		if c.refuse != "" && strings.Contains(name, c.refuse) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if r.Method == http.MethodGet {
			items := map[string][]string{"sandbox/checktypes": c.types, "sandbox/sandboxpools": c.pools, "sandbox/pods": c.pods}[name]
			if name == "sandbox/checktypes" && c.types == nil {
				items = []string{checkType("scan", "")}
			}
			if name == "sandbox/pods" && r.URL.Query().Get("labelSelector") != "checks.depthmark.dev/pool" {
				t.Errorf("the pods are listed with selector %q", r.URL.RawQuery)
			}
			_, _ = fmt.Fprintf(w, `{"items":[%s]}`, strings.Join(items, ","))
			return
		}
		data, _ := io.ReadAll(r.Body)
		if len(data) > 0 {
			var body object
			if err := json.Unmarshal(data, &body); err != nil {
				t.Errorf("%s %s: %v", r.Method, name, err)
			}
			c.bodies[name] = body
		}
		_, _ = io.WriteString(w, cmp.Or(c.deployment, "{}"))
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	ca, token := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "token")
	for path, data := range map[string][]byte{
		ca:    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}),
		token: []byte("t"),
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	api, err := kube.New(srv.URL, ca, token)
	if err != nil {
		t.Fatal(err)
	}
	o := New(cfg, api, slog.New(slog.DiscardHandler))
	o.now = func() time.Time { return start }
	return o
}

// at follows path into v, a list by index and an object by key.
func at(v any, path ...any) any {
	for _, p := range path {
		switch p := p.(type) {
		case int:
			list, _ := v.([]any)
			if p >= len(list) {
				return nil
			}
			v = list[p]
		case string:
			v, _ = v.(map[string]any)[p]
		}
	}
	return v
}

var testConfig = Config{
	Namespace: "sandbox", NetworkPolicy: networkPolicyKubernetes, AgentImage: "ci-check:1",
	Service: Peer{"ci-check", "checks-service"}, Broker: Peer{"ci-check", "checks-broker"},
}

func checkType(name, grants string) string {
	return fmt.Sprintf(`{"metadata":{"name":%q},"spec":{"grants":[%s]}}`, name, grants)
}

func pool(name, grants string) string {
	return fmt.Sprintf(`{"metadata":{"name":%q,"uid":"u-%s"},"spec":{"checkType":"scan","runtimeClassName":"runc","min":2,"max":6,"taskTimeoutSeconds":60,"resources":{"limits":{"memory":"1Gi"}},"grants":[%s]}}`, name, name, grants)
}

func claimedPod(name, pool, claimedAt string) string {
	return fmt.Sprintf(`{"metadata":{"name":%q,"creationTimestamp":"2026-12-24T14:59:50Z","labels":{"checks.depthmark.dev/pool":%q,"checks.depthmark.dev/state":"claimed"},"annotations":{"checks.depthmark.dev/claimed-at":%q}}}`, name, pool, claimedAt)
}

func TestPass_ClosesTheNetworkBeforeAnyPod(t *testing.T) {
	c := &cluster{pools: []string{pool("a", "")}}
	if err := c.operator(t, testConfig).pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"PATCH sandbox/networkpolicies/sandbox-closed", "PATCH sandbox/networkpolicies/sandbox-broker",
		"PATCH sandbox/deployments/a", "PATCH sandbox/sandboxpools/a/status",
	}
	if !slices.Equal(c.writes, want) {
		t.Errorf("got writes %q, want %q", c.writes, want)
	}

	c = &cluster{pools: []string{pool("a", "")}, pods: []string{claimedPod("old", "a", "2026-12-24T10:00:00Z")}, refuse: "sandbox-broker"}
	err := c.operator(t, testConfig).pass(t.Context())
	if err == nil || !strings.Contains(err.Error(), "closing the network") {
		t.Errorf("got %v, want the failed policy", err)
	}
	if len(c.writes) != 2 {
		t.Errorf("after a policy failed, got writes %q, want only the two policies", c.writes)
	}
}

func TestPass_EveryPodIsConfined(t *testing.T) {
	c := &cluster{pools: []string{pool("offline", ""), pool("online", `"github-read","osv"`)}}
	if err := c.operator(t, testConfig).pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]struct{ account, egress, grants any }{
		"offline": {"check-offline", nil, ""},
		"online":  {"check-online", "broker", "github-read,osv"},
	} {
		d := c.bodies["sandbox/deployments/"+name]
		tmpl := at(d, "spec", "template")
		container := at(tmpl, "spec", "containers", 0)
		for what, pair := range map[string][2]any{
			"service account":       {at(tmpl, "spec", "serviceAccountName"), want.account},
			"egress label":          {at(tmpl, "metadata", "labels", "checks.depthmark.dev/egress"), want.egress},
			"check type label":      {at(tmpl, "metadata", "labels", "checks.depthmark.dev/check-type"), "scan"},
			"grants":                {at(tmpl, "metadata", "annotations", "checks.depthmark.dev/grants"), want.grants},
			"runtime class":         {at(tmpl, "spec", "runtimeClassName"), "runc"},
			"host users":            {at(tmpl, "spec", "hostUsers"), false},
			"mounted token":         {at(tmpl, "spec", "automountServiceAccountToken"), false},
			"service variables":     {at(tmpl, "spec", "enableServiceLinks"), false},
			"non-root":              {at(tmpl, "spec", "securityContext", "runAsNonRoot"), true},
			"seccomp":               {at(tmpl, "spec", "securityContext", "seccompProfile", "type"), "RuntimeDefault"},
			"privilege escalation":  {at(container, "securityContext", "allowPrivilegeEscalation"), false},
			"read-only root":        {at(container, "securityContext", "readOnlyRootFilesystem"), true},
			"user":                  {at(tmpl, "spec", "securityContext", "runAsUser"), 65532.0},
			"dropped capabilities":  {at(container, "securityContext", "capabilities", "drop", 0), "ALL"},
			"memory limit":          {at(container, "resources", "limits", "memory"), "1Gi"},
			"work kept in memory":   {at(tmpl, "spec", "volumes", 0, "emptyDir", "medium"), "Memory"},
			"claim leaves the pool": {at(d, "spec", "selector", "matchLabels", "checks.depthmark.dev/state"), "warm"},
			"owner":                 {at(d, "metadata", "ownerReferences", 0, "uid"), "u-" + name},
			"replicas":              {at(d, "spec", "replicas"), 2.0},
		} {
			if pair[0] != pair[1] {
				t.Errorf("%s: %s is %v, want %v", name, what, pair[0], pair[1])
			}
		}
	}
}

func TestPass_ACheckTypeNamesTheImages(t *testing.T) {
	type mount struct{ image, path string }
	c := &cluster{
		types: []string{
			checkType("scan", ""),
			`{"metadata":{"name":"tools"},"spec":{"image":"root@sha256:0","tools":{"b":{"image":"b@sha256:1"},"a":{"image":"a@sha256:2"}}}}`,
		},
		pools: []string{pool("plain", ""), strings.Replace(pool("tools", ""), `"scan"`, `"tools"`, 1)},
	}
	if err := c.operator(t, testConfig).pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	agent := mount{"ci-check:1", "/tools/ci-check"}
	for name, want := range map[string]struct {
		root  string
		tools []mount
	}{
		"plain": {"ci-check:1", []mount{agent}},
		"tools": {"root@sha256:0", []mount{agent, {"a@sha256:2", "/tools/a"}, {"b@sha256:1", "/tools/b"}}},
	} {
		spec := at(c.bodies["sandbox/deployments/"+name], "spec", "template", "spec")
		container := at(spec, "containers", 0)
		if got := at(container, "image"); got != want.root {
			t.Errorf("%s: runs %v, want %s", name, got, want.root)
		}
		if got := at(container, "command", 0); got != "/tools/ci-check/checkd" {
			t.Errorf("%s: starts %v", name, got)
		}
		var got []mount
		for i := 1; at(spec, "volumes", i) != nil; i++ { // the first is /work
			volume, mounted := at(spec, "volumes", i), at(container, "volumeMounts", i)
			if at(volume, "name") != at(mounted, "name") || at(mounted, "readOnly") != true {
				t.Errorf("%s: volume %v is mounted as %v", name, volume, mounted)
			}
			got = append(got, mount{at(volume, "image", "reference").(string), at(mounted, "mountPath").(string)})
		}
		if !slices.Equal(got, want.tools) {
			t.Errorf("%s: finds %v, want %v", name, got, want.tools)
		}
	}
}

func TestPass_ACheckTypeSetsTheDefaultGrants(t *testing.T) {
	of := func(checkType, pool string) string { return strings.Replace(pool, `"scan"`, `"`+checkType+`"`, 1) }
	c := &cluster{
		types: []string{checkType("online", `"github-git","advisories"`), checkType("offline", "")},
		pools: []string{
			of("online", pool("general", "")), of("online", pool("canary", `"osv","github-git"`)),
			of("offline", pool("closed", "")), of("offline", pool("alone", `"osv"`)), of("onlin", pool("typo", "")),
			of("offline", pool("stuck", "")),
		},
		pods: []string{`{"metadata":{"name":"stuck-1","labels":{"checks.depthmark.dev/pool":"stuck","checks.depthmark.dev/state":"warm"}},
			"status":{"conditions":[{"type":"PodScheduled","status":"False","reason":"Unschedulable","message":"no node"}]}}`},
	}
	o := c.operator(t, testConfig)
	pass := func(when string, want map[string][2]string) {
		t.Helper()
		if err := o.pass(t.Context()); err != nil {
			t.Fatal(err)
		}
		for name, want := range want {
			meta := at(c.bodies["sandbox/deployments/"+name], "spec", "template", "metadata")
			status := at(c.bodies["sandbox/sandboxpools/"+name+"/status"], "status")
			egress, _ := at(meta, "labels", "checks.depthmark.dev/egress").(string)
			got := [2]string{at(meta, "annotations", "checks.depthmark.dev/grants").(string), at(status, "message").(string)}
			if got != want || at(status, "grants") != got[0] || (egress == "broker") != (got[0] != "") {
				t.Errorf("%s, pool %s: got %q with egress %q and status %v, want %q", when, name, got, egress, status, want)
			}
		}
	}
	pass("at first", map[string][2]string{
		"general": {"github-git,advisories", ""},
		"canary":  {"osv,github-git,advisories", ""}, // its own first, and each one once
		"closed":  {"", ""},
		"alone":   {"osv", ""},
		"stuck":   {"", "stuck-1: Unschedulable: no node"},
	})
	// Without its type, nobody knows what its pods run.
	if got := at(c.bodies["sandbox/sandboxpools/typo/status"], "status", "message"); got != "no CheckType is named onlin" || c.bodies["sandbox/deployments/typo"] != nil {
		t.Errorf("a pool without its type got message %q and Deployment %v", got, c.bodies["sandbox/deployments/typo"])
	}
	c.types[0] = checkType("online", "")
	pass("without the default", map[string][2]string{"general": {"", ""}, "canary": {"osv,github-git", ""}})

	c.writes, c.refuse = nil, "checktypes"
	if err := o.pass(t.Context()); err == nil || !strings.Contains(err.Error(), "listing the check types") {
		t.Errorf("got %v, want the failed list", err)
	}
	if len(c.writes) != 2 {
		t.Errorf("with the defaults unknown, got writes %q, want only the two policies", c.writes)
	}
}

func TestPass_GrantsNeedABroker(t *testing.T) {
	c := &cluster{pools: []string{pool("online", `"osv","github-read"`), pool("offline", "")}}
	cfg := testConfig
	cfg.Broker = Peer{}
	if err := c.operator(t, cfg).pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c.bodies["sandbox/deployments/online"] != nil || c.bodies["sandbox/deployments/offline"] == nil {
		t.Errorf("got writes %q, want a Deployment for the offline pool only", c.writes)
	}
	got := at(c.bodies["sandbox/sandboxpools/online/status"], "status", "message")
	if got != "grants github-read, osv need POOL_OPERATOR_BROKER, which is not set" {
		t.Errorf("got message %q", got)
	}
}

func TestPass_SaysWhyItsPodsAreRefused(t *testing.T) {
	c := &cluster{pools: []string{pool("a", "")}}
	c.deployment = `{"status":{"conditions":[{"type":"Available","status":"False","message":"no"},
		{"type":"ReplicaFailure","status":"True","message":"pods \"a\" is forbidden: RuntimeClass \"runc\" not found"}]}}`
	if err := c.operator(t, testConfig).pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := at(c.bodies["sandbox/sandboxpools/a/status"], "status", "message"); got != `pods "a" is forbidden: RuntimeClass "runc" not found` {
		t.Errorf("got message %q", got)
	}
}

func TestPass_DeletesAbandonedPodsOnly(t *testing.T) {
	terminating := strings.Replace(claimedPod("terminating", "a", "2026-12-24T10:00:00Z"), `"labels"`, `"deletionTimestamp":"2026-12-24T14:59:59Z","labels"`, 1)
	c := &cluster{
		pools: []string{pool("a", "")}, // 60 s for a task, and two minutes of grace
		pods: []string{
			claimedPod("running", "a", "2026-12-24T14:57:01Z"),
			claimedPod("abandoned", "a", "2026-12-24T14:56:59Z"),
			claimedPod("no-time", "a", ""),
			claimedPod("no-pool", "gone", "2026-12-24T14:59:59Z"),
			terminating,
			strings.NewReplacer(`"claimed"`, `"warm"`, "2026-12-24T14:59:50Z", "2026-12-23T00:00:00Z").Replace(claimedPod("warm-since-yesterday", "a", "")),
		},
	}
	if err := c.operator(t, testConfig).pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	var deleted []string
	for _, w := range c.writes {
		if name, ok := strings.CutPrefix(w, "DELETE sandbox/pods/"); ok {
			deleted = append(deleted, name)
		}
	}
	if want := []string{"abandoned", "no-pool"}; !slices.Equal(deleted, want) {
		t.Errorf("deleted %q, want %q", deleted, want)
	}
	if got := at(c.bodies["sandbox/sandboxpools/a/status"], "status", "claimed"); got != 2.0 {
		t.Errorf("got %v claimed in the status, want 2", got)
	}
}

func TestPass_UnknownDemandKeepsTheSize(t *testing.T) {
	c := &cluster{pools: []string{pool("a", "")}}
	for i := range 5 {
		c.pods = append(c.pods, strings.Replace(claimedPod(fmt.Sprint("p", i), "a", ""), `"claimed"`, `"warm"`, 1))
	}
	cfg := testConfig
	cfg.MetricsURL = &url.URL{Scheme: "http", Host: "127.0.0.1:1", Path: "/metrics"} // nothing listens there
	o := c.operator(t, cfg)
	for _, after := range []time.Duration{0, 2 * shrinkAfter} {
		o.now = func() time.Time { return start.Add(after) }
		if err := o.pass(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := at(c.bodies["sandbox/deployments/a"], "spec", "replicas"); got != 5.0 {
			t.Errorf("after %s without an answer, the pool has %v pods, want the 5 it had", after, got)
		}
	}
}

func TestPass_OneBrokenPoolStopsNoOther(t *testing.T) {
	c := &cluster{pools: []string{pool("a", ""), pool("b", "")}, refuse: "deployments/a"}
	err := c.operator(t, testConfig).pass(t.Context())
	if err == nil || !strings.Contains(err.Error(), "pool a:") || strings.Contains(err.Error(), "pool b") {
		t.Errorf("got %v, want an error for pool a only", err)
	}
	if c.bodies["sandbox/deployments/b"] == nil {
		t.Errorf("pool b was not applied: %q", c.writes)
	}
}

func TestPass_ForgetsADeletedPoolAndWritesAStatusOnce(t *testing.T) {
	c := &cluster{pools: []string{pool("a", "")}}
	o := c.operator(t, testConfig)
	if err := o.pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.pools[0] = strings.TrimSuffix(c.pools[0], "}") + `,"status":{"target":2,"ready":0,"claimed":0,"waiting":0,"grants":"","message":""}}`
	c.writes = nil
	if err := o.pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(c.writes, "PATCH sandbox/sandboxpools/a/status") {
		t.Error("an unchanged status was written again")
	}
	c.pools = nil
	if err := o.pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(o.scalers) != 0 || len(o.targets) != 0 {
		t.Errorf("a deleted pool is still sized: %v %v", o.scalers, o.targets)
	}
}

func TestPolicies(t *testing.T) {
	decode := func(cfg Config) map[string]any {
		out := map[string]any{}
		for _, m := range policies(cfg) {
			data, err := json.Marshal(m.body["spec"])
			if err != nil {
				t.Fatal(err)
			}
			var spec any
			if err := json.Unmarshal(data, &spec); err != nil {
				t.Fatal(err)
			}
			out[m.path[strings.LastIndex(m.path, "/")+1:]] = spec
		}
		return out
	}
	brokerless := testConfig
	brokerless.Broker = Peer{}
	cilium, ciliumBrokerless := testConfig, brokerless
	cilium.NetworkPolicy, ciliumBrokerless.NetworkPolicy = networkPolicyCilium, networkPolicyCilium

	for name, cfg := range map[string]Config{"with a broker": testConfig, "without": brokerless} {
		p := decode(cfg)
		if got := at(p["sandbox-closed"], "egress"); len(got.([]any)) != 0 {
			t.Errorf("%s: sandbox-closed lets out %v", name, got)
		}
		if got := len(at(p["sandbox-closed"], "podSelector").(map[string]any)); got != 0 {
			t.Errorf("%s: sandbox-closed selects %v, want every pod", name, got)
		}
	}
	if got := at(decode(testConfig)["sandbox-broker"], "egress", 0, "ports", 0, "port"); got != 8443.0 {
		t.Errorf("the broker is open on port %v, want 8443", got)
	}
	if got := at(decode(brokerless)["sandbox-broker"], "egress"); len(got.([]any)) != 0 {
		t.Errorf("without a broker, its label lets out %v", got)
	}
	for name, spec := range map[string]any{
		"closed":            decode(cilium)["sandbox-closed"],
		"without a broker":  decode(ciliumBrokerless)["sandbox-broker"],
		"closed, no broker": decode(ciliumBrokerless)["sandbox-closed"],
	} {
		if at(spec, "egress") != nil || at(spec, "egressDeny", 0, "toEntities", 0) != "all" {
			t.Errorf("cilium, %s: got %v out, denying %v", name, at(spec, "egress"), at(spec, "egressDeny"))
		}
	}
	online := decode(cilium)["sandbox-broker"]
	denied, _ := json.Marshal(at(online, "egressDeny", 1, "toEntities"))
	for _, entity := range []string{"world", "host", "remote-node", "kube-apiserver"} {
		if !strings.Contains(string(denied), `"`+entity+`"`) {
			t.Errorf("cilium: a pod with grants is not denied %s: %s", entity, denied)
		}
	}
	in, _ := json.Marshal(at(online, "ingressDeny", 1, "fromEntities"))
	for entity, want := range map[string]bool{
		// The kubelet of the pod's own node, which has both names when that
		// node runs the API server. Denied, no pod there would be ready.
		"host": false, "kube-apiserver": false,
		"world": true, "remote-node": true,
	} {
		if got := strings.Contains(string(in), `"`+entity+`"`); got != want {
			t.Errorf("cilium: %s denied on the way in is %v, want %v: %s", entity, got, want, in)
		}
	}
}

func TestConfigFromEnv(t *testing.T) {
	valid := map[string]string{
		"POOL_OPERATOR_NAMESPACE": "checks-sandbox", "POOL_OPERATOR_SERVICE": "ci-check/checks-service",
		"POOL_OPERATOR_BROKER": "ci-check/checks-broker", "POOL_OPERATOR_NETWORK_POLICY": "cilium",
		"POOL_OPERATOR_METRICS_URL": "http://checks-service.ci-check.svc:8080/metrics",
		"POOL_OPERATOR_AGENT_IMAGE": "ghcr.io/depthmark/ci-check:1.2.3",
	}
	load := func(change map[string]string) (Config, error) {
		return ConfigFromEnv(func(k string) string {
			if v, ok := change[k]; ok {
				return v
			}
			return valid[k]
		})
	}
	cfg, err := load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Broker != (Peer{"ci-check", "checks-broker"}) || cfg.MetricsURL.Port() != "8080" {
		t.Errorf("got %+v", cfg)
	}
	if _, err := load(map[string]string{"POOL_OPERATOR_BROKER": "", "POOL_OPERATOR_METRICS_URL": ""}); err != nil {
		t.Errorf("the broker and the metrics are optional: %v", err)
	}
	for name, values := range map[string][]string{
		"POOL_OPERATOR_AGENT_IMAGE":    {""},
		"POOL_OPERATOR_NAMESPACE":      {"", "Checks", "../x"},
		"POOL_OPERATOR_SERVICE":        {"", "checks-service", "a/b/c", "/x", "checks-sandbox/x"},
		"POOL_OPERATOR_BROKER":         {"checks-broker", "a/", "checks-sandbox/x"},
		"POOL_OPERATOR_NETWORK_POLICY": {"", "calico", "Cilium"},
		"POOL_OPERATOR_METRICS_URL":    {"https://x/metrics", "checks-service:8080", "http://", "http://u:p@x/"},
	} {
		for _, v := range values {
			if _, err := load(map[string]string{name: v}); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("%s=%q: got %v, want an error naming the variable", name, v, err)
			}
		}
	}
}
