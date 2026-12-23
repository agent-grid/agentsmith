package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

func TestSharedBudgetPersistsPagesAcrossReposAndCycles(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := t.Context()
	now := s.Now()
	start := now
	s.Now = func() time.Time { return now }
	s.jobs.requestLimit = 2
	var mu sync.Mutex
	var paths []string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		mu.Lock()
		paths = append(paths, r.URL.Path+"?page="+q.Get("page"))
		mu.Unlock()
		if !strings.HasSuffix(r.URL.Path, "/actions/runs") {
			t.Error("a non-list request ran before the listings finished")
			http.NotFound(w, r)
			return
		}
		var base int64 = 100
		if strings.Contains(r.URL.Path, "/api/") {
			base = 200
		}
		if q.Get("page") == "" {
			q.Set("page", "2")
			w.Header().Set("Link", fmt.Sprintf(`<%s?%s>; rel="next"`, r.URL.Path, q.Encode()))
		} else {
			base++
		}
		testJSON(t, w, map[string]any{"workflow_runs": []github.Run{{ID: base, Created: start.Add(-time.Minute), Updated: start, Status: "completed", Attempt: 1}}})
	}))
	defer fake.Close()
	configurePollTest(t, s, fake.URL, "asa_TESTBUDGET", []string{"Acme/Web", "acme/web", "ACME/API"})
	poll := func() {
		t.Helper()
		if _, err := s.pollCycle(ctx); err != nil {
			t.Fatal(err)
		}
	}
	poll()
	assertCount := func(want int) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(paths) != want {
			t.Fatalf("requests %v, want %d", paths, want)
		}
	}
	assertCount(2)
	for _, repo := range []string{"acme/web", "acme/api"} {
		runs, err := s.Store.PendingPollRuns(ctx, repo)
		if err != nil || len(runs) != 1 {
			t.Fatalf("%s persisted %d runs, error %v", repo, len(runs), err)
		}
		var state repoListingState
		if _, err := s.Store.GetState(ctx, listingKey(repo), &state); err != nil || state.Live.Slices[0].Next == "" {
			t.Fatalf("%s has no saved page cursor", repo)
		}
	}
	status, err := s.Store.JobGitHubStatus(ctx)
	if err != nil || status.WatchedRepos != 2 || status.NextRetryAt == nil || !strings.Contains(status.LastError, "request budget reached") {
		t.Fatalf("budget status %+v, error %v", status, err)
	}
	poll()
	assertCount(2)
	now = *status.NextRetryAt
	poll()
	assertCount(4)
	mu.Lock()
	defer mu.Unlock()
	if !strings.HasSuffix(paths[2], "page=2") || !strings.HasSuffix(paths[3], "page=2") {
		t.Fatalf("resumed requests were %v", paths[2:])
	}
}

