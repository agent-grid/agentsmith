package server

import (
	"context"
	"math"
	"testing"
	"time"
)

// The Fleet jobs tile's mean, median, p95 and p99 come from the same jobs
// (SPEC.md §6 duration): fleet jobs that finished after starting, whatever
// their conclusion, start to completion with queue time left out. Skipped,
// running and hosted jobs and other projects stay out. fleet_summary carries
// the same numbers in whole seconds.
func TestOverviewDurationPercentiles(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := context.Background()
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return at }
	insert := func(id int, repo, conclusion, ranOn string, queue, run time.Duration, done bool) {
		t.Helper()
		start := at.Add(-2 * time.Hour)
		var completed any
		if done {
			completed = start.Add(run).Unix()
		}
		status := "completed"
		if !done {
			status, conclusion = "in_progress", ""
		}
		if _, err := s.Store.DB.Exec(`INSERT INTO jobs(id,run_id,repo,name,status,conclusion,created_at,started_at,completed_at,ran_on,runner_name,labels_json)
			VALUES (?,?,?,'test',?,?,?,?,?,?,'build-1-r1','["self-hosted"]')`,
			id, id, repo, status, conclusion, start.Add(-queue).Unix(), start.Unix(), completed, ranOn); err != nil {
			t.Fatal(err)
		}
	}
	// 21 fleet jobs of 1..21 minutes, every conclusion that held a runner,
	// with long queues that must not count.
	conclusions := []string{"success", "failure", "cancelled", "timed_out"}
	for i := 1; i <= 21; i++ {
		insert(i, "acme/web", conclusions[i%4], "fleet", 30*time.Minute, time.Duration(i)*time.Minute, true)
	}
	insert(100, "acme/web", "skipped", "fleet", 0, 5*time.Hour, true)
	insert(101, "acme/web", "", "fleet", 0, 0, false)
	insert(102, "acme/web", "success", "hosted", 0, 5*time.Hour, true)
	insert(103, "acme/api", "success", "fleet", 0, 5*time.Hour, true)

	ov, err := s.computeOverview(ctx, "24h", overviewWindows["24h"], "acme/web")
	if err != nil {
		t.Fatal(err)
	}
	j := ov.Jobs
	for name, pair := range map[string]struct {
		got  *float64
		want float64
	}{"mean": {j.DurationMeanS, 660}, "p50": {j.DurationP50S, 660}, "p95": {j.DurationP95S, 1200}, "p99": {j.DurationP99S, 1248}} {
		if pair.got == nil || math.Abs(*pair.got-pair.want) > 1e-9 {
			t.Errorf("%s = %v, want %v", name, deref(pair.got), pair.want)
		}
	}
	// The same jobs: mean × jobs ÷ 60 is the minutes.
	if math.Abs(j.Minutes-660*21/60) > 1e-9 {
		t.Errorf("minutes %v, want %v", j.Minutes, 660*21/60)
	}

	// Unfiltered, the other project's 5 h job joins the population.
	all, err := s.computeOverview(ctx, "24h", overviewWindows["24h"])
	if err != nil {
		t.Fatal(err)
	}
	if p := all.Jobs.DurationP99S; p == nil || *p <= 1260 {
		t.Errorf("unfiltered p99 %v, want above 21 minutes", deref(p))
	}

	// fleet_summary carries the same four numbers, rounded to whole seconds.
	s.mcp.srv.Timeout = time.Minute
	sj := structured(t, callTool(t, s, "fleet_summary", map[string]any{"window": "24h"}))["jobs"].(map[string]any)
	for key, got := range map[string]*float64{"duration_mean_s": all.Jobs.DurationMeanS, "duration_p50_s": all.Jobs.DurationP50S,
		"duration_p95_s": all.Jobs.DurationP95S, "duration_p99_s": all.Jobs.DurationP99S} {
		if got == nil || sj[key] != math.Round(*got) {
			t.Errorf("fleet_summary %s = %v, Overview %v", key, sj[key], deref(got))
		}
	}
}
