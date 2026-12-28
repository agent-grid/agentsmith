package store

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
)

// A run finished, and its jobs were last read before that: the fast read gets
// them when it has room, and nothing waits in it. Not once they are read, nor
// while the full sync retries a failure, nor in another repository.
func TestEndedRuns(t *testing.T) {
	ctx := t.Context()
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	created := now.Add(-time.Hour)
	run := github.Run{ID: 1, Name: "CI", Event: "push", Created: created, Updated: created, Status: "in_progress", Attempt: 1}
	jobs := []github.Job{{ID: 11, Name: "test", Created: created, Status: "queued"}}
	save := func(read bool) {
		t.Helper()
		if err := st.UpsertPollRun(ctx, "acme/web", run); err != nil {
			t.Fatal(err)
		}
		if read {
			if err := st.SavePollJobs(ctx, "acme/web", run, jobs, now.Add(-10*time.Minute)); err != nil {
				t.Fatal(err)
			}
		}
	}
	want := func(when string, ended, waits int) {
		t.Helper()
		e, err := st.EndedRuns(ctx, []string{"acme/web"}, 10)
		if err != nil || len(e) != ended || ended == 1 && (e[0].Repo != "acme/web" || e[0].Run.ID != 1 || !e[0].Run.Updated.Equal(run.Updated)) {
			t.Errorf("%s: ended %+v, want %d: %v", when, e, ended, err)
		}
		w, err := st.LongWaitRuns(ctx, created.Add(-time.Hour), now, now, 10)
		if err != nil || len(w) != waits {
			t.Errorf("%s: long waits %+v, want %d: %v", when, w, waits, err)
		}
	}
	save(true)
	want("open", 0, 1)
	run.Status, run.Conclusion, run.Updated = "completed", "cancelled", now.Add(-time.Minute)
	save(false)
	want("finished", 1, 0)
	if e, err := st.EndedRuns(ctx, []string{"acme/api"}, 10); err != nil || len(e) != 0 {
		t.Errorf("another repository: %+v %v", e, err)
	}
	if err := st.PutState(ctx, JobRunFailureKey(1), JobRunFailures{Count: 1}); err != nil {
		t.Fatal(err)
	}
	want("its read failed", 0, 0)
	jobs[0].Status, jobs[0].Conclusion, jobs[0].Completed = "completed", "cancelled", &now
	save(true)
	want("read", 0, 0)
}
