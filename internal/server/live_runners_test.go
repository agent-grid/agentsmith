package server

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// #733: which busy runners can only be on the job counts' repos, which only
// might, and which online machines are idle for certain.
func TestLiveRunners(t *testing.T) {
	t.Parallel()
	runner := func(machine, owner string, busy bool, edit ...func(*filterRunner)) filterRunner {
		r := filterRunner{RunnerLabelSnapshot: store.RunnerLabelSnapshot{MachineID: machine, MachineCurrent: true, Serving: true, Current: true, Listener: true, Busy: busy}, owner: owner}
		for _, f := range edit {
			f(&r)
		}
		return r
	}
	group := func(fresh bool, repos ...string) func(*filterRunner) {
		return func(r *filterRunner) { r.member = runnerGroupMember{repos: repos, fresh: fresh} }
	}
	down := func(r *filterRunner) { r.Listener = false }
	unknown := func(r *filterRunner) { r.Current = false }
	draining := func(r *filterRunner) { r.Serving, r.Draining = false, true }
	// Six busy on four machines, four machines idle.
	spread := []filterRunner{}
	for id, busy := range map[string]int{"m1": 2, "m2": 2, "m3": 1, "m4": 1, "m5": 0, "m6": 0, "m7": 0, "m8": 0} {
		for i := range 3 {
			spread = append(spread, runner(id, "acme/web", i < busy))
		}
	}
	web := []string{"acme/web"}
	for name, tc := range map[string]struct {
		fleet []filterRunner
		repos []string
		scope *overviewScope
		want  api.LiveRunners
	}{
		"spread":            {fleet: spread, want: api.LiveRunners{Busy: 6, IdleMachines: 4}},
		"its project":       {fleet: spread, repos: web, want: api.LiveRunners{Busy: 6, IdleMachines: 4}},
		"another project":   {fleet: spread, repos: []string{"acme/api"}, want: api.LiveRunners{IdleMachines: 4}},
		"group, only these": {fleet: []filterRunner{runner("m", "acme", true, group(true, "acme/web"))}, repos: web, want: api.LiveRunners{BusyMaybe: 1}}, // unwatched repos may use it too
		"group, others too": {fleet: []filterRunner{runner("m", "acme", true, group(true, "acme/web", "acme/api"))}, repos: web, want: api.LiveRunners{BusyMaybe: 1}},
		"group, not these":  {fleet: []filterRunner{runner("m", "acme", true, group(true, "acme/api"))}, repos: web, want: api.LiveRunners{}},
		"group, old read":   {fleet: []filterRunner{runner("m", "acme", true, group(false, "acme/api"))}, repos: web, want: api.LiveRunners{BusyMaybe: 1}},
		"no registration":   {fleet: []filterRunner{runner("m", "", true)}, repos: web, want: api.LiveRunners{BusyMaybe: 1}},
		"not idle for certain": {fleet: []filterRunner{runner("scan", "acme/web", false, unknown), runner("down", "acme/web", false, down),
			runner("job", "acme/web", true, down), runner("job", "acme/web", false), runner("drain", "acme/web", true, draining), runner("idle", "acme/web", false), runner("idle", "acme/web", false, down)}, want: api.LiveRunners{IdleMachines: 1, BusyDraining: 1}},
		// Last seen busy before the scan failed: it may be done (#744).
		"scan failed":            {fleet: []filterRunner{runner("m", "acme/web", true, unknown), runner("m", "acme/web", true)}, want: api.LiveRunners{Busy: 1, BusyMaybe: 1}},
		"draining, another repo": {fleet: []filterRunner{runner("m", "acme/api", true, draining), runner("m", "acme/web", false, draining)}, repos: web, want: api.LiveRunners{}},
		"draining, down":         {fleet: []filterRunner{runner("m", "acme/web", true, draining, down)}, want: api.LiveRunners{}},
		"runner filter":          {fleet: spread, scope: &overviewScope{info: &api.OverviewRunnerScope{Scoped: true}, machines: map[string]int{"m1": 1, "m5": 1}}, want: api.LiveRunners{Busy: 6, IdleMachines: 1}},
	} {
		if got := *liveRunnersOf(tc.fleet, tc.repos, tc.scope); got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}

// #744: the jobs GitHub showed that are held against those busy runners are the
// ones on the same runners: not on a machine that drains, is offline or was
// removed, nor on a runner whose service is down (#764).
func TestLiveRunnersAndTheirJobs(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	e.freeze()
	e.watch("acme/web")
	e.login()
	now := e.now()
	for i, name := range []string{"serving", "draining", "undrained", "offline", "removed", "service down", "down by name", "name taken"} {
		up := i < 5
		var runnerID any = 100 + i // the job's
		switch name {
		case "down by name":
			runnerID = nil
		case "name taken": // by another runner, which is down: it is not this job's
			runnerID = 900
		}
		m := e.mustEnroll()
		h := testHost(name)
		h.OS, h.Arch = "linux", "amd64"
		if code, out := e.heartbeat(m.AgentToken, api.Heartbeat{SentAt: now, Host: h, RunnersOK: true, Runners: []api.RunnerState{
			{RootHash: fmt.Sprintf("a0000000000%d", i), Name: name, GitHubRunnerID: int64(100 + i), Scope: "acme/web", Listener: up, Busy: up}}}); code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", code, out)
		}
		for j := range 1 << i { // so that every sum tells whose jobs are in it
			if _, err := e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, started_at, runner_id, runner_name, ran_on, machine_id, synced_at)
				VALUES (?, 1, 'acme/web', 'CI', 'test', 'in_progress', ?, ?, ?, ?, ?, ?, ?)`, 1000*(i+1)+j, now.Unix(), now.Unix(), runnerID, name, api.RanOnFleet, m.MachineID, now.Unix()); err != nil {
				t.Fatal(err)
			}
		}
		if change := map[string]string{
			"draining":  `drain_desired='drain'`,
			"undrained": `drain_desired='drain', drain_rev=1, drain_reported_rev=1, drain_reported_state='` + api.ReportServing + `', drain_reported_flags=1`,
			"offline":   `last_seen_at=last_seen_at-3600`,
			"removed":   `revoked_at=last_seen_at`,
		}[name]; change != "" {
			if _, err := e.st.DB.Exec(`UPDATE machines SET `+change+` WHERE id=?`, m.MachineID); err != nil {
				t.Fatal(err)
			}
		}
	}
	connectGitHub(t, e.st)
	status, err := e.st.JobGitHubStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	status.Configured, status.LastSuccessAt = true, &now
	if err := e.st.PutState(t.Context(), "github_status", status); err != nil {
		t.Fatal(err)
	}
	// Agents report every 10 s, so a heartbeat is seldom from this second: both
	// counts take a machine as online for the same 30 s.
	for _, tc := range []struct {
		age  time.Duration
		jobs int // of serving (1 job), undrained on the machine itself (4) and name taken (128)
		want api.LiveRunners
	}{
		{0, 133, api.LiveRunners{Busy: 2, BusyDraining: 1}},
		{5 * time.Second, 133, api.LiveRunners{Busy: 2, BusyDraining: 1}},
		{store.OnlineAfter, 133, api.LiveRunners{Busy: 2, BusyDraining: 1}},
		{store.OnlineAfter + time.Second, 0, api.LiveRunners{}},
	} {
		e.advance(now.Add(tc.age).Sub(e.now()))
		ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
		if l := ov.Live; l.Running != 255 || l.RunningFleet != 255 || l.RunningServing != tc.jobs {
			t.Errorf("heartbeats %s old: live %+v, want 255 running, %d of them on the runners counted", tc.age, l, tc.jobs)
		}
		if ov.LiveRunners == nil || *ov.LiveRunners != tc.want {
			t.Errorf("heartbeats %s old: live runners %+v, want %+v", tc.age, ov.LiveRunners, tc.want)
		}
	}
}
