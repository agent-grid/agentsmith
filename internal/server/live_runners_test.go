package server

import (
	"testing"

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
			runner("job", "acme/web", true, down), runner("job", "acme/web", false), runner("drain", "acme/web", true, draining), runner("idle", "acme/web", false), runner("idle", "acme/web", false, down)}, want: api.LiveRunners{IdleMachines: 1}},
		"runner filter": {fleet: spread, scope: &overviewScope{info: &api.OverviewRunnerScope{Scoped: true}, machines: map[string]int{"m1": 1, "m5": 1}}, want: api.LiveRunners{Busy: 6, IdleMachines: 1}},
	} {
		if got := *liveRunnersOf(tc.fleet, tc.repos, tc.scope); got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}
