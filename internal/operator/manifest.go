package operator

import (
	"cmp"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/depthmark/ci-check/internal/sandbox"
)

// object is a Kubernetes object, written the way its YAML reads.
type object = map[string]any

// manifest is an object and the path it is applied at.
type manifest struct {
	path string
	body object
}

// labelApp is how the policies find the pods of the checks service and of the
// broker, and labelNamespace the namespace they are in.
const (
	labelApp       = "app.kubernetes.io/name"
	labelNamespace = "kubernetes.io/metadata.name"
)

// deployment holds the warm pods of a pool. The security settings are the same
// for every pool, so no SandboxPool can leave one out.
func deployment(cfg Config, p Pool, t CheckType, replicas int) manifest {
	namespace := cfg.Namespace
	account, grants := sandbox.ServiceAccountOffline, strings.Join(p.Spec.Grants, ",")
	labels := object{
		sandbox.LabelPool: p.Metadata.Name, sandbox.LabelCheckType: p.Spec.CheckType, sandbox.LabelState: sandbox.StateWarm,
		sandbox.LabelGeneration: strconv.FormatInt(t.Metadata.Generation, 10),
	}
	if grants != "" {
		account = sandbox.ServiceAccountOnline
		labels[sandbox.LabelEgress] = sandbox.EgressBroker
	}
	volumes := []object{{
		// The source stays in memory, and counts against the container's memory
		// limit.
		"name":     "work",
		"emptyDir": object{"medium": "Memory", "sizeLimit": "512Mi"},
	}}
	mounts := []object{{"name": "work", "mountPath": "/work"}}
	mount := func(name, image string) {
		volumes = append(volumes, object{"name": "tool-" + name, "image": object{"reference": image}})
		mounts = append(mounts, object{"name": "tool-" + name, "mountPath": path.Join(sandbox.ToolsDir, name), "readOnly": true})
	}
	mount(sandbox.ToolsAgent, cfg.AgentImage)
	for _, name := range slices.Sorted(maps.Keys(t.Spec.Tools)) {
		mount(name, t.Spec.Tools[name].Image)
	}
	return manifest{
		path: fmt.Sprintf("/apis/apps/v1/namespaces/%s/deployments/%s", namespace, p.Metadata.Name),
		body: object{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata": object{
				"name":      p.Metadata.Name,
				"namespace": namespace,
				"labels":    object{sandbox.LabelPool: p.Metadata.Name},
				// Deleting the pool deletes its Deployment.
				"ownerReferences": []object{{
					"apiVersion": poolAPI, "kind": poolKind, "controller": true,
					"name": p.Metadata.Name, "uid": p.Metadata.UID,
				}},
			},
			"spec": object{
				"replicas": replicas,
				// A claim changes the state, so the pod stops matching: its
				// ReplicaSet lets it go and boots another.
				"selector": object{"matchLabels": object{
					sandbox.LabelPool: p.Metadata.Name, sandbox.LabelState: sandbox.StateWarm,
				}},
				"strategy": object{"rollingUpdate": object{"maxSurge": "25%", "maxUnavailable": 0}},
				"template": object{
					"metadata": object{
						"labels": labels,
						"annotations": object{
							sandbox.AnnotationGrants: grants,
							// Present from the start, so a claim can replace it.
							sandbox.AnnotationClaimedAt: "",
						},
					},
					"spec": object{
						"runtimeClassName":   p.Spec.RuntimeClassName,
						"hostUsers":          p.Spec.HostUsers,
						"serviceAccountName": account,
						// The kubelet pulls the tools with these too: the image of ci-check may be
						// in a private registry.
						"imagePullSecrets":              pullSecrets(cfg),
						"automountServiceAccountToken":  false,
						"enableServiceLinks":            false,
						"terminationGracePeriodSeconds": 1,
						"securityContext": object{
							"runAsNonRoot": true,
							// Some official images name root, or a user that
							// Kubernetes cannot tell from it.
							"runAsUser":      65532,
							"runAsGroup":     65532,
							"seccompProfile": object{"type": "RuntimeDefault"},
						},
						"containers": []object{{
							"name":    "check",
							"image":   cmp.Or(t.Spec.Image, cfg.AgentImage),
							"command": []string{path.Join(sandbox.ToolsDir, sandbox.ToolsAgent, "checkd"), fmt.Sprintf("--listen=:%d", sandbox.AgentPort), "--once"},
							"ports":   []object{{"containerPort": sandbox.AgentPort, "protocol": "TCP"}},
							"readinessProbe": object{
								"tcpSocket": object{"port": sandbox.AgentPort}, "periodSeconds": 1,
							},
							"resources": p.Spec.Resources,
							"securityContext": object{
								"allowPrivilegeEscalation": false,
								"readOnlyRootFilesystem":   true,
								"capabilities":             object{"drop": []string{"ALL"}},
							},
							"volumeMounts": mounts,
						}},
						"volumes": volumes,
					},
				},
			},
		},
	}
}

// pullSecrets names the secrets that the pods pull their images with, as the
// chart's imagePullSecrets do for ci-check.
func pullSecrets(cfg Config) []object {
	secrets := []object{}
	for _, name := range cfg.PullSecrets {
		secrets = append(secrets, object{"name": name})
	}
	return secrets
}

