package server

// Runners GitHub lists and no agent reports (SPEC.md §3.5 "Runners without an
// agent"): counted from the runner lists the sync already stores, apart from
// the agent-reported numbers.

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/store"
)

// fleetListing is what GitHub's runner lists hold beside the fleet's runners.
type fleetListing struct {
	unplaced map[string][][]string // repo → labels of listed runners no machine reports, online or not
	// noAgent: online, and no agent's runner. Only when every repo was asked for.
	noAgent []listedRunner
	// unread: watched repo, or owner → why its list is not known.
	unread  map[string]string
	watched []string
}

// listedRunner is one online runner GitHub lists that no agent reports.
type listedRunner struct {
	scope  string // "owner/repo" or "owner"
	id     int64
	name   string
	os     string // GitHub's word
	labels []string
	busy   bool
	repos  []string  // of an org runner: those its group allows, as last read
	readAt time.Time // when GitHub said so
	fresh  bool
}

func (r listedRunner) routing() routing.Runner {
	return routing.Runner{Scope: r.scope, Labels: r.labels, Busy: r.busy, Repos: r.repos}
}

// canTake: it carries every label and is able to serve one of repos.
func (r listedRunner) canTake(labels []string, repos []string) bool {
	if fit, _ := routing.Fits(r.labels, false, labels); fit != routing.FitYes {
		return false
	}
	return slices.ContainsFunc(repos, func(repo string) bool {
		able, _ := routing.Access(r.scope, r.repos, repo)
		return able
	})
}

// agentRunner is a runner an agent reports, as the lists are matched to it.
type agentRunner struct {
	scope, name string // lower-case; scope as GitHub has it, "" when not known
	id          int64  // the GitHub runner id it reports, 0 when none
	placed      int64  // the id of the listed runner it was matched to, 0 when none
}

// is reports whether the runner listed at scope can be a: by the match
// already made (id, then name), and for one not matched to any, by the same
// id or the same name in a scope that may be its own. A runner whose
// registration is not certain is then never counted a second time.
func (a agentRunner) is(scope string, id int64, name string) bool {
	if a.placed != 0 {
		return a.scope == scope && a.placed == id
	}
	owner, _, isRepo := strings.Cut(scope, "/")
	aOwner, _, aIsRepo := strings.Cut(a.scope, "/")
	related := a.scope == "" || a.scope == scope || owner == aOwner && isRepo != aIsRepo ||
		a.scope == strings.ReplaceAll(scope, "/", "-") // a service's flattened owner-repo
	return related && (a.id != 0 && a.id == id && sameName(a.name, name) || name != "" && a.name == strings.ToLower(name))
}

// listNoAgent fills l's noAgent and unread from the watched repos' stored
// lists (gh) and the runner groups' members. A runner an agent has dropped
// since its list was read is none of these: the list is from before, so only
// a newer one can say that it still runs, now without an agent.
func (s *Server) listNoAgent(ctx context.Context, now time.Time, l *fleetListing, agents []agentRunner, watched []string,
	gh map[string]map[string]store.GitHubRunnerRow, groups runnerGroupsInventory) error {
	l.watched, l.unread = watched, map[string]string{}
	// Which runners were dropped is remembered this long, and no list older
	// than that is counted from.
	oldest := now.Add(-store.SampleRetention)
	add := func(r listedRunner) {
		if r.readAt.Before(oldest) {
			l.unread[r.scope] = api.LabelsListNotRead
		} else if !slices.ContainsFunc(agents, func(a agentRunner) bool { return a.is(r.scope, r.id, r.name) }) {
			l.noAgent = append(l.noAgent, r)
		}
	}
	maxAge := (runnerListCycles+1)*groups.poll + runnerGroupRefreshTimeout
	why := labelsUnknownReasons{s: s, groups: groups, refused: map[string]string{}}
	for _, repo := range watched {
		reason, err := why.reason(ctx, repo, true)
		if err != nil {
			return err
		}
		if reason != api.LabelsNotListed { // not read
			l.unread[repo] = reason
			continue
		}
		for _, g := range gh[repo] {
			if strings.EqualFold(g.Status, "online") {
				add(listedRunner{scope: repo, id: g.ID, name: g.Name, os: g.OS, labels: g.Labels, busy: g.Busy, readAt: g.SeenAt,
					fresh: now.Before(groups.expires(g.SeenAt, maxAge))})
			}
		}
	}
	for _, repo := range watched {
		owner := repoOwner(repo)
		if _, read := groups.members[owner]; !read {
			l.unread[owner] = api.LabelsGroupsUnread
		}
	}
	for owner, members := range groups.members {
		for id, m := range members {
			switch {
			case m.state == nil: // saved by an older version: read again within minutes
				l.unread[owner] = api.LabelsListNotRead
			case m.state.Online && m.labels != nil:
				add(listedRunner{scope: owner, id: id, name: m.name, os: m.state.OS, labels: m.labels, busy: m.state.Busy, repos: m.repos,
					readAt: m.verifiedAt, fresh: m.fresh})
			}
		}
	}
	if err := s.leaveOutDropped(ctx, l); err != nil {
		return err
	}
	slices.SortFunc(l.noAgent, func(a, b listedRunner) int {
		return cmp.Or(strings.Compare(a.scope, b.scope), cmp.Compare(a.id, b.id))
	})
	return nil
}

