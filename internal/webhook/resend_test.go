package webhook

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-github/v93/github"
)

// sent is a fake GitHub: its log, and what came of each request.
type sent struct {
	log    []*github.HookDelivery
	asked  []int64
	since  []time.Time
	down   int           // how many lists fail first
	refuse bool          // it takes no request
	takes  bool          // the service accepts what is sent again
	late   time.Duration // how far the log runs behind
}

func (s *sent) Deliveries(_ context.Context, since time.Time) ([]*github.HookDelivery, error) {
	s.since = append(s.since, since)
	if s.down > 0 {
		s.down--
		return nil, errors.New("down")
	}
	var listed []*github.HookDelivery
	for _, d := range s.log {
		if at := d.GetDeliveredAt(); !at.Before(since) && time.Since(at.Time) >= s.late {
			listed = append(listed, d)
		}
	}
	return listed, nil
}

func (s *sent) Redeliver(_ context.Context, id int64) error {
	s.asked = append(s.asked, id)
	if s.refuse {
		return errors.New("refused")
	}
	i := slices.IndexFunc(s.log, func(d *github.HookDelivery) bool { return d.GetID() == id })
	again := delivery(id+1000, s.log[i].GetGUID(), 503, 0)
	if s.takes {
		again = delivery(id+1000, s.log[i].GetGUID(), 202, 0)
	}
	s.log = slices.Insert(s.log, 0, again)
	return nil
}

func delivery(id int64, guid string, code int, ago time.Duration) *github.HookDelivery {
	status := "OK"
	if code != 202 {
		status = "failed"
	}
	return &github.HookDelivery{
		ID: &id, GUID: &guid, StatusCode: &code, Status: &status, Event: new("pull_request"), Action: new("opened"),
		DeliveredAt: &github.Timestamp{Time: time.Now().Add(-ago)},
	}
}

// during runs Resend for a while, on a clock that does not wait.
func during(t *testing.T, d time.Duration, prepare func() *sent, verify func(*sent)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		gh := prepare()
		ctx, cancel := context.WithTimeout(t.Context(), d)
		defer cancel()
		Resend(ctx, gh, slog.New(slog.DiscardHandler))
		verify(gh)
	})
}

func TestOnlyAMissedDeliveryIsAskedForAgain(t *testing.T) {
	during(t, 2*time.Hour, func() *sent {
		ignored := delivery(5, "e", 502, time.Minute)
		ignored.Action = new("closed")
		other := delivery(6, "f", 502, time.Minute)
		other.Event = new("installation")
		unreachable := delivery(7, "g", 0, 70*time.Hour) // no answer, so no code
		return &sent{takes: true, log: []*github.HookDelivery{
			delivery(1, "a", 202, 0), delivery(2, "b", 503, time.Minute), ignored, other,
			delivery(3, "c", 202, time.Hour), delivery(4, "c", 502, 2*time.Hour), // sent again already
			unreachable,
		}}
	}, func(gh *sent) {
		if !slices.Equal(gh.asked, []int64{2, 7}) {
			t.Errorf("asked for %v", gh.asked)
		}
	})
}

func TestADeliveryIsGivenUpAfterThreeTries(t *testing.T) {
	for name, refuse := range map[string]bool{"the service refuses it": false, "GitHub does not send it": true} {
		t.Run(name, func(t *testing.T) {
			during(t, 24*time.Hour, func() *sent {
				return &sent{refuse: refuse, log: []*github.HookDelivery{delivery(1, "a", 400, 48*time.Hour)}}
			}, func(gh *sent) {
				if len(gh.asked) != resendTries {
					t.Errorf("asked for %v", gh.asked)
				}
				if ago := time.Since(gh.since[len(gh.since)-1]); ago > nextLook+2*resendEvery {
					t.Errorf("it still reads the last %s", ago)
				}
			})
		})
	}
}

func TestALongOutageComesBackInParts(t *testing.T) {
	many := func() *sent {
		gh := &sent{takes: true}
		for i := range resendAtMost*2 + 1 {
			gh.log = append(gh.log, delivery(int64(i), fmt.Sprint(i), 502, 30*time.Hour))
		}
		return gh
	}
	during(t, resendFirst+time.Second, many, func(gh *sent) {
		if len(gh.asked) != resendAtMost {
			t.Errorf("one look asked for %d", len(gh.asked))
		}
	})
	during(t, time.Hour, many, func(gh *sent) {
		slices.Sort(gh.asked)
		if len(gh.asked) != resendAtMost*2+1 || len(slices.Compact(gh.asked)) != resendAtMost*2+1 {
			t.Errorf("all looks asked for %d", len(gh.asked))
		}
	})
}

func TestALateLogDoesNotSendADeliveryTwice(t *testing.T) {
	during(t, 2*time.Hour, func() *sent {
		return &sent{takes: true, late: 7 * time.Minute, log: []*github.HookDelivery{delivery(1, "a", 502, time.Hour)}}
	}, func(gh *sent) {
		if !slices.Equal(gh.asked, []int64{1}) {
			t.Errorf("asked for %v", gh.asked)
		}
	})
}

func TestNothingIsLostWhileGitHubIsDown(t *testing.T) {
	during(t, 6*time.Hour, func() *sent {
		return &sent{takes: true, down: 50, log: []*github.HookDelivery{delivery(1, "a", 502, 71*time.Hour)}}
	}, func(gh *sent) {
		if !slices.Equal(gh.asked, []int64{1}) {
			t.Errorf("asked for %v", gh.asked)
		}
	})
}
