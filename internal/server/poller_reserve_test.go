package server

import (
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/testutil"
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
			fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				if st.PauseReason != api.GitHubPauseReserve || st.NextRetryAt == nil || !st.NextRetryAt.Equal(until) || delay != min(pauseCheckEvery, until.Sub(now)) ||
					st.RateRemaining == nil || *st.RateRemaining != left || !strings.HasSuffix(st.LastError, pausedSuffix(&until)) {
					t.Fatalf("at +%s: wake in %s, status %+v", now.Sub(start), delay, st)
				}
				if got, err := s.githubSync(t.Context()); err != nil || got.PauseReason != st.PauseReason || !got.NextRetryAt.Equal(until) || *got.RateRemaining != left {
					t.Fatalf("at +%s: Settings %+v (%v)", now.Sub(start), got, err)
				}
				if m := mcpSync(st, now); m.OK || m.PauseReason != st.PauseReason || m.Error != "rate_limited" || m.NextRetryAt == nil {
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
			_, st := quotaCycle(t, s)
			if requests == 0 || st.PauseReason != "" || st.NextRetryAt != nil || st.LastError != "" ||
				st.LastSuccessAt == nil || !st.LastSuccessAt.Equal(now) || st.RateRemaining == nil || *st.RateRemaining > next.remaining || *st.RateRemaining < next.remaining-requests {
				t.Fatalf("after the reset: %d requests, %+v", requests, st)
			}
			// Synced again: the MCP sync state is ok and names no pause.
			if m := mcpSync(st, now); !m.OK || m.PauseReason != "" || m.Error != "" {
				t.Fatalf("after the reset: MCP %+v", m)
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
		if *b.Remaining != 4900 || !b.Reset.Equal(real) || !b.HeaderReset {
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
			fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.remaining >= 0 {
					w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(tc.remaining))
					w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(now.Add(10*time.Minute).Unix(), 10))
				}
				check := "/user"
				if tc.watch {
					check = "/repos/acme/web"
				}
				if r.URL.Path != check || checks.Load() > 0 {
					others.Add(1)
					testJSON(t, w, map[string]any{"default_branch": "main", "workflow_runs": []any{}, "runners": []any{}})
					return
				}
				checks.Add(1)
				if tc.code == http.StatusTooManyRequests {
					w.Header().Set("Retry-After", "120")
				}
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(`{"id":1,"login":"octocat","default_branch":"main"}`))
			}))
			defer fake.Close()
			var repos []string
			if tc.watch {
				repos = []string{"acme/web"}
			}
			configurePollTest(t, e.srv, fake.URL, "asa_TESTTOKEN", repos)
			left := 70
			b := githubBudget{rateReading: rateReading{Remaining: &left, Reset: now.Add(time.Hour), HeaderReset: true}}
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

// GitHub counts endpoint families apart for one token: /orgs has a counter of
// its own, far from used up, with another reset than the one /repos runs into.
// Only the /repos reading drives the reserve and what is shown.
func TestOtherEndpointFamiliesNeverMoveTheReserve(t *testing.T) {
	now := jobTestNow
	answer := func(path, resource string, remaining int, reset time.Duration) github.Rate {
		return github.Rate{Path: path, Resource: resource, Remaining: &remaining, Reset: now.Add(reset)}
	}
	const groups = "/orgs/acme/actions/runner-groups"
	for name, resources := range map[string][2]string{"both core": {"core", "core"}, "no name": {}, "named apart": {"core", "org_core"}} {
		var b githubBudget
		b.observe(now, answer("/repos/acme/web", resources[0], 900, 10*time.Minute), nil)
		held := func(when string) {
			t.Helper()
			p := b.limitPause(now, githubRateReserve)
			if p == nil || p.kind != api.GitHubPauseReserve || !p.at.Equal(now.Add(10*time.Minute)) || *b.Remaining != 900 {
				t.Errorf("%s, %s: pause %+v, %d left", name, when, p, *b.Remaining)
			}
		}
		held("at first")
		b.observe(now, answer(groups, resources[1], 4835, 50*time.Minute), nil)
		held("after /orgs")
		b.observe(now, answer("/rate_limit", resources[1], 4847, 50*time.Minute), nil)
		held("after /rate_limit")
		b.spend(now, groups)
		b.observe(now, github.Rate{Path: groups, NotModified: true}, nil)
		held("after a 304 from /orgs")
		if o := b.Others["orgs"]; o == nil || *o.Remaining != 4835 || b.familyPause(now, groups) != nil {
			t.Errorf("%s: /orgs reading %+v", name, o)
		}
		// Used up, /orgs waits for its own reset; /repos is as it was.
		b.observe(now, answer(groups, resources[1], 0, 50*time.Minute), nil)
		if p := b.familyPause(now, groups); p == nil || !p.at.Equal(now.Add(50*time.Minute)) || b.familyPause(now, "/repos/acme/web") != nil {
			t.Errorf("%s: /orgs used up: %+v", name, p)
		}
		held("with /orgs used up")
		// /user shares the /repos counter and may lower it.
		b.observe(now, answer("/user", resources[0], 850, 10*time.Minute), nil)
		if *b.Remaining != 850 {
			t.Errorf("%s: %d left after /user, want 850", name, *b.Remaining)
		}
	}
	// A counter GitHub names otherwise is not that of /repos, also on a path
	// that usually is.
	var b githubBudget
	b.observe(now, answer("/repos/acme/web", "core", 900, 10*time.Minute), nil)
	b.observe(now, answer("/user", "org_core", 4835, 50*time.Minute), nil)
	if *b.Remaining != 900 || !b.Reset.Equal(now.Add(10*time.Minute)) {
		t.Errorf("/user on another counter: %+v", b.rateReading)
	}
	// Refused there, no other request would wait: the credential does.
	refused := answer("/repos/acme/web/other", "other", 0, 50*time.Minute)
	b.observe(now, refused, &github.HTTPError{Status: 403, Remaining: refused.Remaining, Reset: refused.Reset})
	if p := b.limitPause(now, githubRateReserve); p == nil || p.kind != api.GitHubPauseRetry || !p.at.Equal(now.Add(50*time.Minute)) || *b.Remaining != 900 {
		t.Errorf("refused on another counter: pause %+v, %d left", p, *b.Remaining)
	}
}

