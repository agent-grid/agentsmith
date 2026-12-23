package server

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

// The rate headers of real answers are the only source of GitHub's count and
// reset. GET /rate_limit answered a polling login with four times the requests
// it had left and an earlier reset than its real answers: nothing asks it. A
// reserve pause sends nothing before the header's reset, says that count and
// time everywhere, and then the first real answer sets the new ones.
func TestReservePauseEndsAtTheHeadersReset(t *testing.T) {
	for _, next := range []struct {
		name      string
		remaining int
		paused    bool
	}{{"new hour", 4900, false}, {"still at the reserve", 700, true}} {
		t.Run(next.name, func(t *testing.T) {
			s := jobTestServer(t, false)
			start := s.Now().UTC().Truncate(time.Second)
			now := start
			s.Now = func() time.Time { return now }
			remaining, reset := 800, start.Add(40*time.Minute)
			requests := 0
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/rate_limit" {
					t.Error("GET /rate_limit was asked")
					testJSON(t, w, map[string]any{"resources": map[string]any{"core": map[string]any{
						"limit": 5000, "remaining": 4847, "reset": start.Add(30 * time.Minute).Unix()}}})
					return
				}
				requests++
				w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(remaining))
				w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
				switch r.URL.Path {
				case "/repos/acme/web/actions/runs":
					testJSON(t, w, map[string]any{"workflow_runs": []github.Run{}})
				case "/repos/acme/web/actions/runners":
					testJSON(t, w, map[string]any{"runners": []any{}})
				default:
					testJSON(t, w, github.Repo{DefaultBranch: "main"})
				}
			}))
			defer fake.Close()
			configurePollTest(t, s, fake.URL, "asa_TESTTOKEN", []string{"acme/web"})
			check := func(sent int, left int, until time.Time) {
				t.Helper()
				requests = 0
				delay, st := quotaCycle(t, s)
				if requests != sent {
					t.Fatalf("at +%s: %d requests, want %d", now.Sub(start), requests, sent)
				}
				if st.PauseReason != api.GitHubPauseReserve || st.NextRetryAt == nil || !st.NextRetryAt.Equal(until) || delay != until.Sub(now) ||
					st.RateRemaining == nil || *st.RateRemaining != left || !strings.HasSuffix(st.LastError, pausedSuffix(&until)) {
					t.Fatalf("at +%s: wake in %s, status %+v", now.Sub(start), delay, st)
				}
				if got, err := s.githubSync(t.Context()); err != nil || got.PauseReason != st.PauseReason || !got.NextRetryAt.Equal(until) || *got.RateRemaining != left {
					t.Fatalf("at +%s: Settings %+v (%v)", now.Sub(start), got, err)
				}
				if m := mcpSync(st, now); m.OK || m.PauseReason != st.PauseReason || m.NextRetryAt == nil {
					t.Fatalf("at +%s: MCP %+v", now.Sub(start), m)
				}
			}
			check(1, 800, reset) // the first answer says 800 are left
			for _, at := range []time.Duration{time.Minute, 6 * time.Minute, 31 * time.Minute, 40*time.Minute - time.Second} {
				now = start.Add(at)
				check(0, 800, reset)
			}
			now, remaining, reset = reset, next.remaining, reset.Add(time.Hour)
			if next.paused {
				check(1, next.remaining, reset)
				return
			}
			requests = 0
			if _, st := quotaCycle(t, s); requests == 0 || st.PauseReason != "" || st.NextRetryAt != nil || st.LastError != "" ||
				st.LastSuccessAt == nil || !st.LastSuccessAt.Equal(now) || st.RateRemaining == nil || *st.RateRemaining > next.remaining || *st.RateRemaining < next.remaining-requests {
				t.Fatalf("after the reset: %d requests, %+v", requests, st)
			}
		})
	}
}

// #303: an answer without a usable reset leaves one to guess. A reset that has
// just passed (the clocks differ a little) is asked again in a minute, never
// waited out for an hour; only an answer that gives none counts for an hour.
// The next real reset replaces either.
func TestGuessedReset(t *testing.T) {
	now := jobTestNow
	rate := func(remaining int, reset time.Time) github.Rate {
		return github.Rate{Remaining: &remaining, Reset: reset}
	}
	for name, c := range map[string]struct {
		reset time.Time
		wait  time.Duration
	}{"just passed": {now.Add(-time.Second), time.Minute}, "none": {time.Time{}, time.Hour}} {
		var b githubBudget
		b.observeRate(now, rate(70, c.reset))
		if p := b.limitPause(now, githubRateReserve); p == nil || !p.at.Equal(now.Add(c.wait)) {
			t.Errorf("%s: pause %+v, want %s", name, p, c.wait)
		}
		real := now.Add(50 * time.Minute)
		b.observeRate(now, rate(4900, real))
		if *b.Remaining != 4900 || !b.Reset.Equal(real) || !b.ResetFromHeader {
			t.Errorf("%s: then a real reset: %+v", name, b)
		}
	}
}

