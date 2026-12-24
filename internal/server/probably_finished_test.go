package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// #556: during a sync pause, a job whose runner's agent reports it idle since
// the job started leaves every running count and says so, in the API and MCP;
// its status stays GitHub's. A job on a runner without an agent never does.
func TestProbablyFinishedDuringAPause(t *testing.T) {
	f := newWaitingFixture(t)
	e := f.e
	rf := &routingFixture{e: e}
	started := e.now().Add(-20 * time.Minute)
	for _, q := range []string{
		`UPDATE jobs SET started_at=?,runner_id=71,runner_name='mac-1-a',ran_on='fleet',machine_id=? WHERE id=204`,
		`INSERT INTO jobs (id,run_id,repo,workflow_name,name,status,created_at,started_at,runner_name,ran_on,labels_json,synced_at)
			SELECT 206,2,repo,workflow_name,name,status,created_at,?,'elsewhere-1','other',labels_json,synced_at FROM jobs WHERE id=204 AND ?<>''`,
	} {
		if _, err := e.st.DB.Exec(q, started.Unix(), f.mac.MachineID); err != nil {
			t.Fatal(err)
		}
	}
	beat := func(busy bool) {
		rf.beat(f.mac, "darwin", "arm64",
			api.RunnerState{RootHash: "aaaaaaaaaaa1", Name: "mac-1-a", GitHubRunnerID: 71, Scope: "acme/web", Managed: true, Listener: true, Busy: busy, Labels: []string{"mac-ci"}})
	}
	beat(true)
	pauseSync(t, e)
	check := func(when string, idle *time.Time) {
		t.Helper()
		wantLive := api.OpenTotals{Running: 2, RunningFleet: 1, RunningOwnNoAgent: 1}
		if idle != nil {
			wantLive = api.OpenTotals{Running: 1, RunningOwnNoAgent: 1, ProbablyFinished: 1}
		}
		ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
		if l := ov.Live; l.Running != wantLive.Running || l.RunningFleet != wantLive.RunningFleet || l.RunningOwnNoAgent != wantLive.RunningOwnNoAgent || l.ProbablyFinished != wantLive.ProbablyFinished ||
			l.Total != l.Waiting+l.Running+l.ProbablyFinished+l.Unconfirmed {
			t.Errorf("%s: live %+v", when, l)
		}
		same := func(where string, jobs []api.Job) {
			t.Helper()
			seen := 0
			for _, j := range jobs {
				if j.ID != 204 && j.ID != 206 {
					continue
				}
				seen++
				marked := j.ID == 204 && idle != nil
				if j.Status != "in_progress" || !j.Unconfirmed || j.LastKnown == marked || (j.ProbablyFinishedAt != nil) != marked ||
					(marked && !j.ProbablyFinishedAt.Equal(*idle)) {
					t.Errorf("%s: %s job %d: %+v", when, where, j.ID, j)
				}
			}
			if seen != 2 {
				t.Errorf("%s: %s lists %d of the 2 jobs", when, where, seen)
			}
		}
		// Each count has a list of exactly its jobs, whatever window is asked for.
		for status, want := range map[string]int{api.JobsRunning: ov.Live.Running, api.JobsLikelyDone: ov.Live.ProbablyFinished} {
			items := decode[api.JobList](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/jobs?window=30d&status="+status, nil)).Items
			if len(items) != want {
				t.Errorf("%s: status=%s lists %d jobs, the Overview counts %d", when, status, len(items), want)
			}
			for _, j := range items {
				if j.Status != "in_progress" || (j.ProbablyFinishedAt != nil) != (status == api.JobsLikelyDone) {
					t.Errorf("%s: status=%s lists %+v", when, status, j)
				}
			}
		}
		same("overview", ov.Running)
		same("jobs", decode[api.JobList](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/jobs?status=in_progress", nil)).Items)

		live := toolResult(t, e, "fleet_summary")["live"].(map[string]any)
		if live["running"] != float64(wantLive.Running) || live["running_fleet"] != float64(wantLive.RunningFleet) || live["running_own_no_agent"] != float64(wantLive.RunningOwnNoAgent) || (live["probably_finished"] == float64(1)) != (idle != nil) {
			t.Errorf("%s: fleet_summary live %v", when, live)
		}
		row := func(j map[string]any) {
			t.Helper()
			at, marked := j["probably_finished_at"]
			if j["status"] != "in_progress" || marked != (idle != nil) || (marked && at != idle.UTC().Format(time.RFC3339)) {
				t.Errorf("%s: MCP job %v", when, j)
			}
		}
		rows := 0
		for _, x := range toolResult(t, e, "list_jobs")["items"].([]any) {
			if j := x.(map[string]any); j["id"] == float64(204) {
				rows++
				row(j)
			}
		}
		if rows != 1 {
			t.Errorf("%s: list_jobs has job 204 %d times", when, rows)
		}
		res := callTool(t, e.srv, "get_job", map[string]any{"job_id": 204})["structuredContent"].(map[string]any)
		row(res["job"].(map[string]any))
	}
	check("busy", nil)
	e.advance(10 * time.Second)
	idle := e.now()
	beat(false)
	check("idle", &idle)
	e.advance(10 * time.Second)
	beat(true) // the next job, which no sync has told of
	check("busy again", &idle)
	e.advance(31 * time.Second)
	check("agent silent", nil)
}
