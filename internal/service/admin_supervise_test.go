package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// A server that stops with an error is restarted; the supervisor ends with ctx.
func TestSuperviseAdminRestartsAfterError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	finished := make(chan struct{})
	go func() {
		superviseAdmin(ctx, func(ctx context.Context) error {
			if calls.Add(1) < 3 {
				return errors.New("could not stop impersonating an admin pipe client")
			}
			<-ctx.Done()
			return nil
		}, time.Millisecond, func(...any) {})
		close(finished)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if calls.Load() != 3 {
		t.Fatalf("serve ran %d times, want 3", calls.Load())
	}
	cancel()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("supervisor did not stop with ctx")
	}
	if calls.Load() != 3 {
		t.Fatalf("serve restarted after ctx ended: %d", calls.Load())
	}
}
