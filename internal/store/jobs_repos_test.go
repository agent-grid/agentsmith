package store

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
)

func TestCanonicalJobsAndDailyMergeDeduplication(t *testing.T) {
	ctx := t.Context()
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	earlier := now.Add(-time.Minute)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := st.DB.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO repos(full_name,default_branch,first_polled_at) VALUES ('ACME/Web','main',?)", earlier.Unix())
	exec("INSERT INTO runs(id,repo,event,head_branch,head_sha,status,created_at,updated_at) VALUES (1,'ACME/Web','push','main','abc','completed',?,?)", earlier.Unix(), earlier.Unix())
	exec("INSERT INTO jobs(id,run_id,repo,name,status,created_at) VALUES (1,1,'ACME/Web','test','queued',?)", earlier.Unix())
	if err := st.NormalizeJobRepos(ctx); err != nil {
		t.Fatal(err)
	}
	for i, created := range []time.Time{earlier.Add(time.Second), now.Add(time.Second)} {
		run := github.Run{ID: int64(i + 2), Event: "push", Branch: "main", SHA: "abc", Status: "completed", Created: created, Updated: created}
		if err := st.UpsertPollRun(ctx, "aCME/wEb", run); err != nil {
			t.Fatal(err)
		}
	}
	count, err := st.JobMergeCount(ctx, []string{"aCme/Web", "acme/web"}, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil || count != 2 {
		t.Fatalf("merge count = %d, error = %v", count, err)
	}
	jobs, err := st.QueryJobs(ctx, JobQuery{Repo: "ACME/Web"})
	if err != nil || len(jobs) != 1 || jobs[0].Repo != "acme/web" {
		t.Fatalf("canonical jobs = %+v, error = %v", jobs, err)
	}
	pending, err := st.PendingPollRuns(ctx, "AcMe/Web")
	if err != nil || len(pending) != 3 {
		t.Fatalf("canonical pending runs = %+v, error = %v", pending, err)
	}

	run := github.Run{ID: 4, Event: "push", Branch: "main", Status: "completed", Created: now, Updated: now}
	if err := st.UpsertPollRun(ctx, "acme/web", run); err != nil {
		t.Fatal(err)
	}
	exec(`CREATE TRIGGER fail_run_update BEFORE UPDATE ON runs BEGIN SELECT RAISE(ABORT,'unexpected run update'); END`)
	if err := st.UpsertPollRun(ctx, "ACME/WEB", run); err != nil {
		t.Fatal(err)
	}
}
