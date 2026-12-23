package server

import (
	"fmt"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/mcp"
)

// Jobs that ended without ever getting a runner (#559) ran 0 minutes and have
// no duration. The cancelled ones count in every queue time with the whole
// time they waited, those with another conclusion in none: Overview, Repos,
// Capacity and MCP agree. Those cancelled are also
// counted apart, split by whether a newer run took their run's place.
func TestNeverStartedJobsEverywhere(t *testing.T) {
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
	runner := int64(100)
	labels := []string{"self-hosted", "linux"}
	// ran: a fleet job. waited: cancelled (or failed) after wait seconds
	// without a runner, as GitHub sends it.
	ran := func(id int64, created time.Time, conclusion string, queue, duration int) github.Job {
		st := created.Add(time.Duration(queue) * time.Second)
		done := st.Add(time.Duration(duration) * time.Second)
		return github.Job{ID: id, Name: "test", Created: created, Started: &st, Completed: &done, Status: "completed", Conclusion: conclusion,
			RunnerID: &runner, RunnerName: "runner-1", Labels: labels}
	}
	waited := func(id int64, created time.Time, conclusion string, wait int, labels ...string) github.Job {
		none, done := int64(0), created.Add(time.Duration(wait)*time.Second)
		return github.Job{ID: id, Name: "test", Created: created, Started: &created, Completed: &done, Status: "completed", Conclusion: conclusion,
			RunnerID: &none, Labels: labels}
	}
	run := func(id int64, branch, sha string, created time.Time, updated int, jobs ...github.Job) {
		t.Helper()
		seedRun(t, s, "acme/web", github.Run{ID: id, WorkflowID: new(int64(7)), Name: "CI", Event: "push", Branch: branch, SHA: sha, Created: created,
			Updated: created.Add(time.Duration(updated) * time.Second), Status: "completed", Conclusion: "cancelled", Attempt: 1}, jobs...)
	}
	a, b, c := now.Add(-3*time.Hour), now.Add(-2*time.Hour), now.Add(-90*time.Minute)
	run(100, "feat/a", "aaa", a, 601, ran(1, a, "success", 30, 60), waited(2, a, "cancelled", 600, labels...))
	run(101, "feat/a", "bbb", a.Add(599*time.Second), 200, ran(3, a.Add(599*time.Second), "success", 10, 120)) // superseded 100
	run(102, "feat/b", "ccc", b, 301, waited(4, b, "cancelled", 300, labels...))
	run(103, "feat/b", "ccc", b.Add(299*time.Second), 1) // the same commit again: superseded too
	run(104, "feat/c", "ddd", c, 901,
		waited(5, c, "cancelled", 400, labels...), // by hand: no newer run
		ran(6, c, "cancelled", 20, 40),            // cancelled while it ran: as before
		waited(7, c, "failure", 200, labels...),   // failed before it got a runner: no wait
		waited(8, c, "cancelled", 0, labels...),   // cancelled the second it was created: never waited
		waited(9, c, "cancelled", 900, "ubuntu-latest"))
	request := jobEndpointRequests(t, s)

	var ov api.Overview
	decodeEndpoint(t, request("/api/ui/overview?window=24h"), &ov)
	// Fleet waits: 10, 20, 30, 300, 400, 600.
	j := ov.Jobs
	if j.Count != 3 || !near(j.Minutes, 220.0/60) || j.DurationMeanS == nil || !near(*j.DurationMeanS, 220.0/3) || j.DurationP50S == nil || *j.DurationP50S != 60 {
		t.Errorf("jobs: count %d minutes %v durations %v %v, want the 3 that ran", j.Count, j.Minutes, j.DurationMeanS, j.DurationP50S)
	}
	if j.QueueP50S == nil || *j.QueueP50S != 165 || j.QueueP95S == nil || !near(*j.QueueP95S, 550) || !near(*j.QueueMeanS, 1360.0/6) {
		t.Errorf("queue: p50 %v p95 %v mean %v, want 165, 550, %v", j.QueueP50S, j.QueueP95S, j.QueueMeanS, 1360.0/6)
	}
	if want := (api.CancelledWaiting{Count: 3, Superseded: 2, NotSuperseded: 1}); j.CancelledWaiting != want {
		t.Errorf("cancelled waiting %+v, want %+v", j.CancelledWaiting, want)
	}
	if j.QueueJobs != 6 || j.QueueOver5m != 2 || j.QueueOver5mPct == nil || !near(*j.QueueOver5mPct, 200.0/6) || j.DurationMaxS == nil || *j.DurationMaxS != 120 {
		t.Errorf("over 5 minutes: %d of %d, %v; longest %v, want 2 of 6 (300 s is not over) and 120", j.QueueOver5m, j.QueueJobs, j.QueueOver5mPct, j.DurationMaxS)
	}
	if !near(ov.RunnerMinutes.Total, 220.0/60) || len(ov.Providers) != 0 {
		t.Errorf("runner minutes %+v providers %+v", ov.RunnerMinutes, ov.Providers)
	}
	started := 0
	for _, p := range ov.Timeseries {
		started += p.JobsStarted
	}
	if started != 3 {
		t.Errorf("%d jobs started in the series, want 3", started)
	}
	decodeEndpoint(t, request("/api/ui/overview?window=14d"), &ov)
	n, days, over := 0, 0, 0
	for _, d := range ov.QueueTrend {
		n, days, over = n+d.N, days+d.JobsStarted, over+d.Over5m
		if (d.Over5mPct == nil) != (d.N == 0) {
			t.Errorf("queue trend %s: share %v of %d", d.Day, d.Over5mPct, d.N)
		}
	}
	if n != 6 || days != 3 || over != 2 {
		t.Errorf("queue trend: %d waits, %d starts, %d over 5 minutes, want 6, 3 and 2", n, days, over)
	}

	var repos api.List[api.RepoRollup]
	decodeEndpoint(t, request("/api/ui/repos?window=24h"), &repos)
	for _, r := range repos.Items {
		if r.Repo == "acme/web" && (!near(r.Stats.Minutes, 220.0/60) || r.Stats.QueueP95S == nil || !near(*r.Stats.QueueP95S, 550)) {
			t.Errorf("repo stats %+v", r.Stats) // the Overview's waits: without the hosted job's 900 s
		}
	}
	var cap api.Capacity
	decodeEndpoint(t, request("/api/ui/capacity?window=24h"), &cap)
	if cap.JobsStarted != 3 || cap.Demand == nil || cap.Demand.Jobs != 3 || !near(cap.Fleet.RunnerMinutesPerDay, 220.0/60) {
		t.Errorf("capacity: started %d demand %+v minutes %v", cap.JobsStarted, cap.Demand, cap.Fleet.RunnerMinutesPerDay)
	}

	text := func(v any) string { return fmt.Sprint(v) }
	jobs := structured(t, callTool(t, s, "fleet_summary", map[string]any{"window": "24h"}))["jobs"].(map[string]any)
	if jobs["queue_jobs"] != float64(6) || jobs["queue_over_5m"] != float64(2) || jobs["queue_over_5m_pct"] != 33.3 || jobs["duration_max_s"] != float64(120) ||
		jobs["minutes"] != float64(4) || jobs["queue_p50_s"] != float64(165) ||
		text(jobs["cancelled_waiting"]) != "map[count:3 not_superseded:1 superseded:2]" {
		t.Errorf("fleet_summary jobs %+v", jobs)
	}
	qt := structured(t, callTool(t, s, "queue_times", map[string]any{"window": "24h", "group_by": "machine"}))
	all := qt["overall"].(map[string]any)
	if prev := qt["previous"].(map[string]any); prev["over_5m"] != float64(0) || prev["over_5m_pct"] != nil {
		t.Errorf("queue_times previous %+v", prev)
	}
	if all["over_5m"] != float64(2) || all["over_5m_pct"] != 33.3 || all["n"] != float64(6) || all["max_s"] != float64(600) || text(all["cancelled_waiting"]) != "map[count:3 not_superseded:1 superseded:2]" {
		t.Errorf("queue_times overall %+v", all)
	}
	groups := map[any]any{}
	for _, g := range items(qt, "groups") {
		m := g.(map[string]any)
		groups[m["key"]] = m["n"]
		if want := map[any]float64{"build-1": 0, "not_started": 2}[m["key"]]; m["over_5m"] != want {
			t.Errorf("group %v: %v over 5 minutes, want %v", m["key"], m["over_5m"], want)
		}
	}
	if len(groups) != 2 || groups["build-1"] != float64(3) || groups["not_started"] != float64(3) {
		t.Errorf("queue_times by machine %+v", groups)
	}
	row := structured(t, callTool(t, s, "get_job", map[string]any{"job_id": 2}))["job"].(map[string]any)
	if row["queue_s"] != float64(600) || row["started_at"] != nil || row["duration_s"] != nil || row["completed_at"] == nil {
		t.Errorf("get_job %+v", row)
	}
}

