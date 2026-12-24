package server

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// Regression (queue under-reporting): runs whose jobs sit queued keep the
// same updated_at for many cycles. Reading their jobs every cycle spent the
// hourly request budget, the budget paused the poller, the last success went
// stale, and queued_now and the Waiting card swung to 0 with every waiting
// job unconfirmed. An open run GitHub lists unchanged now confirms its
// stored jobs without a jobs read, for at most jobsRereadAfter; a changed
// run, or one past that bound, is read again (SPEC.md §3.1).
func TestPollerConfirmsUnchangedOpenRunsWithoutJobReads(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := t.Context()
	now := s.Now()
	s.Now = func() time.Time { return now }
	created := now.Add(-10 * time.Minute)
	const open = 30
	var mu sync.Mutex
	runs := make([]github.Run, open)
	jobStatus := map[int64]string{}
	for i := range runs {
		runs[i] = github.Run{ID: int64(100 + i), Name: "CI", Event: "push", Branch: "main", Created: created, Updated: created, Status: "queued", Attempt: 1}
	}
	jobReads := map[int64]int{}
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("X-RateLimit-Remaining", "4200")
		p := r.URL.Path
		switch {
		case p == "/repos/acme/web":
			testJSON(t, w, github.Repo{DefaultBranch: "main"})
		case p == "/repos/acme/web/actions/runs":
			testJSON(t, w, map[string]any{"workflow_runs": runs, "total_count": len(runs)})
		case p == "/repos/acme/web/actions/runners":
			testJSON(t, w, map[string]any{"runners": []any{}})
		case strings.HasPrefix(p, "/repos/acme/web/actions/runs/") && strings.HasSuffix(p, "/jobs"):
			id, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(p, "/repos/acme/web/actions/runs/"), "/jobs"), 10, 64)
			if err != nil {
				t.Errorf("jobs path %q", p)
			}
			jobReads[id]++
			// GitHub's started_at on a job no runner has started is its
			// created_at: never a start.
			job := github.Job{ID: id * 10, Attempt: 1, Name: "test", Status: "queued", Created: created, Started: &created,
				Labels: []string{"self-hosted", "linux"}}
			if st := jobStatus[id]; st != "" {
				started := now.Add(-time.Minute)
				job.Status, job.Started = st, &started
			}
			testJSON(t, w, map[string]any{"jobs": []github.Job{job}, "total_count": 1})
		default:
			t.Errorf("unexpected GitHub endpoint %q", p)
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
	reads := func() int {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, c := range jobReads {
			n += c
		}
		clear(jobReads)
		return n
	}
	cycle := func(name string, wantReads, wantQueued int) {
		t.Helper()
		if _, err := s.pollCycle(ctx); err != nil {
			t.Fatal(err)
		}
		status, err := s.Store.JobGitHubStatus(ctx)
		if err != nil || status.LastError != "" || status.LastSuccessAt == nil || !status.LastSuccessAt.Equal(now) {
			t.Fatalf("%s: status %+v %v", name, status, err)
		}
		if got := reads(); got != wantReads {
			t.Fatalf("%s: %d job reads, want %d", name, got, wantReads)
		}
		queued, err := s.Store.QueuedSummary(ctx, now.Add(-time.Hour), "", "")
		if err != nil || queued.Jobs != wantQueued || queued.EarlierRead != nil {
			t.Fatalf("%s: queued_now %+v (%v), want %d", name, queued, err, wantQueued)
		}
		jobs, err := s.Store.QueryJobs(ctx, store.JobQuery{})
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range jobs {
			if j.Unconfirmed || j.ConfirmedAt == nil || !j.ConfirmedAt.Equal(now) {
				t.Fatalf("%s: job %d unconfirmed %v at %v, want confirmed at %v", name, j.ID, j.Unconfirmed, j.ConfirmedAt, now)
			}
			if j.Status == "queued" && (j.StartedAt != nil || j.QueueS != nil) {
				t.Fatalf("%s: queued job %d has started_at %v queue_s %v", name, j.ID, j.StartedAt, j.QueueS)
			}
		}
	}
	cycle("first cycle reads every run's jobs", open, open)
	// Unchanged on GitHub: confirmed without a single jobs read, every
	// cycle, so queued_now holds instead of swinging to 0.
	for i := 1; i <= 4; i++ {
		now = now.Add(time.Minute)
		cycle("unchanged cycle "+strconv.Itoa(i), 0, open)
	}
	// A run GitHub shows changed is read again at once.
	now = now.Add(30 * time.Second)
	mu.Lock()
	runs[0].Updated, runs[0].Status = now.Add(-10*time.Second), "in_progress"
	jobStatus[runs[0].ID] = "in_progress"
	mu.Unlock()
	cycle("changed run", 1, open-1)
	// Past jobsRereadAfter since their last read, unchanged runs are read
	// again (in case GitHub ever changed a job without touching its run);
	// the changed run, read 5 minutes ago exactly, is still within it.
	now = now.Add(jobsRereadAfter)
	cycle("reread bound", open-1, open-1)
	now = now.Add(time.Minute)
	cycle("changed run past the bound", 1, open-1)
	now = now.Add(time.Minute)
	cycle("after the reread", 0, open-1)
}
