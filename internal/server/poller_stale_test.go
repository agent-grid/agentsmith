package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// A job left in_progress locally while polling was off (a disconnect, a gap)
// heals on the next good cycle even when its run is outside the recent-runs
// listing: open runs are re-read by id. A run GitHub no longer has (404 while
// the repository still lists) becomes "gone" instead of running forever.
// Until GitHub confirms them, such jobs read as unconfirmed.
func TestPollerHealsStaleOpenRuns(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := t.Context()
	start := s.Now()
	now := start
	s.Now = func() time.Time { return now }
	old := start.Add(-30 * time.Hour) // outside the 24 h live listing
	completed := old.Add(2 * time.Minute)
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "4200")
		switch r.URL.Path {
		case "/repos/acme/web":
			testJSON(t, w, github.Repo{DefaultBranch: "main"})
		case "/repos/acme/web/actions/runs":
			testJSON(t, w, map[string]any{"workflow_runs": []github.Run{}}) // the stale runs are not listed
		case "/repos/acme/web/actions/runs/31":
			testJSON(t, w, github.Run{ID: 31, Name: "CI", Event: "push", Created: old, Updated: completed, Status: "completed", Conclusion: "success", Attempt: 1})
		case "/repos/acme/web/actions/runs/31/jobs":
			testJSON(t, w, map[string]any{"jobs": []github.Job{{ID: 41, Attempt: 1, Name: "test", Created: old, Started: &old,
				Completed: &completed, RunnerName: "runner-1", Status: "completed", Conclusion: "success"}}})
		case "/repos/acme/web/actions/runs/32", "/repos/acme/web/actions/runs/32/jobs":
			http.NotFound(w, r) // deleted on GitHub
		case "/repos/acme/web/actions/runners":
			testJSON(t, w, map[string]any{"runners": []any{}})
		default:
			t.Errorf("unexpected GitHub endpoint %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	s.jobs.githubBase = fake.URL
	if err := s.Store.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	// The state LIVE was left in: runs and jobs in_progress, read at `old`,
	// then polling stopped.
	for _, id := range []int64{31, 32} {
		run := github.Run{ID: id, Name: "CI", Event: "push", Created: old, Updated: old, Status: "in_progress", Attempt: 1}
		if err := s.Store.UpsertPollRun(ctx, "acme/web", run); err != nil {
			t.Fatal(err)
		}
		job := github.Job{ID: id + 10, Attempt: 1, Name: "test", Created: old, Started: &old, Status: "in_progress"}
		if err := s.Store.SavePollJobs(ctx, "acme/web", run, []github.Job{job}, old); err != nil {
			t.Fatal(err)
		}
	}
	job := func(id int64) store.JobRecord {
		t.Helper()
		got, err := s.Store.QueryJobs(ctx, store.JobQuery{ID: id, Limit: 1})
		if err != nil || len(got) != 1 {
			t.Fatalf("job %d: %v %v", id, got, err)
		}
		return got[0]
	}
	// GitHub not connected: the open jobs are unconfirmed, not "running".
	if j := job(41); !j.Unconfirmed || j.ConfirmedAt == nil || !j.ConfirmedAt.Equal(old) {
		t.Fatalf("before reconnect: %+v", j.Job)
	}
	// Reconnect.
	if err := s.Store.PutSecret(ctx, store.SecretGitHubToken, "asa_TESTTOKEN"); err != nil {
		t.Fatal(err)
	}
	poll := func() {
		t.Helper()
		if _, err := s.pollCycle(ctx); err != nil {
			t.Fatal(err)
		}
	}
	poll()
	if j := job(41); j.Status != "completed" || j.Conclusion != "success" || j.Unconfirmed || j.DurationS == nil {
		t.Fatalf("after reconnect: %+v", j.Job)
	}
	// The deleted run: still open and unconfirmed until it has 404ed four
	// times in a row (retries after 1, 5 and 15 minutes).
	if j := job(42); j.Status != "in_progress" || !j.Unconfirmed {
		t.Fatalf("first 404: %+v", j.Job)
	}
	for _, wait := range []time.Duration{2 * time.Minute, 6 * time.Minute} {
		now = now.Add(wait)
		poll()
	}
	if j := job(42); j.Status != "in_progress" {
		t.Fatalf("third 404 already gone: %+v", j.Job)
	}
	now = now.Add(16 * time.Minute)
	poll()
	if j := job(42); j.Status != "completed" || j.Conclusion != "gone" || j.Unconfirmed {
		t.Fatalf("after 404s: %+v", j.Job)
	}
	// Gone runs are not re-read again.
	runs, err := s.Store.PendingPollRuns(ctx, "acme/web")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		if r.ID == 32 && r.Conclusion != "gone" {
			t.Fatalf("pending: %+v", r)
		}
	}
}
