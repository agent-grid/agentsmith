// Package burst decides how many on-demand cloud VMs the jobs waiting now
// call for (SPEC.md §3.7). It is a pure decision: it reads nothing, starts
// nothing and knows no cloud. Which runner can take which job is
// internal/routing's answer, passed in.
package burst

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
)

// Group is the jobs of one repo and label set that wait for a runner.
type Group struct {
	Repo   string
	Labels []string
	Jobs   []time.Time // when each was created
	// Unseen: how many of Jobs at each time the last read of the queue did not
	// see (by creation time). They are counted, and no VM is wanted for them.
	Unseen map[time.Time]int
	// Idle: the idle runners known to be able to take these jobs, each by
	// a number that is the same in every group it can serve.
	Idle []int
	// Public: the repo is known to be public.
	Public bool
}

// Input is everything one decision depends on.
type Input struct {
	Now      time.Time
	Settings api.BurstSettings
	Groups   []Group
	// Stale: GitHub has not been read recently, so the queue is not known.
	Stale bool
	// Incomplete: the last read may have missed waiting jobs, or is stale. Wanted
	// then stays at Last or above, within the limits and while under half of
	// each daily one is used: no VM is given up for a job that was not seen.
	Incomplete bool
	Last       int // VMs the last recorded decision called for
	// VMHours used in the last 24 hours, and what they cost.
	VMHours, USD float64
}

// Decision is how many VMs should exist now, and why, per group in the
// order given. Groups on GitHub-hosted labels or without labels are left
// out: burst never serves them.
type Decision struct {
	Wanted   int
	Kept     int    // of Wanted, those in no group: called for by Last only (Input.Incomplete)
	Unserved int    // candidates a limit left without a VM
	Reason   string // what held back the whole decision: stale, hours_cap, spend_cap or max_vms
	Groups   []GroupDecision
}

// GroupDecision is one group's part.
type GroupDecision struct {
	Repo    string
	Labels  []string
	Waiting int
	Overdue int // waited longer than wait_s
	Oldest  time.Time
	Wanted  int
	Reason  string // an api.BurstReason* code when Wanted < Overdue, or nothing is overdue
}

// job is one overdue job a pool may serve.
type job struct {
	group   int // in Decision.Groups
	created time.Time
}

// Decide applies the trigger rules of SPEC.md §3.7 in order.
func Decide(in Input) Decision {
	var out Decision
	var candidates []job
	var idle [][]int // per group of out.Groups
	wait := time.Duration(in.Settings.WaitS) * time.Second
	for _, g := range in.Groups {
		if len(g.Jobs) == 0 || len(g.Labels) == 0 || routing.Hosted(g.Labels) {
			continue
		}
		d := GroupDecision{Repo: g.Repo, Labels: g.Labels, Waiting: len(g.Jobs), Oldest: slices.MinFunc(g.Jobs, time.Time.Compare)}
		var overdue []job
		unseen := maps.Clone(g.Unseen)
		for _, t := range g.Jobs {
			if in.Now.Sub(t) <= wait {
				continue
			}
			d.Overdue++
			if unseen[t] > 0 {
				unseen[t]--
				continue
			}
			overdue = append(overdue, job{len(out.Groups), t})
		}
		switch {
		case in.Stale:
			d.Reason = api.BurstReasonStale
		case d.Overdue == 0:
			d.Reason = api.BurstReasonNotOverdue
		case len(overdue) == 0: // none that the last read saw
			d.Reason = api.BurstReasonStale
		case g.Public:
			d.Reason = api.BurstReasonPublicRepo
		case PoolFor(in.Settings.Pools, g.Repo, g.Labels) < 0:
			d.Reason = api.BurstReasonNoPool
		default:
			candidates = append(candidates, overdue...)
		}
		out.Groups = append(out.Groups, d)
		idle = append(idle, g.Idle)
	}
	// Oldest job first, whichever group it is in.
	slices.SortStableFunc(candidates, func(a, b job) int {
		return cmp.Or(a.created.Compare(b.created), cmp.Compare(a.group, b.group))
	})
	taken := idleTakes(candidates, idle)
	limit, held := in.Settings.MaxVMs, api.BurstReasonMaxVMs
	switch {
	case in.VMHours >= in.Settings.MaxVMHoursPerDay:
		limit, held = 0, api.BurstReasonHoursCap
	case in.USD >= in.Settings.MaxUSDPerDay:
		limit, held = 0, api.BurstReasonSpendCap
	}
	for i, j := range candidates {
		g := &out.Groups[j.group]
		if taken[i] {
			g.Reason = cmp.Or(g.Reason, api.BurstReasonIdleRunner) // a limit says more
			continue
		}
		if out.Wanted < limit {
			g.Wanted++
			out.Wanted++
			continue
		}
		g.Reason, out.Reason = held, held
		out.Unserved++
	}
	if in.Stale {
		out.Reason = api.BurstReasonStale
	}
	// From half of a day's limit on, the rest is for jobs that were seen: kept
	// VMs alone never use it up (#801).
	half := in.VMHours >= in.Settings.MaxVMHoursPerDay/2 || in.USD >= in.Settings.MaxUSDPerDay/2
	if in.Incomplete && len(in.Settings.Pools) > 0 && !half {
		out.Kept = max(min(in.Last, limit)-out.Wanted, 0)
		out.Wanted += out.Kept
	}
	return out
}

// idleTakes says which jobs (oldest first) our idle runners take: one job per
// runner, as many jobs as possible, an older one before a newer. idle is each
// group's idle runners.
func idleTakes(jobs []job, idle [][]int) []bool {
	taken := make([]bool, len(jobs))
	has := map[int]int{} // runner → the group of the job it takes
	// free finds a runner for one more job of group, moving a runner's
	// present job to another runner where that helps.
	var free func(group int, tried map[int]bool) bool
	free = func(group int, tried map[int]bool) bool {
		for _, r := range idle[group] {
			if tried[r] {
				continue
			}
			tried[r] = true
			if other, busy := has[r]; !busy || free(other, tried) {
				has[r] = group
				return true
			}
		}
		return false
	}
	for i, j := range jobs {
		taken[i] = free(j.group, map[int]bool{})
	}
	return taken
}

// PoolFor is the index of the first pool that may serve jobs of repo asking
// for labels: it names the repo, and its runners carry every label. -1: none.
func PoolFor(pools []api.BurstPool, repo string, labels []string) int {
	return slices.IndexFunc(pools, func(p api.BurstPool) bool {
		if !slices.ContainsFunc(p.Repos, func(r string) bool { return strings.EqualFold(r, repo) }) {
			return false
		}
		fit, _ := routing.Fits(p.Labels, false, labels)
		return fit == routing.FitYes
	})
}