// leaveOutDropped takes out of l.noAgent each runner that an agent stopped
// reporting at or after the time its list was read. Times are compared in
// whole seconds, as stored.
func (s *Server) leaveOutDropped(ctx context.Context, l *fleetListing) error {
	if len(l.noAgent) == 0 {
		return nil
	}
	var names []string
	var ids []int64
	for _, r := range l.noAgent {
		names, ids = append(names, r.name), append(ids, r.id)
	}
	dropped, err := s.Store.DroppedRunners(ctx, names, ids)
	if err != nil {
		return err
	}
	l.noAgent = slices.DeleteFunc(l.noAgent, func(r listedRunner) bool {
		return slices.ContainsFunc(dropped, func(d store.DroppedRunner) bool {
			a := agentRunner{scope: strings.ToLower(d.Scope), name: strings.ToLower(d.Name), id: d.ID}
			return d.At.Unix() >= r.readAt.Unix() && a.is(r.scope, r.id, r.name)
		})
	})
	return nil
}

// read is what a count over repos' runners without an agent says of its own
// source: when the counted ones were read (the oldest), whether that is not
// current, and the lists that are not known at all.
func (l fleetListing) read(counted []listedRunner, repos []string, stale bool) api.NoAgentRead {
	var out api.NoAgentRead
	for _, r := range counted {
		if at := r.readAt.UTC(); !at.IsZero() && (out.NoAgentAsOf == nil || at.Before(*out.NoAgentAsOf)) {
			out.NoAgentAsOf = &at
		}
		out.NoAgentStale = out.NoAgentStale || stale || !r.fresh
	}
	if l.unread == nil {
		return out
	}
	seen := map[string]bool{}
	note := func(scope, reason string) {
		if reason != "" && !seen[scope] {
			seen[scope] = true
			out.NoAgentUnknown = append(out.NoAgentUnknown, api.NoAgentUnknown{Scope: scope, Reason: reason})
		}
	}
	for _, repo := range repos {
		repo = strings.ToLower(repo)
		if !slices.Contains(l.watched, repo) {
			note(repo, api.LabelsNotWatched)
			continue
		}
		note(repo, l.unread[repo])
		note(repoOwner(repo), l.unread[repoOwner(repo)])
	}
	slices.SortFunc(out.NoAgentUnknown, func(a, b api.NoAgentUnknown) int { return strings.Compare(a.Scope, b.Scope) })
	return out
}

