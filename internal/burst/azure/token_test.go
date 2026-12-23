package azure

import (
	"context"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/burst"
)

func getVM(ctx context.Context, p *Provider) error {
	_, err := p.Get(ctx, testName)
	return err
}

func TestTokenRequest(t *testing.T) {
	f, p := newFake(t)
	f.on("GET", vmsPath+"/"+testName, reply(200, vmBody(testName, "Succeeded")))
	wantErr(t, getVM(t.Context(), p), "", false)
	form, _ := url.ParseQuery(f.requests[0].Body)
	for key, want := range map[string]string{"grant_type": "client_credentials", "client_id": testZero,
		"client_secret": testSecret, "scope": "https://management.azure.com/.default"} {
		if form.Get(key) != want {
			t.Errorf("%s is wrong", key)
		}
	}
	if got := f.sent("GET")[0].Auth; got != "Bearer "+testToken {
		t.Error("the token was not sent")
	}
}

func TestTokenAnswers(t *testing.T) {
	for _, row := range []struct {
		name string
		h    http.HandlerFunc
		code string
	}{
		{"wrong secret", reply(401, `{"error":"invalid_client","error_description":"`+testSecret+`"}`), burst.CloudCredential},
		{"wrong tenant", reply(400, `{"error":"invalid_request"}`), burst.CloudCredential},
		{"403", reply(403, ``), burst.CloudCredential},
		{"busy, as a 400", reply(400, `{"error":"temporarily_unavailable"}`), burst.CloudUnavailable},
		{"429", reply(429, ``), burst.CloudRateLimited},
		{"500", reply(500, ``), burst.CloudUnavailable},
		{"redirect", redirect, burst.CloudUnavailable},
		{"broken", reply(200, `{"access_token":"`+testToken), burst.CloudUnavailable},
		{"empty token", reply(200, tokenBody("", 3600)), burst.CloudUnavailable},
		{"no lifetime", reply(200, tokenBody(testToken, 0)), burst.CloudUnavailable},
		{"oversized", oversized, burst.CloudUnavailable},
		{"connection lost", hangUp, burst.CloudUnavailable},
	} {
		t.Run(row.name, func(t *testing.T) {
			f, p := newFake(t)
			f.on("POST", tokenPath, row.h)
			// Definite even when unavailable: the create itself was never sent.
			wantErr(t, p.Create(t.Context(), testSpec), row.code, true)
			if n := len(f.sent("PUT")); n != 0 {
				t.Errorf("sent %d creates without a token", n)
			}
		})
	}
}

func TestTokenIsCachedUntilShortlyBeforeItExpires(t *testing.T) {
	f, p := newFake(t)
	f.on("GET", vmsPath+"/"+testName, reply(200, vmBody(testName, "Succeeded")))
	for _, step := range []struct {
		after time.Duration
		want  int
	}{{0, 1}, {54 * time.Minute, 1}, {56 * time.Minute, 2}} {
		f.now = testNow.Add(step.after)
		wantErr(t, getVM(t.Context(), p), "", false)
		if n := f.tokens(); n != step.want {
			t.Errorf("after %s: %d token requests, want %d", step.after, n, step.want)
		}
	}
}

func TestTokenIsRenewedOnceAfter401(t *testing.T) {
	f, p := newFake(t)
	f.on("POST", tokenPath, inTurn(reply(200, tokenBody("FAKE-OLD", 3600)), reply(200, tokenBody(testToken, 3600))))
	f.on("PUT", vmsPath+"/"+testName, inTurn(failure(401, "ExpiredAuthenticationToken"), reply(201, "{}")))
	wantErr(t, p.Create(t.Context(), testSpec), "", false)
	puts := f.sent("PUT")
	if len(puts) != 2 || puts[1].Auth != "Bearer "+testToken || puts[0].Body != puts[1].Body {
		t.Fatalf("want the same create again with the new token, got %d requests", len(puts))
	}
}

func TestTokenIsAskedForOnceByCallsAtTheSameTime(t *testing.T) {
	f, p := newFake(t)
	f.on("GET", vmsPath+"/"+testName, reply(200, vmBody(testName, "Succeeded")))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := getVM(t.Context(), p); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := f.tokens(); n != 1 {
		t.Errorf("%d token requests, want 1", n)
	}
}

// Waiting for another call's token ends with the caller's own time.
func TestWaitingForATokenEndsWithTheContext(t *testing.T) {
	_, p := newFake(t)
	p.tokenLock <- struct{}{} // another call holds it
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan error, 1)
	go func() { done <- p.Delete(ctx, testName) }()
	select {
	case err := <-done:
		wantErr(t, err, burst.CloudUnavailable, true)
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting")
	}
}