// Minting a runner registration token is a /repos path with a counter of its
// own (actions_runner_registration). In the PAT-only setup it shares the
// poller's token and budget row, and must not hide what /repos has left.
func TestRunnerRegistrationNeverMovesTheReserve(t *testing.T) {
	now := jobTestNow
	const runs, mint = "/repos/acme/web/actions/runs", "/repos/acme/web/actions/runners/registration-token"
	for _, name := range []string{registrationResource, "", "core"} {
		var b githubBudget
		step := func(path, resource string, remaining int, reset time.Duration, want int, paused bool) {
			t.Helper()
			b.observe(now, github.Rate{Path: path, Resource: resource, Remaining: &remaining, Reset: now.Add(reset)}, nil)
			p := b.limitPause(now, githubRateReserve)
			if *b.Remaining != want || !b.Reset.Equal(now.Add(10*time.Minute)) || (p != nil) != paused || (paused && !p.at.Equal(b.Reset)) {
				t.Errorf("named %q, %d left on %s: %+v, pause %+v", name, remaining, path, b.rateReading, p)
			}
		}
		step(runs, "core", 1100, 10*time.Minute, 1100, false)
		b.spend(now, mint)
		step(mint, name, 9999, time.Hour, 1100, false)
		step(runs, "core", 900, 10*time.Minute, 900, true)
		step(runs, "core", 20, 10*time.Minute, 20, true)
		// Used up, it holds back minting alone.
		step(mint, name, 0, time.Hour, 20, true)
		if p := b.familyPause(now, mint); p == nil || !p.at.Equal(now.Add(time.Hour)) || b.familyPause(now, runs) != nil {
			t.Errorf("named %q: registrations used up: %+v", name, p)
		}
	}
}

// A late answer, sent before the reset and overtaken by one of the new hour,
// says nothing about the new hour.
func TestLateAnswerFromTheHourBefore(t *testing.T) {
	now := jobTestNow
	answer := func(remaining int, reset time.Duration) github.Rate {
		return github.Rate{Path: "/repos/acme/web", Remaining: &remaining, Reset: now.Add(reset)}
	}
	var b githubBudget
	b.observe(now, answer(4900, time.Hour), nil)
	for _, passed := range []time.Duration{-time.Second, 0} {
		b.observe(now, answer(800, passed), nil)
		if p := b.limitPause(now, githubRateReserve); p != nil || *b.Remaining != 4900 || !b.Reset.Equal(now.Add(time.Hour)) || !b.HeaderReset {
			t.Fatalf("reset %s: %+v, pause %+v", passed, b.rateReading, p)
		}
	}
	b.observe(now, answer(800, time.Hour), nil)
	if p := b.limitPause(now, githubRateReserve); p == nil || *b.Remaining != 800 {
		t.Fatalf("same hour: %+v, pause %+v", b.rateReading, p)
	}
}

