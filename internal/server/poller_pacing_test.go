package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// Tests for the states table of #263: pacing, hysteresis, GitHub's own
// limits, conditional requests and repo discovery.

func TestBudgetPauseHysteresis(t *testing.T) {
	t0 := jobTestNow.Truncate(time.Minute)
	m := func(i int) int64 { return t0.Add(time.Duration(i) * time.Minute).Unix() }
	// limit 12, headroom 3: the first three one-request minutes must expire.
	b := githubBudget{Minutes: map[int64]int{m(0): 1, m(1): 1, m(2): 1, m(3): 9}}
	now := t0.Add(10 * time.Minute)
	pause := b.pause(now, 12, githubRateFloor)
	if want := t0.Add(2*time.Minute + budgetWindow); pause == nil || !pause.at.Equal(want) {
		t.Fatalf("pause %v, want until %s", pause, want)
	}
	// One expired bucket brings the count under the limit, but not the pause.
	now = t0.Add(budgetWindow + time.Second)
	if b.used(now) >= 12 || b.pause(now, 12, githubRateFloor) == nil {
		t.Fatalf("resumed after one expired minute: used %d", b.used(now))
	}
	if p := b.pause(t0.Add(2*time.Minute+budgetWindow), 12, githubRateFloor); p != nil {
		t.Fatalf("still paused with the headroom free: %v", p)
	}
	if resumeHeadroom(hourlyGitHubRequests) != 300 || resumeHeadroom(2) != 1 {
		t.Fatal("resume headroom is not a quarter of the limit")
	}
}

func TestReservePauseUntilReset(t *testing.T) {
	now := jobTestNow
	remaining := githubRateFloor
	b := githubBudget{rateReading: rateReading{Remaining: &remaining, Reset: now.Add(30 * time.Minute), HeaderReset: true}}
	if p := b.pause(now, hourlyGitHubRequests, githubRateFloor); p == nil || !p.at.Equal(now.Add(30*time.Minute)) || !strings.Contains(p.reason, "reserve") {
		t.Fatalf("reserve pause %v", p)
	}
	// Discovery and minting stop at the higher reserve already.
	remaining = githubRateReserve
	if b.pause(now, hourlyGitHubRequests, githubRateFloor) != nil {
		t.Fatal("a quota of its own stops at the reserve instead of the floor")
	}
	if b.pause(now, hourlyGitHubRequests, (pollCredential{Source: api.SourceApp}).rateFloor()) == nil {
		t.Fatal("a user login goes on below the reserve")
	}
	if b.limitPause(now, githubRateReserve) == nil {
		t.Fatal("reserve does not pause discovery")
	}
	if p := b.pause(now.Add(30*time.Minute), hourlyGitHubRequests, githubRateFloor); p != nil || b.Remaining != nil {
		t.Fatalf("still paused after the reset: %v", p)
	}
}

func TestSecondaryBackoffExtends(t *testing.T) {
	s := jobTestServer(t, false)
	now := s.Now()
	s.Now = func() time.Time { return now }
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "3800")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary rate limit"}`))
	}))
	defer fake.Close()
	s.jobs.githubBase = fake.URL
	cred := pollCredential{Source: api.SourcePollToken, Token: "asa_TESTBACKOFF", BudgetKey: budgetKey("asa_TESTBACKOFF")}
	client, err := s.newGitHubClient(cred, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Each failure right after the previous backoff doubles it.
	for _, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		if _, err := client.Run(t.Context(), "acme/web", 1); err == nil {
			t.Fatal("secondary limit did not fail")
		}
		b, err := s.readGitHubBudget(t.Context(), cred.BudgetKey)
		if err != nil || !b.RetryAt.Equal(now.Add(want)) {
			t.Fatalf("retry at %s, want %s (%v)", b.RetryAt, now.Add(want), err)
		}
		if _, err := client.Run(t.Context(), "acme/web", 1); err == nil || !strings.Contains(err.Error(), "resuming at") {
			t.Fatalf("request sent during the backoff: %v", err)
		}
		now = b.RetryAt
	}
}

