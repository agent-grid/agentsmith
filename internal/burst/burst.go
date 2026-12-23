// Package burst decides how many on-demand cloud VMs the jobs waiting now
// call for (SPEC.md §3.7). It is a pure decision: it reads nothing, starts
// nothing and knows no cloud. Which runner can take which job is
// internal/routing's answer, passed in.
package burst

import (
	"cmp"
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
	// IdleEligible: idle runners known to be able to take these jobs.
	IdleEligible int
}

// Input is everything one decision depends on.
type Input struct {
	Now      time.Time
	Settings api.BurstSettings
	Groups   []Group
	// Stale: GitHub has not been read recently, so the queue is not known.
	Stale bool
	// VMHours used in the last 24 hours, and what they cost.
	VMHours, USD float64
}

// Decision is how many VMs should exist now, and why, per group in the
// order given. Groups on GitHub-hosted labels or without labels are left
// out: burst never serves them.
type Decision struct {
	Wanted   int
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

// Decide applies the trigger rules of SPEC.md §3.7 in order.
func Decide(in Input) Decision {
	var out Decision
	type job struct {
		group   int
		created time.Time
	}
	var candidates []job
	wait := time.Duration(in.Settings.WaitS) * time.Second
	for _, g := range in.Groups {
		if len(g.Jobs) == 0 || len(g.Labels) == 0 || routing.Hosted(g.Labels) {
			continue
		}
		d := GroupDecision{Repo: g.Repo, Labels: g.Labels, Waiting: len(g.Jobs), Oldest: slices.MinFunc(g.Jobs, time.Time.Compare)}
		var overdue []job
		for _, t := range g.Jobs {
			if in.Now.Sub(t) > wait {
				overdue = append(overdue, job{len(out.Groups), t})
			}
		}
		d.Overdue = len(overdue)
		switch {
		case in.Stale:
			d.Reason = api.BurstReasonStale
		case d.Overdue == 0:
			d.Reason = api.BurstReasonNotOverdue
		case PoolFor(in.Settings.Pools, g.Repo, g.Labels) < 0:
			d.Reason = api.BurstReasonNoPool
		case g.IdleEligible > 0:
			d.Reason = api.BurstReasonIdleRunner
		default:
			candidates = append(candidates, overdue...)
		}
		out.Groups = append(out.Groups, d)
	}
	limit, held := in.Settings.MaxVMs, api.BurstReasonMaxVMs
	switch {
	case in.VMHours >= in.Settings.MaxVMHoursPerDay:
		limit, held = 0, api.BurstReasonHoursCap
	case in.USD >= in.Settings.MaxUSDPerDay:
		limit, held = 0, api.BurstReasonSpendCap
	}
	// Oldest job first, whichever group it is in.
	slices.SortStableFunc(candidates, func(a, b job) int {
		return cmp.Or(a.created.Compare(b.created), cmp.Compare(a.group, b.group))
	})
	for i, j := range candidates {
		g := &out.Groups[j.group]
		if i < limit {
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
	return out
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