// Manual retry in a reserve pause makes one real request, whose headers decide.
// Without them, or while something else holds requests back, nothing changes.
func TestManualRetryInReservePause(t *testing.T) {
	for _, tc := range []struct {
		name            string
		watch           bool
		code, remaining int // remaining -1: no rate headers
		edit            func(*githubBudget, time.Time)
		sent            int // requests; -1: the check, then a sync
		want            string
		left            int
		until           time.Duration
	}{
		{"still low", true, 200, 42, nil, 1, api.GitHubPauseReserve, 42, 10 * time.Minute},
		{"no headers", true, 502, -1, nil, 1, api.GitHubPauseReserve, 69, time.Hour},
		{"not allowed, with headers", true, 403, 42, nil, 1, api.GitHubPauseReserve, 42, 10 * time.Minute},
		{"throttled", true, 429, -1, nil, 1, api.GitHubPauseRetry, 69, 2 * time.Minute},
		// The fake always says 4200; the requests sent since are taken off.
		{"recovered", true, 200, 4200, nil, -1, "", 4200, 0},
		{"before first watch", false, 200, 4200, nil, 1, "", 4200, 0},
		{"own cap used up", true, 200, 4200, func(b *githubBudget, now time.Time) {
			b.Minutes = map[int64]int{now.Truncate(time.Minute).Unix(): 400}
		}, 0, api.GitHubPauseReserve, 70, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			e.login()
			e.freeze()
			now := e.now()
			var checks, others atomic.Int32
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.remaining >= 0 {
					w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(tc.remaining))
					w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(now.Add(10*time.Minute).Unix(), 10))
				}
				if r.URL.Path != "/user" {
					others.Add(1)
					testJSON(t, w, map[string]any{"default_branch": "main", "workflow_runs": []any{}, "runners": []any{}})
					return
				}
				checks.Add(1)
				if tc.code == http.StatusTooManyRequests {
					w.Header().Set("Retry-After", "120")
				}
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(`{"id":1,"login":"octocat"}`))
			}))
			defer fake.Close()
			var repos []string
			if tc.watch {
				repos = []string{"acme/web"}
			}
			configurePollTest(t, e.srv, fake.URL, "asa_TESTTOKEN", repos)
			left := 70
			b := githubBudget{Remaining: &left, Reset: now.Add(time.Hour), ResetFromHeader: true}
			if tc.edit != nil {
				tc.edit(&b, now)
			}
			if err := e.st.PutState(t.Context(), budgetKey("asa_TESTTOKEN"), b); err != nil {
				t.Fatal(err)
			}
			if st := e.syncStatus(); st.PauseReason != api.GitHubPauseReserve || st.RateRemaining == nil || *st.RateRemaining != left {
				t.Fatalf("before: %+v", st)
			}
			// Without a retry a cycle sends nothing.
			if _, err := e.srv.pollCycle(t.Context()); err != nil || checks.Load()+others.Load() != 0 {
				t.Fatalf("no retry: %d requests (%v)", checks.Load()+others.Load(), err)
			}
			e.mustStatus(http.StatusAccepted, "POST", syncPath, nil)
			if _, err := e.srv.pollCycle(t.Context()); err != nil {
				t.Fatal(err)
			}
			st := e.syncStatus()
			synced := tc.sent == -1
			if synced && st.RateRemaining != nil && *st.RateRemaining >= tc.left-int(others.Load()) {
				st.RateRemaining = &tc.left
			}
			if checks.Load() != int32(min(1, max(tc.sent, -tc.sent))) || (others.Load() > 0) != synced || (st.LastSuccessAt != nil) != synced {
				t.Fatalf("%d checks, %d other requests: %+v", checks.Load(), others.Load(), st)
			}
			if st.RetryPending || st.PauseReason != tc.want || st.RateRemaining == nil || *st.RateRemaining != tc.left ||
				(tc.want != "" && (st.NextRetryAt == nil || !st.NextRetryAt.Equal(now.Add(tc.until)))) {
				t.Fatalf("after: %+v", st)
			}
		})
	}
}