func TestConditionalGet304NotCounted(t *testing.T) {
	s := jobTestServer(t, false)
	var sent, notModified atomic.Int32
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent.Add(1)
		w.Header().Set("X-RateLimit-Remaining", "4000")
		if r.Header.Get("If-None-Match") == `W/"v1"` {
			notModified.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `W/"v1"`)
		testJSON(t, w, github.Run{ID: 7, Status: "in_progress", Attempt: 1})
	}))
	defer fake.Close()
	s.jobs.githubBase = fake.URL
	counted := 0
	client := func(token string) *github.Client {
		c, err := s.newGitHubClient(pollCredential{Source: api.SourcePollToken, Token: token, BudgetKey: budgetKey(token)}, func(n int) { counted += n })
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	a := client("asa_TESTETAG")
	for range 3 {
		run, err := a.Run(t.Context(), "acme/web", 7)
		if err != nil || run.ID != 7 || run.Status != "in_progress" {
			t.Fatalf("run %+v, error %v", run, err)
		}
	}
	b, err := s.readGitHubBudget(t.Context(), budgetKey("asa_TESTETAG"))
	if err != nil || b.used(s.Now()) != 1 || counted != 1 || notModified.Load() != 2 || b.Remaining == nil || *b.Remaining != 4000 {
		t.Fatalf("304s counted: used %d, counted %d, 304s %d, remaining %v (%v)", b.used(s.Now()), counted, notModified.Load(), b.Remaining, err)
	}
	// Another token never gets the cached answer.
	if _, err := client("asa_TESTOTHER").Run(t.Context(), "acme/web", 7); err != nil || notModified.Load() != 2 || sent.Load() != 4 {
		t.Fatalf("cache crossed tokens: 304s %d, error %v", notModified.Load(), err)
	}
}

// pacingServer answers the live listing with listed completed runs, their
// jobs, and old open runs by id; it counts by-id reads.
func pacingServer(t *testing.T, listed []github.Run, byID *atomic.Int32) *httptest.Server {
	return testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/web/actions/runs":
			testJSON(t, w, map[string]any{"workflow_runs": listed})
		case strings.HasSuffix(r.URL.Path, "/jobs"):
			testJSON(t, w, map[string]any{"jobs": []github.Job{}})
		case strings.HasPrefix(r.URL.Path, "/repos/acme/web/actions/runs/"):
			byID.Add(1)
			var id int64
			fmt.Sscan(strings.TrimPrefix(r.URL.Path, "/repos/acme/web/actions/runs/"), &id)
			testJSON(t, w, github.Run{ID: id, Status: "in_progress", Attempt: 1, Created: jobTestNow.Add(-48 * time.Hour), Updated: jobTestNow})
		case r.URL.Path == "/repos/acme/web/actions/runners":
			testJSON(t, w, map[string]any{"runners": []github.Runner{}})
		default:
			testJSON(t, w, github.Repo{ID: 1, FullName: "acme/web", DefaultBranch: "main"})
		}
	}))
}

