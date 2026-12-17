package cloud

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestOIDCSlowFailure(t *testing.T) {
	for _, operation := range []string{"discovery", "keys"} {
		t.Run(operation, func(t *testing.T) {
			f := setupOIDC(t)
			s := &authRouter{Server: f.s}
			attempt := func(ctx context.Context) bool {
				if operation == "discovery" {
					return s.discover(ctx)
				}
				return s.verifySignature(ctx, "test", "input", nil)
			}
			started, release := make(chan struct{}), make(chan struct{})
			calls := 0
			s.Client.Transport = authTransport(func(*http.Request) *http.Response {
				calls++
				if calls == 1 {
					close(started)
					<-release
				}
				f.now = f.now.Add(oidcRetry + time.Second)
				return authReply("{}")
			})
			done := make(chan bool, 1)
			go func() { done <- attempt(context.Background()) }()
			<-started
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			other := make(chan bool, 1)
			go func() { other <- attempt(ctx) }()
			select {
			case <-other:
			case <-time.After(time.Second):
				t.Error("cancelled request stuck behind upstream")
			}
			close(release)
			if <-done || attempt(context.Background()) || calls != 1 {
				t.Fatal("slow failure bypassed cooldown")
			}
			f.now = f.now.Add(oidcRetry)
			if attempt(context.Background()) || calls != 2 {
				t.Fatal("issuer retry did not recover")
			}
		})
	}
}
