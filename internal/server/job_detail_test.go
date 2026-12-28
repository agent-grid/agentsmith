package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// GET /api/ui/jobs/{id}: one stored job as the list has it, with who started
// its run, whether that came from a fork, and how current it is.
func TestJobDetail(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	e.watch("acme/web")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.st.DB.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	created := e.now().Add(-10 * time.Minute)
	at := func(d time.Duration) int64 { return created.Add(d).Unix() }
	for _, r := range []struct {
		id     int
		status string
		actor  string
		fork   any
	}{{1, "completed", "dependabot[bot]", 1}, {2, "in_progress", "", nil}} {
		exec(`INSERT INTO runs (id, repo, event, status, actor, fork_pr, created_at, updated_at) VALUES (?, 'acme/web', 'pull_request', ?, ?, ?, ?, ?)`,
			r.id, r.status, r.actor, r.fork, at(0), at(0))
	}
	job := func(id, run, attempt int, status, conclusion string, started, completed any) {
		t.Helper()
		exec(`INSERT INTO jobs (id, run_id, run_attempt, repo, workflow_name, name, event, status, conclusion, created_at, started_at, completed_at, synced_at,
			runner_id, runner_name, ran_on, labels_json) VALUES (?, ?, ?, 'acme/web', 'CI', 'test', 'pull_request', ?, ?, ?, ?, ?, ?, 7, 'GitHub Actions 7', 'hosted', '["ubuntu-latest"]')`,
			id, run, attempt, status, conclusion, at(0), started, completed, e.now().Unix())
	}
	job(11, 1, 1, "completed", "success", at(time.Minute), at(3*time.Minute))
	job(12, 2, 1, "in_progress", "", at(time.Minute), nil)
	job(13, 1, 2, "completed", "success", at(-time.Hour), at(-50*time.Minute)) // copied into the re-run
	job(14, 9, 1, "completed", "failure", at(time.Minute), at(2*time.Minute))  // its run is not stored
	job(15, 1, 1, "completed", "skipped", at(0), at(0))                        // in no list, and it has a page
	exec(`UPDATE jobs SET runner_id=0, runner_name='', ran_on='' WHERE id=15`)

	e.mustStatus(http.StatusUnauthorized, "GET", "/api/ui/jobs/11", nil)
	e.login()
	get := func(id string) api.JobDetail {
		t.Helper()
		return decode[api.JobDetail](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/jobs/"+id, nil))
	}
	// Never synced: an open job is not confirmed, and the answer says so first.
	if raw := string(e.mustStatus(http.StatusOK, "GET", "/api/ui/jobs/12", nil)); !strings.HasPrefix(raw, `{"jobs_frozen_since":"never_synced","id":12,`) || strings.Contains(raw, "started_by") || strings.Contains(raw, `"fork"`) {
		t.Errorf("open, never synced: %s", raw)
	}
	synced := e.now()
	if err := e.st.PutState(t.Context(), "github_status", api.GitHubStatus{Configured: true, LastSuccessAt: &synced}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.PutSecret(t.Context(), store.SecretGitHubToken, "github_pat_TESTTOKEN"); err != nil {
		t.Fatal(err)
	}
	if j := get("11"); j.ID != 11 || j.StartedBy != "dependabot[bot]" || !j.Fork || j.Copied || j.QueueS == nil || *j.QueueS != 60 || *j.DurationS != 120 || j.RanOn != api.RanOnHosted || j.GitHub.Stale || j.JobsFrozenSince != "" {
		t.Errorf("finished: %+v", j)
	}
	if j := get("12"); j.StartedBy != "" || j.Fork || j.Unconfirmed || j.CompletedAt != nil || j.DurationS != nil {
		t.Errorf("running: %+v", j)
	}
	if j := get("13"); !j.Copied || j.RunAttempt != 2 || j.QueueS != nil || j.StartedBy != "dependabot[bot]" {
		t.Errorf("copy: %+v", j)
	}
	if j := get("14"); j.StartedBy != "" || j.Fork {
		t.Errorf("no run: %+v", j)
	}
	// Skipped while its page was open. Placement still knows no such job.
	if j := get("15"); j.Conclusion != "skipped" || j.StartedAt != nil || j.QueueS != nil || j.DurationS != nil {
		t.Errorf("skipped: %+v", j)
	}
	e.mustStatus(http.StatusNotFound, "GET", "/api/ui/jobs/15/placement", nil)
	e.mustStatus(http.StatusOK, "GET", "/api/ui/jobs/11/placement", nil)
	for _, id := range []string{"99", "0", "-1", "abc", "11x", "99999999999999999999"} {
		e.mustStatus(http.StatusNotFound, "GET", "/api/ui/jobs/"+id, nil)
	}

	// GitHub paused: the open job is last known, a finished one stays as it is.
	retry := e.now().Add(30 * time.Minute)
	if err := e.st.PutState(t.Context(), "github_status", api.GitHubStatus{Configured: true, LastSuccessAt: &synced, PauseReason: api.GitHubPauseReserve, NextRetryAt: &retry}); err != nil {
		t.Fatal(err)
	}
	if j := get("12"); !j.LastKnown || !j.GitHub.Stale || j.GitHub.PauseReason != api.GitHubPauseReserve || j.JobsFrozenSince == "" || j.ConfirmedAt == nil {
		t.Errorf("running, paused: %+v", j)
	}
	if j := get("11"); j.Unconfirmed || j.LastKnown {
		t.Errorf("finished, paused: %+v", j)
	}
}
