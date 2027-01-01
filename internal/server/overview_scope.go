package server

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/store"
)

// overviewScope narrows the Overview's runner numbers to the runners a
// runner filter selects (SPEC.md §7.1). Machine samples are per machine,
// so past runner counts are scoped by the machines hosting those runners
// now, clipped to how many of them each hosts.
type overviewScope struct {
	info     *api.OverviewRunnerScope
	runners  []scopedRunner
	machines map[string]int // machine id → runners in scope on it
}

// overviewRunnerScope is nil without a runner filter.
func (s *Server) overviewRunnerScope(ctx context.Context, now time.Time, repos []string, f runnerFilter) (*overviewScope, error) {
	if !f.on() {
		return nil, nil
	}
	fleet, inventory, err := s.runnerFilterInputs(ctx, now)
	if err != nil {
		return nil, err
	}
	info := &api.OverviewRunnerScope{Labels: slices.Sorted(slices.Values(f.labels)), Groups: []api.RunnerGroupOption{}}
	if info.Labels == nil {
		info.Labels = []string{}
	}
	if len(f.groups) > 0 {
		info.GroupsStatus = inventory.status
		for key := range f.groups {
			i := slices.IndexFunc(inventory.options, func(o api.RunnerGroupOption) bool { return o.Key == key })
			if i >= 0 {
				info.Groups = append(info.Groups, inventory.options[i])
				continue
			}
			owner, id, _ := strings.Cut(key, ":")
			n, _ := strconv.ParseInt(id, 10, 64)
			info.Groups = append(info.Groups, api.RunnerGroupOption{Key: key, Owner: owner, ID: n})
		}
		slices.SortFunc(info.Groups, func(a, b api.RunnerGroupOption) int { return strings.Compare(a.Key, b.Key) })
	}
	scope := &overviewScope{info: info, machines: map[string]int{}}
	// Without a verified inventory for every selected group's owner,
	// membership is unknown, not empty: the numbers stay fleet-wide and say
	// so, never zeros (§7.3).
	for key := range f.groups {
		owner, _, _ := strings.Cut(key, ":")
		if _, verified := inventory.members[owner]; !verified {
			return scope, nil
		}
	}
	info.Scoped = true
	scope.runners, _, _ = runnersInScope(fleet, repos, f.labels, f.groups, inventory)
	for _, r := range scope.runners {
		scope.machines[r.MachineID]++
	}
	hosted := map[string]int{}
	for _, r := range fleet {
		hosted[r.MachineID]++
	}
	for id, n := range scope.machines {
		if hosted[id] > n {
			info.SharedMachines++
		}
	}
	return scope, nil
}

// samples keeps the machines in scope, their runner counts clipped to the
// runners in scope there.
func (sc *overviewScope) samples(in []store.JobSample) []store.JobSample {
	out := make([]store.JobSample, 0, len(in))
	for _, sample := range in {
		n, ok := sc.machines[sample.MachineID]
		if !ok {
			continue
		}
		if sample.Online != nil && *sample.Online > n {
			sample.Online = &n
		}
		if sample.Busy != nil && *sample.Busy > n {
			sample.Busy = &n
		}
		out = append(out, sample)
	}
	return out
}

// runnerHours clips each observed pair like samples, before weighting.
// The archive rows belong to this request alone.
func (sc *overviewScope) runnerHours(in []store.RunnerHour) []store.RunnerHour {
	out := in[:0]
	for _, h := range in {
		if n, ok := sc.machines[h.MachineID]; ok {
			h.Online, h.Busy = min(h.Online, n), min(h.Busy, n)
			out = append(out, h)
		}
	}
	return out
}

func (sc *overviewScope) machineIDs(in []string) []string {
	return slices.DeleteFunc(slices.Clone(in), func(id string) bool { _, ok := sc.machines[id]; return !ok })
}

// counts are the live machine and runner counts in scope, by the rules of
// the unscoped counts (JobFleetCounts): membership is the last verified
// one, stale or not (runner_scope.groups_status says which), so a stale
// inventory never turns live runners into zeros.
func (sc *overviewScope) counts(stopped map[string]bool) (machines, runners api.Counts) {
	type machine struct{ serving, draining, busy bool }
	seen := map[string]*machine{}
	for _, r := range sc.runners {
		m := seen[r.MachineID]
		if m == nil {
			m = &machine{serving: r.Serving, draining: r.Draining}
			seen[r.MachineID] = m
		}
		runners.Total++
		switch {
		case r.Draining:
			runners.Draining++
		case r.Serving && r.Listener:
			runners.Online++
			if r.Busy {
				runners.Busy++
				m.busy = true
			}
			if routing.Reserved(r.known) {
				runners.Reserved++
			}
		case r.MachineStopped:
			runners.MachineStopped++
		case r.Stopped:
			runners.Stopped++
		}
	}
	runners.Offline = runners.Total - runners.Online - runners.Draining - runners.Stopped - runners.MachineStopped
	for id, m := range seen {
		machines.Total++
		switch {
		case m.draining:
			machines.Draining++
		case m.serving:
			machines.Online++
			if m.busy {
				machines.Busy++
			}
		case stopped[id]:
			machines.Stopped++
		}
	}
	machines.Offline = machines.Total - machines.Online - machines.Draining - machines.Stopped
	return machines, runners
}

// overviewRunnerScoped: the Overview fields a runner filter narrows (or,
// for idle_cant_take, nulls), out of overviewFleetWide.
var overviewRunnerScoped = []string{"machines", "runners", "utilization_pct", "coverage_pct",
	"timeseries.busy_runners", "timeseries.online_runners", "timeseries.cpu_pct", "timeseries.idle_cant_take",
	"timeseries.from_jobs.busy_runners", "waiting.idle_runners", "waiting.reserved_labels"}
