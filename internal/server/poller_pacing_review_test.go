package server

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// Round 1 review of #267: one test per finding.

// setBudgetUsed replaces key's minute buckets with used requests a minute ago.
func setBudgetUsed(t *testing.T, s *Server, key string, used int) {
	t.Helper()
	if err := s.editGitHubBudget(t.Context(), key, func(b *githubBudget) error {
		b.Minutes = map[int64]int{s.Now().Add(-time.Minute).Truncate(time.Minute).Unix(): used}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// #1: a computed backfill end of 0 is a cap, not "no limit", also after a
// cycle whose only request was refunded as a 304.
func TestBackfillCapHoldsAfter304Listing(t *testing.T) {
	s := jobTestServer(t, false)
	for i := range 30 {
		run := github.Run{ID: int64(500 + i), Attempt: 1, Status: "completed", Conclusion: "success", Created: s.Now().Add(-48 * time.Hour), Updated: s.Now().Add(-47 * time.Hour)}
		if err := s.Store.UpsertPollRun(t.Context(), "acme/web", run); err != nil {
			t.Fatal(err)
		}
	}
	var jobReads atomic.Int32
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/web/actions/runs":
			if r.Header.Get("If-None-Match") == `"l1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"l1"`)
			testJSON(t, w, map[string]any{"workflow_runs": []github.Run{}})
		case strings.HasSuffix(r.URL.Path, "/jobs"):
			jobReads.Add(1)
			testJSON(t, w, map[string]any{"jobs": []github.Job{}})
		case r.URL.Path == "/repos/acme/web/actions/runners":
			testJSON(t, w, map[string]any{"runners": []github.Runner{}})
		default:
			testJSON(t, w, github.Repo{ID: 1, FullName: "acme/web", DefaultBranch: "main"})
		}
	}))
	defer fake.Close()
	configurePollTest(t, s, fake.URL, "asa_TESTCAP", []string{"acme/web"})
	key := budgetKey("asa_TESTCAP")
	cycle := func(used int) int32 {
		t.Helper()
		setBudgetUsed(t, s, key, used)
		before := jobReads.Load()
		if _, err := s.pollCycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		return jobReads.Load() - before
	}
	cycle(0) // stores the listing's ETag and the branch
	if n := cycle(1150); n != 0 {
		t.Fatalf("backfill cap 0 read %d job lists", n)
	}
	if n := cycle(1000); n > 2 {
		t.Fatalf("backfill cap 2 read %d job lists", n)
	}
}

// #2: the delay paces the runner group refresh after the cycle too.
func TestPacingCountsRunnerGroupRequests(t *testing.T) {
	s := jobTestServer(t, false)
	s.jobs.requestLimit = 60 // one request a minute
	var sent atomic.Int32
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent.Add(1)
		switch {
		case r.URL.Path == "/repos/acme/web/actions/runs":
			testJSON(t, w, map[string]any{"workflow_runs": []github.Run{}})
		case r.URL.Path == "/repos/acme/web/actions/runners":
			testJSON(t, w, map[string]any{"runners": []github.Runner{}})
		case r.URL.Path == "/orgs/acme/actions/runner-groups":
			fmt.Fprint(w, `{"total_count":3,"runner_groups":[{"id":1,"name":"a","inherited":false},{"id":2,"name":"b","inherited":false},{"id":3,"name":"c","inherited":false}]}`)
		case strings.HasPrefix(r.URL.Path, "/orgs/acme/actions/runner-groups/"):
			fmt.Fprint(w, `{"total_count":0,"runners":[]}`)
		default:
			fmt.Fprint(w, `{"id":1,"full_name":"acme/web","default_branch":"main","owner":{"type":"Organization"}}`)
		}
	}))
	defer fake.Close()
	configurePollTest(t, s, fake.URL, "asa_TESTGROUPS", []string{"acme/web"})
	delay, err := s.pollCycle(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	groups, err := s.Store.RunnerGroupSnapshots(t.Context(), []string{"acme"})
	if err != nil || !groups["acme"].LastOK {
		t.Fatalf("runner groups not refreshed: %+v, %v", groups, err)
	}
	if want := time.Duration(sent.Load()) * time.Minute; delay != want {
		t.Fatalf("delay %s for %d requests, want %s", delay, sent.Load(), want)
	}
}

