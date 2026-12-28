package server

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// liveRunners says what the agents report beside GitHub's job counts
// (Overview.live_runners, #733). Busy runners are the whole fleet's by the
// rule of Counts.Busy, placed by the job counts' scope, which a runner filter
// does not change; the draining machines' are apart, as their jobs are
// (OpenTotals.RunningServing, #744). Idle machines are among the machines the
// page counts.
func (s *Server) liveRunners(ctx context.Context, now time.Time, repos []string, scope *overviewScope) (*api.LiveRunners, error) {
	snapshots, err := s.Store.RunnerLabelSnapshots(ctx, now)
	if err != nil {
		return nil, err
	}
	var groups runnerGroupsInventory
	if len(repos) > 0 {
		if groups, err = s.runnerGroupInventory(ctx, now); err != nil {
			return nil, err
		}
	}
	return liveRunnersOf(placeRunners(snapshots, groups), repos, scope), nil
}

func liveRunnersOf(fleet []filterRunner, repos []string, scope *overviewScope) *api.LiveRunners {
	type machine struct{ online, notIdle bool }
	out, machines := &api.LiveRunners{}, map[string]*machine{}
	for _, r := range fleet {
		if !r.Serving {
			if in, _ := runsFor(r, repos); in && r.MachineCurrent && r.Draining && r.Listener && r.Busy {
				out.BusyDraining++
			}
			continue
		}
		m := machines[r.MachineID]
		if m == nil {
			m = &machine{}
			machines[r.MachineID] = m
		}
		// After a failed scan the state is only the last one known.
		m.online = m.online || r.Listener
		m.notIdle = m.notIdle || r.Busy || !r.Current
		if !r.Listener || !r.Busy {
			continue
		}
		switch in, sure := runsFor(r, repos); {
		case in && sure && r.Current:
			out.Busy++
		case in:
			out.BusyMaybe++
		}
	}
	for id, m := range machines {
		counted := scope == nil || !scope.info.Scoped || scope.machines[id] > 0
		if counted && m.online && !m.notIdle {
			out.IdleMachines++
		}
	}
	return out
}

// runsFor: whether a runner can run jobs of the repos (all of them without a
// project filter), and whether it can run no others. An org runner never can be
// sure: GitHub is asked only which watched repos may use its runner group, so
// others may too. Without fresh evidence of the group it might run any.
func runsFor(r filterRunner, repos []string) (in, sure bool) {
	if len(repos) == 0 {
		return true, true
	}
	if strings.Contains(r.owner, "/") {
		return slices.Contains(repos, r.owner), true
	}
	if r.owner == "" || !r.member.fresh {
		return true, false
	}
	return slices.ContainsFunc(r.member.repos, func(repo string) bool { return slices.Contains(repos, repo) }), false
}
