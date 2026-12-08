package service

import (
	"context"
	"time"
)

// superviseAdmin runs serve until ctx ends. Each run gets a fresh goroutine:
// the admin pipe server returns an error when its thread may still carry a
// client's token (RevertToSelf failed), and that goroutine must end so the
// runtime discards its locked thread. A nil return means serve stopped for
// ctx.
func superviseAdmin(ctx context.Context, serve func(context.Context) error, delay time.Duration, logf func(...any)) {
	for {
		done := make(chan error, 1)
		go func() { done <- serve(ctx) }()
		err := <-done
		if err == nil || ctx.Err() != nil {
			return
		}
		logf("admin pipe stopped; restarting: ", err)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return
		}
	}
}