// #3: a pause that starts inside BeforeRequest keeps its resume time.
func TestBudgetPauseSavedFromBeforeRequest(t *testing.T) {
	s := jobTestServer(t, false)
	now := s.Now().Truncate(time.Minute)
	s.Now = func() time.Time { return now }
	s.jobs.requestLimit = 8 // headroom 2
	key := budgetKey("asa_TESTSAVE")
	if err := s.editGitHubBudget(t.Context(), key, func(b *githubBudget) error {
		b.Minutes = map[int64]int{now.Add(-60 * time.Minute).Unix(): 1, now.Add(-30 * time.Minute).Unix(): 7}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("a request was sent during the pause")
	}))
	defer fake.Close()
	s.jobs.githubBase = fake.URL
	client, err := s.newGitHubClient(pollCredential{Source: api.SourcePollToken, Token: "asa_TESTSAVE", BudgetKey: key}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Run(t.Context(), "acme/web", 1); err == nil {
		t.Fatal("no pause at the limit")
	}
	b, err := s.readGitHubBudget(t.Context(), key)
	if err != nil || b.PausedUntil.IsZero() {
		t.Fatalf("pause not saved: %+v, %v", b, err)
	}
	// The oldest bucket expires: 7 of 8 used, but the pause holds.
	now = now.Add(time.Minute + time.Second)
	if _, err := client.Run(t.Context(), "acme/web", 1); err == nil || !strings.Contains(err.Error(), "request budget reached") {
		t.Fatalf("resumed after one expired bucket: %v", err)
	}
}

// #4: the conditional-read cache is dropped with the credential.
func TestETagCacheClearedWithCredential(t *testing.T) {
	e, f, _ := newGHEnv(t)
	e.connect(f)
	inner := testutil.Handler(f.ts)
	testutil.SetHandler(f.ts, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/acme/web/actions/runs/7" {
			w.Header().Set("ETag", `"r7"`)
			testJSON(t, w, github.Run{ID: 7})
			return
		}
		inner.ServeHTTP(w, r)
	}))
	fill := func() {
		t.Helper()
		cred, _ := e.srv.pollingCredential(t.Context())
		client, err := e.srv.newGitHubClient(cred, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.Run(t.Context(), "acme/web", 7); err != nil || e.srv.jobs.etags.Len() != 1 {
			t.Fatalf("not cached: %d entries, %v", e.srv.jobs.etags.Len(), err)
		}
	}
	fill()
	e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/github/connection", nil)
	if n := e.srv.jobs.etags.Len(); n != 0 {
		t.Fatalf("%d cached responses after disconnect", n)
	}
	e.mustStatus(http.StatusNoContent, "PUT", "/api/ui/settings/github-token?kind=poll", api.SetTokenRequest{Token: "github_pat_TESTONE"})
	f.mu.Lock()
	f.validTokens["github_pat_TESTONE"] = true
	f.mu.Unlock()
	fill()
	e.mustStatus(http.StatusNoContent, "PUT", "/api/ui/settings/github-token?kind=poll", api.SetTokenRequest{Token: "github_pat_TESTTWO"})
	if n := e.srv.jobs.etags.Len(); n != 0 {
		t.Fatalf("%d cached responses after the poll token was replaced", n)
	}
}

func rateLimitInstallations(f *fakeGitHub) {
	inner := testutil.Handler(f.ts)
	testutil.SetHandler(f.ts, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user/installations" {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		inner.ServeHTTP(w, r)
	}))
}

