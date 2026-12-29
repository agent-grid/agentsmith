package store

import (
	"slices"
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
		{"requested", "requested", nil, 0, 0}, // held once more, before GitHub took it up
		{"queued", "queued", nil, 7 * time.Minute, 7 * time.Minute},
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
	// Open jobs are read by their status, however old the oldest one let go is.
	rows, err := st.DB.Query("EXPLAIN QUERY PLAN SELECT COUNT(*) FROM jobs j INDEXED BY jobs_by_status WHERE " + jobActive + " AND " + openSince("j.", t0))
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
	if want := "SEARCH j USING INDEX jobs_by_status (status=?)"; !strings.Contains(plan, want) {
		t.Errorf("no %q in the plan:\n%s", want, plan)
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

// The lists of jobs have a job that was let go in their period, however long ago
// it was created and whether or not it has finished (#781), after all the others:
// pages go on into them. Statistics do not.
func TestJobsLetGoInThePeriodAreListed(t *testing.T) {
	st := openTokens(t)
	ctx := t.Context()
	now := time.Date(2026, 1, 20, 16, 0, 0, 0, time.UTC)
	st.Clock = func() time.Time { return now }
	add := func(id int64, status string, created, released time.Duration) {
		t.Helper()
		var let any
		if released != 0 {
			let = now.Add(-released).Unix()
		}
		if _, err := st.DB.Exec(`INSERT INTO jobs(id,run_id,run_attempt,repo,workflow_name,name,status,created_at,released_at,ran_on,runner_name,runner_group_name) VALUES (?,?,1,'acme/web','CI','test',?,?,?,'hosted','x','GitHub Actions')`,
			id, id, status, now.Add(-created).Unix(), let); err != nil {
			t.Fatal(err)
		}
	}
	const day = 24 * time.Hour
	add(1, "completed", time.Hour, 0)
	add(2, "completed", 5*time.Hour, 2*time.Hour) // held, all in the period: once
	add(3, "completed", 9*day, 3*time.Hour)
	add(4, "queued", 12*day, time.Hour)
	add(5, "completed", 9*day, 2*day) // let go before the period
	add(6, "waiting", 9*day, 0)       // still held
	add(7, "completed", 9*day, 0)
	for _, tc := range []struct {
		name string
		q    JobQuery
		want []int64
	}{
		{"list", JobQuery{LetGo: true}, []int64{1, 2, 3, 4}},
		{"until before the last was let go", JobQuery{LetGo: true, To: now.Add(-90 * time.Minute)}, []int64{2, 3}},
		{"completed", JobQuery{LetGo: true, Status: "completed"}, []int64{1, 2, 3}},
		{"queued", JobQuery{LetGo: true, Status: "queued"}, []int64{4}},
		{"queued, until before it was let go", JobQuery{LetGo: true, Status: "queued", To: now.Add(-90 * time.Minute)}, []int64{}},
		{"by provider", JobQuery{LetGo: true, Provider: api.ProviderGitHub}, []int64{1, 2, 3, 4}},
		{"statistics", JobQuery{}, []int64{1, 2}},
	} {
		tc.q.From = now.Add(-day)
		for _, limit := range []int{0, 1, 2, 3, 4, 5} {
			q, got := tc.q, []int64{}
			q.Limit = limit
			for range 10 {
				page, err := st.QueryJobs(ctx, q)
				if err != nil {
					t.Fatal(err)
				}
				for _, j := range page {
					got = append(got, j.ID)
				}
				if limit == 0 || len(page) < limit {
					break
				}
				last := page[len(page)-1]
				q.CursorTime, q.CursorID = last.CreatedAt, last.ID
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("%s, pages of %d: jobs %v, want %v", tc.name, limit, got, tc.want)
			}
		}
	}
}

// A job's queue time starts when it was let go, also once it has started or
// finished (#781).
func TestQueueTimeLeavesOutTheHold(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	created := t0.Add(-5 * 24 * time.Hour)
	runner := int64(5)
	at := func(d time.Duration) *time.Time { v := t0.Add(d); return &v }
	for _, tc := range []struct {
		name  string
		reads []github.Job // a minute apart, from t0
		want  float64      // -1: none
	}{
		{"never held", []github.Job{{Status: "queued"}, {Status: "in_progress", Started: at(30 * time.Second), RunnerID: &runner}}, 5*86400 + 30},
		{"running", []github.Job{{Status: "waiting"}, {Status: "queued"}, {Status: "in_progress", Started: at(100 * time.Second), RunnerID: &runner}}, 40},
		{"finished", []github.Job{{Status: "pending"}, {Status: "queued"}, {Status: "completed", Conclusion: "success", Started: at(100 * time.Second), Completed: at(110 * time.Second), RunnerID: &runner}}, 40},
		{"let go, started and finished between two reads", []github.Job{{Status: "waiting"}, {Status: "completed", Conclusion: "success", Started: at(20 * time.Second), Completed: at(40 * time.Second), RunnerID: &runner}}, 0},
		{"started before the read that saw it let go", []github.Job{{Status: "waiting"}, {Status: "queued"}, {Status: "in_progress", Started: at(58 * time.Second), RunnerID: &runner}}, 0},
		{"cancelled in the queue", []github.Job{{Status: "waiting"}, {Status: "queued"}, {Status: "completed", Conclusion: "cancelled", Started: &created, Completed: at(90 * time.Second)}}, 30},
		{"cancelled while held", []github.Job{{Status: "waiting"}, {Status: "completed", Conclusion: "cancelled", Started: &created, Completed: at(40 * time.Second)}}, 5*86400 + 40},
	} {
		st := openTokens(t)
		for i, job := range tc.reads {
			now := t0.Add(time.Duration(i) * time.Minute)
			st.Clock = func() time.Time { return now }
			run := github.Run{ID: 1, Name: "CI", Event: "push", Created: created, Updated: now, Status: job.Status, Attempt: 1}
			job.ID, job.Name, job.Created = 11, "test", created
			if err := st.UpsertPollRun(t.Context(), "acme/web", run); err != nil {
				t.Fatal(err)
			}
			if err := st.SavePollJobs(t.Context(), "acme/web", run, []github.Job{job}, now); err != nil {
				t.Fatal(err)
			}
		}
		jobs, err := st.QueryJobs(t.Context(), JobQuery{ID: 11})
		if err != nil || len(jobs) != 1 {
			t.Fatalf("%s: %v, %v", tc.name, jobs, err)
		}
		got := -1.0
		if q := jobs[0].QueueS; q != nil {
			got = *q
		}
		if got != tc.want {
			t.Errorf("%s: queue time %v s, want %v", tc.name, got, tc.want)
		}
	}
}

// A run that starts at an unchanged updated_at is stored, and so are the jobs
// read with it (#781).
func TestARunThatStartsAtTheSameTimeIsStored(t *testing.T) {
	st := openTokens(t)
	ctx := t.Context()
	now := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	st.Clock = func() time.Time { return now }
	run := github.Run{ID: 1, Name: "CI", Event: "push", Created: now, Updated: now, Attempt: 1}
	for _, status := range []string{"queued", "in_progress", "queued", "in_progress", "completed", "in_progress"} {
		run.Status = status
		if err := st.UpsertPollRun(ctx, "acme/web", run); err != nil {
			t.Fatal(err)
		}
		if ok, err := st.ConfirmUnchangedRunJobs(ctx, "acme/web", run, now.Add(-time.Minute), now); err != nil || ok {
			t.Fatalf("%s: confirmed without a read: %v, %v", status, ok, err)
		}
		if err := st.SavePollJobs(ctx, "acme/web", run, []github.Job{{ID: 11, Name: "test", Created: now, Status: status}}, now); err != nil {
			t.Fatal(err)
		}
	}
	var got string
	if err := st.DB.QueryRow(`SELECT r.status||' '||j.status FROM runs r JOIN jobs j ON j.run_id=r.id`).Scan(&got); err != nil || got != "completed completed" {
		t.Errorf("run and job %q, %v; want both completed for good", got, err)
	}
	st = openTokens(t)
	run.Status = "queued"
	for _, status := range []string{"queued", "in_progress"} {
		run.Status = status
		if err := st.UpsertPollRun(ctx, "acme/web", run); err != nil {
			t.Fatal(err)
		}
		if err := st.SavePollJobs(ctx, "acme/web", run, []github.Job{{ID: 11, Name: "test", Created: now, Status: status}}, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.DB.QueryRow(`SELECT r.status||' '||j.status FROM runs r JOIN jobs j ON j.run_id=r.id`).Scan(&got); err != nil || got != "in_progress in_progress" {
		t.Errorf("run and job %q, %v; want both in progress", got, err)
	}
}

// A run that was started again and finished between two reads has jobs that no
// read saw since: none counts as waiting, and the run is read again (#781).
func TestARunFinishedInANewAttemptIsReadAgain(t *testing.T) {
	st := openTokens(t)
	ctx := t.Context()
	now := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	st.Clock = func() time.Time { return now }
	if err := st.PutSetting(ctx, SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	run := github.Run{ID: 1, Name: "CI", Event: "push", Created: now, Updated: now, Attempt: 1, Status: "in_progress"}
	if err := st.UpsertPollRun(ctx, "acme/web", run); err != nil {
		t.Fatal(err)
	}
	if err := st.SavePollJobs(ctx, "acme/web", run, []github.Job{{ID: 11, Name: "test", Created: now, Status: "queued"}}, now); err != nil {
		t.Fatal(err)
	}
	if err := st.PutState(ctx, "github_status", api.GitHubStatus{Configured: true, LastSuccessAt: &now}); err != nil {
		t.Fatal(err)
	}
	waiting := func() int {
		t.Helper()
		totals, err := st.OpenJobTotals(ctx, now.Add(-QueueHorizon), now)
		if err != nil {
			t.Fatal(err)
		}
		return totals.Waiting
	}
	if n := waiting(); n != 1 {
		t.Fatalf("before: %d waiting, want 1", n)
	}
	run.Attempt, run.Status, run.Conclusion, run.Updated = 2, "completed", "success", now.Add(time.Minute)
	if err := st.UpsertPollRun(ctx, "acme/web", run); err != nil {
		t.Fatal(err)
	}
	if n := waiting(); n != 0 {
		t.Errorf("finished in attempt 2, its jobs not read: %d waiting, want 0", n)
	}
	if ended, err := st.EndedRuns(ctx, []string{"acme/web"}, 10); err != nil || len(ended) != 1 || ended[0].Run.ID != 1 {
		t.Errorf("runs to read again: %+v, %v; want run 1", ended, err)
	}
}