// A stored reset that is only a guess does not make an answer late.
func TestLowAnswerCountsAgainstAGuessedReset(t *testing.T) {
	now := jobTestNow
	var b githubBudget
	for _, remaining := range []int{4000, 900} {
		b.observe(now, github.Rate{Path: "/repos/acme/web", Remaining: &remaining, Reset: now.Add(-time.Second)}, nil)
	}
	if p := b.limitPause(now, githubRateReserve); p == nil || *b.Remaining != 900 || !p.at.Equal(now.Add(time.Minute)) {
		t.Fatalf("%+v, pause %+v", b.rateReading, p)
	}
}

// If GitHub renames the main counter, the reserve goes on working: a name not
// known here drives it as long as nothing better is known.
func TestRenamedCounterDrivesTheReserve(t *testing.T) {
	now := jobTestNow
	const repo = "/repos/acme/web"
	var b githubBudget
	step := func(path, resource string, remaining int, reset time.Duration, want int, until time.Duration) {
		t.Helper()
		b.observe(now, github.Rate{Path: path, Resource: resource, Remaining: &remaining, Reset: now.Add(reset)}, nil)
		p := b.limitPause(now, githubRateReserve)
		if b.Remaining == nil || *b.Remaining != want || !b.Reset.Equal(now.Add(until)) || (p != nil) != (want <= githubRateReserve) {
			t.Fatalf("%d left on %s as %q: %+v, pause %+v", remaining, path, resource, b.rateReading, p)
		}
	}
	for _, left := range []int{900, 500, 1} {
		step(repo, "repo_core", left, 10*time.Minute, left, 10*time.Minute)
		if optionalShare(b.Remaining) != 0 {
			t.Errorf("optional work goes on at %d left", left)
		}
	}
	// Never by a registration or /orgs, nor by another unknown name with more.
	step(repo+"/actions/runners/registration-token", "repo_core", 9999, time.Hour, 1, 10*time.Minute)
	step(repo, registrationResource, 9999, time.Hour, 1, 10*time.Minute)
	step("/orgs/acme/actions/runner-groups", "repo_core", 4835, 50*time.Minute, 1, 10*time.Minute)
	step("/user", "user_core", 4900, 50*time.Minute, 1, 10*time.Minute)

	// The next answer of the main counter replaces a provisional reading,
	// whatever the resets; from then on the unknown name is apart.
	for _, main := range []string{"core", ""} {
		b = githubBudget{}
		step(repo, "repo_core", 4900, time.Hour, 4900, time.Hour)
		step(repo, main, 900, 10*time.Minute, 900, 10*time.Minute)
		step(repo, "repo_core", 4900, time.Hour, 900, 10*time.Minute)
		step(repo, "repo_core", 1, time.Hour, 900, 10*time.Minute)
		// Its hour over, nothing better is known again.
		now = now.Add(11 * time.Minute)
		step(repo, "repo_core", 700, 40*time.Minute, 700, 40*time.Minute)
	}
	// Of two unknown names the one with less left drives.
	b = githubBudget{}
	step("/user", "user_core", 4900, 50*time.Minute, 4900, 50*time.Minute)
	step(repo, "repo_core", 900, 10*time.Minute, 900, 10*time.Minute)
	step("/user", "user_core", 4899, 50*time.Minute, 900, 10*time.Minute)

	// An answer without a count replaces nothing, and a registration alone
	// drives nothing.
	b.observe(now, github.Rate{Path: repo}, nil)
	if *b.Remaining != 900 || b.Provisional != "repo_core" {
		t.Errorf("after an answer without headers: %+v", b)
	}
	b = githubBudget{}
	left := 1
	b.observe(now, github.Rate{Path: repo + "/actions/runners/registration-token", Resource: registrationResource, Remaining: &left, Reset: now.Add(time.Hour)}, nil)
	if b.Remaining != nil || b.limitPause(now, githubRateReserve) != nil {
		t.Errorf("a registration drives the reserve: %+v", b)
	}
}

// A server clock hours behind makes the reset look that far off. Once it is
// put right the next check, minutes later, ends the pause.
func TestPauseIsCheckedAgainWithinMinutes(t *testing.T) {
	now := jobTestNow
	p := githubPause{at: now.Add(5 * time.Hour)}
	if d := p.wake(now); d != pauseCheckEvery {
		t.Errorf("sleeps %s", d)
	}
	if d := p.wake(p.at.Add(-time.Minute)); d != time.Minute {
		t.Errorf("sleeps %s with a minute to go", d)
	}
}

