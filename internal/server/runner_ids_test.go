package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// GitHub numbers repository runners per repository, so the same runner id
// names different runners in different repos (#186). build-1 has acme/web's
// runners 21 to 24; build-2 has acme/api's runners 21 and 23. Every place
// that matches a GitHub runner id must also match the repo.
func TestRunnerIDsRepeatAcrossRepos(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	e.watch("acme/web", "acme/api")
	web, apiM := e.mustEnroll(), e.mustEnroll()
	e.login()
	rf := &routingFixture{e: e}
	rf.beat(web, "linux", "amd64",
		api.RunnerState{RootHash: "aaaaaaaaaaa1", Name: "web-1", Scope: "acme/web", GitHubRunnerID: 21, Managed: true, Listener: true},
		api.RunnerState{RootHash: "aaaaaaaaaaa2", Name: "web-2", Scope: "acme/web", GitHubRunnerID: 22, Managed: true, Listener: true},
		api.RunnerState{RootHash: "aaaaaaaaaaa3", Name: "web-3", Scope: "acme/web", GitHubRunnerID: 23, Managed: true, Listener: true},
		api.RunnerState{RootHash: "aaaaaaaaaaa4", Name: "web-4", Scope: "acme/web", GitHubRunnerID: 24, Managed: true, Listener: true})
	rf.beat(apiM, "linux", "amd64",
		api.RunnerState{RootHash: "bbbbbbbbbbb1", Name: "api-1", Scope: "acme/api", GitHubRunnerID: 21, Managed: true, Listener: true},
		api.RunnerState{RootHash: "bbbbbbbbbbb2", Name: "api-2", Scope: "acme/api", GitHubRunnerID: 23, Managed: true, Listener: true})
	now := e.now()
	for _, g := range []struct {
		repo string
		id   int
		name string
	}{{"acme/web", 21, "web-1"}, {"acme/web", 22, "web-2"}, {"acme/web", 23, "web-3"}, {"acme/web", 24, "web-4"},
		{"acme/api", 21, "api-1"}, {"acme/api", 23, "api-2"}} {
		if _, err := e.st.DB.Exec(`INSERT INTO gh_runners (repo, id, name, os, status, busy, labels_json, seen_at)
			VALUES (?, ?, ?, 'Linux', 'online', 0, '["self-hosted","linux","x64"]', ?)`, g.repo, g.id, g.name, now.Unix()); err != nil {
			t.Fatal(err)
		}
	}

	// Machines: filtering to a repo marks only the machine with its runners.
	serves := func(q string) map[string]*bool {
		list := decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines"+q, nil))
		out := map[string]*bool{}
		for _, m := range list.Items {
			out[m.ID] = m.ServesFilter
		}
		return out
	}
	is := func(p *bool, want bool) bool { return p != nil && *p == want }
	if got := serves("?repos=acme/web"); !is(got[web.MachineID], true) || !is(got[apiM.MachineID], false) {
		t.Fatalf("repos=acme/web: web %v, api %v", got[web.MachineID], got[apiM.MachineID])
	}
	if got := serves("?repos=acme/api"); !is(got[web.MachineID], false) || !is(got[apiM.MachineID], true) {
		t.Fatalf("repos=acme/api: web %v, api %v", got[web.MachineID], got[apiM.MachineID])
	}

	// A waiting acme/web job: build-1's four runners can take it, build-2's
	// two are acme/api's.
	if _, err := e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, labels_json, synced_at)
		VALUES (401, 1, 'acme/web', 'CI', 'test', 'queued', ?, '["self-hosted","linux"]', ?)`, now.Add(-3*time.Minute).Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	status, err := e.st.JobGitHubStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	status.Configured, status.LastSuccessAt = true, &now
	if err := e.st.PutState(t.Context(), "github_status", status); err != nil {
		t.Fatal(err)
	}

	// Routing for acme/web: only build-1 has eligible runners.
	r := decode[api.Routing](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/repos/acme/web/routing", nil))
	if len(r.Items) != 1 || r.Items[0].EligibleRunners != 4 {
		t.Fatalf("routing: %+v", r.Items)
	}
	if m := lineFor(t, r.Items[0], web.MachineID); m.EligibleRunners != 4 {
		t.Fatalf("routing build-1: %+v", m)
	}
	if m := lineFor(t, r.Items[0], apiM.MachineID); m.Reason != api.RoutingNoRunner || m.EligibleRunners != 0 {
		t.Fatalf("routing build-2: %+v", m)
	}

	// Waiting picture under the acme/web filter.
	w := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h&repos=acme/web", nil)).Waiting
	if w.Jobs != 1 || w.IdleRunners != 6 || w.IdleCanTake != 4 || w.IdleCantTakeScope != 2 {
		t.Fatalf("waiting: %+v", w)
	}

	// Drain: an acme/web job on GitHub runner 21 (build-1's web-1) is not a
	// job on build-2's api-1, which has the same id in acme/api.
	if _, err := e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, started_at, runner_id, runner_name, labels_json, synced_at)
		VALUES (402, 1, 'acme/web', 'CI', 'build', 'in_progress', ?, ?, 21, 'web-1', '["self-hosted","linux"]', ?)`,
		now.Add(-2*time.Minute).Unix(), now.Add(-time.Minute).Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	if busy, err := e.st.GitHubJobInProgress(t.Context(), web.MachineID); err != nil || !busy {
		t.Fatalf("build-1 runs job 402: %v %v", busy, err)
	}
	if busy, err := e.st.GitHubJobInProgress(t.Context(), apiM.MachineID); err != nil || busy {
		t.Fatalf("build-2 has no acme/web runner, but job 402 counts for it: %v %v", busy, err)
	}

	// A runner whose scope isn't a well-formed owner/repo is unknown and
	// matches by id or name, as an empty scope does: here an observed runner
	// found through its systemd unit (actions.runner.acme-web.web-5.service)
	// with scope "acme-web". Its in-progress acme/web job is seen, so the
	// drain is never told "safe" by mistake, and build-2's acme/api runners
	// still don't match.
	unit := e.mustEnroll()
	rf.beat(unit, "linux", "amd64",
		api.RunnerState{RootHash: "ccccccccccc1", Name: "web-5", Scope: "acme-web", Listener: true, Busy: true})
	if _, err := e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, started_at, runner_id, runner_name, labels_json, synced_at)
		VALUES (403, 1, 'acme/web', 'CI', 'lint', 'in_progress', ?, ?, 25, 'web-5', '["self-hosted","linux"]', ?)`,
		now.Add(-2*time.Minute).Unix(), now.Add(-time.Minute).Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	obs, err := e.st.ObservedRunnersWithGitHubJob(t.Context(), unit.MachineID)
	if err != nil || !obs["ccccccccccc1"] {
		t.Fatalf("unit-name scope: the observed runner's acme/web job isn't matched: %v %v", obs, err)
	}
	if busy, err := e.st.GitHubJobInProgress(t.Context(), apiM.MachineID); err != nil || busy {
		t.Fatalf("build-2 after the unit-name runner: %v %v", busy, err)
	}
	for _, scope := range []string{"acme", "", "acme/web/extra", "acme/we b"} {
		if _, err := e.st.DB.Exec(`UPDATE runners SET scope=? WHERE machine_id=?`, scope, unit.MachineID); err != nil {
			t.Fatal(err)
		}
		if obs, err := e.st.ObservedRunnersWithGitHubJob(t.Context(), unit.MachineID); err != nil || !obs["ccccccccccc1"] {
			t.Fatalf("scope %q is unknown and must match: %v %v", scope, obs, err)
		}
	}
	// A well-formed scope of another repo never matches.
	if _, err := e.st.DB.Exec(`UPDATE runners SET scope='acme/api' WHERE machine_id=?`, unit.MachineID); err != nil {
		t.Fatal(err)
	}
	if obs, err := e.st.ObservedRunnersWithGitHubJob(t.Context(), unit.MachineID); err != nil || obs["ccccccccccc1"] {
		t.Fatalf("scope acme/api matched an acme/web job: %v %v", obs, err)
	}
}

// Slot 2's case on #194: runner id 101 is build-1's org runner (acme) and
// build-2's acme/api runner. One acme/web job runs on build-1's runner 101.
// build-2's drain view must not list it, and an org runner whose id only
// collides with a repo runner's doesn't serve that repo.
func TestRunnerID101AcrossScopes(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	e.watch("acme/web", "acme/api")
	org, repo := e.mustEnroll(), e.mustEnroll()
	e.login()
	rf := &routingFixture{e: e}
	rf.beat(org, "linux", "amd64",
		api.RunnerState{RootHash: "aaaaaaaaaaa1", Name: "org-1", Scope: "acme", GitHubRunnerID: 101, Managed: true, Listener: true, Busy: true})
	rf.beat(repo, "linux", "amd64",
		api.RunnerState{RootHash: "bbbbbbbbbbb1", Name: "api-1", Scope: "acme/api", GitHubRunnerID: 101, Managed: true, Listener: true})
	now := e.now()
	if _, err := e.st.DB.Exec(`INSERT INTO gh_runners (repo, id, name, os, status, busy, labels_json, seen_at)
		VALUES ('acme/api', 101, 'api-1', 'Linux', 'online', 0, '["self-hosted","linux","x64"]', ?)`, now.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, started_at, runner_id, runner_name, labels_json, synced_at)
		VALUES (501, 1, 'acme/web', 'CI', 'build', 'in_progress', ?, ?, 101, 'org-1', '["self-hosted","linux"]', ?)`,
		now.Add(-2*time.Minute).Unix(), now.Add(-time.Minute).Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	ids := func(js []store.JobRecord) []int64 {
		var out []int64
		for _, j := range js {
			out = append(out, j.ID)
		}
		return out
	}
	if js, err := e.st.RunnerJobsAround(t.Context(), repo.MachineID, 101, "api-1", nil); err != nil || len(js) != 0 {
		t.Fatalf("build-2's acme/api runner 101 lists %v (%v)", ids(js), err)
	}
	// The org scope is unknown, so it matches by id, as before #186.
	if js, err := e.st.RunnerJobsAround(t.Context(), org.MachineID, 101, "org-1", nil); err != nil || len(js) != 1 || js[0].ID != 501 {
		t.Fatalf("build-1's runner 101 lists %v (%v)", ids(js), err)
	}
	// Machines: acme/api's GitHub runner 101 is api-1, not build-1's org-1.
	list := decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines?repos=acme/api", nil))
	for _, m := range list.Items {
		want := m.ID == repo.MachineID
		if m.ServesFilter == nil || *m.ServesFilter != want {
			t.Fatalf("repos=acme/api: %s serves %v, want %v", m.ID, m.ServesFilter, want)
		}
	}
}
