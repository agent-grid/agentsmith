package store

import (
	"context"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

// An open job is confirmed only while GitHub syncs (configured, a success
// within UnconfirmedAfter) and the poller read it at or after that success
// (SPEC.md §3.1 "Unconfirmed jobs"). Completed jobs are never unconfirmed.
// While no sync is current, the jobs open at the last one are last known (~)
// and queued-now still counts them, never a zero (#507); a job the last sync
// did not read (?) never counts. A completed run with a job still open stays
// pending for the poller.
func TestUnconfirmedJobs(t *testing.T) {
	ctx := t.Context()
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	st.Clock = func() time.Time { return now }
	at := func(m int) time.Time { return now.Add(time.Duration(m) * time.Minute) }
	save := func(runID int64, runStatus string, synced time.Time, jobs ...github.Job) {
		t.Helper()
		run := github.Run{ID: runID, Name: "CI", Event: "push", Created: at(-60), Updated: at(-60), Status: runStatus, Attempt: 1}
		if err := st.UpsertPollRun(ctx, "acme/web", run); err != nil {
			t.Fatal(err)
		}
		if err := st.SavePollJobs(ctx, "acme/web", run, jobs, synced); err != nil {
			t.Fatal(err)
		}
	}
	started := at(-50)
	save(1, "in_progress", at(-1), github.Job{ID: 11, Name: "fresh", Created: at(-60), Started: &started, Status: "in_progress"})
	save(2, "in_progress", at(-30), github.Job{ID: 21, Name: "stale", Created: at(-60), Started: &started, Status: "in_progress"})
	save(3, "queued", at(-1), github.Job{ID: 31, Name: "waiting", Created: at(-20), Status: "queued", Labels: []string{"self-hosted"}})
	// A completed run whose job GitHub still reported open when read.
	save(4, "completed", at(-1), github.Job{ID: 41, Name: "lagging", Created: at(-60), Started: &started, Status: "in_progress"},
		github.Job{ID: 42, Name: "done", Created: at(-60), Started: &started, Completed: &started, Status: "completed", Conclusion: "success"})
	var current *time.Time // current_until
	setStatus := func(configured bool, success *time.Time, pause string) {
		t.Helper()
		if err := st.PutState(ctx, "github_status", api.GitHubStatus{Configured: configured, LastSuccessAt: success, PauseReason: pause, CurrentUntil: current}); err != nil {
			t.Fatal(err)
		}
	}
	states := func() string {
		t.Helper()
		jobs, err := st.QueryJobs(ctx, JobQuery{})
		if err != nil {
			t.Fatal(err)
		}
		out := ""
		for _, j := range jobs {
			mark := "ok"
			if j.Unconfirmed {
				mark = "?"
			}
			if j.LastKnown {
				mark = "~"
			}
			out += j.Name + ":" + mark + " "
		}
		return out
	}
	queued := func() int {
		t.Helper()
		n, _, _, err := st.QueuedSummary(ctx, at(-72*60), "", "")
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	last := at(-1)
	for _, tc := range []struct {
		name       string
		configured bool
		success    *time.Time
		clock      time.Time
		want       string
		queued     int
		pause      string
	}{
		{"never synced", false, nil, now, "waiting:? done:ok lagging:? stale:? fresh:? ", 0, ""},
		{"syncing", true, &last, now, "waiting:ok done:ok lagging:ok stale:? fresh:ok ", 1, ""},
		{"disconnected", false, &last, now, "waiting:~ done:ok lagging:~ stale:? fresh:~ ", 1, ""},
		{"sync stalled", true, &last, at(5), "waiting:~ done:ok lagging:~ stale:? fresh:~ ", 1, ""},
		{"paused, last sync a minute ago", true, &last, now, "waiting:~ done:ok lagging:~ stale:? fresh:~ ", 1, api.GitHubPauseReserve},
	} {
		setStatus(tc.configured, tc.success, tc.pause)
		now = tc.clock
		if got := states(); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
		if got := queued(); got != tc.queued {
			t.Errorf("%s: queued %d, want %d", tc.name, got, tc.queued)
		}
		now = time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	}
	// A slowed cycle stays current until its successor was due plus the margin,
	// at most SyncCurrentMax after it (last + 15 min), whatever is stored, unless polling pauses or the credential is not usable any more.
	due := at(18)
	current = &due
	for _, tc := range []struct {
		clock          time.Time
		pause          string
		unusable, want bool
	}{{at(5), "", false, false}, {at(14), "", false, false}, {at(15), "", false, true}, {due, "", false, true}, {at(5), api.GitHubPauseReserve, false, true}, {at(5), "", true, true}} {
		setStatus(true, &last, tc.pause)
		now, st.GitHubUsable = tc.clock, func(context.Context) bool { return !tc.unusable }
		if g, err := st.JobGitHubStatus(ctx); err != nil || g.Stale != tc.want {
			t.Errorf("current until %s, %+v: stale %v (%v)", due.Format("15:04"), tc, g.Stale, err)
		}
	}
	now, st.GitHubUsable = time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC), nil
	runs, err := st.PendingPollRuns(ctx, "acme/web")
	if err != nil {
		t.Fatal(err)
	}
	pending := map[int64]bool{}
	for _, r := range runs {
		pending[r.ID] = true
	}
	if !pending[4] {
		t.Errorf("completed run with an open job is not pending: %v", pending)
	}
	if err := st.MarkRunGone(ctx, "acme/web", 2, now); err != nil {
		t.Fatal(err)
	}
	gone, err := st.QueryJobs(ctx, JobQuery{ID: 21, Limit: 1})
	if err != nil || gone[0].Status != "completed" || gone[0].Conclusion != "gone" || gone[0].Unconfirmed || gone[0].DurationS != nil {
		t.Fatalf("gone: %+v %v", gone, err)
	}
}
