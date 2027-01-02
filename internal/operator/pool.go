package operator

import (
	"cmp"
	"encoding/json/jsontext"
	"slices"
	"time"

	"github.com/depthmark/ci-check/internal/sandbox"
)

const (
	poolAPI  = "checks.depthmark.dev/v1alpha1"
	poolKind = "SandboxPool"
)

// CheckType is one type of check: the images its jobs run from and their default
// egress, whichever pool runs them. The API server has already checked that each
// image is pinned by digest.
type CheckType struct {
	Metadata struct {
		Name       string `json:"name"`
		Generation int64  `json:"generation"`
	} `json:"metadata"`
	Spec struct {
		// Image is the root of the pods, or empty for that of ci-check.
		Image string `json:"image"`
		// Tools are images that the pods find under sandbox.ToolsDir, by name.
		Tools map[string]struct {
			Image string `json:"image"`
		} `json:"tools"`
		Grants []string `json:"grants"`
	} `json:"spec"`
}

// Pool is a SandboxPool. The API server has already checked it against the
// schema in the chart's crds/crds.yaml: a runtime class is named, and min is at
// most max.
type Pool struct {
	Metadata struct {
		Name string `json:"name"`
		UID  string `json:"uid"`
	} `json:"metadata"`
	Spec   PoolSpec   `json:"spec"`
	Status PoolStatus `json:"status"`
}

// PoolSpec is what a platform team decides about one pool. It has no field
// that weakens a pod: what every check pod must have is in deployment.
type PoolSpec struct {
	// CheckType names the type of check the pods run.
	CheckType        string `json:"checkType"`
	RuntimeClassName string `json:"runtimeClassName"`

	// HostUsers runs the pods without a user namespace. Only a runtime class
	// that boots a machine per pod needs it.
	HostUsers bool `json:"hostUsers"`

	// Min is how many warm pods always wait, and Max how many pods the pool
	// may hold, claimed ones included.
	Min int `json:"min"`
	Max int `json:"max"`

	// TaskTimeoutSeconds is the longest a job may hold its pod.
	TaskTimeoutSeconds int `json:"taskTimeoutSeconds"`

	Resources jsontext.Value `json:"resources"`

	// Grants name what the broker may do for the pods, on top of the defaults
	// of their check type. Without any of either, they have no network at all.
	Grants []string `json:"grants"`
}

// PoolStatus is what `kubectl get sandboxpools` shows.
type PoolStatus struct {
	Target  int    `json:"target"`
	Ready   int    `json:"ready"`
	Claimed int    `json:"claimed"`
	Waiting int    `json:"waiting"`
	Grants  string `json:"grants"` // those of the check type included
	Message string `json:"message"`
}

// condition is what Kubernetes says of a pod or a Deployment.
type condition struct {
	Type               string    `json:"type"`
	Status             string    `json:"status"`
	LastTransitionTime time.Time `json:"lastTransitionTime"`
	Reason             string    `json:"reason"`
	Message            string    `json:"message"`
}

type pod struct {
	Metadata struct {
		Name              string            `json:"name"`
		Labels            map[string]string `json:"labels"`
		Annotations       map[string]string `json:"annotations"`
		CreationTimestamp time.Time         `json:"creationTimestamp"`
		DeletionTimestamp time.Time         `json:"deletionTimestamp"`
	} `json:"metadata"`
	Status struct {
		Conditions        []condition `json:"conditions"`
		ContainerStatuses []struct {
			State struct {
				Waiting struct {
					Reason  string `json:"reason"`
					Message string `json:"message"`
				} `json:"waiting"`
			} `json:"state"`
		} `json:"containerStatuses"`
	} `json:"status"`
}

func (p pod) pool() string  { return p.Metadata.Labels[sandbox.LabelPool] }
func (p pod) claimed() bool { return p.Metadata.Labels[sandbox.LabelState] != sandbox.StateWarm }

// claimedSince is when a job took the pod. A claim with no readable time
// counts from the pod's creation, so it cannot hide a pod from the timeout.
func (p pod) claimedSince() time.Time {
	at, err := time.Parse(time.RFC3339, p.Metadata.Annotations[sandbox.AnnotationClaimedAt])
	if err != nil {
		return p.Metadata.CreationTimestamp
	}
	return at
}

// bootTime is how long the pod took to be ready, or false while it is not.
func (p pod) bootTime() (time.Duration, bool) {
	for _, c := range p.Status.Conditions {
		if c.Type == "Ready" && c.Status == "True" {
			return c.LastTransitionTime.Sub(p.Metadata.CreationTimestamp), true
		}
	}
	return 0, false
}

// stuck is why the pod cannot start, or nothing while it still may.
func (p pod) stuck() string {
	for _, c := range p.Status.Conditions {
		if c.Type == "PodScheduled" && c.Status == "False" {
			return p.Metadata.Name + ": " + c.Reason + ": " + c.Message
		}
	}
	for _, c := range p.Status.ContainerStatuses {
		if w := c.State.Waiting; w.Reason != "" && w.Reason != "ContainerCreating" {
			return p.Metadata.Name + ": " + w.Reason + ": " + w.Message
		}
	}
	return ""
}

// census is what the pods of one pool look like in one pass.
type census struct {
	warm, ready, claimed int
	stuck                string // why one of the warm pods cannot start
	// boot is the median boot time of the pods that are ready. One pod that
	// waited minutes for a node does not move it, as it would a p95 of three.
	boot time.Duration
}

func count(pods []pod) census {
	c := census{boot: assumedBoot}
	var boots []time.Duration
	for _, p := range pods {
		switch boot, ready := p.bootTime(); {
		case p.claimed():
			c.claimed++
		case ready:
			c.warm++
			c.ready++
			boots = append(boots, boot)
		default:
			c.warm++
			c.stuck = cmp.Or(c.stuck, p.stuck())
		}
	}
	if len(boots) > 0 {
		slices.Sort(boots)
		c.boot = boots[(len(boots)-1)/2]
	}
	return c
}
