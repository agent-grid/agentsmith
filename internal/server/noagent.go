package server

// Runners GitHub lists and no agent reports (SPEC.md §3.5 "Runners without an
// agent"): counted from the runner lists the sync already stores, apart from
// the agent-reported numbers.

import (
	"cmp"
	"context"
	"maps"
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
	// lists: watched repo, or owner → its list that is counted from, whatever
	// is on it. unread: → why it is not known.
	lists   map[string]listRead
	unread  map[string]api.NoAgentUnknown
	watched []string
}

// listRead is one stored runner list: when GitHub gave it, and whether that is
// still current.
type listRead struct {
	checked  bool // complete registration fields and pagination verified
	deferred bool // routine sync inside the pause after a successful checked read
	at       time.Time
	fresh    bool
	old      bool // too old for the scaler (newestLists)
	// noAccess: read by the scaler since (useList), and which repos the
	// organization's groups allow is not current.
	noAccess bool
}

// listedRunner is one online runner GitHub lists that no agent reports.
type listedRunner struct {
	scope  string // "owner/repo" or "owner"
	id     int64
	name   string
	os     string // GitHub's word
	labels []string
	busy   bool
	repos  []string // of an org runner: those its group allows, as last read
	group  string   // of an org runner: its group's key, "owner:id"
	listRead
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
	l.watched, l.lists, l.unread = watched, map[string]listRead{}, map[string]api.NoAgentUnknown{}
	unread := func(scope, reason string) { l.unread[scope] = api.NoAgentUnknown{Scope: scope, Reason: reason} }
	// Which runners were dropped is remembered this long, and no list older
	// than that is counted from.
	oldest := now.Add(-store.SampleRetention)
	usable := func(scope string, list listRead) bool {
		switch {
		case list.at.IsZero():
			unread(scope, api.LabelsListNotRead)
		case list.at.Before(oldest):
			at := list.at.UTC()
			l.unread[scope] = api.NoAgentUnknown{Scope: scope, Reason: api.NoAgentListTooOld, ReadAt: &at}
		default:
			l.lists[scope] = list
			return true
		}
		return false
	}
	add := func(r listedRunner) {
		if !slices.ContainsFunc(agents, func(a agentRunner) bool { return a.is(r.scope, r.id, r.name) }) {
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
			unread(repo, reason)
			continue
		}
		list := listRead{at: why.readAt[repo], fresh: now.Before(groups.expires(why.readAt[repo], maxAge))}
		if !usable(repo, list) {
			continue
		}
		for _, g := range gh[repo] {
			if strings.EqualFold(g.Status, "online") {
				add(listedRunner{scope: repo, id: g.ID, name: g.Name, os: g.OS, labels: g.Labels, busy: g.Busy, listRead: list})
			}
		}
	}
	for _, repo := range watched {
		owner := repoOwner(repo)
		if _, read := groups.members[owner]; !read {
			unread(owner, api.LabelsGroupsUnread)
		}
	}
	for owner, members := range groups.members {
		// Saved by an older version, without states: read again within minutes.
		if slices.ContainsFunc(slices.Collect(maps.Values(members)), func(m runnerGroupMember) bool { return m.state == nil }) {
			unread(owner, api.LabelsListNotRead)
			continue
		}
		if !usable(owner, groups.read[owner]) {
			continue
		}
		for id, m := range members {
			if m.state.Online && m.labels != nil {
				add(listedRunner{scope: owner, id: id, name: m.name, os: m.state.OS, labels: m.labels, busy: m.state.Busy, repos: m.repos, group: m.key,
					listRead: groups.read[owner]})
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
// whole seconds, as stored: in the same second the drop wins, since a runner
// left out comes back with the next list, and one counted twice is wrong now.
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
			return d.At.Unix() >= r.at.Unix() && a.is(r.scope, r.id, r.name)
		})
	})
	return nil
}

