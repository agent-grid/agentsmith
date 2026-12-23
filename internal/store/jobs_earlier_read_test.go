package store

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

// The bound of "confirmed" (SPEC.md §3.1): three intervals, or three syncs as
// they really ran, whichever is longer, within an hour before the last one.
func TestConfirmedFrom(t *testing.T) {
	now := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	ago := func(m int) time.Time { return now.Add(-time.Duration(m) * time.Minute) }
	for name, c := range map[string]struct {
		interval int
		stale    bool
		syncs    []int // minutes ago, newest first
		want     int
	}{
		"on time, every minute":                  {60, false, []int{0, 1, 2}, 5},
		"on time, every 6 minutes":               {360, false, []int{0, 6, 12}, 18},
		"before the next sync":                   {360, false, []int{5, 11, 17}, 18},
		"spaced out to 12 minutes":               {360, false, []int{0, 12, 24}, 24},
		"spaced out, before the next sync":       {360, false, []int{11, 23, 35}, 35},
		"spaced out to 20 minutes":               {60, false, []int{0, 20, 40}, 40},
		"after a long gap":                       {360, false, []int{0, 200, 206}, 60},
		"interval longer than the hour":          {3600, false, []int{0, 60, 120}, 180},
		"first sync":                             {60, false, []int{0}, 5},
		"last sync older than the bound, slowed": {60, false, []int{14}, 14},
		"stale: as at the last sync":             {60, true, []int{90, 91, 92}, 95},
		"stale, spaced out":                      {360, true, []int{90, 102, 114}, 114},
	} {
		g := api.GitHubStatus{Stale: c.stale}
		for _, m := range c.syncs {
			g.RecentSyncs = append(g.RecentSyncs, ago(m))
		}
		g.LastSuccessAt = &g.RecentSyncs[0]
		if got := ConfirmedFrom(g, now, c.interval); !got.Equal(ago(c.want)) {
			t.Errorf("%s: %s ago, want %d min", name, now.Sub(got), c.want)
		}
	}
	if got := ConfirmedFrom(api.GitHubStatus{}, now, 60); !got.IsZero() {
		t.Errorf("never synced: %s", got)
	}
	// Stored by a server from before RecentSyncs.
	last := ago(12)
	if got := ConfirmedFrom(api.GitHubStatus{LastSuccessAt: &last}, now, 60); !got.Equal(last) {
		t.Errorf("no recent syncs stored: %s", got)
	}
}

// Jobs of an earlier read within the bound count, and are said; one past it,
// or left out of a later read of its run, is unconfirmed. Paused, the same
// jobs are last known, without the note.
func TestEarlierReadJobsCount(t *testing.T) {
	ctx := t.Context()
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	st.Clock = func() time.Time { return now }
	at := func(m int) time.Time { return now.Add(-time.Duration(m) * time.Minute) }
	save := func(runID int64, read time.Time, jobs ...github.Job) {
		t.Helper()
		run := github.Run{ID: runID, Name: "CI", Created: at(60), Updated: at(60), Status: "in_progress", Attempt: 1}
		if err := st.UpsertPollRun(ctx, "acme/web", run); err != nil {
			t.Fatal(err)
		}
		if err := st.SavePollJobs(ctx, "acme/web", run, jobs, read); err != nil {
			t.Fatal(err)
		}
	}
	started := at(40)
	waits := func(id int64, created int) github.Job {
		return github.Job{ID: id, Name: "test", Created: at(created), Status: "queued", Labels: []string{"self-hosted"}}
	}
	runs := func(id int64) github.Job {
		return github.Job{ID: id, Name: "build", Created: at(50), Started: &started, Status: "in_progress"}
	}
	save(1, at(0), waits(11, 20), runs(12))
	save(2, at(12), waits(21, 45), runs(22))
	save(3, at(24), waits(31, 30))
	save(4, at(25), waits(41, 55), runs(42)) // past the bound
	save(5, at(12), waits(51, 58))
	save(5, at(0)) // GitHub no longer lists its job
	last := at(0)
	status := api.GitHubStatus{Configured: true, LastSuccessAt: &last, RecentSyncs: []time.Time{at(0), at(12), at(24)}}
	put := func() {
		t.Helper()
		if err := st.PutState(ctx, "github_status", status); err != nil {
			t.Fatal(err)
		}
	}
	check := func(name string, waiting, running *api.EarlierRead, lastKnown bool) {
		t.Helper()
		got, err := st.OpenJobTotals(ctx, at(72*60), now)
		if err != nil {
			t.Fatal(err)
		}
		if got.Total != 8 || got.Waiting != 3 || got.Queued != 3 || got.Running != 2 || got.Unconfirmed != 3 || !got.OldestCreatedAt.Equal(at(45)) {
			t.Errorf("%s: %+v", name, got)
		}
		same := func(a, b *api.EarlierRead) bool {
			return (a == nil) == (b == nil) && (a == nil || a.Jobs == b.Jobs && a.ReadAt.Equal(b.ReadAt))
		}
		if !same(got.WaitingEarlierRead, waiting) || !same(got.RunningEarlierRead, running) {
			t.Errorf("%s: earlier read %+v and %+v, want %+v and %+v", name, got.WaitingEarlierRead, got.RunningEarlierRead, waiting, running)
		}
		q, err := st.QueuedSummary(ctx, at(72*60), "", "")
		if err != nil || q.Jobs != 3 || q.OldestID != 21 || !q.Oldest.Equal(at(45)) || !same(q.EarlierRead, waiting) {
			t.Errorf("%s: queued %+v %v", name, q, err)
		}
		jobs, err := st.QueryJobs(ctx, JobQuery{})
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range jobs {
			known := j.ID != 41 && j.ID != 42 && j.ID != 51
			early := !lastKnown && (j.ID == 21 || j.ID == 22 || j.ID == 31)
			if j.Unconfirmed != (lastKnown || !known) || j.LastKnown != (lastKnown && known) || j.EarlierRead != early {
				t.Errorf("%s: job %d unconfirmed %v, last known %v, earlier read %v", name, j.ID, j.Unconfirmed, j.LastKnown, j.EarlierRead)
			}
		}
	}
	put()
	check("current", &api.EarlierRead{Jobs: 2, ReadAt: at(24)}, &api.EarlierRead{Jobs: 1, ReadAt: at(12)}, false)
	status.PauseReason = api.GitHubPauseBudget
	put()
	check("paused", nil, nil, true)
}
