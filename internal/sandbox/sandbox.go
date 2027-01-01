// Package sandbox names what the checks service, the pool operator and the
// broker write on a check pod and read back from it. The three run apart and
// agree through these names only, so each one is defined here once.
package sandbox

const (
	// LabelPool is the SandboxPool a pod belongs to. A claimed pod keeps it.
	LabelPool = "checks.depthmark.dev/pool"

	// LabelCheckType is the type of check the pod runs, whichever pool it is
	// from. The broker signs in its name.
	LabelCheckType = "checks.depthmark.dev/check-type"

	// LabelGeneration is the generation of the check type that the pod was made
	// for. The checks service claims only pods of the generation it reads.
	LabelGeneration = "checks.depthmark.dev/check-type-generation"

	// LabelState is StateWarm until the checks service claims the pod for one
	// job. The claim makes it StateClaimed, which takes the pod out of its
	// pool for good.
	LabelState   = "checks.depthmark.dev/state"
	StateWarm    = "warm"
	StateClaimed = "claimed"

	// LabelEgress is EgressBroker on a pod that may reach the broker. A pod
	// without it reaches nothing.
	LabelEgress  = "checks.depthmark.dev/egress"
	EgressBroker = "broker"

	// AnnotationGrants lists what the broker may do for the pod, separated by
	// commas. The operator writes it from the pod's CheckType and SandboxPool,
	// so a job cannot add one.
	AnnotationGrants = "checks.depthmark.dev/grants"

	// AnnotationClaim is the ID of the job that claimed the pod, and
	// AnnotationClaimedAt when it did, in RFC 3339. They are annotations and
	// not labels because Cilium creates one identity per set of labels.
	AnnotationClaim     = "checks.depthmark.dev/claim"
	AnnotationClaimedAt = "checks.depthmark.dev/claimed-at"
)

const (
	// ServiceAccountOffline and ServiceAccountOnline run the check pods. No
	// role is bound to either, and neither token is mounted. The checks
	// service asks Kubernetes for a token of the online one, bound to one pod,
	// when a job needs the broker.
	ServiceAccountOffline = "check-offline"
	ServiceAccountOnline  = "check-online"

	// EgressAudience is the audience of that token, so the API server refuses
	// it and only the broker accepts it.
	EgressAudience = "checks-egress"

	// AgentPort is where checkd takes its one task, and BrokerPort where the
	// broker takes the requests of a check.
	AgentPort  = 7443
	BrokerPort = 8443
)

// ToolsDir is where a check pod finds the images of its check type, each in a
// folder of its name, and that of ci-check in the one called ToolsAgent.
const (
	ToolsDir   = "/tools"
	ToolsAgent = "ci-check"
)
