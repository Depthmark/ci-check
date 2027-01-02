package webhook

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/go-github/v93/github"
)

const (
	// resendFirst lets the pod become ready before GitHub delivers to it again.
	resendFirst = 30 * time.Second
	resendEvery = 5 * time.Minute

	// firstLook is as long as GitHub keeps a delivery. Each look after that
	// goes back an hour before the last one, because GitHub's log runs late.
	//
	// shortcut: a start reads all three days again, keep the time of the last look when that is thousands of pages
	firstLook = 3 * 24 * time.Hour
	nextLook  = time.Hour

	// resendAtMost is how many a look asks for. A check fails when it waits
	// too long for a pod, so a long outage must not come back all at once.
	//
	// shortcut: the same for every installation, follow the size of the pools when 600 an hour is too slow or too fast
	resendAtMost = 50

	// resendTries is how often one delivery is asked for, and resendAfter how
	// long GitHub's log gets to show what came of it.
	resendTries = 3
	resendAfter = 10 * time.Minute
)

// DeliveryLog is what GitHub keeps of the deliveries it sent to the App.
type DeliveryLog interface {
	// Deliveries returns those since a time, the newest first.
	Deliveries(ctx context.Context, since time.Time) ([]*github.HookDelivery, error)
	Redeliver(ctx context.Context, id int64) error
}

type resender struct {
	github DeliveryLog
	logger *slog.Logger
	asked  map[string]asked // by GUID, which a delivery keeps when it is sent again
}

type asked struct {
	tries int
	last  time.Time
}

// Resend asks GitHub, until ctx ends, to send again each delivery that the
// service did not accept: GitHub never does so by itself.
func Resend(ctx context.Context, gh DeliveryLog, logger *slog.Logger) {
	r := &resender{github: gh, logger: logger}
	since := time.Now().Add(-firstLook)
	for wait := resendFirst; ; wait = resendEvery {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		started := time.Now()
		pending, err := r.look(ctx, since)
		if err != nil {
			if ctx.Err() == nil {
				logger.Error("missed deliveries not looked for", "error", err)
			}
			continue
		}
		if !pending {
			since = started.Add(-nextLook)
		}
	}
}

// look goes through the deliveries since a time once. pending says that one of
// them may have to be asked for later, so the next look must go as far back.
func (r *resender) look(ctx context.Context, since time.Time) (pending bool, err error) {
	deliveries, err := r.github.Deliveries(ctx, since)
	if err != nil {
		return false, err
	}
	accepted := map[string]bool{}
	for _, d := range deliveries {
		if code := d.GetStatusCode(); d.GetStatus() == "OK" || code >= 200 && code < 400 {
			accepted[d.GetGUID()] = true
		}
	}
	listed, sent := map[string]asked{}, 0
	for _, d := range deliveries {
		guid := d.GetGUID()
		if _, seen := listed[guid]; seen || accepted[guid] || !asks(d.GetEvent(), d.GetAction()) {
			continue
		}
		a := r.asked[guid]
		log := r.logger.With("delivery_id", guid, "event", d.GetEvent(), "delivered_at", d.GetDeliveredAt().Time, "status", d.GetStatus(), "status_code", d.GetStatusCode())
		switch {
		case a.tries > resendTries: // given up
		case time.Since(a.last) < resendAfter:
			pending = true
		case a.tries == resendTries:
			a.tries++
			log.Error("missed delivery given up", "tries", resendTries)
		case sent == resendAtMost:
			pending = true
		default:
			pending = true
			sent++
			a.tries++
			a.last = time.Now()
			if err := r.github.Redeliver(ctx, d.GetID()); err != nil {
				log.Error("missed delivery not asked for", "try", a.tries, "error", err)
			} else {
				log.Info("missed delivery asked for again", "try", a.tries)
			}
		}
		listed[guid] = a
	}
	r.asked = listed
	return pending, nil
}
