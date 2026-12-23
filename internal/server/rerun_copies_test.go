package server

import (
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/analytics"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

// rerunCopyFixture stores one run of acme/web re-run with "Re-run failed
// jobs" (SPEC.md §6 "Re-run copies"). Attempt 1: Test (fleet, passed, 120 s,
// queue 30 s), Lint (on a runner without an agent, passed, 60 s,
// queue 20 s) and E2E (fleet, failed, 300 s, queue 40 s). Attempt 2, created
// 30 minutes later: GitHub's copies of Test (job 11) and Lint (job 12), with
// the first attempt's runner, start and completion, and E2E (job 13), which
// really ran again (fleet, passed, 200 s, queue 10 s).
func rerunCopyFixture(t *testing.T) (*Server, time.Time) {
	t.Helper()
	s := jobTestServer(t, true)
	ctx := t.Context()
	now := s.Now()
	if _, err := s.Store.DB.ExecContext(ctx, `INSERT INTO machines(id,display_name,os,created_at,last_seen_at)
		VALUES ('build-1','build-1','linux',?,?)`, now.Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.DB.ExecContext(ctx, `INSERT INTO runners(machine_id,root_hash,name,scope,github_runner_id,listener,busy,first_seen_at,last_seen_at)
		VALUES ('build-1','1','runner-1','acme/web',100,1,0,?,?)`, now.Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	fleet, outside := int64(100), int64(200)
	at := func(t time.Time, s int) *time.Time { v := t.Add(time.Duration(s) * time.Second); return &v }
	c1 := now.Add(-50 * time.Minute)
	c2 := c1.Add(30 * time.Minute)
	test := github.Job{ID: 1, Name: "Test", Created: c1, Status: "completed", Conclusion: "success", RunnerID: &fleet,
		RunnerName: "runner-1", Started: at(c1, 30), Completed: at(c1, 150)}
	lint := github.Job{ID: 2, Name: "Lint", Created: c1, Status: "completed", Conclusion: "success", RunnerID: &outside,
		RunnerName: "temp-1", RunnerGroup: "external", Started: at(c1, 20), Completed: at(c1, 80)}
	e2e := github.Job{ID: 3, Name: "E2E", Created: c1, Status: "completed", Conclusion: "failure", RunnerID: &fleet,
		RunnerName: "runner-1", Started: at(c1, 40), Completed: at(c1, 340)}
	copyOf := func(j github.Job, id int64) github.Job {
		j.ID, j.Created, j.Attempt = id, c2, 2
		return j
	}
	rerun := github.Job{ID: 13, Attempt: 2, Name: "E2E", Created: c2, Status: "completed", Conclusion: "success", RunnerID: &fleet,
		RunnerName: "runner-1", Started: at(c2, 10), Completed: at(c2, 210)}
	for _, attempt := range []struct {
		n       int
		created time.Time
		jobs    []github.Job
	}{{1, c1, []github.Job{test, lint, e2e}}, {2, c2, []github.Job{copyOf(test, 11), copyOf(lint, 12), rerun}}} {
		run := github.Run{ID: 10, Name: "Checks", Branch: "main", Event: "pull_request", Created: c1, Updated: attempt.created.Add(5 * time.Minute),
			Status: "completed", Conclusion: "success", Attempt: attempt.n}
		if err := s.Store.UpsertPollRun(ctx, "acme/web", run); err != nil {
			t.Fatal(err)
		}
		if err := s.Store.SavePollJobs(ctx, "acme/web", run, attempt.jobs, now); err != nil {
			t.Fatal(err)
		}
	}
	return s, now
}

// A copied job counts once: in minutes, counts, durations and queue times,
// on the fleet and outside it. The re-run that ran again counts as its own
// job. The Jobs list still shows the copies, marked.
func TestRerunCopiesCountOnce(t *testing.T) {
	s, now := rerunCopyFixture(t)
	ctx := t.Context()
	request := jobEndpointRequests(t, s)

	// Jobs list: all six, the two copies marked.
	var page api.List[api.Job]
	decodeEndpoint(t, request("/api/ui/jobs?window=24h"), &page)
	copied := map[int64]bool{}
	for _, j := range page.Items {
		copied[j.ID] = j.Copied
	}
	want := map[int64]bool{1: false, 2: false, 3: false, 11: true, 12: true, 13: false}
	if len(copied) != len(want) {
		t.Fatalf("jobs list = %v, want %v", copied, want)
	}
	for id, c := range want {
		if copied[id] != c {
			t.Errorf("job %d copied = %v, want %v", id, copied[id], c)
		}
	}

	// Overview: fleet jobs Test, E2E and its re-run; Lint outside, once. All
	// four waited for one of your own runners: 10, 20, 30 and 40 s.
	var ov api.Overview
	decodeEndpoint(t, request("/api/ui/overview?window=1h"), &ov)
	j := ov.Jobs
	if j.Count != 3 || j.SuccessPct == nil || math.Abs(*j.SuccessPct-200.0/3) > 1e-9 || !near(j.Minutes, 620.0/60) {
		t.Errorf("jobs = count %d success %v minutes %v, want 3, 66.7%%, %v", j.Count, j.SuccessPct, j.Minutes, 620.0/60)
	}
	if j.DurationMeanS == nil || !near(*j.DurationMeanS, 620.0/3) || j.DurationP50S == nil || *j.DurationP50S != 200 {
		t.Errorf("durations = mean %v p50 %v, want %v and 200", j.DurationMeanS, j.DurationP50S, 620.0/3)
	}
	// p95 and p99 over 120, 200 and 300 s; with the Test copy (120 s) they
	// would be 285 and 297.
	if j.DurationP95S == nil || !near(*j.DurationP95S, 290) || j.DurationP99S == nil || !near(*j.DurationP99S, 298) {
		t.Errorf("duration p95 %v p99 %v, want 290 and 298", j.DurationP95S, j.DurationP99S)
	}
	if j.QueueP50S == nil || *j.QueueP50S != 25 || j.QueueJobs != 4 || j.QueueP99S == nil || *j.QueueP99S > 40 {
		t.Errorf("queue = p50 %v p99 %v, want 25 and at most 40", j.QueueP50S, j.QueueP99S)
	}
	if rm := ov.RunnerMinutes; !near(rm.Fleet, 620.0/60) || !near(rm.Outside, 1) || !near(rm.Total, 680.0/60) {
		t.Errorf("runner_minutes = %+v, want fleet %v outside 1", rm, 620.0/60)
	}
	if !near(ov.OtherMinutes, 1) || ov.HostedMinutes != 0 {
		t.Errorf("other minutes %v hosted %v, want 1 and 0", ov.OtherMinutes, ov.HostedMinutes)
	}
	if len(ov.Providers) != 1 || ov.Providers[0].Provider != api.ProviderOwnNoAgent || ov.Providers[0].Jobs != 1 || !near(ov.Providers[0].Minutes, 1) {
		t.Errorf("providers = %+v, want one job of 1 min on an own runner without an agent", ov.Providers)
	}
	started := 0
	for _, p := range ov.Timeseries {
		started += p.JobsStarted
	}
	if started != 4 {
		t.Errorf("jobs started in the series = %d, want 4", started)
	}
	for _, r := range ov.Recent {
		if r.Copied {
			t.Errorf("recent jobs list a copy: %d", r.ID)
		}
	}

	// Repos and Benchmarks.
	var repos api.List[api.RepoRollup]
	decodeEndpoint(t, request("/api/ui/repos?window=24h"), &repos)
	for _, r := range repos.Items {
		if r.Repo == "acme/web" && (r.Stats.Jobs != 4 || !near(r.Stats.Minutes, 680.0/60)) {
			t.Errorf("repo stats = %+v, want 4 jobs and %v min", r.Stats, 680.0/60)
		}
	}
	// queue_trend (14 days and more): the fleet jobs started are Test, E2E and
	// its re-run, and Lint waited too; the copies neither start nor wait again.
	var ov14 api.Overview
	decodeEndpoint(t, request("/api/ui/overview?window=14d"), &ov14)
	n, startedDays := 0, 0
	for _, d := range ov14.QueueTrend {
		n += d.N
		startedDays += d.JobsStarted
	}
	if n != 4 || startedDays != 3 {
		t.Errorf("queue_trend n %d, jobs_started %d; want 4 and 3", n, startedDays)
	}
	all := s.mustQuery(t, store.JobQuery{From: now.Add(-time.Hour), To: now, IncludeCopies: true})
	// Benchmarks, handed the copies: two more passing runs of Test on
	// build-1 make three real ones (enough for a cell); the copy of Test
	// would make a fourth.
	bench := slices.Clone(all)
	for _, j := range all {
		if j.ID == 1 {
			for _, id := range []int64{21, 22} {
				extra := j
				extra.ID = id
				bench = append(bench, extra)
			}
		}
	}
	b := analytics.Benchmarks(bench, "24h", "", "")
	if len(b.Options) != 1 || b.Options[0].Jobs != 6 {
		t.Errorf("benchmark options = %+v, want one workflow with 6 jobs (not the 2 copies)", b.Options)
	}
	if cell, ok := benchCell(b, "Test", "build-1"); !ok || cell.N != 3 {
		t.Errorf("benchmark Test on build-1 = %+v, want n 3", cell)
	}
	if len(all) != 6 {
		t.Fatalf("store has %d jobs, want 6", len(all))
	}
	if got := s.mustQuery(t, store.JobQuery{From: now.Add(-time.Hour), To: now}); len(got) != 4 {
		t.Errorf("statistics population = %d jobs, want 4", len(got))
	}
	// Even handed the copies, the analytics leave them out (api.Job.Counted).
	if r := analytics.Repos(all, nil, nil); len(r) != 1 || r[0].Stats.Jobs != 4 || !near(r[0].Stats.Minutes, 680.0/60) {
		t.Errorf("rollup over every job = %+v, want 4 jobs", r)
	}
	var pop analytics.Population
	for _, j := range all {
		pop.Add(j.Job)
	}
	if pop.Count != 4 || len(pop.Durations) != 4 {
		t.Errorf("population over every job = %d jobs, %d durations; want 4 each", pop.Count, len(pop.Durations))
	}

	// Machine page and the store's own counts.
	_, stats, err := s.machineJobHistory(ctx, "build-1", now.Add(-time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Started != 3 || stats.Timed != 3 || stats.DurationMeanS == nil || !near(*stats.DurationMeanS, 620.0/3) {
		t.Errorf("machine stats = %+v, want 3 started and timed, mean %v", stats, 620.0/3)
	}
	if n, err := s.Store.JobsStartedSince(ctx, "build-1", now.Add(-time.Hour)); err != nil || n != 3 {
		t.Errorf("jobs started since = %d, %v; want 3", n, err)
	}
	days, err := s.Store.FleetStartsByDay(ctx, now.Add(-24*time.Hour), now.Add(-time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	if total := days[0] + days[1]; total != 3 {
		t.Errorf("fleet starts by day = %v, want 3 in all", days)
	}

	// MCP: fleet_summary counts once; list_jobs leaves copies out; get_job
	// of a copy marks it.
	sum := structured(t, callTool(t, s, "fleet_summary", map[string]any{"window": "24h"}))
	if n := sum["jobs"].(map[string]any)["count"]; n != 3.0 {
		t.Errorf("fleet_summary jobs.count = %v, want 3", n)
	}
	if p99 := sum["jobs"].(map[string]any)["duration_p99_s"]; p99 != 298.0 {
		t.Errorf("fleet_summary jobs.duration_p99_s = %v, want 298", p99)
	}
	list := structured(t, callTool(t, s, "list_jobs", map[string]any{"window": "24h"}))
	if items := list["items"].([]any); len(items) != 4 {
		t.Errorf("list_jobs = %d items, want 4", len(items))
	}
	job := structured(t, callTool(t, s, "get_job", map[string]any{"job_id": 11}))
	if row := job["job"].(map[string]any); row["copied"] != true {
		t.Errorf("get_job copy = %v, want copied", row)
	}
	job = structured(t, callTool(t, s, "get_job", map[string]any{"job_id": 13}))
	if row := job["job"].(map[string]any); row["copied"] != nil {
		t.Errorf("get_job re-run = %v, want no copied", row)
	}
}

func benchCell(b api.Benchmarks, job, machine string) (api.BenchmarkCell, bool) {
	for _, r := range b.Rows {
		if r.Job == job {
			c, ok := r.Cells[machine]
			return c, ok
		}
	}
	return api.BenchmarkCell{}, false
}

func (s *Server) mustQuery(t *testing.T, q store.JobQuery) []store.JobRecord {
	t.Helper()
	jobs, err := s.Store.QueryJobs(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	return jobs
}

// Copies don't weigh in the busiest job a repo's setup suggests. A third
// attempt copies Test and Lint again: with copies they would have 3 rows
// each against E2E's 2; without them E2E (2 runs) beats Test and Lint (1).
func TestRerunCopiesBusiestJob(t *testing.T) {
	s, now := rerunCopyFixture(t)
	ctx := t.Context()
	c1 := now.Add(-50 * time.Minute)
	c3 := c1.Add(40 * time.Minute)
	at := func(s int) *time.Time { v := c1.Add(time.Duration(s) * time.Second); return &v }
	fleet := int64(100)
	run := github.Run{ID: 10, Name: "Checks", Branch: "main", Event: "pull_request", Created: c1, Updated: c3.Add(5 * time.Minute),
		Status: "completed", Conclusion: "success", Attempt: 3}
	jobs := []github.Job{
		{ID: 21, Attempt: 3, Name: "Test", Created: c3, Status: "completed", Conclusion: "success", RunnerID: &fleet,
			RunnerName: "runner-1", Started: at(30), Completed: at(150)},
		{ID: 22, Attempt: 3, Name: "Lint", Created: c3, Status: "completed", Conclusion: "success", RunnerID: &fleet,
			RunnerName: "runner-1", Started: at(20), Completed: at(80)},
	}
	if err := s.Store.UpsertPollRun(ctx, "acme/web", run); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.SavePollJobs(ctx, "acme/web", run, jobs, now); err != nil {
		t.Fatal(err)
	}
	b, err := s.Store.BusiestJob(ctx, "acme/web", now.Add(-24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if b == nil || b.Workflow != "Checks" || b.Job != "E2E" {
		t.Fatalf("busiest = %+v, want Checks / E2E", b)
	}
}

// A first-attempt job whose started_at GitHub reports before its created_at
// (clock skew) is not a copy: it is counted and not marked. The attempt-2
// copies of the fixture stay excluded and marked.
func TestRerunCopyNeedsLaterAttempt(t *testing.T) {
	s, now := rerunCopyFixture(t)
	ctx := t.Context()
	request := jobEndpointRequests(t, s)
	c := now.Add(-10 * time.Minute)
	started, completed := c.Add(-2*time.Second), c.Add(58*time.Second)
	fleet := int64(100)
	run := github.Run{ID: 30, Name: "Checks", Branch: "main", Event: "push", Created: c, Updated: c.Add(2 * time.Minute),
		Status: "completed", Conclusion: "success", Attempt: 1}
	skewed := github.Job{ID: 31, Attempt: 1, Name: "Build", Created: c, Status: "completed", Conclusion: "success",
		RunnerID: &fleet, RunnerName: "runner-1", Started: &started, Completed: &completed}
	if err := s.Store.UpsertPollRun(ctx, "acme/web", run); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.SavePollJobs(ctx, "acme/web", run, []github.Job{skewed}, now); err != nil {
		t.Fatal(err)
	}

	var page api.List[api.Job]
	decodeEndpoint(t, request("/api/ui/jobs?window=24h"), &page)
	copied := map[int64]bool{}
	for _, j := range page.Items {
		copied[j.ID] = j.Copied
	}
	if c, ok := copied[31]; !ok || c {
		t.Errorf("first-attempt job 31: listed %v copied %v, want listed and not copied", ok, c)
	}
	if !copied[11] || !copied[12] {
		t.Errorf("attempt-2 copies 11 and 12 copied = %v and %v, want both", copied[11], copied[12])
	}

	// Fleet jobs: Test, E2E, its re-run and Build; never the copies.
	var ov api.Overview
	decodeEndpoint(t, request("/api/ui/overview?window=1h"), &ov)
	if j := ov.Jobs; j.Count != 4 || !near(j.Minutes, 680.0/60) {
		t.Errorf("jobs = count %d minutes %v, want 4 and %v", j.Count, j.Minutes, 680.0/60)
	}
}

// The busiest job's labels and run link come from its latest real run, not
// from a newer copy. Run 40 ran Deploy first; run 50 ran it later with new
// labels; then run 40 was re-run, copying the old Deploy as the newest row.
func TestRerunCopiesBusiestJobLatestRun(t *testing.T) {
	s := jobTestServer(t, true)
	ctx := t.Context()
	now := s.Now()
	at := func(t time.Time, s int) *time.Time { v := t.Add(time.Duration(s) * time.Second); return &v }
	cA, cB, cCopy := now.Add(-3*time.Hour), now.Add(-2*time.Hour), now.Add(-1*time.Hour)
	deploy := func(id int64, attempt int, created time.Time, started time.Time, labels []string) github.Job {
		return github.Job{ID: id, Attempt: attempt, Name: "Deploy", Created: created, Status: "completed", Conclusion: "success",
			Labels: labels, Started: at(started, 10), Completed: at(started, 70)}
	}
	for _, r := range []struct {
		id      int64
		attempt int
		updated time.Time
		job     github.Job
	}{
		{40, 1, cA, deploy(41, 1, cA, cA, []string{"self-hosted", "old"})},
		{50, 1, cB, deploy(51, 1, cB, cB, []string{"self-hosted", "new"})},
		{40, 2, cCopy, deploy(42, 2, cCopy, cA, []string{"self-hosted", "old"})},
	} {
		run := github.Run{ID: r.id, Name: "Ship", Branch: "main", Event: "push", Created: r.updated, Updated: r.updated.Add(5 * time.Minute),
			Status: "completed", Conclusion: "success", Attempt: r.attempt, URL: fmt.Sprintf("https://github.com/acme/web/actions/runs/%d", r.id)}
		if err := s.Store.UpsertPollRun(ctx, "acme/web", run); err != nil {
			t.Fatal(err)
		}
		if err := s.Store.SavePollJobs(ctx, "acme/web", run, []github.Job{r.job}, now); err != nil {
			t.Fatal(err)
		}
	}
	b, err := s.Store.BusiestJob(ctx, "acme/web", now.Add(-24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if b == nil || b.Job != "Deploy" || b.URL != "https://github.com/acme/web/actions/runs/50" || !slices.Equal(b.Labels, []string{"self-hosted", "new"}) {
		t.Fatalf("busiest = %+v, want Deploy from run 50 with labels [self-hosted new]", b)
	}
}

// A skipped job never held a runner, so it doesn't weigh in the busiest job
// either. report-failure is skipped in each of four runs; test runs in only
// three of them but never skipped. With skipped rows report-failure (4 rows)
// would beat test (3); counted, test wins.
func TestBusiestJobSkipsSkipped(t *testing.T) {
	s := jobTestServer(t, true)
	ctx := t.Context()
	now := s.Now()
	at := func(t time.Time, s int) *time.Time { v := t.Add(time.Duration(s) * time.Second); return &v }
	for i := range 4 {
		c := now.Add(-time.Duration(4-i) * time.Hour)
		run := github.Run{ID: int64(60 + i), Name: "CI", Branch: "main", Event: "pull_request", Created: c, Updated: c.Add(5 * time.Minute),
			Status: "completed", Conclusion: "success", Attempt: 1}
		jobs := []github.Job{{ID: int64(600 + 10*i), Attempt: 1, Name: "report-failure", Created: c, Status: "completed",
			Conclusion: "skipped", Started: at(c, 0), Completed: at(c, 0)}}
		if i > 0 {
			jobs = append(jobs, github.Job{ID: int64(601 + 10*i), Attempt: 1, Name: "test", Created: c, Status: "completed",
				Conclusion: "success", Labels: []string{"self-hosted"}, Started: at(c, 10), Completed: at(c, 70)})
		}
		if err := s.Store.UpsertPollRun(ctx, "acme/web", run); err != nil {
			t.Fatal(err)
		}
		if err := s.Store.SavePollJobs(ctx, "acme/web", run, jobs, now); err != nil {
			t.Fatal(err)
		}
	}
	b, err := s.Store.BusiestJob(ctx, "acme/web", now.Add(-24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if b == nil || b.Workflow != "CI" || b.Job != "test" {
		t.Fatalf("busiest = %+v, want CI / test", b)
	}
}
