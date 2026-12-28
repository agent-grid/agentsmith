package server

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

// Regression (queue_s: 0 on queued jobs): GitHub sends started_at =
// created_at on a job still queued. list_jobs and get_job report no
// started_at for it and queue_s as the wait when GitHub was last read for it
// (confirmed_at − created_at, never to now: #594), and queue_times keeps it out of its
// percentiles, which cover only jobs a runner started (SPEC.md §6), while
// counting it in queued_now.
func TestMCPQueuedJobWaitSoFar(t *testing.T) {
	s := jobTestServer(t, false)
	now := s.Now().UTC().Truncate(time.Second)
	created := now.Add(-7 * time.Minute)
	started := now.Add(-20 * time.Minute)
	pickedUp := started.Add(45 * time.Second)
	done := pickedUp.Add(time.Minute)
	seedRun(t, s, "acme/web", github.Run{ID: 1, Name: "CI", Event: "push", Created: started, Updated: done, Status: "completed", Attempt: 1},
		github.Job{ID: 11, Name: "build", RunnerName: "runner-1", Created: started, Started: &pickedUp, Completed: &done, Status: "completed", Conclusion: "success",
			Labels: []string{"self-hosted"}})
	seedRun(t, s, "acme/web", github.Run{ID: 2, Name: "CI", Event: "push", Created: created, Updated: created, Status: "queued", Attempt: 1},
		github.Job{ID: 21, Name: "test", Created: created, Started: &created, Status: "queued", Labels: []string{"self-hosted"}})

	row := func(id int64) map[string]any {
		t.Helper()
		jobs := structured(t, callTool(t, s, "list_jobs", map[string]any{"window": "24h"}))
		for _, it := range items(jobs, "items") {
			m := it.(map[string]any)
			if m["id"] == float64(id) {
				return m
			}
		}
		t.Fatalf("job %d not listed", id)
		return nil
	}
	q := row(21)
	if _, ok := q["started_at"]; ok || q["queue_s"] != float64(7*60) || q["unconfirmed"] == true {
		t.Fatalf("queued job: %+v, want no started_at and queue_s 420", q)
	}
	if g := structured(t, callTool(t, s, "get_job", map[string]any{"job_id": 21}))["job"].(map[string]any); g["queue_s"] != float64(7*60) || g["started_at"] != nil {
		t.Fatalf("get_job queued: %+v", g)
	}
	if c := row(11); c["queue_s"] != float64(45) {
		t.Fatalf("started job queue_s: %v, want 45", c["queue_s"])
	}
	qt := structured(t, callTool(t, s, "queue_times", map[string]any{"window": "24h"}))
	overall := qt["overall"].(map[string]any)
	if overall["n"] != float64(1) || overall["p50_s"] != float64(45) || qt["queued_now"] != float64(1) {
		t.Fatalf("queue_times: overall %+v queued_now %v, want only the started job (45 s) and 1 queued", overall, qt["queued_now"])
	}
	// Created while the read that brought it ran: it had not waited yet (#765).
	if q := jobRow(api.Job{Status: "queued", CreatedAt: now.Add(time.Second), ConfirmedAt: &now}); q.QueueS == nil || *q.QueueS != 0 {
		t.Errorf("job created during the read: queue_s %v, want 0", q.QueueS)
	}
	// Two minutes on GitHub was not read again: the job may have started, so
	// its wait has not grown, although the job still counts as confirmed.
	s.Now = func() time.Time { return now.Add(2 * time.Minute) }
	g := structured(t, callTool(t, s, "get_job", map[string]any{"job_id": 21}))["job"].(map[string]any)
	for name, q := range map[string]map[string]any{"list_jobs": row(21), "get_job": g} {
		if q["unconfirmed"] == true || q["queue_s"] != float64(7*60) || q["confirmed_at"] != now.Format(time.RFC3339) {
			t.Errorf("%s between two reads: %+v, want queue_s 420 as of the read", name, q)
		}
	}
	// Ten minutes on without a sync: unconfirmed, and the wait is the same.
	s.Now = func() time.Time { return now.Add(10 * time.Minute) }
	if q := row(21); q["unconfirmed"] != true || q["queue_s"] != float64(7*60) {
		t.Fatalf("unconfirmed queued job: %+v, want queue_s 420 (up to confirmed_at)", q)
	}
}
