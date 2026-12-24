package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
)

// GitHub sends started_at = created_at on a job that is still queued. That
// is not a start: it is stored as NULL, so the job has no queue time yet and
// never counts as a 0 s wait in the queue percentiles (SPEC.md §6). Once a
// runner starts it, its queue time is started_at − created_at as before.
func TestQueuedJobStartedAtIsNotAStart(t *testing.T) {
	ctx := t.Context()
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	created := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	run := github.Run{ID: 1, Name: "CI", Event: "push", Created: created, Updated: created, Status: "queued", Attempt: 1}
	if err := st.UpsertPollRun(ctx, "acme/web", run); err != nil {
		t.Fatal(err)
	}
	get := func() JobRecord {
		t.Helper()
		jobs, err := st.QueryJobs(ctx, JobQuery{ID: 11, Limit: 1})
		if err != nil || len(jobs) != 1 {
			t.Fatalf("%+v %v", jobs, err)
		}
		return jobs[0]
	}
	for _, status := range []string{"queued", "waiting", "pending", "requested"} {
		job := github.Job{ID: 11, Attempt: 1, Name: "test", Status: status, Created: created, Started: &created}
		if err := st.SavePollJobs(ctx, "acme/web", run, []github.Job{job}, created.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		var stored sql.NullInt64
		if err := st.DB.QueryRowContext(ctx, `SELECT started_at FROM jobs WHERE id=11`).Scan(&stored); err != nil || stored.Valid {
			t.Fatalf("%s: stored started_at %+v %v, want NULL", status, stored, err)
		}
		if j := get(); j.StartedAt != nil || j.QueueS != nil {
			t.Fatalf("%s: started_at %v queue_s %v, want neither", status, j.StartedAt, j.QueueS)
		}
	}
	// A row stored before v16 still carries GitHub's placeholder: reads
	// ignore it on a job that has not started.
	if _, err := st.DB.ExecContext(ctx, `UPDATE jobs SET started_at=created_at, status='queued' WHERE id=11`); err != nil {
		t.Fatal(err)
	}
	if j := get(); j.StartedAt != nil || j.QueueS != nil {
		t.Fatalf("legacy row: started_at %v queue_s %v, want neither", j.StartedAt, j.QueueS)
	}
	started := created.Add(90 * time.Second)
	run.Updated, run.Status = started, "in_progress"
	if err := st.UpsertPollRun(ctx, "acme/web", run); err != nil {
		t.Fatal(err)
	}
	job := github.Job{ID: 11, Attempt: 1, Name: "test", Status: "in_progress", Created: created, Started: &started}
	if err := st.SavePollJobs(ctx, "acme/web", run, []github.Job{job}, started); err != nil {
		t.Fatal(err)
	}
	if j := get(); j.StartedAt == nil || !j.StartedAt.Equal(started) || j.QueueS == nil || *j.QueueS != 90 {
		t.Fatalf("started: started_at %v queue_s %v, want %v and 90", j.StartedAt, j.QueueS, started)
	}
}

// ConfirmUnchangedRunJobs confirms the open jobs of an open run only while
// the stored run is what GitHub shows, its jobs were read at that very
// updated_at and attempt, and that read is recent enough; and only the jobs
// that read returned.
func TestConfirmUnchangedRunJobs(t *testing.T) {
	ctx := t.Context()
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	t0 := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	run := github.Run{ID: 1, Name: "CI", Event: "push", Created: t0, Updated: t0, Status: "queued", Attempt: 1}
	if err := st.UpsertPollRun(ctx, "acme/web", run); err != nil {
		t.Fatal(err)
	}
	// Job 12 was left over from earlier and is not in this read.
	if _, err := st.DB.ExecContext(ctx, `INSERT INTO jobs (id, run_id, repo, name, status, created_at, synced_at)
		VALUES (12, 1, 'acme/web', 'left out', 'queued', ?, ?)`, t0.Unix(), t0.Add(-time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	read := t0.Add(time.Minute)
	if err := st.SavePollJobs(ctx, "acme/web", run, []github.Job{
		{ID: 11, Attempt: 1, Name: "test", Status: "queued", Created: t0},
		{ID: 13, Attempt: 1, Name: "lint", Status: "completed", Conclusion: "success", Created: t0},
	}, read); err != nil {
		t.Fatal(err)
	}
	synced := func(id int64) int64 {
		t.Helper()
		var v sql.NullInt64
		if err := st.DB.QueryRowContext(ctx, `SELECT synced_at FROM jobs WHERE id=?`, id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v.Int64
	}
	confirm := func(name string, r github.Run, since, now time.Time, want bool) {
		t.Helper()
		got, err := st.ConfirmUnchangedRunJobs(ctx, "acme/web", r, since, now)
		if err != nil || got != want {
			t.Fatalf("%s: confirmed %v (%v), want %v", name, got, err, want)
		}
	}
	now := read.Add(2 * time.Minute)
	confirm("unchanged", run, now.Add(-5*time.Minute), now, true)
	if synced(11) != now.Unix() || synced(12) != t0.Add(-time.Hour).Unix() || synced(13) != read.Unix() {
		t.Fatalf("after confirm: 11=%d 12=%d 13=%d", synced(11), synced(12), synced(13))
	}
	// A second confirmation keeps confirming the job the read saw.
	later := now.Add(time.Minute)
	confirm("again", run, later.Add(-5*time.Minute), later, true)
	if synced(11) != later.Unix() {
		t.Fatalf("second confirm: %d", synced(11))
	}
	// A sync that began before the last read never dates the job back; a read
	// from hours ahead is a clock set back, and the jobs are read again.
	confirm("began before the read", run, read.Add(-5*time.Minute), read.Add(-time.Second), true)
	if synced(11) != later.Unix() {
		t.Fatalf("confirmed back to %d", synced(11))
	}
	confirm("the clock was set back", run, read.Add(-3*time.Hour), read.Add(-2*time.Hour), false)
	changed := run
	changed.Updated = t0.Add(30 * time.Second)
	confirm("changed updated_at", changed, later.Add(-5*time.Minute), later, false)
	rerun := run
	rerun.Attempt = 2
	confirm("new attempt", rerun, later.Add(-5*time.Minute), later, false)
	moved := run
	moved.Status = "in_progress"
	confirm("other status", moved, later.Add(-5*time.Minute), later, false)
	confirm("read too old", run, read.Add(time.Second), later, false)
	done := run
	done.Status = "completed"
	confirm("completed run", done, later.Add(-5*time.Minute), later, false)
	other := run
	other.ID = 2
	confirm("unknown run", other, later.Add(-5*time.Minute), later, false)
	if synced(11) != later.Unix() {
		t.Fatalf("a refused confirmation changed synced_at: %d", synced(11))
	}
}

// v16 clears GitHub's started_at placeholder on jobs stored while waiting,
// leaves started jobs alone, and adds runs.jobs_read_at.
func TestMigrateV16ClearsWaitingStartedAt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agentsmith.db")
	all := migrations
	migrations = all[:15]
	s1, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := s1.DB.ExecContext(ctx, `INSERT INTO jobs (id, run_id, repo, name, status, created_at, started_at) VALUES
		(1, 1, 'acme/web', 'waiting', 'queued', 100, 100),
		(2, 1, 'acme/web', 'running', 'in_progress', 100, 160),
		(3, 1, 'acme/web', 'done', 'completed', 100, 130)`); err != nil {
		t.Fatal(err)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for id, want := range map[int64]sql.NullInt64{1: {}, 2: {Int64: 160, Valid: true}, 3: {Int64: 130, Valid: true}} {
		var got sql.NullInt64
		if err := s.DB.QueryRowContext(ctx, `SELECT started_at FROM jobs WHERE id=?`, id).Scan(&got); err != nil || got != want {
			t.Fatalf("job %d: started_at %+v %v, want %+v", id, got, err, want)
		}
	}
	if _, err := s.DB.ExecContext(ctx, `SELECT jobs_read_at FROM runs`); err != nil {
		t.Fatal(err)
	}
}
