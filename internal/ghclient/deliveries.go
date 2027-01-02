package ghclient

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/go-github/v93/github"
)

const (
	deliveriesTimeout = 5 * time.Minute
	redeliverTimeout  = 30 * time.Second
)

// asApp returns a client that signs as the App itself: no installation may
// read the deliveries.
func (c *Client) asApp() (*github.Client, error) {
	client, err := github.NewClient(github.WithTransport(c.app.Transport(nil)), github.WithURLs(&c.apiURL, &c.apiURL))
	if err != nil {
		return nil, fmt.Errorf("building the client: %w", err)
	}
	return client, nil
}

// Deliveries returns what GitHub delivered to the App since a time, the newest
// first. One that was sent again is there once for each try.
func (c *Client) Deliveries(ctx context.Context, since time.Time) ([]*github.HookDelivery, error) {
	ctx, cancel := context.WithTimeout(ctx, deliveriesTimeout)
	defer cancel()
	gh, err := c.asApp()
	if err != nil {
		return nil, err
	}
	var deliveries []*github.HookDelivery
	for d, err := range gh.Apps.ListHookDeliveriesIter(ctx, &github.ListCursorOptions{PerPage: 100}) {
		if err != nil {
			return nil, fmt.Errorf("listing the deliveries: %w", err)
		}
		if d.GetDeliveredAt().Before(since) {
			break
		}
		deliveries = append(deliveries, d)
	}
	return deliveries, nil
}

// Redeliver asks GitHub to send a delivery again.
func (c *Client) Redeliver(ctx context.Context, id int64) error {
	ctx, cancel := context.WithTimeout(ctx, redeliverTimeout)
	defer cancel()
	gh, err := c.asApp()
	if err != nil {
		return err
	}
	_, _, err = gh.Apps.RedeliverHookDelivery(ctx, id)
	// GitHub answers 202, which go-github takes for an error.
	if _, ok := errors.AsType[*github.AcceptedError](err); ok {
		return nil
	}
	return err
}
