package server

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// Tests for a budget pause whose cap changes while it lasts.

// capMinutes is 400 requests: 100 in each of four minutes, 10 minutes apart,
// the first at t0.
func capMinutes(t0 time.Time) map[int64]int {
	minutes := map[int64]int{}
	for i := range 4 {
		minutes[t0.Add(time.Duration(i)*10*time.Minute).Unix()] = 100
	}
	return minutes
}

func TestBudgetPauseFollowsCap(t *testing.T) {
	t0 := jobTestNow.Truncate(time.Minute)
	now := t0.Add(35 * time.Minute)
	expires := func(i int) time.Time { return t0.Add(time.Duration(i)*10*time.Minute + budgetWindow) }
	for _, c := range []struct {
		name string
		cap  int
		want time.Time // zero: not paused
	}{
		{"unchanged", 400, expires(0)},
		{"raised, headroom fits", 800, time.Time{}},
		{"raised, headroom fits exactly", 534, time.Time{}}, // 400 + 133 <= 534
		{"raised, headroom does not fit", 500, expires(0)},  // 400 + 125 > 500
		{"lowered", 200, expires(2)},                        // 250 must expire
		{"lowered to the least", 60, expires(3)},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := githubBudget{Minutes: capMinutes(t0)}
			if p := b.pause(now, 400, githubRateFloor); p == nil || !p.at.Equal(expires(0)) {
				t.Fatalf("pause at the first cap: %v", p)
			}
			p := b.pause(now, c.cap, githubRateFloor)
			if c.want.IsZero() {
				if p != nil || !b.PausedUntil.IsZero() {
					t.Fatalf("still paused: %v, saved %s", p, b.PausedUntil)
				}
				return
			}
			if p == nil || !p.at.Equal(c.want) || !b.PausedUntil.Equal(c.want) || p.kind != api.GitHubPauseBudget {
				t.Fatalf("pause %v, saved %s, want until %s", p, b.PausedUntil, c.want)
			}
			// It holds to that end, and not beyond.
			if p := b.pause(c.want.Add(-time.Second), c.cap, githubRateFloor); p == nil || !p.at.Equal(c.want) {
				t.Fatalf("a second before the end: %v", p)
			}
			if p := b.pause(c.want, c.cap, githubRateFloor); p != nil {
				t.Fatalf("paused past the end: %v", p)
			}
		})
	}
}

// GitHub's own limits hold whatever the cap.
func TestBudgetPauseRaisedCapKeepsGitHubLimit(t *testing.T) {
	t0 := jobTestNow.Truncate(time.Minute)
	now := t0.Add(35 * time.Minute)
	b := githubBudget{Minutes: capMinutes(t0)}
	b.pause(now, 400, githubRateFloor)
	b.RetryAt, b.RetryReason = now.Add(5*time.Minute), "asked to wait"
	if p := b.pause(now, 800, githubRateFloor); p == nil || p.kind != api.GitHubPauseRetry || !p.at.Equal(b.RetryAt) {
		t.Fatalf("GitHub's wait lost: %v", p)
	}
}

// pausedStore has a budget row at the cap of 400 with its pause saved, as a
// server before a restart left it. The fast read is at its own cap too: it
// would make a read right after the start (#890).
func pausedStore(t *testing.T, st *store.Store, token string, t0 time.Time) {
	t.Helper()
	b := githubBudget{Minutes: capMinutes(t0), FastMinutes: capMinutes(t0), PausedUntil: t0.Add(budgetWindow)}
	if err := st.PutState(t.Context(), budgetKey(token), b); err != nil {
		t.Fatal(err)
	}
}

