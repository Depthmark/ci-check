// Package operator keeps each SandboxPool filled with warm check pods, sized
// by how fast the checks service uses them, and closes the network around them
// before the first one starts.
//
// It is one loop over the whole state, with no watch, no queue and no leader:
// each pass reads what exists and applies what should. When a pass fails, or
// the operator is down, nothing changes, and the ReplicaSets keep replacing
// each pod the service claims.
package operator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/depthmark/ci-check/internal/kube"
	"github.com/depthmark/ci-check/internal/sandbox"
)

const (
	// interval is the time between two passes.
	interval = 5 * time.Second

	// claimGrace is how long a claimed pod outlives its task's timeout before
	// it counts as abandoned. The service deletes each pod it claimed, so an
	// older one means the service died holding it.
	claimGrace = 2 * time.Minute
)

// Operator runs the pools of one namespace.
type Operator struct {
	cfg      Config
	api      *kube.Client
	logger   *slog.Logger
	now      func() time.Time
	demand   *demand // nil without a metrics URL
	policies []manifest
	scalers  map[string]*scaler // by pool
	targets  map[string]int     // last size applied, by pool
}

// New returns the operator of cfg.
func New(cfg Config, api *kube.Client, logger *slog.Logger) *Operator {
	o := &Operator{
		cfg:      cfg,
		api:      api,
		logger:   logger,
		now:      time.Now,
		policies: policies(cfg),
		scalers:  map[string]*scaler{},
		targets:  map[string]int{},
	}
	if cfg.MetricsURL != nil {
		o.demand = newDemand(cfg.MetricsURL)
	}
	return o
}

