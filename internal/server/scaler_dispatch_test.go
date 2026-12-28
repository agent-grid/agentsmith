//go:build !windows

package server

import (
	"testing"
	"time"
)

func TestScalerDispatchCredential(t *testing.T) {
	l := waiting(t)
	l.one()
	credential := &azureError{Code: azureCredential, Definite: true}
	l.az.set(func() { l.az.beforePost = func() error { return credential } })
	l.scalerFixture.minute()
	l.e.srv.Wait()
	l.wantSent()
	if a := l.auto(); len(a) != 1 || a[0].Tries != 1 || a[0].Error != azureCredential {
		t.Fatal("expected one failed sign-in")
	}
	if got := l.times(); got.sent.Valid || got.job.Valid {
		t.Fatalf("no management POST, called_at present=%t, trigger present=%t", got.sent.Valid, got.job.Valid)
	}

	// The same error after a POST (two 401s) still leaves a first call.
	l.az.set(func() {
		l.az.beforePost = func() error {
			l.e.advance(2 * time.Second)
			return nil
		}
		l.az.fail["start"] = credential
	})
	l.minute()
	l.wantSent("start 1")
	if got := l.times(); got.sent.Int64 != l.e.now().Unix() || got.job.Int64 != 1 {
		t.Fatal("missing first POST or timed it before sign-in")
	}
}
