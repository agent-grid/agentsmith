package server

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

// #303: other tools signed in as the same GitHub account used its hourly
// limit, GitHub's count fell to the reserve, and the poller waited out a
// guessed hour without a request. During a reserve pause it now asks GitHub
// (GET /rate_limit, not counted by GitHub or by the budget) at most every
// rateProbeEvery and resumes as soon as GitHub's count is above the reserve
// or its real reset has passed. The status names the reason.
func TestReservePauseProbesRateLimit(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := t.Context()
	now := s.Now().UTC().Truncate(time.Second)
	s.Now = func() time.Time { return now }
	var mu sync.Mutex
	probes, others := 0, 0
	probeRemaining, probeReset := 70, now.Add(20*time.Minute)
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/rate_limit" {
			probes++
			testJSON(t, w, map[string]any{"resources": map[string]any{"core": map[string]any{
				"limit": 5000, "remaining": probeRemaining, "reset": probeReset.Unix()}}})
			return
		}
		others++
		w.Header().Set("X-RateLimit-Remaining", "4200")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(now.Add(30*time.Minute).Unix(), 10))
		switch r.URL.Path {
		case "/repos/acme/web":
			testJSON(t, w, github.Repo{DefaultBranch: "main"})
		case "/repos/acme/web/actions/runs":
			testJSON(t, w, map[string]any{"workflow_runs": []github.Run{}, "total_count": 0})
		case "/repos/acme/web/actions/runners":
			testJSON(t, w, map[string]any{"runners": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	s.jobs.githubBase = fake.URL
	if err := s.Store.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.PutSecret(ctx, store.SecretGitHubToken, "asa_TESTTOKEN"); err != nil {
		t.Fatal(err)
	}
	cred, err := s.pollingCredential(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The state production was in: 70 left, a reset guessed an hour ahead.
	if err := s.editGitHubBudget(ctx, cred.BudgetKey, func(b *githubBudget) error {
		left := 70
		b.Remaining, b.Reset, b.ResetFromHeader = &left, now.Add(time.Hour), false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The status production showed: paused on the guessed hour, with this
	// credential already the one polling (a new one would clear the error).
	if err := s.Store.PutState(ctx, "github_poll_budget_key", cred.BudgetKey); err != nil {
		t.Fatal(err)
	}
	guessed := now.Add(time.Hour)
	if err := s.Store.PutState(ctx, "github_status", api.GitHubStatus{Configured: true, NextRetryAt: &guessed,
		PauseReason: api.GitHubPauseReserve, LastError: "acme/web: request budget reached (GitHub reserve)" + pausedSuffix(&guessed)}); err != nil {
		t.Fatal(err)
	}
	counts := func() (int, int) {
		mu.Lock()
		defer mu.Unlock()
		p, o := probes, others
		probes, others = 0, 0
		return p, o
	}
	cycle := func(name string) (time.Duration, api.GitHubStatus) {
		t.Helper()
		delay, err := s.pollCycle(ctx)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		status, err := s.Store.JobGitHubStatus(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return delay, status
	}

	// Still low on GitHub: paused until GitHub's real reset (20 min, not the
	// guessed hour), probing again within rateProbeEvery.
	delay, status := cycle("still low")
	if p, o := counts(); p != 1 || o != 0 {
		t.Fatalf("still low: %d probes, %d other requests, want 1 and 0", p, o)
	}
	if status.PauseReason != api.GitHubPauseReserve || status.NextRetryAt == nil || !status.NextRetryAt.Equal(probeReset) ||
		status.RateRemaining == nil || *status.RateRemaining != 70 || !strings.Contains(status.LastError, "GitHub reserve") {
		t.Fatalf("still low: status %+v", status)
	}
	// The message names the resume time the probe found, not an old one.
	if want := pausedSuffix(&probeReset); !strings.HasSuffix(status.LastError, want) {
		t.Fatalf("still low: last_error %q, want it to end %q", status.LastError, want)
	}
	if delay != rateProbeEvery {
		t.Fatalf("still low: wake in %v, want %v", delay, rateProbeEvery)
	}
	budget, err := s.readGitHubBudget(ctx, cred.BudgetKey)
	if err != nil || budget.used(now) != 0 {
		t.Fatalf("the probe counted against the budget: %d %v", budget.used(now), err)
	}
	// Within rateProbeEvery: no second probe.
	now = now.Add(time.Minute)
	if _, status = cycle("too soon"); status.PauseReason != api.GitHubPauseReserve {
		t.Fatalf("too soon: %+v", status)
	}
	if p, o := counts(); p != 0 || o != 0 {
		t.Fatalf("too soon: %d probes, %d other requests", p, o)
	}
	// GitHub's count recovered (other tools stopped): the next probe resumes
	// polling at once, long before either reset.
	mu.Lock()
	probeRemaining = 4500
	mu.Unlock()
	now = now.Add(rateProbeEvery)
	_, status = cycle("recovered")
	if p, o := counts(); p != 1 || o == 0 {
		t.Fatalf("recovered: %d probes, %d other requests, want 1 and some", p, o)
	}
	if status.PauseReason != "" || status.NextRetryAt != nil || status.LastError != "" || status.LastSuccessAt == nil || !status.LastSuccessAt.Equal(now) {
		t.Fatalf("recovered: status %+v", status)
	}
	// Synced again: the MCP sync state is ok and names no pause.
	if g := mcpSync(status, now); !g.OK || g.PauseReason != "" || g.Error != "" {
		t.Fatalf("mcp after recovery: %+v", g)
	}
}

// A probe that fails keeps the pause and is not retried before
// rateProbeEvery; the MCP sync state names the reserve pause.
func TestReservePauseProbeFailureKeepsPause(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := t.Context()
	now := s.Now().UTC().Truncate(time.Second)
	s.Now = func() time.Time { return now }
	var mu sync.Mutex
	probes := 0
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/rate_limit" {
			t.Errorf("request during the pause: %s", r.URL.Path)
		}
		probes++
		http.Error(w, "unavailable", http.StatusBadGateway)
	}))
	defer fake.Close()
	s.jobs.githubBase = fake.URL
	if err := s.Store.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.PutSecret(ctx, store.SecretGitHubToken, "asa_TESTTOKEN"); err != nil {
		t.Fatal(err)
	}
	cred, err := s.pollingCredential(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reset := now.Add(time.Hour)
	if err := s.editGitHubBudget(ctx, cred.BudgetKey, func(b *githubBudget) error {
		left := 70
		b.Remaining, b.Reset = &left, reset
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for i, wantProbes := range []int{1, 1, 2} {
		delay, err := s.pollCycle(ctx)
		if err != nil {
			t.Fatal(err)
		}
		status, err := s.Store.JobGitHubStatus(ctx)
		if err != nil || status.PauseReason != api.GitHubPauseReserve || !status.NextRetryAt.Equal(reset) {
			t.Fatalf("cycle %d: %+v %v", i, status, err)
		}
		mu.Lock()
		got := probes
		mu.Unlock()
		if got != wantProbes {
			t.Fatalf("cycle %d: %d probes, want %d", i, got, wantProbes)
		}
		if delay > rateProbeEvery {
			t.Fatalf("cycle %d: wake in %v, more than %v", i, delay, rateProbeEvery)
		}
		if g := mcpSync(status, now); g.OK || g.PauseReason != api.GitHubPauseReserve || g.Error != "rate_limited" {
			t.Fatalf("cycle %d: mcp %+v", i, g)
		}
		now = now.Add(3 * time.Minute)
	}
}