// The status follows the pause through cap changes and clears with it.
func TestPollBudgetPauseStatusFollowsCap(t *testing.T) {
	s := jobTestServer(t, false)
	now := jobTestNow.Truncate(time.Minute)
	s.Now = func() time.Time { return now }
	t0 := now.Add(-35 * time.Minute)
	var byID atomic.Int32
	fake := pacingServer(t, nil, &byID)
	defer fake.Close()
	configurePollTest(t, s, fake.URL, "asa_TESTCAP", []string{"acme/web"})
	pausedStore(t, s.Store, "asa_TESTCAP", t0)
	poll := func(limit int) api.GitHubStatus {
		t.Helper()
		if err := s.Store.PutSetting(t.Context(), store.SettingGitHubRequestsPerHour, limit); err != nil {
			t.Fatal(err)
		}
		if _, err := s.pollCycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		st, err := s.Store.JobGitHubStatus(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	for _, c := range []struct {
		limit int
		want  time.Time
	}{{400, t0.Add(budgetWindow)}, {200, t0.Add(20*time.Minute + budgetWindow)}, {400, t0.Add(budgetWindow)}} {
		st := poll(c.limit)
		if st.PauseReason != api.GitHubPauseBudget || st.NextRetryAt == nil || !st.NextRetryAt.Equal(c.want) ||
			!strings.HasSuffix(st.LastError, c.want.Format(time.RFC3339)) || st.LastSuccessAt != nil {
			t.Fatalf("cap %d, want paused until %s: %+v", c.limit, c.want, st)
		}
	}
	if s.jobs.cycles != 0 {
		t.Fatalf("%d cycles ran during the pause", s.jobs.cycles)
	}
	st := poll(800)
	if st.PauseReason != "" || st.NextRetryAt != nil || st.LastError != "" || st.LastSuccessAt == nil || s.jobs.cycles != 1 {
		t.Fatalf("raised cap, %d cycles: %+v", s.jobs.cycles, st)
	}
}

// A new server finds the saved pause and a higher saved cap.
func TestBudgetPauseSavedBeforeRestartEndsUnderHigherCap(t *testing.T) {
	s := jobTestServer(t, false)
	var byID atomic.Int32
	fake := pacingServer(t, nil, &byID)
	defer fake.Close()
	configurePollTest(t, s, fake.URL, "asa_TESTRESTART", []string{"acme/web"})
	pausedStore(t, s.Store, "asa_TESTRESTART", jobTestNow.Truncate(time.Minute).Add(-35*time.Minute))
	if err := s.Store.PutSetting(t.Context(), store.SettingGitHubRequestsPerHour, 800); err != nil {
		t.Fatal(err)
	}
	again, err := New(Config{Listen: "127.0.0.1:7878"}, s.Store, nil)
	if err != nil {
		t.Fatal(err)
	}
	again.Now, again.jobs.githubBase = s.Now, fake.URL
	if _, err := again.pollCycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	st, err := again.Store.JobGitHubStatus(t.Context())
	if err != nil || st.PauseReason != "" || st.NextRetryAt != nil || st.LastSuccessAt == nil {
		t.Fatalf("still paused after the restart: %+v, %v", st, err)
	}
}

// Raising the cap in Settings wakes the paused loop: it syncs at once.
func TestBudgetPauseEndsWhenSettingsRaiseCap(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	e.freeze()
	var byID atomic.Int32
	inner := pacingServer(t, nil, &byID)
	defer inner.Close()
	var requests atomic.Int32
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		testutil.Handler(inner).ServeHTTP(w, r)
	}))
	defer fake.Close()
	configurePollTest(t, e.srv, fake.URL, "asa_TESTTOKEN", []string{"acme/web"})
	pausedStore(t, e.st, "asa_TESTTOKEN", e.now().UTC().Truncate(time.Minute).Add(-35*time.Minute))
	ctx, cancel := context.WithCancel(t.Context())
	e.srv.startJobs(ctx)
	defer func() { cancel(); e.srv.Wait() }()
	waitFor := func(what string, ok func(api.GitHubSync) bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for st := e.syncStatus(); !ok(st); st = e.syncStatus() {
			if time.Now().After(deadline) {
				t.Fatalf("%s: %+v", what, st)
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitFor("not paused", func(st api.GitHubSync) bool { return st.PauseReason == api.GitHubPauseBudget })
	if n := requests.Load(); n != 0 {
		t.Fatalf("%d requests during the pause", n)
	}
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", `{"github_requests_per_hour":800}`)
	waitFor("no sync after raising the cap", func(st api.GitHubSync) bool {
		return st.PauseReason == "" && st.NextRetryAt == nil && st.LastSuccessAt != nil
	})
}