// A row stored before the families were kept apart loads as the /repos
// reading: its pause holds, and the first real /repos answer replaces it, also
// with an earlier reset, since it may have been another family's.
func TestStoredBudgetFromBeforeFamilies(t *testing.T) {
	s := jobTestServer(t, false)
	now := jobTestNow
	key := budgetKey("asa_TESTTOKEN")
	if _, err := s.Store.DB.Exec(`INSERT INTO state (key, value_json, updated_at) VALUES (?, ?, 0)`, key,
		`{"Minutes":{"1":2},"Remaining":900,"Reset":"`+now.Add(50*time.Minute).Format(time.RFC3339)+`","ResetFromHeader":true,"RetryAt":"0001-01-01T00:00:00Z","RetryReason":"","SecondaryFailures":2,"PausedUntil":"0001-01-01T00:00:00Z","RateProbedAt":"2026-01-02T15:00:00Z"}`); err != nil {
		t.Fatal(err)
	}
	b, err := s.readGitHubBudget(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	if p := b.limitPause(now, githubRateReserve); p == nil || !p.at.Equal(now.Add(50*time.Minute)) || *b.Remaining != 900 || b.SecondaryFailures != 2 || b.Minutes[1] != 2 {
		t.Fatalf("loaded %+v, pause %+v", b, p)
	}
	left := 1200
	b.observe(now, github.Rate{Path: "/repos/acme/web", Remaining: &left, Reset: now.Add(10 * time.Minute)}, nil)
	if *b.Remaining != 1200 || !b.Reset.Equal(now.Add(10*time.Minute)) {
		t.Fatalf("after a real answer: %+v", b.rateReading)
	}
}

// End to end: runner groups are read from /orgs. With its counter full, the
// numbers shown and the pause stay those of /repos. When GitHub refuses /orgs,
// only the runner group reads wait; the live listing goes on.
func TestRunnerGroupReadsHaveTheirOwnLimit(t *testing.T) {
	s := jobTestServer(t, false)
	start := s.Now().UTC().Truncate(time.Second)
	now := start
	s.Now = func() time.Time { return now }
	orgLeft, orgReset, refuse := 4835, start.Add(50*time.Minute), false
	listings, orgs := 0, 0
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		left, reset := 1900, start.Add(10*time.Minute)
		if now.After(reset) {
			reset = reset.Add(time.Hour)
		}
		if strings.HasPrefix(r.URL.Path, "/orgs/") {
			orgs++
			left, reset = orgLeft, orgReset
		}
		w.Header().Set("X-RateLimit-Resource", "core")
		w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(left))
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
		switch {
		case strings.HasPrefix(r.URL.Path, "/orgs/") && refuse:
			w.WriteHeader(http.StatusForbidden)
			testJSON(t, w, map[string]any{"message": "API rate limit exceeded"})
		case strings.HasPrefix(r.URL.Path, "/orgs/"):
			testJSON(t, w, map[string]any{"total_count": 0, "runner_groups": []any{}})
		case r.URL.Path == "/repos/acme/web/actions/runs":
			listings++
			testJSON(t, w, map[string]any{"workflow_runs": []github.Run{}})
		case r.URL.Path == "/repos/acme/web/actions/runners":
			testJSON(t, w, map[string]any{"runners": []any{}})
		default:
			testJSON(t, w, map[string]any{"id": 1, "full_name": "acme/web", "default_branch": "main", "owner": map[string]any{"type": "Organization"}})
		}
	}))
	defer fake.Close()
	configurePollTest(t, s, fake.URL, "asa_TESTTOKEN", []string{"acme/web"})
	cycle := func(at time.Duration, wantOrgs bool) {
		t.Helper()
		now, listings, orgs = start.Add(at), 0, 0
		_, st := quotaCycle(t, s)
		if listings == 0 || (orgs > 0) != wantOrgs {
			t.Fatalf("+%s: %d listings, %d /orgs requests, want some %v", at, listings, orgs, wantOrgs)
		}
		if st.PauseReason != "" || st.NextRetryAt != nil || st.LastError != "" || st.LastSuccessAt == nil || !st.LastSuccessAt.Equal(now) ||
			st.RateRemaining == nil || *st.RateRemaining > 1900 {
			t.Fatalf("+%s: %+v", at, st)
		}
		if got, err := s.githubSync(t.Context()); err != nil || got.PauseReason != "" || *got.RateRemaining > 1900 {
			t.Fatalf("+%s: Settings %+v (%v)", at, got, err)
		}
	}
	cycle(0, true)
	refuse, orgLeft = true, 0
	cycle(12*time.Minute, true) // refused, until orgReset
	cycle(24*time.Minute, false)
	cycle(49*time.Minute, false)
	refuse, orgLeft, orgReset = false, 5000, orgReset.Add(time.Hour)
	cycle(51*time.Minute, true)
}
