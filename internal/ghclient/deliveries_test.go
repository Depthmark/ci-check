package ghclient

import (
	"slices"
	"testing"
	"time"

	"github.com/depthmark/ci-check/internal/ghfake"
)

func TestDeliveriesSinceATime(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	gh := &ghfake.GitHub{}
	for i := range 7 {
		gh.Deliveries = append(gh.Deliveries, map[string]any{"id": i, "guid": "g", "status": "OK", "delivered_at": now.Add(-time.Duration(i) * time.Hour).Format(time.RFC3339)})
	}
	got, err := start(t, gh).Deliveries(t.Context(), now.Add(-2*time.Hour))
	if err != nil || len(got) != 3 || got[0].GetID() != 0 || got[2].GetID() != 2 {
		t.Errorf("got %v, %v", got, err)
	}
	if calls := gh.Calls(); len(calls) != 2 {
		t.Errorf("it read on past the time: %v", calls)
	}
}

func TestRedeliver(t *testing.T) {
	var sent []string
	gh := &ghfake.GitHub{Redeliver: func(id string) { sent = append(sent, id) }}
	if err := start(t, gh).Redeliver(t.Context(), 12); err != nil || !slices.Equal(sent, []string{"12"}) {
		t.Errorf("sent %v, %v", sent, err)
	}
}