// policies close the namespace for every pod in it, then open the broker to
// the pods that carry its label. They select no pool by name, so deleting a
// pool never leaves one of its pods without them.
func policies(cfg Config) []manifest {
	if cfg.NetworkPolicy == networkPolicyCilium {
		return ciliumPolicies(cfg)
	}
	peer := func(p Peer) object {
		return object{
			"namespaceSelector": object{"matchLabels": object{labelNamespace: p.Namespace}},
			"podSelector":       object{"matchLabels": object{labelApp: p.Name}},
		}
	}
	toBroker := []object{} // none configured: the label opens nothing
	if cfg.Broker != (Peer{}) {
		toBroker = append(toBroker, object{
			"to":    []object{peer(cfg.Broker)},
			"ports": []object{{"protocol": "TCP", "port": sandbox.BrokerPort}},
		})
	}
	policy := func(name string, spec object) manifest {
		return manifest{
			path: fmt.Sprintf("/apis/networking.k8s.io/v1/namespaces/%s/networkpolicies/%s", cfg.Namespace, name),
			body: object{
				"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy",
				"metadata": object{"name": name, "namespace": cfg.Namespace},
				"spec":     spec,
			},
		}
	}
	return []manifest{
		policy("sandbox-closed", object{
			"podSelector": object{},
			"policyTypes": []string{"Ingress", "Egress"},
			"ingress": []object{{
				"from":  []object{peer(cfg.Service)},
				"ports": []object{{"protocol": "TCP", "port": sandbox.AgentPort}},
			}},
			"egress": []object{},
		}),
		policy("sandbox-broker", object{
			"podSelector": object{"matchLabels": object{sandbox.LabelEgress: sandbox.EgressBroker}},
			"policyTypes": []string{"Egress"},
			"egress":      toBroker,
		}),
	}
}

// ciliumPolicies say the same with deny rules as well. Policies that allow add
// up, so a cluster-wide one that lets every pod resolve names would open DNS
// here, and a DNS query can carry a file out. In Cilium, only a deny beats an
// allow. Each deny names everything but the one peer, since it would beat the
// allow for that peer too.
func ciliumPolicies(cfg Config) []manifest {
	const namespace, app = "k8s:io.kubernetes.pod.namespace", "k8s:" + labelApp
	only := func(p Peer) []object {
		return []object{{"matchLabels": object{namespace: p.Namespace, app: p.Name}}}
	}
	allBut := func(p Peer) []object {
		return []object{
			{"matchExpressions": []object{{"key": namespace, "operator": "NotIn", "values": []string{p.Namespace}}}},
			{"matchExpressions": []object{
				{"key": namespace, "operator": "In", "values": []string{p.Namespace}},
				{"key": app, "operator": "NotIn", "values": []string{p.Name}},
			}},
		}
	}
	port := func(n int) []object {
		return []object{{"ports": []object{{"port": strconv.Itoa(n), "protocol": "TCP"}}}}
	}
	// What is not a pod. The kubelet probes a pod from its own node, so host is
	// missing on the way in. So is kube-apiserver: a node that runs the API
	// server has both names, and the deny would beat host. An API server
	// anywhere else is a remote-node or in the world as well.
	outside := []string{"world", "remote-node", "ingress", "health", "init", "unmanaged"}

	policy := func(name, operator string, spec object) manifest {
		spec["endpointSelector"] = object{"matchExpressions": []object{{
			"key": "k8s:" + sandbox.LabelEgress, "operator": operator, "values": []string{sandbox.EgressBroker},
		}}}
		spec["ingress"] = []object{{"fromEndpoints": only(cfg.Service), "toPorts": port(sandbox.AgentPort)}}
		spec["ingressDeny"] = []object{{"fromEndpoints": allBut(cfg.Service)}, {"fromEntities": outside}}
		return manifest{
			path: fmt.Sprintf("/apis/cilium.io/v2/namespaces/%s/ciliumnetworkpolicies/%s", cfg.Namespace, name),
			body: object{
				"apiVersion": "cilium.io/v2", "kind": "CiliumNetworkPolicy",
				"metadata": object{"name": name, "namespace": cfg.Namespace},
				"spec":     spec,
			},
		}
	}
	nothing := object{"egressDeny": []object{{"toEntities": []string{"all"}}}}
	toBroker := nothing // none configured: the label opens nothing
	if cfg.Broker != (Peer{}) {
		toBroker = object{
			"egress":     []object{{"toEndpoints": only(cfg.Broker), "toPorts": port(sandbox.BrokerPort)}},
			"egressDeny": []object{{"toEndpoints": allBut(cfg.Broker)}, {"toEntities": append(outside, "host", "kube-apiserver")}},
		}
	}
	return []manifest{
		policy("sandbox-closed", "NotIn", maps.Clone(nothing)),
		policy("sandbox-broker", "In", maps.Clone(toBroker)),
	}
}

// brokerless says why a pool that asks for grants cannot run.
func brokerless(p Pool, cfg Config) string {
	if len(p.Spec.Grants) == 0 || cfg.Broker != (Peer{}) {
		return ""
	}
	return "grants " + strings.Join(slices.Sorted(slices.Values(p.Spec.Grants)), ", ") + " need POOL_OPERATOR_BROKER, which is not set"
}
