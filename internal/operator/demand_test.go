package operator

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// replicas serves each address's text at /metrics. An address with no text
// refuses connections.
type replicas map[string]string

func (r replicas) demand(t *testing.T) *demand {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		text := r[req.Header.Get("X-Dialled")]
		if req.Host != "checks-service.ci-check.svc:8080" || req.URL.Path != "/metrics" {
			t.Errorf("got a request for %s%s", req.Host, req.URL.Path)
		}
		if text == "500" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, text)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse("http://checks-service.ci-check.svc:8080/metrics")
	if err != nil {
		t.Fatal(err)
	}
	d := newDemand(u)
	d.lookup = func(context.Context, string) ([]string, error) {
		var addrs []string
		for a := range r {
			addrs = append(addrs, a)
		}
		if len(addrs) == 0 {
			return nil, errors.New("no such host")
		}
		return addrs, nil
	}
	d.client.Transport = roundTripper(func(req *http.Request) (*http.Response, error) {
		host, port, _ := net.SplitHostPort(req.URL.Host)
		if port != "8080" || r[host] == "" {
			return nil, errors.New("connection refused")
		}
		req = req.Clone(req.Context())
		req.Header.Set("X-Dialled", host)
		req.URL.Host = strings.TrimPrefix(srv.URL, "http://")
		return http.DefaultTransport.RoundTrip(req)
	})
	return d
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDemand_AddsReplicasAndMeasuresTheRate(t *testing.T) {
	r := replicas{
		"10.0.0.1": "# HELP x y\ndepthmark_checks_pool_waiting{pool=\"a\"} 3\ndepthmark_checks_pool_claims_total{pool=\"a\"} 100\n",
		"fd00::1":  "depthmark_checks_pool_waiting{zone=\"1\",pool=\"a\"} 2\ndepthmark_checks_pool_claims_total{pool=\"a\"} 500\ndepthmark_checks_pool_waiting{pool=\"b\"} 1\n",
	}
	d := r.demand(t)
	check := func(after time.Duration, wantWaiting int, wantRate float64) {
		t.Helper()
		loads, err := d.read(t.Context(), start.Add(after))
		if err != nil {
			t.Fatal(err)
		}
		got := loads["a"]
		if got.waiting != wantWaiting || math.Abs(got.claimsPerSecond-wantRate) > 1e-9 {
			t.Errorf("after %s: got %+v, want %d waiting and %v claims a second", after, got, wantWaiting, wantRate)
		}
	}
	check(0, 5, 0) // the first totals say nothing about when
	r["10.0.0.1"] = "depthmark_checks_pool_waiting{pool=\"a\"} 0\ndepthmark_checks_pool_claims_total{pool=\"a\"} 112\n"
	r["fd00::1"] = "depthmark_checks_pool_claims_total{pool=\"a\"} 518\n"
	check(5*time.Second, 0, 0.5) // 12 and 18 claims in the last minute
	r["fd00::1"] = "depthmark_checks_pool_claims_total{pool=\"a\"} 6\n"
	check(10*time.Second, 0, 0.6) // that replica restarted, and made 6 since
	check(64*time.Second, 0, 0.6)
	check(66*time.Second, 0, 0.1)
	check(71*time.Second, 0, 0)
	if len(d.recent) != 0 {
		t.Errorf("claims older than %s are kept: %v", rateWindow, d.recent)
	}
}

func TestDemand_UnknownIsAnError(t *testing.T) {
	tests := []struct {
		name string
		r    replicas
		want string
	}{
		{"no replica", replicas{}, "finding the checks service"},
		{"one replica of two does not answer", replicas{"10.0.0.1": "x 1\n", "10.0.0.2": ""}, "connection refused"},
		{"a refusal", replicas{"10.0.0.1": "500"}, "answered 500"},
		{"more than one read takes", replicas{"10.0.0.1": strings.Repeat("x", maxMetricsBytes+1)}, "more than 4194304 bytes"},
		{"a value that is not a count", replicas{"10.0.0.1": "depthmark_checks_pool_waiting{pool=\"a\"} NaN\n"}, `reports "NaN"`},
		{"a negative value", replicas{"10.0.0.1": "depthmark_checks_pool_waiting{pool=\"a\"} -4\n"}, `reports "-4"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.r.demand(t).read(t.Context(), start)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want an error with %q", err, tt.want)
			}
		})
	}
}
