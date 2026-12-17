package reporter

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const interval = 15 * time.Second

// Send only fresh samples. No backlog survives a network outage or sleep.
// Keep the highest timestamp Cloud may have accepted, even across clock
// corrections. Only a definitive stale_report leaves that bound unchanged.
func (c *cli) run(ctx context.Context, cfg config, store *store) error {
	last, err := store.deliveryBound()
	if err != nil {
		return err
	}
	base := 2 * interval
	failing := false
	for ctx.Err() == nil {
		h := c.sample(ctx, cfg)
		if ctx.Err() != nil {
			return nil
		}
		var err error
		if h.SentAt <= last {
			err = failure{reason: errors.New("device clock moved backwards; check time synchronization")}
		} else {
			if err := store.saveBound(h.SentAt); err != nil {
				return err
			}
			err = c.post(ctx, cfg.Origin, "heartbeat", cfg.Token, h, &struct{}{})
			if errors.Is(err, errStaleReport) {
				if err := store.saveBound(last); err != nil {
					return err
				}
			} else {
				last = h.SentAt
			}
		}
		if ctx.Err() != nil {
			return nil
		}
		delay := interval
		if err != nil {
			var retry bool
			delay, retry = retryDelay(err, base)
			if !retry {
				return err
			}
			if !failing {
				fmt.Fprintln(c.out, "Reporting paused, retrying:", err)
			}
			failing = true
			base = min(maxDelay, base*2)
		} else {
			if failing {
				fmt.Fprintln(c.out, "Reporting resumed.")
			}
			base = 2 * interval
			failing = false
		}
		if err := c.wait(ctx, delay); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil
			}
			return err
		}
	}
	return nil
}
