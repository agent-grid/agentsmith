package store

import (
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

// When a held run and its job count as let go (#686), step by step. GitHub
// moves updated_at only when the job starts.
func TestReleasedAt(t *testing.T) {
	st := openTokens(t)
	ctx := t.Context()
	t0 := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	created := t0.Add(-5 * 24 * time.Hour)
	started := t0.Add(170 * time.Second)
	for i, tc := range []struct {
		run, job        string
		started         *time.Time
		wantRun, wantAt time.Duration // after t0; 0: none
	}{
		{"queued", "queued", nil, 0, 0}, // GitHub may list it so for good
		{"waiting", "waiting", nil, 0, 0},
		{"queued", "queued", nil, 2 * time.Minute, 2 * time.Minute},
		{"in_progress", "in_progress", &started, 2 * time.Minute, 2 * time.Minute},
		{"pending", "pending", nil, 0, 0}, // held again
		// Let go and started between two reads: no later than its start.
		{"in_progress", "in_progress", &started, 5 * time.Minute, 170 * time.Second},
	} {
		now := t0.Add(time.Duration(i) * time.Minute)
		st.Clock = func() time.Time { return now }
		updated := created
		if i >= 3 {
			updated = started
		}
		run := github.Run{ID: 1, Name: "CI", Event: "push", Created: created, Updated: updated, Status: tc.run, Attempt: 1}
		if err := st.UpsertPollRun(ctx, "acme/web", run); err != nil {
			t.Fatal(err)
		}
		if err := st.SavePollJobs(ctx, "acme/web", run, []github.Job{{ID: 11, Name: "test", Created: created, Status: tc.job, Started: tc.started}}, now); err != nil {
			t.Fatal(err)
		}
		var runAt, jobAt int64
		var status string
		if err := st.DB.QueryRow(`SELECT COALESCE(r.released_at,0),COALESCE(j.released_at,0),r.status FROM runs r JOIN jobs j ON j.run_id=r.id`).Scan(&runAt, &jobAt, &status); err != nil {
			t.Fatal(err)
		}
		at := func(d time.Duration) int64 {
			if d == 0 {
				return 0
			}
			return t0.Add(d).Unix()
		}
		if runAt != at(tc.wantRun) || jobAt != at(tc.wantAt) || status != tc.run {
			t.Errorf("step %d, %s: run %s let go at %d, job at %d; want %d and %d", i, tc.job, status, runAt, jobAt, at(tc.wantRun), at(tc.wantAt))
		}
		// The lists of open jobs take it only once it was let go.
		jobs, err := st.QueryJobs(ctx, JobQuery{From: now.Add(-QueueHorizon), To: now, ActiveOnly: true})
		if err != nil || (len(jobs) == 1) != (tc.wantAt != 0) {
			t.Errorf("step %d: open jobs %+v, %v", i, jobs, err)
		}
		if len(jobs) == 1 && !jobs[0].WaitsSince().Equal(t0.Add(tc.wantAt)) {
			t.Errorf("step %d: waits since %s", i, jobs[0].WaitsSince())
		}
	}
	// The bound keeps the lists of open jobs on their index.
	rows, err := st.DB.Query("EXPLAIN QUERY PLAN SELECT COUNT(*) FROM jobs j INDEXED BY jobs_by_created WHERE " + openSince("j.", t0))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan string
	for rows.Next() {
		var a, b, c int
		var step string
		if err := rows.Scan(&a, &b, &c, &step); err != nil {
			t.Fatal(err)
		}
		plan += step + "\n"
	}
	for _, want := range []string{"SEARCH j USING INDEX jobs_by_created (created_at>?)", "SEARCH l USING INDEX jobs_by_released (released_at>?)"} {
		if !strings.Contains(plan, want) {
			t.Errorf("no %q in the plan:\n%s", want, plan)
		}
	}
	if w := (api.Job{CreatedAt: created}).WaitsSince(); !w.Equal(created) {
		t.Errorf("never held: waits since %s", w)
	}
}

// A run that is held or let go at the same updated_at has jobs that no read saw
// since: none is confirmed without a read, and it is unread since it was let go,
// however long ago its jobs were read.
func TestARunHeldOrLetGoIsReadAgain(t *testing.T) {
	st := openTokens(t)
	ctx := t.Context()
	t0 := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	now, created := t0, t0.Add(-5*24*time.Hour)
	st.Clock = func() time.Time { return now }
	if err := st.PutSetting(ctx, SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	run := github.Run{ID: 1, Name: "CI", Event: "push", Created: created, Updated: created, Attempt: 1}
	store := func(status string) {
		t.Helper()
		run.Status = status
		if err := st.UpsertPollRun(ctx, "acme/web", run); err != nil {
			t.Fatal(err)
		}
	}
	read := func(status string) {
		t.Helper()
		if err := st.SavePollJobs(ctx, "acme/web", run, []github.Job{{ID: 11, Name: "test", Created: created, Status: status}}, now); err != nil {
			t.Fatal(err)
		}
	}
	confirmed := func() bool {
		t.Helper()
		ok, err := st.ConfirmUnchangedRunJobs(ctx, "acme/web", run, now.Add(-5*time.Minute), now)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	releasedAt := func(table string) (at int64) {
		t.Helper()
		if err := st.DB.QueryRow(`SELECT COALESCE(released_at,0) FROM ` + table).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	store("in_progress")
	read("in_progress")
	if !confirmed() {
		t.Fatal("unchanged: not confirmed")
	}
	now = t0.Add(time.Minute)
	store("waiting")
	if confirmed() {
		t.Fatal("held: its jobs were confirmed as they were")
	}
	read("waiting")
	now = t0.Add(time.Hour)
	store("queued")
	if confirmed() {
		t.Fatal("let go: its jobs were confirmed as they were")
	}
	if u, err := st.UnreadRuns(ctx); err != nil || len(u) != 1 || !u[0].Since.Equal(now) {
		t.Fatalf("let go: unread %+v, %v; want it since %s", u, err, now)
	}
	read("queued")
	let := now.Unix()
	// An older listing comes in late: the next read takes the run back, and the
	// job waits since the same time all along.
	now = now.Add(time.Minute)
	store("waiting")
	if run, job := releasedAt("runs"), releasedAt("jobs"); run != 0 || job != let {
		t.Errorf("an older listing: run let go at %d, job at %d; want 0 and %d", run, job, let)
	}
	store("queued")
	read("queued")
	if run, job := releasedAt("runs"), releasedAt("jobs"); run != now.Unix() || job != let {
		t.Errorf("the next read: run let go at %d, job at %d; want %d and %d", run, job, now.Unix(), let)
	}
	// Started again: a new attempt was not held.
	run.Attempt, run.Updated = 2, now
	store("queued")
	if at := releasedAt("runs"); at != 0 {
		t.Errorf("a new attempt: let go at %d, want never", at)
	}
}