// read is what a count over repos' runners without an agent says of its own
// source, from the lists behind them and never from what is on those: an old
// list without such a runner lacks the ones that started since. When the
// oldest was read, whether one is not current, and which are not known at all.
func (l fleetListing) read(repos []string, stale bool) api.NoAgentRead {
	var out api.NoAgentRead
	if l.unread == nil { // a runner filter: these runners are in no number
		return out
	}
	seen := map[string]bool{}
	note := func(scope string, u api.NoAgentUnknown) {
		if u.Reason != "" && !seen[scope] {
			seen[scope] = true
			out.NoAgentUnknown = append(out.NoAgentUnknown, u)
		}
	}
	look := func(scope string) {
		note(scope, l.unread[scope])
		if list, ok := l.lists[scope]; ok {
			if at := list.at.UTC(); out.NoAgentAsOf == nil || at.Before(*out.NoAgentAsOf) {
				out.NoAgentAsOf = &at
			}
			out.NoAgentStale = out.NoAgentStale || stale || !list.fresh
		}
	}
	for _, repo := range repos {
		repo = strings.ToLower(repo)
		if !slices.Contains(l.watched, repo) {
			note(repo, api.NoAgentUnknown{Scope: repo, Reason: api.LabelsNotWatched})
			continue
		}
		look(repo)
		look(repoOwner(repo))
	}
	slices.SortFunc(out.NoAgentUnknown, func(a, b api.NoAgentUnknown) int { return strings.Compare(a.Scope, b.Scope) })
	return out
}

// named lists the runners without an agent by name, for the Machines page: those
// that serve one of repos (every one without a project filter) and that the
// runner filter selects, by the same labels and groups as the fleet's own.
// nil when no list is looked at (a demo server).
func (l fleetListing) named(repos []string, filter runnerFilter, stale bool) *api.NoAgentRunners {
	if l.unread == nil {
		return nil
	}
	var in []listedRunner
	for _, r := range l.noAgent {
		fit, _ := routing.Fits(r.labels, false, filter.labels)
		if fit == routing.FitYes && (len(repos) == 0 || r.canTake(nil, repos)) && (len(filter.groups) == 0 || filter.groups[r.group]) {
			in = append(in, r)
		}
	}
	slices.SortStableFunc(in, func(a, b listedRunner) int {
		return cmp.Or(strings.Compare(a.scope, b.scope), strings.Compare(strings.ToLower(a.name), strings.ToLower(b.name)))
	})
	out := &api.NoAgentRunners{Items: []api.NoAgentRunner{}}
	for i, r := range in {
		if i == api.MaxNoAgentRunners {
			out.More = len(in) - i
			break
		}
		out.Items = append(out.Items, api.NoAgentRunner{Name: r.name, Scope: r.scope, Labels: nonNil(r.labels), Busy: r.busy})
	}
	if len(repos) == 0 {
		repos = l.watched
	}
	if len(filter.groups) > 0 { // only the lists of these groups' orgs can have one
		other := func(scope string) bool {
			for key := range filter.groups {
				if owner, _, _ := strings.Cut(key, ":"); owner == scope {
					return false
				}
			}
			return true
		}
		l.lists, l.unread = maps.Clone(l.lists), maps.Clone(l.unread)
		maps.DeleteFunc(l.lists, func(scope string, _ listRead) bool { return other(scope) })
		maps.DeleteFunc(l.unread, func(scope string, _ api.NoAgentUnknown) bool { return other(scope) })
	}
	out.NoAgentRead = l.read(repos, stale)
	return out
}

// noAgentGroup adds to a waiting group the runners without an agent that can
// take it: their own counts, and one entry of matching without a machine.
func (l fleetListing) noAgentGroup(ag *api.WaitingGroup, g routing.Group, stale bool) {
	entry := api.WaitingMachine{NoAgent: true, Pressure: []string{}}
	for _, r := range l.noAgent {
		if !r.canTake(g.Labels, []string{g.Repo}) {
			continue
		}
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
	ag.NoAgentRead = l.read([]string{g.Repo}, stale)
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
	row.NoAgentRead = l.read(agents.Repos, stale)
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
// the lists behind the pools' repos: stale here means that one is old, so what
// is on it was left out and what started since is missing.
func (l fleetListing) burstNoAgent(pools []api.BurstPool) (idle []routing.Runner, existing int, read api.NoAgentRead) {
	var repos []string
	for _, p := range pools {
		repos = append(repos, p.Repos...)
	}
	for _, r := range l.noAgent {
		if !r.fresh {
			continue // it may be gone: never held against a waiting job
		}
		if !r.busy {
			idle = append(idle, r.routing())
		}
		if slices.ContainsFunc(pools, func(p api.BurstPool) bool { return r.canTake(p.Labels, p.Repos) }) {
			existing++
		}
	}
	return idle, existing, l.read(repos, false)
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
	c.NoAgentRead = l.read(l.watched, stale)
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