func seedOpenRuns(t *testing.T, s *Server, n int) {
	t.Helper()
	for i := range n {
		run := github.Run{ID: int64(1000 + i), Attempt: 1, Status: "in_progress", Created: s.Now().Add(-48 * time.Hour), Updated: s.Now().Add(-47 * time.Hour)}
		if err := s.Store.UpsertPollRun(t.Context(), "acme/web", run); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPollPacesDelayToSustainableRate(t *testing.T) {
	if got := pacedDelay(time.Minute, 100, 1200); got != 5*time.Minute {
		t.Fatalf("100 requests at 1200/h paced %s, want 5m", got)
	}
	if got := pacedDelay(time.Minute, 10, 1200); got != time.Minute {
		t.Fatalf("a light cycle paced %s, want the poll interval", got)
	}
	s := jobTestServer(t, false)
	s.jobs.requestLimit = 60 // one request a minute
	listed := []github.Run{{ID: 1, Attempt: 1, Status: "completed", Created: jobTestNow.Add(-time.Hour), Updated: jobTestNow}, {ID: 2, Attempt: 1, Status: "completed", Created: jobTestNow.Add(-time.Hour), Updated: jobTestNow}}
	var byID atomic.Int32
	fake := pacingServer(t, listed, &byID)
	defer fake.Close()
	configurePollTest(t, s, fake.URL, "asa_TESTPACE", []string{"acme/web"})
	delay, err := s.pollCycle(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	status, _ := s.Store.JobGitHubStatus(t.Context())
	// Listing, two job reads and the branch: at least four minutes.
	if delay < 4*time.Minute || delay%time.Minute != 0 || status.NextRetryAt != nil || status.LastSuccessAt == nil {
		t.Fatalf("delay %s, status %+v", delay, status)
	}
}

func TestPollShrinksOptionalWorkUnderLoad(t *testing.T) {
	for _, c := range []struct{ used, want int }{{0, 50}, {600, 50}, {900, 25}, {1199, 1}, {1300, 1}} {
		if got := optionalCap(openRunRefreshesPerRepo, c.used, 1200, 1); got != c.want {
			t.Fatalf("cap at %d used is %d, want %d", c.used, got, c.want)
		}
	}
	if optionalCap(backfillRequestsPerCycle, 1150, 1200, 0) != 0 {
		t.Fatal("backfill still runs at the limit")
	}
	s := jobTestServer(t, false)
	s.jobs.requestLimit = 1000
	seedOpenRuns(t, s, 20)
	// 900 of 1000 in use, 902 after the live reads: open-run refreshes drop
	// from 41 to 8.
	if err := s.editGitHubBudget(t.Context(), budgetKey("asa_TESTLOAD"), func(b *githubBudget) error {
		b.Minutes = map[int64]int{s.Now().Add(-time.Minute).Truncate(time.Minute).Unix(): 900}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var byID atomic.Int32
	fake := pacingServer(t, nil, &byID)
	defer fake.Close()
	configurePollTest(t, s, fake.URL, "asa_TESTLOAD", []string{"acme/web"})
	if _, err := s.pollCycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	status, _ := s.Store.JobGitHubStatus(t.Context())
	if byID.Load() != 8 || status.LastSuccessAt == nil {
		t.Fatalf("refreshed %d open runs, want 8; status %+v", byID.Load(), status)
	}
}

func TestBudgetStopAfterLiveKeepsSync(t *testing.T) {
	s := jobTestServer(t, false)
	// Listing and branch fit; the old open run's refresh hits the limit.
	s.jobs.requestLimit = 3
	seedOpenRuns(t, s, 1)
	var byID atomic.Int32
	fake := pacingServer(t, nil, &byID)
	defer fake.Close()
	configurePollTest(t, s, fake.URL, "asa_TESTSTOP", []string{"acme/web"})
	if _, err := s.pollCycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	status, _ := s.Store.JobGitHubStatus(t.Context())
	if byID.Load() != 1 || status.LastSuccessAt == nil || status.NextRetryAt == nil || !strings.Contains(status.LastError, "request budget reached") {
		t.Fatalf("refreshes %d, status %+v", byID.Load(), status)
	}
}

func TestDiscoveryIgnoresPollBudget(t *testing.T) {
	e, f, _ := newGHEnv(t)
	e.connect(f)
	key := appBudgetKey(4242)
	if err := e.srv.editGitHubBudget(t.Context(), key, func(b *githubBudget) error {
		b.Minutes = map[int64]int{e.srv.Now().Truncate(time.Minute).Unix(): hourlyGitHubRequestsUser}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b, _ := e.srv.readGitHubBudget(t.Context(), key)
	if b.pause(e.srv.Now(), hourlyGitHubRequestsUser, githubRateFloor) == nil {
		t.Fatal("the poll budget is not paused")
	}
	list := decode[api.GitHubRepoList](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/repos", nil))
	if list.Error != "" || list.Incomplete || len(list.Items) != 3 {
		t.Fatalf("discovery during a poll budget pause: %+v", list)
	}
}

func TestDiscoveryRateLimitedServesCache(t *testing.T) {
	e, f, _ := newGHEnv(t)
	e.connect(f)
	if list := decode[api.GitHubRepoList](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/repos", nil)); len(list.Items) != 3 {
		t.Fatalf("first listing: %+v", list)
	}
	inner := testutil.Handler(f.ts)
	testutil.SetHandler(f.ts, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user/installations" {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		inner.ServeHTTP(w, r)
	}))
	for range 2 { // the 429 itself, then the RetryAt it left
		list := decode[api.GitHubRepoList](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/repos", nil))
		if list.Error != "rate_limited" || !list.Incomplete || len(list.Items) != 3 || list.Items[0].FullName != "acme/web" {
			t.Fatalf("rate limited listing: %+v", list)
		}
	}
}