// Run makes a pass every interval until ctx ends.
func (o *Operator) Run(ctx context.Context) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := o.pass(ctx); err != nil && ctx.Err() == nil {
			o.logger.Error("pass failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (o *Operator) pass(ctx context.Context) error {
	for _, policy := range o.policies {
		if err := o.apply(ctx, policy, nil); err != nil {
			// Until the network is known to be closed, no pod is created,
			// replaced or added.
			return fmt.Errorf("closing the network: %w", err)
		}
	}

	var pools struct {
		Items []Pool `json:"items"`
	}
	path := fmt.Sprintf("/apis/%s/namespaces/%s/", poolAPI, o.cfg.Namespace)
	if err := o.api.Do(ctx, http.MethodGet, path+"sandboxpools", "", nil, &pools); err != nil {
		return fmt.Errorf("listing the pools: %w", err)
	}
	// After the pools, so a type created just before its pool is never missed.
	var types struct {
		Items []CheckType `json:"items"`
	}
	if err := o.api.Do(ctx, http.MethodGet, path+"checktypes", "", nil, &types); err != nil {
		return fmt.Errorf("listing the check types: %w", err)
	}
	defaults := map[string][]string{}
	for _, t := range types.Items {
		defaults[t.Metadata.Name] = t.Spec.Grants
	}
	var pods struct {
		Items []pod `json:"items"`
	}
	path = o.podPath("") + "?labelSelector=" + url.QueryEscape(sandbox.LabelPool)
	if err := o.api.Do(ctx, http.MethodGet, path, "", nil, &pods); err != nil {
		return fmt.Errorf("listing the pods: %w", err)
	}

	now := o.now()
	loads := map[string]load{}
	if o.demand != nil {
		var err error
		if loads, err = o.demand.read(ctx, now); err != nil {
			loads = nil
			o.logger.Warn("demand unknown, each pool keeps its size", "error", err)
		}
	}

	timeouts := map[string]time.Duration{}
	for _, p := range pools.Items {
		timeouts[p.Metadata.Name] = time.Duration(p.Spec.TaskTimeoutSeconds) * time.Second
	}
	var errs []error
	byPool := map[string][]pod{}
	for _, p := range pods.Items {
		if !p.Metadata.DeletionTimestamp.IsZero() {
			continue
		}
		timeout, known := timeouts[p.pool()]
		if p.claimed() && (!known || now.Sub(p.claimedSince()) > timeout+claimGrace) {
			// Its pool is gone or its job is, and no ReplicaSet owns it.
			o.logger.Warn("deleting an abandoned pod", "pod", p.Metadata.Name, "pool", p.pool(),
				"claim", p.Metadata.Annotations[sandbox.AnnotationClaim])
			if err := o.api.Do(ctx, http.MethodDelete, o.podPath("/"+p.Metadata.Name), "", nil, nil); err != nil && !kube.NotFound(err) {
				errs = append(errs, fmt.Errorf("deleting pod %s: %w", p.Metadata.Name, err))
			}
			continue
		}
		byPool[p.pool()] = append(byPool[p.pool()], p)
	}
	for _, p := range pools.Items {
		if err := o.reconcile(ctx, now, p, defaults, count(byPool[p.Metadata.Name]), loads); err != nil {
			errs = append(errs, fmt.Errorf("pool %s: %w", p.Metadata.Name, err))
		}
	}
	for name := range o.scalers {
		if _, known := timeouts[name]; !known {
			delete(o.scalers, name)
			delete(o.targets, name)
		}
	}
	return errors.Join(errs...)
}

// reconcile applies the Deployment of one pool and records what it saw.
// defaults are the grants of each check type, and loads is nil when the demand
// is unknown.
func (o *Operator) reconcile(ctx context.Context, now time.Time, p Pool, defaults map[string][]string, c census, loads map[string]load) error {
	name := p.Metadata.Name
	granted, known := defaults[p.Spec.CheckType]
	for _, grant := range granted {
		// Behind the pool's own: the broker takes the first that allows a
		// request, so a pool can replace the credential of a default.
		if !slices.Contains(p.Spec.Grants, grant) {
			p.Spec.Grants = append(p.Spec.Grants, grant)
		}
	}
	status := PoolStatus{
		Ready: c.ready, Claimed: c.claimed, Grants: strings.Join(p.Spec.Grants, ","), Message: brokerless(p, o.cfg),
	}
	if status.Message == "" {
		status.Message = c.stuck
		if !known && c.stuck == "" {
			status.Message = "no CheckType is named " + p.Spec.CheckType + ", so this pool has no default grants"
		}
		var l *load
		if loads != nil {
			asked := loads[name]
			l = &asked
			status.Waiting = asked.waiting
		}
		if o.scalers[name] == nil {
			o.scalers[name] = &scaler{}
		}
		status.Target = o.scalers[name].size(now, p.Spec, c, l)
		var applied struct {
			Status struct {
				Conditions []condition `json:"conditions"`
			} `json:"status"`
		}
		if err := o.apply(ctx, deployment(o.cfg.Namespace, p, status.Target), &applied); err != nil {
			return fmt.Errorf("applying its Deployment: %w", err)
		}
		for _, c := range applied.Status.Conditions {
			// The API server refuses its pods: no such runtime class, or a
			// quota that is reached.
			if c.Type == "ReplicaFailure" && c.Status == "True" {
				status.Message = c.Message
			}
		}
		if last, ok := o.targets[name]; !ok || last != status.Target {
			o.logger.Info("pool sized", "pool", name, "target", status.Target, "was", last, "ready", c.ready,
				"claimed", c.claimed, "waiting", status.Waiting, "boot_seconds", c.boot.Seconds())
			o.targets[name] = status.Target
		}
	}
	if status == p.Status {
		return nil
	}
	path := fmt.Sprintf("/apis/%s/namespaces/%s/sandboxpools/%s/status", poolAPI, o.cfg.Namespace, name)
	err := o.api.Do(ctx, http.MethodPatch, path, "application/merge-patch+json", object{"status": status}, nil)
	if err != nil && !kube.NotFound(err) {
		return fmt.Errorf("writing its status: %w", err)
	}
	return nil
}

// apply makes the object what m says and takes back any field someone else
// changed, then decodes the object into out. An unchanged object costs a read.
func (o *Operator) apply(ctx context.Context, m manifest, out any) error {
	return o.api.Do(ctx, http.MethodPatch, m.path+"?fieldManager=pool-operator&force=true", "application/apply-patch+yaml", m.body, out)
}

func (o *Operator) podPath(suffix string) string {
	return "/api/v1/namespaces/" + o.cfg.Namespace + "/pods" + suffix
}
