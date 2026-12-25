package operator

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

const (
	// rateWindow is how far back the claim rate looks.
	rateWindow = time.Minute

	// maxMetricsBytes bounds one replica's answer.
	maxMetricsBytes = 4 << 20
)

// demandLine matches the two metrics the checks service exports for each pool:
// a gauge of the jobs waiting for a pod, and a counter of the pods claimed.
var demandLine = regexp.MustCompile(`(?m)^depthmark_checks_pool_(waiting|claims_total)\{(?:[^}]*,)?pool="([^"]+)"[^}]*\} (\S+)`)

type claims struct {
	at    time.Time
	count float64
}

// demand reads the metrics of every replica of the checks service. Each one
// queues its own jobs, so their numbers add up.
type demand struct {
	url    *url.URL
	client *http.Client
	lookup func(ctx context.Context, host string) ([]string, error)

	totals map[string]float64  // last claims_total, by replica address and pool
	recent map[string][]claims // of the last rateWindow, by pool
}

func newDemand(u *url.URL) *demand {
	return &demand{
		url:    u,
		client: &http.Client{Timeout: 2 * time.Second},
		lookup: net.DefaultResolver.LookupHost,
		recent: map[string][]claims{},
	}
}

// read returns the load of each pool that has one. It fails when a replica
// does not answer, because a partial sum would shrink a busy pool.
func (d *demand) read(ctx context.Context, now time.Time) (map[string]load, error) {
	addrs, err := d.lookup(ctx, d.url.Hostname())
	if err != nil {
		return nil, fmt.Errorf("finding the checks service: %w", err)
	}
	loads := map[string]load{}
	totals := map[string]float64{}
	for _, addr := range addrs {
		body, err := d.fetch(ctx, addr)
		if err != nil {
			return nil, err
		}
		for _, m := range demandLine.FindAllStringSubmatch(body, -1) {
			pool := m[2]
			value, err := strconv.ParseFloat(m[3], 64)
			if err != nil || !(value >= 0 && value < 1e9) {
				return nil, fmt.Errorf("%s reports %q for pool %q, want a count", addr, m[3], pool)
			}
			l := loads[pool]
			if m[1] == "waiting" {
				l.waiting += int(value)
				loads[pool] = l
				continue
			}
			loads[pool] = l
			key := addr + " " + pool
			totals[key] = value
			last, seen := d.totals[key]
			switch {
			case !seen: // no telling when these claims happened
			case value < last: // the replica restarted, and counts from zero again
				d.recent[pool] = append(d.recent[pool], claims{now, value})
			case value > last:
				d.recent[pool] = append(d.recent[pool], claims{now, value - last})
			}
		}
	}
	d.totals = totals
	for pool, all := range d.recent {
		kept, sum := all[:0], 0.0
		for _, c := range all {
			if now.Sub(c.at) < rateWindow {
				kept = append(kept, c)
				sum += c.count
			}
		}
		if len(kept) == 0 {
			delete(d.recent, pool)
			continue
		}
		d.recent[pool] = kept
		l := loads[pool]
		l.claimsPerSecond = sum / rateWindow.Seconds()
		loads[pool] = l
	}
	return loads, nil
}

func (d *demand) fetch(ctx context.Context, addr string) (string, error) {
	u := *d.url
	u.Host = net.JoinHostPort(addr, cmp.Or(d.url.Port(), "80"))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", fmt.Errorf("building the metrics request: %w", err)
	}
	req.Host = d.url.Host
	resp, err := d.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("reading the checks service's metrics: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the checks service at %s answered %d for its metrics", addr, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetricsBytes+1))
	if err != nil {
		return "", fmt.Errorf("reading the checks service's metrics: %w", err)
	}
	if len(body) > maxMetricsBytes {
		return "", fmt.Errorf("the checks service at %s reports more than %d bytes of metrics", addr, maxMetricsBytes)
	}
	return string(body), nil
}
