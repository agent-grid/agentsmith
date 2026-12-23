package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

const syncPath = "/api/ui/github/sync"

func (e *testEnv) syncStatus() api.GitHubSync {
	e.t.Helper()
	return decode[api.GitHubSync](e.t, e.mustStatus(http.StatusOK, "GET", syncPath, nil))
}

func TestGitHubSyncAccess(t *testing.T) {
	e := newTestEnv(t)
	for _, method := range []string{"GET", "POST"} {
		e.mustStatus(http.StatusUnauthorized, method, syncPath, nil)
	}
	e.login()
	e.mustStatus(http.StatusForbidden, "POST", syncPath, nil, withHeader("Origin", "https://example.com"))
	e.mustStatus(http.StatusForbidden, "POST", syncPath, nil, withHeader("Content-Type", "text/plain"))
	e.mustStatus(http.StatusConflict, "POST", syncPath, nil)
	dev := newDevEnv(t, "")
	devSignIn(t, dev)
	dev.mustStatus(http.StatusForbidden, "POST", syncPath, nil)
	e.srv.Cfg.Demo = true
	for _, method := range []string{"GET", "POST"} {
		e.mustStatus(http.StatusForbidden, method, syncPath, nil)
	}
	if len(e.srv.jobs.wake) != 0 {
		t.Fatal("rejected request woke poller")
	}
}

// Discovery can be the first client to see a limit. No poll or watched
// repository is needed to explain it. A different identity starts clean.
func TestGitHubSyncStatus(t *testing.T) {
	e, f, _ := newGHEnv(t)
	e.connect(f)
	e.freeze()
	var calls atomic.Int32
	f.ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "75")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	e.mustStatus(http.StatusOK, "GET", "/api/ui/github/repos", nil)
	st := e.syncStatus()
	if !st.Configured || st.Source != api.SourceApp || st.PauseReason != api.GitHubPauseRetry ||
		st.NextRetryAt == nil || !st.NextRetryAt.Equal(e.now().Add(75*time.Second)) || calls.Load() != 1 {
		t.Fatalf("discovery pause: %+v, calls %d", st, calls.Load())
	}
	e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/github/connection", nil)
	if st := e.syncStatus(); st.Configured || st.PauseReason != "" || st.NextRetryAt != nil {
		t.Fatalf("disconnected: %+v", st)
	}
	configurePollTest(t, e.srv, f.ts.URL, "asa_TESTTOKEN", []string{"acme/web"})
	if st := e.syncStatus(); !st.Configured || st.Source != api.SourcePollToken || st.PauseReason != "" || st.NextRetryAt != nil {
		t.Fatalf("different credential: %+v", st)
	}
}

