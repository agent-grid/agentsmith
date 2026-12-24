package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// The live list stops at 200 jobs, the numbers do not: 218 waiting and 30
// running are 218 and 30 on the Overview and over MCP, with and without a
// project filter, and still once they are only last known.
func TestLiveTotalsPastTheListCap(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	e.watch("acme/web", "acme/api")
	e.login()
	now := e.now()
	add := func(id int, repo, status, ranOn string, age time.Duration, synced any) {
		t.Helper()
		var started any
		if status == "in_progress" {
			started = now.Add(-age).Unix()
		}
		if _, err := e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, started_at, ran_on, labels_json, synced_at)
			VALUES (?, 1, ?, 'CI', 'test', ?, ?, ?, ?, '["self-hosted","linux"]', ?)`, id, repo, status, now.Add(-age).Unix(), started, ranOn, synced); err != nil {
			t.Fatal(err)
		}
	}
	id := 1000
	for i := range 218 { // 200 of acme/web, 18 of acme/api
		repo, status := "acme/web", "queued"
		if i >= 200 {
			repo = "acme/api"
		}
		if i == 0 {
			status = "pending"
		}
		id++
		add(id, repo, status, "", time.Duration(i+1)*time.Second, now.Unix())
	}
	for i := range 30 { // older than every waiting job: all past the cut
		ranOn := api.RanOnFleet
		if i < 4 {
			ranOn = api.RanOnHosted
		} else if i < 9 { // stored as other; three have a runner name, so are own
			ranOn = api.RanOnOther
		}
		id++
		add(id, "acme/web", "in_progress", ranOn, time.Hour, now.Unix())
		if i >= 4 && i < 7 {
			if _, err := e.st.DB.Exec(`UPDATE jobs SET runner_name='own-1' WHERE id=?`, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Not counted: not read by the last sync (two), finished, too old.
	add(5001, "acme/web", "queued", "", 2*time.Hour, now.Add(-time.Hour).Unix())
	add(5002, "acme/web", "in_progress", api.RanOnFleet, 2*time.Hour, nil)
	add(5003, "acme/web", "completed", api.RanOnFleet, time.Minute, now.Unix())
	add(5004, "acme/web", "queued", "", 80*time.Hour, now.Unix())

	connectGitHub(t, e.st)
	status, err := e.st.JobGitHubStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	status.Configured, status.LastSuccessAt = true, &now
	put := func() {
		t.Helper()
		if err := e.st.PutState(t.Context(), "github_status", status); err != nil {
			t.Fatal(err)
		}
	}
	put()

	check := func(when string) {
		t.Helper()
		for _, c := range []struct {
			query, repo string
			want        api.OpenTotals
			oldest      time.Duration
			listed      int
		}{
			{"", "", api.OpenTotals{Total: 250, Waiting: 217, Queued: 217, Pending: 1, Running: 30, RunningFleet: 21, RunningOwnNoAgent: 3, Unconfirmed: 2}, 218 * time.Second, 200},
			{"&repos=acme/web", "acme/web", api.OpenTotals{Total: 232, Waiting: 199, Queued: 199, Pending: 1, Running: 30, RunningFleet: 21, RunningOwnNoAgent: 3, Unconfirmed: 2}, 200 * time.Second, 200},
			{"&repos=acme/api", "acme/api", api.OpenTotals{Total: 18, Waiting: 18, Queued: 18}, 218 * time.Second, 18},
		} {
			ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h"+c.query, nil))
			got := ov.Live
			if got.OldestCreatedAt == nil || !got.OldestCreatedAt.Equal(now.Add(-c.oldest).Truncate(time.Second)) {
				t.Errorf("%s %q: oldest %v", when, c.repo, got.OldestCreatedAt)
			}
			if got.LongestWaitS == nil {
				t.Errorf("%s %q: no longest wait", when, c.repo)
			}
			got.OldestCreatedAt, got.LongestWaitS = nil, nil
			if got != c.want || len(ov.Running) != c.listed {
				t.Errorf("%s %q: live %+v, %d listed; want %+v, %d", when, c.repo, got, len(ov.Running), c.want, c.listed)
			}
			if ov.Waiting.Jobs != ov.Live.Waiting {
				t.Errorf("%s %q: waiting.jobs %d, live.waiting %d", when, c.repo, ov.Waiting.Jobs, ov.Live.Waiting)
			}
			args := map[string]any{}
			if c.repo != "" {
				args["repos"] = []string{c.repo}
			}
			res, _ := callTool(t, e.srv, "fleet_summary", args)["structuredContent"].(map[string]any)
			live, _ := res["live"].(map[string]any)
			if live["waiting"] != float64(c.want.Waiting) || live["running"] != float64(c.want.Running) || live["running_fleet"] != float64(c.want.RunningFleet) || live["running_own_no_agent"] != float64(c.want.RunningOwnNoAgent) || live["oldest_wait_s"] == nil {
				t.Errorf("%s %q: fleet_summary live %v", when, c.repo, live)
			}
		}
	}
	check("current")
	until := now.Add(45 * time.Minute)
	status.PauseReason, status.NextRetryAt = api.GitHubPauseReserve, &until
	put()
	check("paused")
}

// Without any sync no open job is known to be open: none is counted.
func TestLiveTotalsNeverSynced(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	if _, err := e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, labels_json) VALUES (1, 1, 'acme/web', 'CI', 'test', 'queued', ?, '[]')`, e.now().Unix()); err != nil {
		t.Fatal(err)
	}
	ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	if want := (api.OpenTotals{Total: 1, Unconfirmed: 1}); ov.Live != want {
		t.Fatalf("live %+v", ov.Live)
	}
}