func TestRateReserveSecondaryBackoffAndTokenRotation(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := t.Context()
	start := s.Now()
	now := start
	s.Now = func() time.Time { return now }
	var mu sync.Mutex
	requests := make(map[string]int)
	probes := make(map[string]int)
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("Authorization")
		if r.URL.Path == "/rate_limit" {
			// A reserve pause asks GitHub for its own count (#303): still at
			// the reserve, same reset. Not a counted request.
			mu.Lock()
			probes[token]++
			mu.Unlock()
			testJSON(t, w, map[string]any{"resources": map[string]any{"core": map[string]any{
				"limit": 5000, "remaining": githubRateReserve, "reset": start.Add(time.Hour).Unix()}}})
			return
		}
		mu.Lock()
		requests[token]++
		mu.Unlock()
		switch token {
		case "Bearer asa_TESTRESERVE":
			w.Header().Set("X-RateLimit-Remaining", fmt.Sprint(githubRateReserve))
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(start.Add(time.Hour).Unix()))
			testJSON(t, w, map[string]any{})
		case "Bearer asa_TESTSECONDARY":
			w.Header().Set("X-RateLimit-Remaining", "3800")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary RATE LIMIT"}`))
		case "Bearer asa_TESTTHIRD":
			if strings.HasSuffix(r.URL.Path, "/actions/runs") {
				testJSON(t, w, map[string]any{"workflow_runs": []github.Run{}})
				return
			}
			testJSON(t, w, github.Repo{DefaultBranch: "main"})
		default:
			t.Error("unexpected authentication header")
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	configurePollTest(t, s, fake.URL, "asa_TESTRESERVE", []string{"acme/web", "acme/api"})
	poll := func() {
		t.Helper()
		if _, err := s.pollCycle(ctx); err != nil {
			t.Fatal(err)
		}
	}
	retryAfter := func(want time.Time) {
		t.Helper()
		status, err := s.Store.JobGitHubStatus(ctx)
		if err != nil || status.NextRetryAt == nil || !status.NextRetryAt.Equal(want) {
			t.Fatalf("retry status %+v, want %s, error %v", status, want, err)
		}
	}
	rotate := func(token string) {
		t.Helper()
		if err := s.Store.PutSecret(ctx, store.SecretGitHubToken, token); err != nil {
			t.Fatal(err)
		}
		s.onSettingsChanged(ctx)
	}
	poll()
	poll()
	retryAfter(start.Add(time.Hour))
	rotate("asa_TESTSECONDARY")
	poll()
	retryAfter(start.Add(time.Minute))
	now = start.Add(time.Minute)
	poll()
	retryAfter(now.Add(2 * time.Minute))
	rotate("asa_TESTTHIRD")
	poll()
	status, err := s.Store.JobGitHubStatus(ctx)
	if err != nil || status.NextRetryAt != nil || status.LastError != "" {
		t.Fatalf("replacement token status %+v, error %v", status, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests["Bearer asa_TESTRESERVE"] != 1 || requests["Bearer asa_TESTSECONDARY"] != 2 || requests["Bearer asa_TESTTHIRD"] < 2 {
		t.Fatal("rate pause didn't stop all requests or rotation didn't resume polling")
	}
	// Only the reserve pause probes; a secondary-limit backoff never does.
	if probes["Bearer asa_TESTRESERVE"] != 1 || probes["Bearer asa_TESTSECONDARY"] != 0 || probes["Bearer asa_TESTTHIRD"] != 0 {
		t.Fatalf("rate_limit probes %v, want one, during the reserve pause", probes)
	}
}

func TestHistoryResumesAnchoredPageAfterFailure(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := t.Context()
	now := s.Now()
	start := now
	s.Now = func() time.Time { return now }
	wantRange := start.Add(-72*time.Hour).Format(time.RFC3339) + ".." + start.Add(-24*time.Hour-time.Second).Format(time.RFC3339)
	var mu sync.Mutex
	historyRequests := 0
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/repos/acme/web/actions/runs":
			if q.Get("created") != wantRange {
				if strings.HasPrefix(q.Get("created"), start.Add(-72*time.Hour+time.Minute).Format(time.RFC3339)) {
					t.Error("history lower bound drifted")
				}
				testJSON(t, w, map[string]any{"workflow_runs": []github.Run{}})
				return
			}
			mu.Lock()
			historyRequests++
			request := historyRequests
			mu.Unlock()
			runID := int64(70)
			created := start.Add(-72 * time.Hour)
			if q.Get("page") == "" {
				q.Set("page", "2")
				w.Header().Set("Link", fmt.Sprintf(`<%s?%s>; rel="next"`, r.URL.Path, q.Encode()))
			} else if request == 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			} else {
				runID++
				created = created.Add(time.Second)
			}
			testJSON(t, w, map[string]any{"workflow_runs": []github.Run{{ID: runID, Created: created, Updated: start, Status: "completed", Attempt: 1}}})
		case "/repos/acme/web/actions/runners":
			testJSON(t, w, map[string]any{"runners": []github.Runner{}})
		case "/repos/acme/web":
			testJSON(t, w, github.Repo{DefaultBranch: "main"})
		default:
			testJSON(t, w, map[string]any{"jobs": []github.Job{}})
		}
	}))
	defer fake.Close()
	configurePollTest(t, s, fake.URL, "asa_TESTHISTORY", []string{"acme/web"})
	if _, err := s.pollCycle(ctx); err != nil {
		t.Fatal(err)
	}
	runs, err := s.Store.PendingPollRuns(ctx, "acme/web")
	if err != nil || len(runs) != 1 || runs[0].ID != 70 {
		t.Fatalf("persisted history %v, error %v", runs, err)
	}
	now = now.Add(time.Minute)
	if _, err := s.pollCycle(ctx); err != nil {
		t.Fatal(err)
	}
	runs, err = s.Store.PendingPollRuns(ctx, "acme/web")
	if err != nil || len(runs) != 1 || runs[0].ID != 71 {
		t.Fatalf("resumed history %v, error %v", runs, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if historyRequests != 3 {
		t.Fatalf("history made %d requests, want 3", historyRequests)
	}
}

func configurePollTest(t *testing.T, s *Server, base, token string, repos []string) {
	t.Helper()
	s.jobs.githubBase = base
	if err := s.Store.PutSetting(t.Context(), store.SettingWatchedRepos, repos); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.PutSecret(t.Context(), store.SecretGitHubToken, token); err != nil {
		t.Fatal(err)
	}
}

func TestOldCompletedRunRecoversAfterRepeatedGitHubAndSQLiteFailures(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := t.Context()
	now := s.Now()
	s.Now = func() time.Time { return now }
	run := github.Run{ID: 101, Attempt: 1, Status: "completed", Conclusion: "success", Created: now.Add(-8 * 24 * time.Hour), Updated: now}
	if err := s.Store.UpsertPollRun(ctx, "acme/web", run); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.DB.ExecContext(ctx, `CREATE TRIGGER fail_polled_jobs BEFORE INSERT ON jobs BEGIN SELECT RAISE(ABORT,'test write failure'); END`); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/web/actions/runs":
			testJSON(t, w, map[string]any{"workflow_runs": []github.Run{}})
		case "/repos/acme/web/actions/runners":
			testJSON(t, w, map[string]any{"runners": []github.Runner{}})
		case "/repos/acme/web":
			testJSON(t, w, github.Repo{DefaultBranch: "main"})
		case "/repos/acme/web/actions/runs/101/jobs":
			if calls.Add(1) <= 5 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			testJSON(t, w, map[string]any{"jobs": []github.Job{{ID: 201, Created: run.Created, Status: "completed", Conclusion: "success"}}})
		default:
			t.Errorf("unexpected fake endpoint %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	configurePollTest(t, s, fake.URL, "asa_TESTRETRY", []string{"acme/web"})
	poll := func() {
		t.Helper()
		if _, err := s.pollCycle(ctx); err != nil {
			t.Fatal(err)
		}
	}
	key := store.JobRunFailureKey(run.ID)
	for i, delay := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour, time.Hour, time.Hour} {
		poll()
		var state store.JobRunFailures
		if _, err := s.Store.GetState(ctx, key, &state); err != nil || !state.NextRetryAt.Equal(now.Add(delay)) {
			t.Fatalf("failure %d: got %+v, wanted %v delay, error %v", i+1, state, delay, err)
		}
		now = state.NextRetryAt.Add(-time.Second)
		poll()
		if calls.Load() != int32(i+1) {
			t.Fatal("retried before the checkpoint's deadline")
		}
		now = state.NextRetryAt
	}
	pending, err := s.Store.PendingPollRuns(ctx, "acme/web")
	if err != nil || len(pending) != 1 || pending[0].ID != run.ID {
		t.Fatalf("run stopped being pending: %+v, %v", pending, err)
	}
	if _, err := s.Store.DB.ExecContext(ctx, "DROP TRIGGER fail_polled_jobs"); err != nil {
		t.Fatal(err)
	}
	poll()
	jobs, err := s.Store.QueryJobs(ctx, store.JobQuery{})
	if err != nil || len(jobs) != 1 || jobs[0].ID != 201 || calls.Load() != 7 {
		t.Fatalf("jobs did not recover: %+v, error %v", jobs, err)
	}
	var state store.JobRunFailures
	if found, err := s.Store.GetState(ctx, key, &state); err != nil || found {
		t.Fatalf("successful sync kept retry state: %+v, %v", state, err)
	}
}

func TestRunNotFoundPreservesOpenJobsAndRecoversAccess(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := t.Context()
	now := s.Now()
	s.Now = func() time.Time { return now }
	run := github.Run{ID: 100, Attempt: 1, Status: "in_progress", Created: now.Add(-30 * time.Hour), Updated: now}
	if err := s.Store.UpsertPollRun(ctx, "acme/web", run); err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	if err := s.Store.SavePollJobs(ctx, "acme/web", run, []github.Job{{ID: 200, Created: run.Created, Status: "waiting", RunnerID: &zero}}, now); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/web/actions/runs":
			testJSON(t, w, map[string]any{"workflow_runs": []github.Run{}})
		case "/repos/acme/web/actions/runners":
			testJSON(t, w, map[string]any{"runners": []github.Runner{}})
		case "/repos/acme/web":
			testJSON(t, w, github.Repo{DefaultBranch: "main"})
		case "/repos/acme/web/actions/runs/100":
			if calls.Add(1) == 1 {
				http.NotFound(w, r)
				return
			}
			updated := run
			updated.Status = "completed"
			updated.Conclusion = "success"
			testJSON(t, w, updated)
		case "/repos/acme/web/actions/runs/100/jobs":
			testJSON(t, w, map[string]any{"jobs": []github.Job{{ID: 200, Created: run.Created, Status: "completed", Conclusion: "success"}}})
		default:
			t.Errorf("unexpected fake endpoint %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	configurePollTest(t, s, fake.URL, "asa_TESTACCESS", []string{"acme/web"})
	poll := func() {
		t.Helper()
		if _, err := s.pollCycle(ctx); err != nil {
			t.Fatal(err)
		}
	}
	checkJob := func(status string) {
		t.Helper()
		jobs, err := s.Store.QueryJobs(ctx, store.JobQuery{})
		if err != nil || len(jobs) != 1 || jobs[0].Status != status || jobs[0].RunnerID != nil || jobs[0].RanOn != "" {
			t.Fatalf("job after lookup: %+v, %v", jobs, err)
		}
	}
	poll()
	checkJob("waiting")
	pending, err := s.Store.PendingPollRuns(ctx, "acme/web")
	if err != nil || len(pending) != 1 || pending[0].Status != "in_progress" || pending[0].Conclusion != "" {
		t.Fatalf("404 rewrote the open run: %+v, %v", pending, err)
	}
	st, err := s.Store.JobGitHubStatus(ctx)
	if err != nil || !strings.Contains(st.LastError, "not found or no access") {
		t.Fatalf("missing access status: %+v, %v", st, err)
	}
	now = now.Add(30 * time.Second)
	poll()
	repo, err := s.Store.JobRepo(ctx, "acme/web")
	if calls.Load() != 1 || err != nil || repo.LastError != "not found or no access" {
		t.Fatalf("cooldown status: %+v, %v", repo, err)
	}
	now = now.Add(30 * time.Second)
	poll()
	checkJob("completed")
	repo, err = s.Store.JobRepo(ctx, "acme/web")
	if calls.Load() != 2 || err != nil || repo.LastError != "" {
		t.Fatalf("recovered repo status: %+v, %v", repo, err)
	}
}

func TestNewJobsAcrossReposPrecedeDueRetriesAndColdJobs(t *testing.T) {
	s := jobTestServer(t, false)
	now := s.Now()
	var mu sync.Mutex
	var jobs []string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/actions/runs"):
			id, at := int64(10), now.Add(-10*time.Minute)
			if strings.Contains(r.URL.Path, "/web/") {
				id, at = 11, now.Add(-3*time.Hour)
			}
			testJSON(t, w, map[string]any{"workflow_runs": []github.Run{{ID: id, Created: at, Updated: at, Attempt: 1, Status: "completed"}}})
		case strings.HasSuffix(r.URL.Path, "/jobs"):
			mu.Lock()
			jobs = append(jobs, r.URL.Path)
			mu.Unlock()
			testJSON(t, w, map[string]any{"jobs": []github.Job{}})
		case strings.HasSuffix(r.URL.Path, "/runners"):
			testJSON(t, w, map[string]any{"runners": []github.Runner{}})
		default:
			testJSON(t, w, github.Repo{DefaultBranch: "main"})
		}
	}))
	defer fake.Close()
	configurePollTest(t, s, fake.URL, "asa_TESTLIVE", []string{"acme/web", "acme/api"})
	failed := github.Run{ID: 12, Attempt: 1, Status: "completed", Created: now.Add(-48 * time.Hour), Updated: now}
	if err := s.Store.UpsertPollRun(t.Context(), "acme/web", failed); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.PutState(t.Context(), store.JobRunFailureKey(failed.ID), store.JobRunFailures{
		Count: 1, NextRetryAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pollCycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(jobs) != 3 || !strings.HasSuffix(jobs[0], "/api/actions/runs/10/jobs") ||
		!strings.HasSuffix(jobs[1], "/web/actions/runs/12/jobs") || !strings.HasSuffix(jobs[2], "/web/actions/runs/11/jobs") {
		t.Fatalf("jobs sync order %v", jobs)
	}
}
