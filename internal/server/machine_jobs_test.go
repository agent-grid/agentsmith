package server

import (
	"math"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

func TestMachineJobHistory(t *testing.T) {
	s := jobTestServer(t, true)
	ctx := t.Context()
	now := s.Now()
	insertMachines := func() {
		t.Helper()
		if _, err := s.Store.DB.ExecContext(ctx, `INSERT INTO machines(id,display_name,os,created_at,last_seen_at)
			VALUES ('build-1','Build 1','windows',?,?),('build-2','Build 2','windows',?,?)`,
			now.Unix(), now.Unix(), now.Unix(), now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	request := jobEndpointRequests(t, s)
	read := func(machine, window string) api.MachineDetail {
		t.Helper()
		var detail api.MachineDetail
		decodeEndpoint(t, request("/api/ui/machines/"+machine+"?window="+window), &detail)
		return detail
	}

	start := now.Add(-2 * time.Hour)
	created := start.Add(-time.Minute)
	completed := start.Add(363 * time.Second)
	runnerID := int64(30)
	run := github.Run{ID: 10, Name: "Checks", Created: created, Updated: now, Status: "completed", Attempt: 1}
	if err := s.Store.UpsertPollRun(ctx, "acme/web", run); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.SavePollJobs(ctx, "acme/web", run, []github.Job{
		{ID: 100, Name: "Windows build", Created: created, Status: "completed", Conclusion: "success",
			RunnerID: &runnerID, RunnerName: "build-1-pr", Started: &start, Completed: &completed},
	}, now); err != nil {
		t.Fatal(err)
	}
	insertMachines()
	if _, err := s.Store.DB.ExecContext(ctx, `INSERT INTO runners(machine_id,root_hash,name,scope,github_runner_id,listener,first_seen_at,last_seen_at)
		VALUES ('build-1','1','build-1-pr','acme-web',NULL,1,?,?),('build-2','2','build-2-pr','acme/web',31,1,?,?)`,
		now.Unix(), now.Unix(), now.Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.RetryAttribution(ctx, "build-1", now); err != nil {
		t.Fatal(err)
	}
	empty := read("build-1", "24h")
	if empty.RecentJobs == nil || len(empty.RecentJobs) != 0 || empty.JobStats != (api.MachineJobStats{}) {
		t.Fatalf("service-only scope is not canonical: %+v / %+v", empty.RecentJobs, empty.JobStats)
	}

	if _, err := s.Store.DB.ExecContext(ctx, `UPDATE runners SET scope='acme/web',github_runner_id=30 WHERE machine_id='build-1'`); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.RetryAttribution(ctx, "build-1", now); err != nil {
		t.Fatal(err)
	}
	detail := read("build-1", "24h")
	if len(detail.RecentJobs) != 1 || detail.RecentJobs[0].ID != 100 || detail.RecentJobs[0].QueueS == nil ||
		*detail.RecentJobs[0].QueueS != 60 || detail.RecentJobs[0].DurationS == nil || *detail.RecentJobs[0].DurationS != 363 ||
		detail.JobStats.Started != 1 || detail.JobStats.Timed != 1 {
		t.Fatalf("retained job: %+v / %+v", detail.RecentJobs, detail.JobStats)
	}
	for _, got := range []*float64{detail.JobStats.DurationMeanS, detail.JobStats.DurationP50S, detail.JobStats.DurationP95S, detail.JobStats.DurationP99S} {
		if got == nil || *got != 363 {
			t.Fatalf("expected 363 seconds, got %v", got)
		}
	}
	if d := read("build-1", "1h"); len(d.RecentJobs) != 0 || d.JobStats != (api.MachineJobStats{}) {
		t.Fatalf("outside the selected hour: %+v / %+v", d.RecentJobs, d.JobStats)
	}

	insert := func(id int, machine, status, conclusion string, started, finished any) {
		t.Helper()
		if _, err := s.Store.DB.ExecContext(ctx, `INSERT INTO jobs
			(id,run_id,repo,name,status,conclusion,created_at,started_at,completed_at,machine_id)
			VALUES (?,10,'acme/web','Check',?,?,?,?,?,NULLIF(?,''))`,
			id, status, conclusion, created.Unix(), started, finished, machine); err != nil {
			t.Fatal(err)
		}
	}
	boundary := now.Add(-time.Hour).Unix()
	for i := 1; i <= 21; i++ {
		insert(i, "build-1", "completed", "success", boundary, boundary+int64(i))
	}
	insert(40, "build-1", "in_progress", "", boundary+1, nil)
	insert(41, "build-1", "completed", "success", boundary+2, nil)
	insert(42, "build-1", "completed", "success", boundary+3, boundary+2)
	insert(43, "build-1", "completed", "skipped", boundary+4, boundary+4)
	insert(44, "build-1", "completed", "success", nil, boundary+4)
	insert(45, "build-1", "completed", "success", boundary-1, boundary+4)
	insert(46, "build-1", "in_progress", "", now.Unix()+1, nil)
	insert(47, "build-2", "completed", "failure", boundary+5, boundary+5)
	insert(48, "", "completed", "success", boundary+6, boundary+7)
	detail = read("build-1", "1h")
	stats := detail.JobStats
	if detail.Window != "1h" || len(detail.RecentJobs) != 20 || detail.RecentJobs[0].ID != 42 ||
		detail.RecentJobs[2].ID != 40 || detail.RecentJobs[3].ID != 21 || detail.RecentJobs[19].ID != 5 ||
		stats.Started != 24 || stats.Timed != 21 {
		t.Fatalf("wrong window, order, or population: %+v / %+v", detail.RecentJobs, stats)
	}
	for _, pair := range []struct {
		got  *float64
		want float64
	}{{stats.DurationMeanS, 11}, {stats.DurationP50S, 11}, {stats.DurationP95S, 20}, {stats.DurationP99S, 20.8}} {
		if pair.got == nil || math.Abs(*pair.got-pair.want) > 1e-9 {
			t.Fatalf("expected statistic %v, got %v", pair.want, pair.got)
		}
	}
	other := read("build-2", "1h")
	if len(other.RecentJobs) != 1 || other.RecentJobs[0].ID != 47 || other.JobStats.Started != 1 ||
		other.JobStats.Timed != 1 || other.JobStats.DurationP99S == nil || *other.JobStats.DurationP99S != 0 {
		t.Fatalf("other machine and genuine zero duration: %+v / %+v", other.RecentJobs, other.JobStats)
	}
}
