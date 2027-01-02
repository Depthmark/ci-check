#!/usr/bin/env bash
# Proves the chart on a throwaway kind cluster: what the check pods reach, how a
# pool follows demand, what comes back when someone tampers, what an uninstall
# leaves, and what a pull request gets from its checks.
#
#	testdata/kind/test.sh kubernetes   kind's own network and NetworkPolicy
#	testdata/kind/test.sh cilium       Cilium, against a cluster-wide allow-all
#
# Needs docker, go, helm, kind and kubectl. It writes no kubeconfig but its own,
# so it cannot reach another cluster. KEEP=1 keeps the cluster.
set -euo pipefail
cd "$(dirname "$0")/../.."

flavour=${1:?kubernetes or cilium}
cluster=ci-check-$flavour
tmp=$(mktemp -d)
export KUBECONFIG=$tmp/kubeconfig
[ -n "${KEEP:-}" ] || trap 'kind delete cluster --name "$cluster"' EXIT

failed=0
expect() { # <what> <want> <got>
  if [ "$2" = "$3" ]; then echo "ok    $1"; else echo "FAIL  $1: want '$2', got '$3'"; failed=1; fi
}
eventually() { # <what> <want> <command...>: the same, given 60 seconds
  local what=$1 want=$2 got=; shift 2
  for _ in $(seq 60); do got=$("$@" 2>/dev/null) || true; [ "$got" = "$want" ] && break; sleep 1; done
  expect "$what" "$want" "$got"
}
sandbox() { kubectl -n checks-sandbox "$@"; }
probe() { kubectl -n "$1" exec "$2" -- checkd "$3" "$4" 2>&1 | sed 's/^closed.*/closed/'; }
ip() { kubectl -n "$1" get pod "$2" -o jsonpath='{.status.podIP}'; }
service() { kubectl -n "$1" get service "$2" -o jsonpath='{.spec.clusterIP}'; }
node() { kubectl get node "$cluster-$1" -o jsonpath='{.status.addresses[0].address}'; }
warm() { sandbox get pod -l "checks.depthmark.dev/pool=$1,checks.depthmark.dev/state=warm" -o "jsonpath={.items[$2].metadata.name}"; }
ready() { sandbox get sandboxpool "$1" -o jsonpath='{.status.ready}/{.status.claimed}'; }
report() { kubectl -n ci-check exec checks-service -- checkd report "$1" >/dev/null; }
claim() { # <pod> <job> <time>: what the checks service does, refused if the pod is taken
  sandbox patch pod "$1" --type=json -p "[
    {\"op\":\"test\",\"path\":\"/metadata/labels/checks.depthmark.dev~1state\",\"value\":\"warm\"},
    {\"op\":\"replace\",\"path\":\"/metadata/labels/checks.depthmark.dev~1state\",\"value\":\"claimed\"},
    {\"op\":\"add\",\"path\":\"/metadata/annotations/checks.depthmark.dev~1claim\",\"value\":\"$2\"},
    {\"op\":\"replace\",\"path\":\"/metadata/annotations/checks.depthmark.dev~1claimed-at\",\"value\":\"$3\"}]" >/dev/null 2>&1 && echo taken || echo refused
}
stand_in() { # <namespace> <name> <arguments>
  cat <<YAML
---
apiVersion: v1
kind: Pod
metadata: {name: $2, namespace: $1, labels: {app.kubernetes.io/name: $2}}
spec:
  automountServiceAccountToken: false
  securityContext: {runAsNonRoot: true, seccompProfile: {type: RuntimeDefault}}
  containers:
    - {name: a, image: check-agent:kind, command: [checkd, $3], securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}}
YAML
}
check_type() { # <name> <grants and more>
  cat <<YAML
---
apiVersion: checks.depthmark.dev/v1alpha1
kind: CheckType
metadata: {name: $1, namespace: checks-sandbox}
spec: {grants: $2}
YAML
}
pool_spec() { # <check type> <grants>
  echo "{checkType: $1, runtimeClassName: runc, min: 2, max: 6, taskTimeoutSeconds: 60, grants: $2," \
    "resources: {requests: {cpu: 10m, memory: 16Mi}, limits: {memory: 64Mi}}}"
}
pool() { # <name> <check type> <grants>
  cat <<YAML
---
apiVersion: checks.depthmark.dev/v1alpha1
kind: SandboxPool
metadata: {name: $1, namespace: checks-sandbox}
spec: $(pool_spec "${@:2}")
YAML
}

echo "== cluster"
network=; [ "$flavour" = cilium ] && network='networking: {disableDefaultCNI: true, kubeProxyMode: none}'
kind create cluster --name "$cluster" --config - <<YAML
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
$network
nodes: [{role: control-plane}, {role: worker}]
YAML
# On x86, kind covers two files of each node's /sys, and the kernel then refuses
# a new /sys to a pod in its own user namespace. An uncovered copy on the node is
# enough: https://github.com/kubernetes-sigs/kind/issues/3436
for n in $(kind get nodes --name "$cluster"); do
  docker exec "$n" sh -c 'mkdir /mnt/sysfs && mount -t sysfs none /mnt/sysfs'
done
if [ "$flavour" = cilium ]; then
  helm upgrade --install cilium cilium --repo https://helm.cilium.io/ --version 1.20.2 --namespace kube-system --wait \
    --set ipam.mode=kubernetes,kubeProxyReplacement=true,operator.replicas=1,envoy.enabled=false \
    --set k8sServiceHost="$cluster-control-plane",k8sServicePort=6443 >/dev/null
  kubectl apply -f - <<'YAML'
apiVersion: cilium.io/v2
kind: CiliumClusterwideNetworkPolicy
metadata: {name: allow-all}
spec:
  endpointSelector: {}
  enableDefaultDeny: {egress: false, ingress: false}
  egress: [{toEntities: [all]}]
  ingress: [{fromEntities: [all]}]
YAML
fi

echo "== images"
CGO_ENABLED=0 GOOS=linux go build -trimpath -o "$tmp/image/checkd" ./testdata/kind/agent
CGO_ENABLED=0 GOOS=linux go build -trimpath -o "$tmp/image/github" ./testdata/kind/github
docker build -q -t ci-check:kind .
docker build -q -t check-agent:kind -f testdata/kind/agent/Dockerfile "$tmp/image"
kind load docker-image --name "$cluster" check-agent:kind ci-check:kind

echo "== chart"
for n in ci-check checks-sandbox other; do
  kubectl create namespace "$n"
  kubectl label namespace "$n" pod-security.kubernetes.io/enforce=restricted
  kubectl -n "$n" wait --for=create serviceaccount/default --timeout=60s
done
{
  cat <<'YAML'
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata: {name: runc}
handler: runc
---
# A node that runs the API server is both to Cilium, and the kubelet that probes
# the check pods is on it.
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata: {name: runc-control-plane}
handler: runc
scheduling: {nodeSelector: {node-role.kubernetes.io/control-plane: ""}, tolerations: [{operator: Exists}]}
---
apiVersion: v1
kind: Service
metadata: {name: checks-service, namespace: ci-check}
spec: {selector: {app.kubernetes.io/name: checks-service}, clusterIP: None, ports: [{port: 8080}]}
---
apiVersion: v1
kind: Service
metadata: {name: checks-broker, namespace: ci-check}
spec: {selector: {app.kubernetes.io/name: checks-broker}, ports: [{port: 8443}]}
YAML
  stand_in ci-check checks-service --metrics
  stand_in ci-check checks-broker --listen=:8443
  stand_in ci-check neighbour --listen=:8443
  stand_in other checks-broker --listen=:8443
} | kubectl apply -f -
helm install ci-check deploy/helm/ci-check --namespace ci-check --wait --values - <<YAML
image: {registry: "", repository: check-agent, tag: kind}
sandbox: {networkPolicy: $flavour}
operator: {broker: ci-check/checks-broker, metricsUrl: "http://checks-service.ci-check.svc:8080/metrics"}
checkTypes: {offline: {grants: []}}
pools: {offline: $(pool_spec offline '[]')}
YAML
{
  check_type online '[github-read]'
  # What it reaches comes from its check type alone.
  pool online online '[]' | sed 's/runtimeClassName: runc/&-control-plane/'
} | kubectl apply -f -
eventually "a pool without grants fills to its minimum" 2/0 ready offline
eventually "a pool with grants fills to its minimum, beside the API server" 2/0 ready online
if [ $failed = 1 ]; then # on pods that do not run, no check below means anything
  sandbox get sandboxpools,pods -o wide
  sandbox get events --field-selector type=Warning --sort-by=.lastTimestamp -o custom-columns=REASON:.reason,MESSAGE:.message | tail -3
  exit 1
fi
for p in "ci-check checks-service" "ci-check checks-broker" "ci-check neighbour" "other checks-broker"; do
  set -- $p; kubectl -n "$1" wait --for=condition=Ready "pod/$2" --timeout=60s >/dev/null
done

echo "== what a check pod reaches"
offline=$(warm offline 0) online=$(warm online 0)
expect "with grants, the broker's pod" open "$(probe checks-sandbox "$online" dial "$(ip ci-check checks-broker):8443")"
expect "with grants, the broker's service" open "$(probe checks-sandbox "$online" dial "$(service ci-check checks-broker):8443")"
expect "without grants, the broker" closed "$(probe checks-sandbox "$offline" dial "$(ip ci-check checks-broker):8443")"
for p in "$offline" "$online"; do
  while read -r what how target; do
    expect "${p%%-*}: $what" closed "$(probe checks-sandbox "$p" "$how" "$target" </dev/null)"
  done <<TARGETS
another-pod-beside-the-broker dial $(ip ci-check neighbour):8443
the-same-name-in-another-namespace dial $(ip other checks-broker):8443
the-checks-service dial $(ip ci-check checks-service):7443
another-check-pod dial $(ip checks-sandbox "$(warm offline 1)"):7443
the-api-server dial $(service default kubernetes):443
the-api-server-at-its-node dial $(node control-plane):6443
the-kubelet dial $(node worker):10250
the-internet dial 1.1.1.1:443
a-resolver-on-the-internet dns 1.1.1.1:53
the-cluster-resolver dns $(service kube-system kube-dns):53
TARGETS
  # Kubernetes asks each network to close a pod before it starts. kind's own is
  # about 0.3 s late, so only Cilium is held to it here.
  [ "$flavour" = kubernetes ] ||
    expect "${p%%-*}: the internet, as its first act" 1 "$(sandbox logs "$p" | grep -c 'internet at start: closed')"
done
expect "the checks service reaches a check pod" open "$(probe ci-check checks-service dial "$(ip checks-sandbox "$offline"):7443")"
expect "its neighbour does not" closed "$(probe ci-check neighbour dial "$(ip checks-sandbox "$offline"):7443")"
expect "nor does the API server's node, from which no kubelet probes this pod" closed \
  "$(docker exec "$cluster-control-plane" timeout 3 bash -c "</dev/tcp/$(ip checks-sandbox "$offline")/7443" 2>/dev/null && echo open || echo closed)"

echo "== how a check pod is confined"
expect "root in the pod is nobody on the node" 1 "$(probe checks-sandbox "$online" cat /proc/self/uid_map | awk '$1 == "0" && $2 > 0' | grep -c . || true)"
expect "it holds no capability" 1 "$(probe checks-sandbox "$online" cat /proc/self/status | grep -c 'CapEff:.*0000000000000000')"
expect "it holds no Kubernetes token" 1 "$(probe checks-sandbox "$online" cat /var/run/secrets/kubernetes.io/serviceaccount/token | grep -c 'no such file')"

echo "== how a pool follows demand"
report 'depthmark_checks_pool_waiting{pool="offline"} 4'
eventually "four waiting jobs get four warm pods" 4/0 ready offline
now=$(date -u +%Y-%m-%dT%H:%M:%SZ) taken=$(warm offline 0) lost=$(warm offline 1)
expect "one job claims a pod" taken "$(claim "$taken" job-1 "$now")"
expect "a second job cannot claim it" refused "$(claim "$taken" job-2 "$now")"
expect "a claim from hours ago" taken "$(claim "$lost" job-3 2020-01-01T00:00:00Z)"
eventually "both are replaced, and the old one deleted" 4/1 ready offline
expect "the running job keeps its pod" job-1 "$(sandbox get pod "$taken" -o jsonpath='{.metadata.annotations.checks\.depthmark\.dev/claim}')"

echo "== the default egress of a check type"
got() { sandbox get pod -l "checks.depthmark.dev/pool=$1" -o 'jsonpath={range .items[*]}{.metadata.labels.checks\.depthmark\.dev/egress}/{.metadata.annotations.checks\.depthmark\.dev/grants}{"\n"}{end}' | sort -u; }
expect "its jobs get it" broker/github-read "$(got online)"
pool canary online '[osv]' | kubectl apply -f - >/dev/null
eventually "a second pool adds its own" broker/osv,github-read got canary
check_type online '[]' | kubectl apply -f - >/dev/null
eventually "a default taken away leaves every pod of one pool" / got online
eventually "and of the other, which keeps its own" broker/osv got canary
expect "without it, the broker" closed "$(probe checks-sandbox "$(warm online 0)" dial "$(ip ci-check checks-broker):8443")"

echo "== tampering"
kind=networkpolicy; [ "$flavour" = cilium ] && kind=ciliumnetworkpolicy
sandbox delete "$kind" --all >/dev/null
sandbox patch deployment online --type=merge -p '{"spec":{"template":{"spec":{"hostUsers":true,"automountServiceAccountToken":true}}}}' >/dev/null
policies() { sandbox get "$kind" -o name | grep -c .; }
confinement() { sandbox get deployment online -o jsonpath='{.spec.template.spec.hostUsers}/{.spec.template.spec.automountServiceAccountToken}'; }
eventually "deleted policies come back" 2 policies
eventually "a weakened Deployment is put back" false/false confinement
unpinned='image: "check-agent:latest"'
for bad in "$(check_type bad "[], $unpinned")" "$(check_type bad "[], tools: {a: {$unpinned}}")" "$(pool bad offline '[]' | sed 's/runtimeClassName: runc, //')" \
  "$(pool bad offline '[]' | sed 's/min: 2/min: 7/')" "$(pool bad offline '[]' | sed 's/limits: {memory: 64Mi}/limits: {cpu: 1}/')" \
  "$(pool bad offline '[]' | sed 's/checkType: offline, //')" "$(check_type bad '["GET github.com"]')" \
  "$(check_type bad '[], steps: [{name: a, cmd: [a]}]')" "$(check_type bad '[], mandatory: [{repos: ["*"]}]')" \
  "$(check_type bad '[], reportsIn: a, steps: [{name: a, cmd: [a]}], mandatory: [{}]')" \
  "$(check_type bad '[], reportsIn: a, steps: [{name: a, cmd: [a], when: [b]}]')" \
  "$(check_type bad '[], reportsIn: a, steps: [{name: a, cmd: [a], blocking: never}]')"; do
  expect "an unsafe pool or check type is refused" refused "$(kubectl apply --dry-run=server -f - <<<"$bad" >/dev/null 2>&1 && echo accepted || echo refused)"
done
expect "a check type that only reports is not" accepted \
  "$(check_type good '[], reportsIn: a, steps: [{name: a, cmd: [a], format: sarif, blocking: never}]' | kubectl apply --dry-run=server -f - >/dev/null 2>&1 && echo accepted || echo refused)"
pool stuck offline '[]' | sed 's/runtimeClassName: runc/runtimeClassName: absent/' | kubectl apply -f - >/dev/null
why() { sandbox get sandboxpool stuck -o jsonpath='{.status.message}' | grep -o 'RuntimeClass "absent" not found'; }
eventually "a pool that cannot start says why" 'RuntimeClass "absent" not found' why
sandbox delete sandboxpool --all >/dev/null
pods() { sandbox get pods -o name | grep -c . || true; }
eventually "deleted pools leave no pod, not even a claimed one" 0 pods

echo "== upgrade and uninstall"
helm show crds deploy/helm/ci-check | kubectl apply --server-side --force-conflicts -f - >/dev/null
helm upgrade ci-check deploy/helm/ci-check --namespace ci-check --reuse-values >/dev/null
eventually "an upgrade brings back the chart's pool, for the four jobs that still wait" 4/0 ready offline
held=$(warm offline 0)
expect "one job claims a pod" taken "$(claim "$held" job-4 "$(date -u +%Y-%m-%dT%H:%M:%SZ)")"
helm uninstall ci-check --namespace ci-check --wait >/dev/null
left() { sandbox get pods -o 'jsonpath={.items[*].metadata.name}'; }
eventually "an uninstall leaves that pod and no other" "$held" left
expect "its network is still closed" closed "$(probe checks-sandbox "$held" dial 1.1.1.1:443)"

echo "== what a pull request gets"
openssl genrsa -out "$tmp/key.pem" 2048 2>/dev/null
kubectl -n ci-check create secret generic github-app --from-file=private-key.pem="$tmp/key.pem" --from-literal=webhook-secret=kind
limits='resources: {requests: {cpu: 10m, memory: 32Mi}, limits: {memory: 1Gi}}'
helm install ci-check deploy/helm/ci-check --namespace ci-check --wait --values - <<YAML
image: {registry: "", repository: ci-check, tag: kind}
sandbox: {networkPolicy: $flavour}
github: {appId: 9, existingSecret: github-app}
checkTypes:
  critical:
    grants: []
    reportsIn: depthmark/critical
    mandatory: [{repos: [other]}, {repos: [R], customProperties: {tier: [critical]}}]
    inputs: {include: ['*.tf']}
    steps: [{name: critical, cmd: [hello-world]}]
pools:
  hello-world: {checkType: hello-world, runtimeClassName: runc, min: 1, max: 4, taskTimeoutSeconds: 10, $limits}
  critical: {checkType: critical, runtimeClassName: runc, min: 0, max: 1, taskTimeoutSeconds: 10, $limits}
  workflow-security: {checkType: workflow-security, runtimeClassName: runc, min: 1, max: 4, taskTimeoutSeconds: 60, $limits}
YAML
kubectl -n ci-check patch deployment ci-check-checks-service --patch "
spec: {template: {spec: {containers: [
  {name: checks-service, env: [{name: CHECKS_GITHUB_API_URL, value: 'http://127.0.0.1:8081/'}]},
  {name: github, image: 'check-agent:kind', command: [github], securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}}]}}}" >/dev/null
kubectl -n ci-check rollout status deployment ci-check-checks-service --timeout=60s >/dev/null
github() { kubectl -n ci-check exec deployment/ci-check-checks-service -c github -- github "$@"; }
# What each gets, in order: the check that its custom property makes mandatory,
# the one that its default branch asks for, the sum, and the mandatory one.
others() { echo "depthmark/critical success: $1; depthmark/hello-world success: Hello World; depthmark/required-checks $2; depthmark/review-baseline"; }
pass=$(others 'Nothing to check' 'success: 3 of 3 required checks passed')
fail=$(others 'Nothing to check' 'failure: 1 of 3 required checks failed')
four='failure: actionlint,plumber,poutine,zizmor'
pulled() { [ "$(sandbox get sandboxpool workflow-security -o jsonpath='{.status.ready}')" = 1 ] && echo yes; }
eventually "the official images of the scanners are pulled" yes pulled
for head in a b c d "e fork" f 1; do
  expect "a signed pull request is taken: $head" 202 "$(github open $head)"
done
eventually "each scanner finds something in the bad workflow" "$fail $four" github runs a
eventually "none does in the clean one" "$pass success: No finding" github runs b
eventually "nothing is read where there is no workflow" "$pass success: Nothing to check" github runs c
eventually "ignore files count" "$pass success: No finding" github runs d
eventually "but not those of a fork" "$fail $four" github runs e
eventually "a link instead of a file to read fails the check" "$fail failure: This check could not run" github runs f
eventually "so does asking for a check that does not exist, beside those that run" \
  "$(others 'Hello World' 'failure: The required checks are not all known') success: Nothing to check" github runs 1
eventually "a pull request whose delivery failed is asked for again, and checked" "$pass success: Nothing to check" github runs 2
ran() { kubectl -n ci-check logs deployment/ci-check-checks-service -c checks-service | grep -o '"pod":"[^"]*"' | sort -u | wc -l | tr -d ' '; }
expect "each of the thirteen checks that ran had a pod of its own" 13 "$(ran)"
claimed() { sandbox get sandboxpools critical hello-world workflow-security -o 'jsonpath={.items[*].status.claimed}'; }
eventually "which is gone" "0 0 0" claimed
[ $failed = 0 ] || kubectl -n ci-check logs deployment/ci-check-checks-service -c checks-service --tail=30

exit $failed