// queue_rising counts a job cancelled while it waited, by when its wait
// ended: a queue so long that jobs are given up on must not look short.
func TestQueueRisingCountsCancelledWaits(t *testing.T) {
	s := jobTestServer(t, false)
	now := s.Now().UTC().Truncate(time.Second)
	id := int64(1000)
	add := func(created time.Time, wait time.Duration, runner string) {
		id++
		started, done := created.Add(wait), created.Add(wait+time.Minute)
		j := github.Job{ID: id, Name: "test", RunnerName: runner, Created: created, Started: &started, Completed: &done, Status: "completed", Conclusion: "success", Labels: []string{"self-hosted"}}
		if runner == "" {
			j.Started, j.Completed, j.Conclusion = &created, &started, "cancelled"
		}
		seedRun(t, s, "acme/web", github.Run{ID: id, Name: "CI", Event: "push", Created: created, Updated: *j.Completed, Status: "completed", Attempt: 1}, j)
	}
	rising := func() bool {
		t.Helper()
		out, err := s.attention(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range out.Items {
			if it.Kind == mcp.KindQueueRising {
				return true
			}
		}
		return false
	}
	for i := range 20 {
		add(now.Add(-time.Duration(3+i)*time.Hour), time.Minute, "runner-1")
	}
	for i := range 9 {
		add(now.Add(-time.Duration(20+i)*time.Minute), 10*time.Second, "runner-1")
	}
	if rising() {
		t.Fatal("rising with short waits only")
	}
	for range 3 { // created before the last hour, given up on inside it
		add(now.Add(-80*time.Minute), time.Hour, "")
	}
	if !rising() {
		t.Fatal("not rising with three jobs cancelled after an hour's wait")
	}
}
