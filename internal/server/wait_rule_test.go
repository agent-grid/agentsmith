package server

import (
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/mcp"
)

// Every shape a job can have, and the one rule for which of them are waits
// (#577, SPEC.md §6 "Which waits count"). The card, the trend, Capacity,
// Repos and MCP all give the same set for the same window.
func TestWaitRuleEverywhere(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := t.Context()
	now := s.Now().UTC().Truncate(time.Second)
	if _, err := s.Store.DB.ExecContext(ctx, `INSERT INTO machines(id,display_name,os,created_at,last_seen_at)
		VALUES ('build-1','build-1','linux',?,?)`, now.Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.DB.ExecContext(ctx, `INSERT INTO runners(machine_id,root_hash,name,scope,github_runner_id,listener,busy,first_seen_at,last_seen_at)
		VALUES ('build-1','1','runner-1','acme/web',100,1,0,?,?)`, now.Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	settings.WatchedRepos = []string{"acme/web"}
	if err := s.Store.SaveSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	id := int64(0)
	add := func(ago time.Duration, edit func(j *github.Job, at func(s int) *time.Time)) {
		t.Helper()
		id++
		created := now.Add(-ago)
		j := github.Job{ID: id, Attempt: 1, Name: "test", Created: created, Status: "completed", Conclusion: "success", Labels: []string{"self-hosted", "linux"}}
		edit(&j, func(s int) *time.Time { v := created.Add(time.Duration(s) * time.Second); return &v })
		status := "completed"
		if j.Status != "completed" {
			status = "in_progress"
		}
		seedRun(t, s, "acme/web", github.Run{ID: 100 + id, Name: "CI", Event: "push", Created: created, Updated: created, Status: status, Attempt: j.Attempt}, j)
	}
	type edit = func(j *github.Job, at func(s int) *time.Time)
	started := func(runner int64, name, group string, wait, ran int) edit {
		return func(j *github.Job, at func(int) *time.Time) {
			j.RunnerID, j.RunnerName, j.RunnerGroup, j.Started, j.Completed = &runner, name, group, at(wait), at(wait+ran)
		}
	}
	cancelled := func(wait int, labels ...string) edit {
		return func(j *github.Job, at func(int) *time.Time) {
			j.Conclusion, j.Started, j.Completed, j.Labels = "cancelled", at(0), at(wait), labels
		}
	}
	const day = 24 * time.Hour
	own := []string{"self-hosted", "linux"}

	// In, by when the wait ended: 10, 50, 100, 200, 400, 700, 1200, 1800 s.
	add(2*time.Hour, started(100, "runner-1", "", 10, 60))
	add(20*time.Minute, func(j *github.Job, at func(int) *time.Time) { // still running
		started(100, "runner-1", "", 50, 0)(j, at)
		j.Status, j.Conclusion, j.Completed = "in_progress", "", nil
	})
	add(3*time.Hour, started(200, "temp-1", "external", 100, 600)) // no agent
	add(3*time.Hour, cancelled(200))                               // no labels
	add(3*time.Hour, cancelled(400, own...))
	add(3*time.Hour, func(j *github.Job, at func(int) *time.Time) { // a group's name but no runner
		cancelled(700, own...)(j, at)
		j.RunnerGroup = "external"
	})
	add(day+10*time.Minute, cancelled(1200, own...))                // created before the window
	add(day+20*time.Minute, started(100, "runner-1", "", 1800, 60)) // so was this
	// p95 is at rank 6.65 of 0 to 7; the last four are over 5 minutes.
	const n, over, p50, p95, max = 8, 4, 300.0, 1200 + .65*600, 1800.0
	const mean = (10 + 50 + 100 + 200 + 400 + 700 + 1200 + 1800.0) / n
	cancelledWaiting := api.CancelledWaiting{Count: 4, NotSuperseded: 4}

	// Out.
	add(day+time.Hour, started(100, "runner-1", "", 60, 7200)) // started before the window, ran into it
	add(3*time.Hour, cancelled(0, own...))                     // cancelled at once
	add(3*time.Hour, started(300, "GitHub Actions 1", "GitHub Actions", 900, 60))
	add(3*time.Hour, started(400, "blacksmith-4vcpu-1", "Default", 1000, 60))
	add(3*time.Hour, cancelled(1000, "ubuntu-latest"))
	add(3*time.Hour, cancelled(1000, "blacksmith-4vcpu"))
	add(30*time.Minute, func(j *github.Job, at func(int) *time.Time) { j.Status, j.Conclusion = "queued", "" })
	add(time.Hour, func(j *github.Job, at func(int) *time.Time) { // a re-run copy
		started(100, "runner-1", "", -3600, 60)(j, at)
		j.Attempt = 2
	})
	add(3*time.Hour, func(j *github.Job, at func(int) *time.Time) {
		started(100, "runner-1", "", 1000, 60)(j, at)
		j.Conclusion = "skipped"
	})
	add(3*time.Hour, func(j *github.Job, at func(int) *time.Time) { // never got a runner, not cancelled
		cancelled(1000, own...)(j, at)
		j.Conclusion = "failure"
	})

	request := jobEndpointRequests(t, s)
	var ov api.Overview
	decodeEndpoint(t, request("/api/ui/overview?window=24h"), &ov)
	j := ov.Jobs
	if j.QueueJobs != n || j.QueueOver5m != over || !near(*j.QueueOver5mPct, 50) || !near(*j.QueueP50S, p50) || !near(*j.QueueP95S, p95) || !near(*j.QueueMeanS, mean) {
		t.Errorf("card: %d waits, %d over 5 minutes (%v), p50 %v p95 %v mean %v", j.QueueJobs, j.QueueOver5m, *j.QueueOver5mPct, *j.QueueP50S, *j.QueueP95S, *j.QueueMeanS)
	}
	if j.CancelledWaiting != cancelledWaiting {
		t.Errorf("card: cancelled waiting %+v", j.CancelledWaiting)
	}
	// Jobs, minutes and durations stay the fleet jobs created in the window;
	// the running one is a job without a duration. Hosted stays apart.
	if j.Count != 2 || !near(j.Minutes, 1) || *j.DurationMaxS != 60 || !near(ov.HostedMinutes, 1) || !near(ov.OtherMinutes, 11) {
		t.Errorf("jobs: count %d minutes %v longest %v hosted %v other %v", j.Count, j.Minutes, *j.DurationMaxS, ov.HostedMinutes, ov.OtherMinutes)
	}
	if ov.Live.Waiting != 1 {
		t.Errorf("waiting now %d, want the queued job", ov.Live.Waiting)
	}

	// 14 days also hold the wait that ended before the last 24 hours.
	decodeEndpoint(t, request("/api/ui/overview?window=14d"), &ov)
	trend, trendOver := 0, 0
	for _, d := range ov.QueueTrend {
		trend, trendOver = trend+d.N, trendOver+d.Over5m
	}
	if trend != n+1 || trend != ov.Jobs.QueueJobs || trendOver != over {
		t.Errorf("trend: %d waits, %d over 5 minutes; its card has %d", trend, trendOver, ov.Jobs.QueueJobs)
	}

	var c api.Capacity
	decodeEndpoint(t, request("/api/ui/capacity?window=24h&repos=acme/web"), &c)
	rows := 0
	for _, q := range c.QueueByLabels {
		rows += q.Jobs
		if len(q.Labels) == 0 && (q.Jobs != 1 || *q.QueueP50S != 200) {
			t.Errorf("capacity, no labels: %+v", q)
		}
	}
	if rows != n || len(c.QueueByLabels) != 2 {
		t.Errorf("capacity: %d waits in %d label sets, want %d in 2", rows, len(c.QueueByLabels), n)
	}
	var repos api.List[api.RepoRollup]
	decodeEndpoint(t, request("/api/ui/repos?window=24h"), &repos)
	for _, r := range repos.Items {
		if r.Repo == "acme/web" && (r.Stats.QueueP95S == nil || !near(*r.Stats.QueueP95S, p95) || !near(*r.Workflows[0].Jobs[0].Stats.QueueP95S, p95)) {
			t.Errorf("repos: %+v", r.Stats)
		}
	}

	qt := structured(t, callTool(t, s, "queue_times", map[string]any{"window": "24h", "group_by": "machine"}))
	all, prev := qt["overall"].(map[string]any), qt["previous"].(map[string]any)
	if all["n"] != float64(n) || all["over_5m"] != float64(over) || all["over_5m_pct"] != float64(50) || all["p50_s"] != p50 || all["p95_s"] != p95 || all["max_s"] != max {
		t.Errorf("queue_times overall %+v", all)
	}
	if prev["n"] != float64(1) || prev["p50_s"] != float64(60) {
		t.Errorf("queue_times previous %+v, want the wait that ended before the window", prev)
	}
	if qt["queued_now"] != float64(1) {
		t.Errorf("queued_now %v", qt["queued_now"])
	}
	groups := map[any]any{}
	for _, g := range items(qt, "groups") {
		groups[g.(map[string]any)["key"]] = g.(map[string]any)["n"]
	}
	if len(groups) != 3 || groups["build-1"] != float64(3) || groups["own-no-agent"] != float64(1) || groups["not_started"] != float64(4) {
		t.Errorf("queue_times by machine %+v", groups)
	}
}

// The edges of a window: both ends are in it, a job created at its start is
// read once, and midnight belongs to one day.
func TestWaitWindowEdges(t *testing.T) {
	s := jobTestServer(t, false)
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return at }
	from, midnight := at.Add(-14*24*time.Hour), time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	for i, j := range []struct {
		started time.Time
		wait    int
	}{
		{from.Add(10 * time.Second), 10}, // created exactly at the start
		{from, 60},                       // taken exactly at the start
		{from.Add(-time.Second), 60},     // a second earlier: the window before
		{at, 60},                         // taken exactly at the end
		{at.Add(time.Second), 60},        // after it
		{midnight.Add(-time.Second), 59},
		{midnight, 60},
	} {
		if _, err := s.Store.DB.Exec(`INSERT INTO jobs(id,run_id,repo,workflow_name,name,status,conclusion,created_at,started_at,completed_at,ran_on,runner_name,labels_json)
			VALUES (?,?,'acme/web','CI','test','completed','success',?,?,?,'fleet','build-1-r1','["self-hosted"]')`,
			i+1, i+1, j.started.Unix()-int64(j.wait), j.started.Unix(), j.started.Unix()+60); err != nil {
			t.Fatal(err)
		}
	}
	ov, err := s.computeOverview(t.Context(), "14d", overviewWindows["14d"])
	if err != nil {
		t.Fatal(err)
	}
	days, n := map[string]int{}, 0
	for _, d := range ov.QueueTrend {
		days[d.Day], n = d.N, n+d.N
	}
	if ov.Jobs.QueueJobs != 5 || n != 5 {
		t.Errorf("%d waits on the card, %d in the trend, want 5 in both", ov.Jobs.QueueJobs, n)
	}
	if days["2026-11-17"] != 2 || days["2026-11-19"] != 1 || days["2026-11-20"] != 1 || days["2026-12-01"] != 1 {
		t.Errorf("waits by day %v", days)
	}
	qt := structured(t, callTool(t, s, "queue_times", map[string]any{"window": "14d"}))
	if a, b := qt["overall"].(map[string]any)["n"], qt["previous"].(map[string]any)["n"]; a != float64(5) || b != float64(1) {
		t.Errorf("queue_times: %v now and %v before, want 5 and 1", a, b)
	}
	repos := items(structured(t, callTool(t, s, "list_repos", map[string]any{"window": "14d"})), "items")
	if len(repos) != 1 || repos[0].(map[string]any)["queue_p95_s"] != float64(60) {
		t.Errorf("list_repos %+v, want a queue p95 of 60 s", repos)
	}
}

// Waits of jobs created before the window follow the same repo and workflow
// filters as its own jobs, are in the hour they ended, and raise Capacity's
// queue hint.
func TestEarlierWaitsFilteredAndGrouped(t *testing.T) {
	s := jobTestServer(t, false)
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return at }
	settings, err := s.Store.Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	settings.WatchedRepos = []string{"acme/api", "acme/web"}
	if err := s.Store.SaveSettings(t.Context(), settings); err != nil {
		t.Fatal(err)
	}
	// All created before 12:00 the day before, and taken at 12:05.
	started := at.Add(-24*time.Hour + 5*time.Minute).Unix()
	const long = 3 * 86400 // created before queue_times' previous window too
	for i, j := range []struct {
		repo, workflow string
		wait           int64
	}{{"acme/web", "CI", 900}, {"acme/web", "Deploy", long}, {"acme/api", "CI", long}} {
		if _, err := s.Store.DB.Exec(`INSERT INTO jobs(id,run_id,repo,workflow_name,name,status,conclusion,created_at,started_at,completed_at,ran_on,runner_name,labels_json)
			VALUES (?,?,?,?,'test','completed','success',?,?,?,'fleet','build-1-r1','["self-hosted"]')`,
			i+1, i+1, j.repo, j.workflow, started-j.wait, started, started+60); err != nil {
			t.Fatal(err)
		}
	}
	const webP95 = 900 + .95*(long-900.0)
	request := jobEndpointRequests(t, s)
	var ov api.Overview
	decodeEndpoint(t, request("/api/ui/overview?window=24h&repos=acme/web"), &ov)
	if ov.Jobs.QueueJobs != 2 || ov.Jobs.QueueP95S == nil || !near(*ov.Jobs.QueueP95S, webP95) {
		t.Errorf("card for acme/web: %d waits, p95 %v, want its own 2", ov.Jobs.QueueJobs, ov.Jobs.QueueP95S)
	}
	for _, c := range []struct {
		args map[string]any
		want float64
	}{
		{map[string]any{}, 3},
		{map[string]any{"repos": []string{"acme/web"}}, 2},
		{map[string]any{"repo": "acme/web"}, 2},
		{map[string]any{"repo": "acme/web", "workflow": "CI"}, 1},
	} {
		c.args["window"], c.args["group_by"] = "24h", "hour"
		qt := structured(t, callTool(t, s, "queue_times", c.args))
		groups := items(qt, "groups")
		if n := qt["overall"].(map[string]any)["n"]; n != c.want {
			t.Errorf("queue_times %v: %v waits, want %v", c.args, n, c.want)
		}
		if len(groups) != 1 || groups[0].(map[string]any)["key"] != "12" {
			t.Errorf("queue_times %v by hour: %v, want hour 12 only", c.args, groups)
		}
	}
	repos := items(structured(t, callTool(t, s, "list_repos", map[string]any{"window": "24h", "repos": []string{"acme/web"}})), "items")
	if len(repos) != 1 || repos[0].(map[string]any)["queue_p95_s"] != webP95 {
		t.Errorf("list_repos %v, want a queue p95 of %v", repos, webP95)
	}
	var c api.Capacity
	decodeEndpoint(t, request("/api/ui/capacity?window=24h"), &c)
	if !slices.ContainsFunc(c.Hints, func(h api.Hint) bool { return hintCode(h.Text).Code == mcp.HintQueueOver120 }) {
		t.Errorf("capacity hints %+v, want the queue hint", c.Hints)
	}
}