// noAgentGroup adds to a waiting group the runners without an agent that can
// take it: their own counts, and one entry of matching without a machine.
func (l fleetListing) noAgentGroup(ag *api.WaitingGroup, g routing.Group, stale bool) {
	entry := api.WaitingMachine{NoAgent: true, Pressure: []string{}}
	var counted []listedRunner
	for _, r := range l.noAgent {
		if !r.canTake(g.Labels, []string{g.Repo}) {
			continue
		}
		counted = append(counted, r)
		entry.Runners++
		if r.busy {
			entry.Busy++
		}
		if x := routing.ReservedLabel(r.labels); x != "" {
			entry.Reserved++
			entry.ReservedLabels = addSorted(entry.ReservedLabels, x)
		}
	}
	ag.EligibleNoAgent, ag.EligibleBusyNoAgent = entry.Runners, entry.Busy
	ag.NoAgentRead = l.read(counted, []string{g.Repo}, stale)
	if entry.Runners > 0 {
		ag.Matching = append(ag.Matching, entry)
	}
}

// noAgentCapability adds to a label set's row the runners without an agent:
// both is the same set over the agents' runners and these.
func (l fleetListing) noAgentCapability(row *api.LabelCapability, agents, both routing.Capability, stale bool) {
	row.RunnersNoAgent, row.BusyNoAgent = both.Runners-agents.Runners, both.Busy-agents.Busy
	row.IdleNoAgent = row.RunnersNoAgent - row.BusyNoAgent
	row.WaitingRunnersNoAgent = both.WaitingRunners - agents.WaitingRunners
	row.IdleCanTakeNoAgent = both.IdleCanTake - agents.IdleCanTake
	row.WaitingMatchedNoAgent = agents.WaitingUnmatched - both.WaitingUnmatched
	var counted []listedRunner
	for _, r := range l.noAgent {
		if r.canTake(agents.Labels, agents.Repos) {
			counted = append(counted, r)
		}
	}
	row.NoAgentRead = l.read(counted, agents.Repos, stale)
}

// withNoAgent is runners and then the listed ones as the matcher sees them.
func (l fleetListing) withNoAgent(runners []routing.Runner) []routing.Runner {
	out := slices.Clone(runners)
	for _, r := range l.noAgent {
		out = append(out, r.routing())
	}
	return out
}

// burstNoAgent is what the dry run takes from the runners without an agent:
// the current idle ones are runners like the fleet's own, and the current
// ones a pool's VMs would look like count as VMs that exist. read speaks of
// the lists behind the pools' repos: stale here means that runners were left
// out because their list is old.
func (l fleetListing) burstNoAgent(pools []api.BurstPool) (idle []routing.Runner, existing int, read api.NoAgentRead) {
	var repos []string
	for _, p := range pools {
		repos = append(repos, p.Repos...)
	}
	var counted []listedRunner
	old := false
	for _, r := range l.noAgent {
		serves := slices.ContainsFunc(repos, func(repo string) bool { able, _ := routing.Access(r.scope, r.repos, repo); return able })
		if !r.fresh {
			old = old || serves
			continue // it may be gone: never held against a waiting job
		}
		if serves {
			counted = append(counted, r)
		}
		if !r.busy {
			idle = append(idle, r.routing())
		}
		if slices.ContainsFunc(pools, func(p api.BurstPool) bool { return r.canTake(p.Labels, p.Repos) }) {
			existing++
		}
	}
	read = l.read(counted, repos, false)
	read.NoAgentStale = old
	return idle, existing, read
}

// capacityNoAgent counts them per OS pool of Capacity, now.
func (l fleetListing) capacityNoAgent(c *api.Capacity, stale bool) {
	for _, r := range l.noAgent {
		pools := []*api.CapacityPool{&c.Fleet}
		if i := slices.IndexFunc(c.Pools, func(p api.CapacityPool) bool { return p.Name == listedOS(r.os) }); i >= 0 {
			pools = append(pools, &c.Pools[i])
		}
		for _, p := range pools {
			p.RunnersNoAgent++
			if r.busy {
				p.BusyNoAgent++
			}
		}
	}
	c.NoAgentRead = l.read(l.noAgent, l.watched, stale)
}

// listedOS is a pool's name for GitHub's OS word.
func listedOS(os string) string {
	switch os = strings.ToLower(os); os {
	case "macos":
		return "darwin"
	case "win":
		return "windows"
	}
	return os
}