// #5: a stored listing is served only to its own connection, and a
// disconnect clears it.
func TestDiscoveryStoredListingScopedToConnection(t *testing.T) {
	e, f, _ := newGHEnv(t)
	e.connect(f)
	other := lastDiscovery{ConnectionID: "other-connection", Items: []api.GitHubRepo{{ID: 99, FullName: "evil/repo"}}}
	if err := e.st.PutState(t.Context(), "github_discovery", other); err != nil {
		t.Fatal(err)
	}
	rateLimitInstallations(f)
	list := decode[api.GitHubRepoList](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/repos", nil))
	if list.Error != "rate_limited" || len(list.Items) != 0 {
		t.Fatalf("served another connection's listing: %+v", list)
	}
	if err := e.st.PutState(t.Context(), "github_discovery", lastDiscovery{ConnectionID: "x", Items: other.Items}); err != nil {
		t.Fatal(err)
	}
	e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/github/connection", nil)
	var stored lastDiscovery
	if _, err := e.st.GetState(t.Context(), "github_discovery", &stored); err != nil || stored.ConnectionID != "" || len(stored.Items) != 0 {
		t.Fatalf("listing kept after disconnect: %+v, %v", stored, err)
	}
}

// #6, #6a: the stored listing served on rate_limited also seeds what may be
// added; an empty failed listing seeds nothing; a complete empty answer
// replaces the stored listing.
func TestDiscoveryRateLimitedSeedsAdditions(t *testing.T) {
	e, f, _ := newGHEnv(t)
	e.connect(f)
	ctx := t.Context()
	c, _, _ := e.srv.loadAppCredential(ctx)
	inner := testutil.Handler(f.ts)
	var mode atomic.Int32 // 0 normal, 1 rate limited, 2 no installations
	testutil.SetHandler(f.ts, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user/installations" {
			switch mode.Load() {
			case 1:
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusForbidden)
				return
			case 2:
				fmt.Fprint(w, `{"total_count":0,"installations":[]}`)
				return
			}
		}
		inner.ServeHTTP(w, r)
	}))
	forget := func() {
		e.srv.gh.mu.Lock()
		e.srv.gh.discovered = map[string]map[string]bool{}
		e.srv.gh.mu.Unlock()
	}
	get := func() api.GitHubRepoList {
		t.Helper()
		return decode[api.GitHubRepoList](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/github/repos", nil))
	}
	clearRetry := func() {
		t.Helper()
		if err := e.srv.editGitHubBudget(ctx, appBudgetKey(4242), func(b *githubBudget) error { b.RetryAt = time.Time{}; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	// No stored listing yet: an empty rate-limited answer seeds nothing.
	mode.Store(1)
	if list := get(); list.Error != "rate_limited" || len(list.Items) != 0 {
		t.Fatalf("first rate-limited listing: %+v", list)
	}
	e.srv.gh.mu.Lock()
	_, seeded := e.srv.gh.discovered[c.ConnectionID]
	e.srv.gh.mu.Unlock()
	if seeded {
		t.Fatal("an empty failed listing seeded the addable set")
	}
	clearRetry()
	mode.Store(0)
	if list := get(); len(list.Items) != 3 {
		t.Fatalf("complete listing: %+v", list)
	}
	// After a restart the memory is empty; a rate-limited listing serves
	// the stored repos, and they can be added.
	forget()
	mode.Store(1)
	if list := get(); list.Error != "rate_limited" || len(list.Items) != 3 {
		t.Fatalf("rate-limited listing: %+v", list)
	}
	if err := e.srv.checkAppAdditions(ctx, nil, []string{"acme/web"}); err != nil {
		t.Fatalf("stored repo cannot be added: %v", err)
	}
	// A complete "no installations" replaces the stored listing.
	clearRetry()
	mode.Store(2)
	if list := get(); list.Error != "no_installations" {
		t.Fatalf("no installations: %+v", list)
	}
	clearRetry()
	mode.Store(1)
	if list := get(); list.Error != "rate_limited" || len(list.Items) != 0 {
		t.Fatalf("stale listing after no installations: %+v", list)
	}
}

// #7: minting is not paused by the poller's own budget.
func TestMintIgnoresPollBudget(t *testing.T) {
	s := jobTestServer(t, false)
	var sent atomic.Int32
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent.Add(1)
		testJSON(t, w, github.Registration{Token: "asa_TESTREGISTRATION", Expires: s.Now().Add(time.Hour)})
	}))
	defer fake.Close()
	s.jobs.githubBase = fake.URL
	if err := s.Store.PutSetting(t.Context(), store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	setBudgetUsed(t, s, budgetKey("asa_TESTMINT"), hourlyGitHubRequests)
	if token, _, err := s.mintWith(t.Context(), "asa_TESTMINT", "acme/web"); err != nil || token != "asa_TESTREGISTRATION" || sent.Load() != 1 {
		t.Fatalf("mint during a poll budget pause: sent %d, %v", sent.Load(), err)
	}
}