// Start a real poll loop. Park an ordinary cycle, queue Retry, then park
// the retry too. Neither a new tab nor the request ending starts a second
// poller. The second listing proves we actually retried the watched repo.
func TestGitHubSyncRetry(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	e.freeze()
	var listings atomic.Int32
	started := make(chan int32, 4)
	release := make(chan struct{})
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/web/actions/runs":
			started <- listings.Add(1)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, `{"workflow_runs":[],"total_count":0}`)
		case "/repos/acme/web":
			fmt.Fprint(w, `{"default_branch":"main"}`)
		case "/repos/acme/web/actions/runners":
			fmt.Fprint(w, `{"runners":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	configurePollTest(t, e.srv, fake.URL, "asa_TESTTOKEN", []string{"acme/web"})
	// Only the live listing, no second request for historical pages.
	if err := e.st.PutSetting(t.Context(), store.SettingBackfillHours, 1); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	e.srv.startJobs(ctx)
	defer func() { cancel(); close(release); e.srv.Wait() }()
	for n := int32(1); n <= 2; n++ {
		select {
		case got := <-started:
			if got != n {
				t.Fatalf("listing %d, want %d", got, n)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("listing %d did not start", n)
		}
		e.mustStatus(http.StatusAccepted, "POST", syncPath, nil)
		if !e.syncStatus().RetryPending {
			t.Fatal("lost pending retry")
		}
		if n == 2 && len(e.srv.jobs.wake) != 0 {
			t.Fatal("duplicate retry queued a third poll")
		}
		release <- struct{}{}
	}
	deadline := time.Now().Add(5 * time.Second)
	for e.syncStatus().RetryPending {
		if time.Now().After(deadline) {
			t.Fatal("retry never completed")
		}
		time.Sleep(time.Millisecond)
	}
	if st := e.syncStatus(); st.LastSuccessAt == nil || st.LastError != "" || listings.Load() != 2 {
		t.Fatalf("retry result: %+v, listings %d", st, listings.Load())
	}
	resp, _ := e.do("POST", syncPath, nil)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "30" {
		t.Fatalf("cooldown: HTTP %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
}

func TestGitHubSyncReserve(t *testing.T) {
	for _, tc := range []struct {
		name            string
		watch           bool
		code, remaining int
		want            string
	}{
		{"still low", true, 200, 42, api.GitHubPauseReserve},
		{"unavailable", true, 502, 0, api.GitHubPauseReserve},
		{"probe throttled", true, 429, 0, api.GitHubPauseRetry},
		{"recovered", true, 200, 4200, ""},
		{"before first watch", false, 200, 4200, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			e.login()
			e.freeze()
			now := e.now()
			var probes, calls atomic.Int32
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/rate_limit" {
					probes.Add(1)
					w.Header().Set("Retry-After", "120")
					w.WriteHeader(tc.code)
					fmt.Fprintf(w, `{"resources":{"core":{"limit":5000,"remaining":%d,"reset":%d}}}`, tc.remaining, now.Add(10*time.Minute).Unix())
					return
				}
				calls.Add(1)
				fmt.Fprint(w, `{"default_branch":"main","workflow_runs":[],"total_count":0,"runners":[]}`)
			}))
			defer fake.Close()
			var repos []string
			if tc.watch {
				repos = []string{"acme/web"}
			}
			configurePollTest(t, e.srv, fake.URL, "asa_TESTTOKEN", repos)
			left := 70
			b := githubBudget{Remaining: &left, Reset: now.Add(time.Hour), RateProbedAt: now}
			if err := e.st.PutState(t.Context(), budgetKey("asa_TESTTOKEN"), b); err != nil {
				t.Fatal(err)
			}
			if st := e.syncStatus(); st.PauseReason != api.GitHubPauseReserve || st.RateRemaining == nil || *st.RateRemaining != left {
				t.Fatalf("before: %+v", st)
			}
			e.mustStatus(http.StatusAccepted, "POST", syncPath, nil)
			if _, err := e.srv.pollCycle(t.Context()); err != nil {
				t.Fatal(err)
			}
			st := e.syncStatus()
			wantSync := tc.watch && tc.want == ""
			if probes.Load() != 1 || st.RetryPending || st.PauseReason != tc.want ||
				(calls.Load() > 0) != wantSync || (st.LastSuccessAt != nil) != wantSync {
				t.Fatalf("result: %+v, probes %d, calls %d", st, probes.Load(), calls.Load())
			}
			if tc.code == 429 && (st.NextRetryAt == nil || !st.NextRetryAt.Equal(now.Add(120*time.Second))) {
				t.Fatalf("lost probe backoff: %+v", st)
			}
		})
	}
}

func TestGitHubSyncBlocked(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	e.freeze()
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("blocked request to %s", r.URL.Path)
	}))
	defer fake.Close()
	configurePollTest(t, e.srv, fake.URL, "asa_TESTTOKEN", []string{"acme/web"})
	until := e.now().Truncate(time.Minute).Add(time.Hour)
	spent := map[int64]int{until.Add(-budgetWindow).Unix(): hourlyGitHubRequestsUser}
	for kind, b := range map[string]githubBudget{
		api.GitHubPauseRetry:  {RetryAt: until},
		api.GitHubPauseBudget: {PausedUntil: until},
	} {
		b.Minutes = spent
		if err := e.st.PutState(t.Context(), budgetKey("asa_TESTTOKEN"), b); err != nil {
			t.Fatal(err)
		}
		e.mustStatus(http.StatusAccepted, "POST", syncPath, nil)
		if _, err := e.srv.pollCycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		if st := e.syncStatus(); st.PauseReason != kind || st.NextRetryAt == nil || !st.NextRetryAt.Equal(until) || st.RetryPending {
			t.Fatalf("%s: %+v", kind, st)
		}
		e.advance(syncRetryInterval)
	}
	if err := e.st.PutSetting(t.Context(), store.SettingWatchedRepos, []string{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.pollCycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if st, err := e.st.JobGitHubStatus(t.Context()); err != nil || st.PauseReason != "" || st.NextRetryAt != nil {
		t.Fatalf("no watched repos: %+v %v", st, err)
	}
}

// The loop is asleep between cycles. Retry wakes it for a real poll long
// before the poll interval would.
func TestGitHubSyncRetryWakesSleepingLoop(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	e.freeze()
	listed := make(chan struct{}, 4)
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/acme/web/actions/runs" {
			listed <- struct{}{}
		}
		fmt.Fprint(w, `{"default_branch":"main","workflow_runs":[],"total_count":0,"runners":[]}`)
	}))
	defer fake.Close()
	configurePollTest(t, e.srv, fake.URL, "asa_TESTTOKEN", []string{"acme/web"})
	if err := e.st.PutSetting(t.Context(), store.SettingBackfillHours, 1); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	e.srv.startJobs(ctx)
	defer func() { cancel(); e.srv.Wait() }()
	waitListing := func(what string) {
		t.Helper()
		select {
		case <-listed:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not list runs", what)
		}
	}
	waitListing("first cycle")
	deadline := time.Now().Add(5 * time.Second)
	for e.syncStatus().LastSuccessAt == nil {
		if time.Now().After(deadline) {
			t.Fatal("first cycle never finished")
		}
		time.Sleep(time.Millisecond)
	}
	// On a slow machine the first cycle may still be finishing here, and
	// the retry is then queued behind it. Either way only Retry can cause
	// the second listing: the poll interval is far longer than this test.
	select {
	case <-listed:
		t.Fatal("loop polled again without a retry")
	case <-time.After(50 * time.Millisecond):
	}
	e.mustStatus(http.StatusAccepted, "POST", syncPath, nil)
	waitListing("retry")
	for e.syncStatus().RetryPending {
		if time.Now().After(deadline) {
			t.Fatal("retry never completed")
		}
		time.Sleep(time.Millisecond)
	}
}

// A retry belongs to the connection it was requested for. Another identity
// is refused while it is pending. The next cycle clears it without probing
// for either identity, and the cooldown still applies.
func TestGitHubSyncIdentityChange(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	e.freeze()
	now := e.now()
	var probes atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rate_limit" {
			probes.Add(1)
		}
		fmt.Fprint(w, `{"default_branch":"main","workflow_runs":[],"total_count":0,"runners":[]}`)
	}))
	defer fake.Close()
	configurePollTest(t, e.srv, fake.URL, "asa_TESTTOKEN", []string{"acme/web"})
	left := 70
	b := githubBudget{Remaining: &left, Reset: now.Add(time.Hour), RateProbedAt: now}
	if err := e.st.PutState(t.Context(), budgetKey("asa_TESTTOKEN"), b); err != nil {
		t.Fatal(err)
	}
	e.mustStatus(http.StatusAccepted, "POST", syncPath, nil)
	configurePollTest(t, e.srv, fake.URL, "asa_OTHERTOKEN", []string{"acme/web"})
	e.mustStatus(http.StatusConflict, "POST", syncPath, nil)
	if st := e.syncStatus(); st.RetryPending || st.PauseReason != "" {
		t.Fatalf("new identity shows the old retry or pause: %+v", st)
	}
	// The new identity is in its own reserve pause, probed just now. Only a
	// manual retry may probe again this early, and this retry was not its.
	if err := e.st.PutState(t.Context(), budgetKey("asa_OTHERTOKEN"), b); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.pollCycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if st := e.syncStatus(); probes.Load() != 0 || e.srv.jobs.retry.pending() != "" || st.LastSuccessAt != nil || st.PauseReason != api.GitHubPauseReserve {
		t.Fatalf("after cycle: %+v, probes %d, pending %q", st, probes.Load(), e.srv.jobs.retry.pending())
	}
	resp, _ := e.do("POST", syncPath, nil)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("cooldown after identity change: HTTP %d", resp.StatusCode)
	}
	e.advance(syncRetryInterval)
	e.mustStatus(http.StatusAccepted, "POST", syncPath, nil)
}

// An app connection that needs reconnecting cannot be retried.
func TestGitHubSyncReconnectNeeded(t *testing.T) {
	e, f, _ := newGHEnv(t)
	e.connect(f)
	e.expireAccess()
	f.mu.Lock()
	f.refreshOK = false
	f.mu.Unlock()
	if _, err := e.srv.appToken(t.Context()); err != errAppReconnect {
		t.Fatalf("rejected refresh: %v", err)
	}
	// Connecting woke the poller. Only a wake from the refused retry counts.
	select {
	case <-e.srv.jobs.wake:
	default:
	}
	before := f.apiCalls.Load()
	e.mustStatus(http.StatusConflict, "POST", syncPath, nil)
	if st := e.syncStatus(); st.Configured || st.RetryPending || len(e.srv.jobs.wake) != 0 || f.apiCalls.Load() != before {
		t.Fatalf("broken connection: %+v, wake %d", st, len(e.srv.jobs.wake))
	}
}

// A cycle that fails before reaching GitHub still ends the retry, so the
// button is not stuck on pending. The cooldown runs from acceptance.
func TestGitHubSyncRetryFailedCycle(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	e.freeze()
	configurePollTest(t, e.srv, "http://127.0.0.1:0", "asa_TESTTOKEN", []string{"acme/web"})
	e.mustStatus(http.StatusAccepted, "POST", syncPath, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := e.srv.pollCycle(ctx); err == nil {
		t.Fatal("cycle with a cancelled context succeeded")
	}
	if e.syncStatus().RetryPending {
		t.Fatal("failed cycle left the retry pending")
	}
	resp, _ := e.do("POST", syncPath, nil)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "30" {
		t.Fatalf("cooldown: HTTP %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
}

// Before the first repository is watched there is nothing to sync. A retry
// without a reserve pause sends nothing, and a GitHub backoff keeps its
// deadline.
func TestGitHubSyncRetryNoWatchedRepos(t *testing.T) {
	for name, backoff := range map[string]bool{"no pause": false, "github backoff": true} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t)
			e.login()
			e.freeze()
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("request to %s", r.URL.Path)
			}))
			defer fake.Close()
			configurePollTest(t, e.srv, fake.URL, "asa_TESTTOKEN", nil)
			until := e.now().Add(time.Hour)
			if backoff {
				if err := e.st.PutState(t.Context(), budgetKey("asa_TESTTOKEN"), githubBudget{RetryAt: until}); err != nil {
					t.Fatal(err)
				}
			}
			e.mustStatus(http.StatusAccepted, "POST", syncPath, nil)
			if _, err := e.srv.pollCycle(t.Context()); err != nil {
				t.Fatal(err)
			}
			st := e.syncStatus()
			if st.RetryPending || st.LastSuccessAt != nil || (st.PauseReason == api.GitHubPauseRetry) != backoff ||
				(backoff && (st.NextRetryAt == nil || !st.NextRetryAt.Equal(until))) || (!backoff && st.NextRetryAt != nil) {
				t.Fatalf("result: %+v", st)
			}
		})
	}
}
