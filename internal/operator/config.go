package operator

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// The kinds of policy a cluster may enforce.
const (
	networkPolicyKubernetes = "kubernetes"
	networkPolicyCilium     = "cilium"
)

// label is a DNS label, the form of a namespace and of an app's name.
var label = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Peer is the pods of one namespace that carry one app.kubernetes.io/name.
type Peer struct{ Namespace, Name string }

// Config is what the operator reads once, at its start.
type Config struct {
	// Namespace holds the pools and their pods, and nothing else.
	Namespace string
	// AgentImage is the image of ci-check, which each check pod gets checkd from.
	AgentImage string

	// PullSecrets are the secrets that the check pods pull their images with, for
	// a registry that is private.
	PullSecrets []string
	// Service is the checks service, the only one to reach a check pod.
	Service Peer
	// Broker is the only thing a check pod with grants reaches. Without one,
	// a pool that asks for grants does not run.
	Broker Peer
	// NetworkPolicy is the kind of policy the cluster enforces.
	NetworkPolicy string
	// MetricsURL is where the checks service exports its demand. Without it,
	// each pool stays at its minimum.
	MetricsURL *url.URL
}

// ConfigFromEnv reads the POOL_OPERATOR_ variables through getenv, and names
// the first one that is missing or wrong.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	cfg := Config{
		Namespace: getenv("POOL_OPERATOR_NAMESPACE"), NetworkPolicy: getenv("POOL_OPERATOR_NETWORK_POLICY"),
		AgentImage: getenv("POOL_OPERATOR_AGENT_IMAGE"),
	}
	for _, name := range strings.Split(getenv("POOL_OPERATOR_PULL_SECRETS"), ",") {
		if name != "" {
			cfg.PullSecrets = append(cfg.PullSecrets, name)
		}
	}
	if !label.MatchString(cfg.Namespace) {
		return Config{}, fmt.Errorf("POOL_OPERATOR_NAMESPACE must be the namespace of the check pods (got %q)", cfg.Namespace)
	}
	if cfg.NetworkPolicy != networkPolicyKubernetes && cfg.NetworkPolicy != networkPolicyCilium {
		return Config{}, fmt.Errorf("POOL_OPERATOR_NETWORK_POLICY must be %q or %q, the kind this cluster enforces (got %q)",
			networkPolicyKubernetes, networkPolicyCilium, cfg.NetworkPolicy)
	}
	if cfg.AgentImage == "" {
		return Config{}, errors.New("POOL_OPERATOR_AGENT_IMAGE must be the image of ci-check, which holds checkd")
	}
	var err error
	if cfg.Service, err = peer(getenv("POOL_OPERATOR_SERVICE")); err != nil {
		return Config{}, fmt.Errorf("POOL_OPERATOR_SERVICE %w", err)
	}
	if v := getenv("POOL_OPERATOR_BROKER"); v != "" {
		if cfg.Broker, err = peer(v); err != nil {
			return Config{}, fmt.Errorf("POOL_OPERATOR_BROKER %w", err)
		}
	}
	for name, p := range map[string]Peer{"POOL_OPERATOR_SERVICE": cfg.Service, "POOL_OPERATOR_BROKER": cfg.Broker} {
		if p.Namespace == cfg.Namespace {
			return Config{}, fmt.Errorf("%s must be outside %s, whose network is closed", name, cfg.Namespace)
		}
	}
	if v := getenv("POOL_OPERATOR_METRICS_URL"); v != "" {
		u, err := url.Parse(v)
		if err != nil || u.Scheme != "http" || u.Hostname() == "" || u.User != nil {
			return Config{}, fmt.Errorf("POOL_OPERATOR_METRICS_URL must be an http URL, such as http://checks-service.ci-check.svc:8080/metrics (got %q)", v)
		}
		cfg.MetricsURL = u
	}
	return cfg, nil
}

func peer(s string) (Peer, error) {
	namespace, name, _ := strings.Cut(s, "/")
	if !label.MatchString(namespace) || !label.MatchString(name) {
		return Peer{}, fmt.Errorf("must be <namespace>/<app.kubernetes.io/name>, such as ci-check/checks-service (got %q)", s)
	}
	return Peer{Namespace: namespace, Name: name}, nil
}
