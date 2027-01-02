package serverupdate

import (
	"context"
	"time"
)

type systemClock struct{ began time.Time }

// SystemClock is this machine's.
func SystemClock() Clock { return systemClock{time.Now()} }

func (systemClock) Now() time.Time                       { return time.Now() }
func (systemClock) Boot() (string, time.Duration, error) { return sinceBoot() }
func (c systemClock) Elapsed() time.Duration             { return time.Since(c.began) } // monotonic
func (systemClock) WithTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d)
}

func (systemClock) Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// counted is time that has passed for certain. Setting the clock can't change
// it. Time in which the machine was off is not counted, and neither is the time
// between two boots: the sum can only be too small.
type counted struct {
	Sum  time.Duration `json:"sum_ns"`
	Boot string        `json:"boot"`
	Up   time.Duration `json:"up_ns"`
}

// add counts the time since the last add.
func (c *counted) add(boot string, up time.Duration) {
	switch {
	case boot == "": // not known now
		return
	case c.Boot == boot:
		c.Sum += max(0, up-c.Up)
	case c.Boot != "":
		c.Sum += max(0, up) // all of this boot is after the last add
	}
	c.Boot, c.Up = boot, up
}
