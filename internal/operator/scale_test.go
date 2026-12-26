package operator

import (
	"encoding/json/v2"
	"fmt"
	"testing"
	"time"
)

var start = time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)

func TestSize(t *testing.T) {
	spec := PoolSpec{Min: 2, Max: 10}
	tests := []struct {
		name string
		c    census
		l    *load
		want int
	}{
		{"idle stays at the minimum", census{warm: 2, boot: time.Second}, &load{}, 2},
		{"one pod for each waiting job", census{warm: 2, boot: time.Second}, &load{waiting: 5}, 5},
		{"claims expected while a pod boots, with a margin", census{warm: 2, boot: 10 * time.Second}, &load{claimsPerSecond: 0.3}, 5},
		{"waiting and expected add up", census{warm: 2, boot: 10 * time.Second}, &load{waiting: 3, claimsPerSecond: 0.2}, 6},
		{"never above the maximum", census{warm: 2, boot: time.Second}, &load{waiting: 500}, 10},
		{"claimed pods count in the maximum", census{warm: 2, claimed: 7, boot: time.Second}, &load{waiting: 500}, 3},
		{"the maximum wins over the minimum", census{claimed: 9, boot: time.Second}, &load{waiting: 5}, 1},
		{"more claimed than the maximum", census{claimed: 12, boot: time.Second}, &load{waiting: 5}, 0},
		{"unknown demand keeps the size", census{warm: 7, boot: time.Second}, nil, 7},
		{"unknown demand still fills to the minimum", census{boot: time.Second}, nil, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var s scaler
			if got := s.size(start, spec, tt.c, tt.l); got != tt.want {
				t.Errorf("got %d warm pods, want %d", got, tt.want)
			}
		})
	}
}

func TestSize_GrowsAtOnceAndShrinksAfterThePeakPasses(t *testing.T) {
	var s scaler
	spec := PoolSpec{Min: 2, Max: 50}
	steps := []struct {
		after   time.Duration
		waiting int
		want    int
	}{
		{0, 0, 2},
		{5 * time.Second, 20, 20},
		{10 * time.Second, 0, 20},
		{2 * time.Minute, 8, 20},
		{5*time.Minute + 4*time.Second, 0, 20},
		{5*time.Minute + 5*time.Second, 0, 8}, // the peak of 20 is 5 minutes old
		{7 * time.Minute, 0, 2},
	}
	for _, step := range steps {
		if got := s.size(start.Add(step.after), spec, census{warm: 2, boot: time.Second}, &load{waiting: step.waiting}); got != step.want {
			t.Fatalf("at %s with %d waiting: got %d, want %d", step.after, step.waiting, got, step.want)
		}
	}
	if len(s.needs) > 3 {
		t.Errorf("%d needs are kept, want only those of the last %s", len(s.needs), shrinkAfter)
	}
}

func TestSize_ARestartedOperatorDoesNotShrinkABusyPool(t *testing.T) {
	var s scaler
	if got := s.size(start, PoolSpec{Min: 2, Max: 50}, census{warm: 30, boot: time.Second}, &load{}); got != 30 {
		t.Errorf("got %d warm pods, want the 30 that run", got)
	}
}

func TestCount(t *testing.T) {
	parse := func(status string) pod {
		var p pod
		if err := json.Unmarshal([]byte(`{"metadata":{"name":"p","creationTimestamp":"2026-12-24T15:00:00Z","labels":{"checks.depthmark.dev/state":"warm"}},"status":`+status+`}`), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	made := func(state string, boot time.Duration) pod {
		ready := "False"
		if boot > 0 {
			ready = "True"
		}
		p := parse(fmt.Sprintf(`{"conditions":[{"type":"Ready","status":%q,"lastTransitionTime":%q}]}`, ready, start.Add(boot).Format(time.RFC3339)))
		p.Metadata.Labels["checks.depthmark.dev/state"] = state
		return p
	}
	got := count([]pod{
		made("warm", 3*time.Second), made("warm", 4*time.Second), made("warm", 0),
		made("warm", 5*time.Minute), // waited for a node
		made("claimed", 9*time.Second), made("", 0),
	})
	want := census{warm: 4, ready: 3, claimed: 2, boot: 4 * time.Second}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	for status, want := range map[string]string{
		`{"conditions":[{"type":"PodScheduled","status":"False","reason":"Unschedulable","message":"0/3 nodes are available"}]}`: "p: Unschedulable: 0/3 nodes are available",
		`{"containerStatuses":[{"state":{"waiting":{"reason":"ErrImagePull","message":"not found"}}}]}`:                          "p: ErrImagePull: not found",
		`{"containerStatuses":[{"state":{"waiting":{"reason":"ContainerCreating"}}}]}`:                                           "",
		`{"containerStatuses":[{"state":{"running":{}}}]}`:                                                                       "",
	} {
		if got := count([]pod{parse(status)}).stuck; got != want {
			t.Errorf("%s: got %q, want %q", status, got, want)
		}
	}
	if got := count(nil); got.boot != assumedBoot {
		t.Errorf("with no pod measured, got a boot of %s, want %s", got.boot, assumedBoot)
	}
}
