package server

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func parseRunnerGroups(raw string) (map[string]bool, string) {
	if raw == "" {
		return nil, ""
	}
	values := strings.SplitN(raw, ",", 21)
	if len(values) > 20 {
		return nil, "at most 20 runner groups"
	}
	groups := make(map[string]bool, len(values))
	for _, value := range values {
		owner, id, ok := strings.Cut(strings.ToLower(strings.TrimSpace(value)), ":")
		n, err := strconv.ParseInt(id, 10, 64)
		if !ok || !orgLoginRE.MatchString(owner) ||
			strings.Trim(id, "0123456789") != "" || err != nil || n <= 0 {
			return nil, "runner groups must be owner:id with a positive numeric id"
		}
		groups[runnerGroupKey(owner, n)] = true
	}
	return groups, ""
}

func runnerGroupKey(owner string, id int64) string {
	return owner + ":" + strconv.FormatInt(id, 10)
}

type runnerGroupMember struct {
	id            int64
	key           string
	name          string // GitHub's name for it, "" when the snapshot has none
	repos, labels []string
	fresh         bool
	verifiedAt    time.Time          // when GitHub gave the membership; zero when not known
	state         *store.RunnerState // nil when the snapshot has none
}

type runnerGroupsInventory struct {
	options []api.RunnerGroupOption
	status  string
	members map[string]map[int64]runnerGroupMember
	// names: owner → runner name → GitHub runner id, -1 when two members
	// share the name (never matched).
	names   map[string]map[string]int64
	watched map[string][]string
	// read: owner → when GitHub gave the stored groups, members or none.
	read map[string]listRead
	sync api.GitHubStatus // the last sync, for expires
	// poll is the interval in effect, for how old a runner list may be.
	poll time.Duration
}

// expires is when a list GitHub gave at read stops being current: after
// maxAge, or, for one that was current at the last sync, when the next sync,
// which refreshes it, was due (GitHubStatus.CurrentUntil).
func (g runnerGroupsInventory) expires(read time.Time, maxAge time.Duration) time.Time {
	at := read.Add(maxAge)
	if g.sync.CurrentUntil != nil && g.sync.LastSuccessAt != nil && !at.Before(*g.sync.LastSuccessAt) {
		at = maxTime(at, *g.sync.CurrentUntil)
	}
	return at
}

// member is the group membership of a fleet runner: by its GitHub runner id
// when the agent reported one, else by its name in the owner, the rule
// runnerMatchesJob uses for jobs. A reported id never falls back to the
// name, so a name match can't override a conflicting id, and is no match when
// GitHub names that member differently.
func (g runnerGroupsInventory) member(owner string, id int64, name string) runnerGroupMember {
	if id == 0 && name != "" {
		id = g.names[owner][name]
	}
	if id <= 0 {
		return runnerGroupMember{}
	}
	m := g.members[owner][id]
	if !sameName(m.name, name) {
		return runnerGroupMember{}
	}
	return m
}

// hasName: GitHub lists a runner of owner with that name, whatever its id.
func (g runnerGroupsInventory) hasName(owner, name string) bool {
	for n := range g.names[owner] {
		if strings.EqualFold(n, name) {
			return true
		}
	}
	return false
}

// sameName is what a match by runner id needs too: where GitHub and the agent
// both have a name for it, the same one. A repo's runner ids and its org's
// are separate numbers and can coincide (#186).
func sameName(a, b string) bool { return a == "" || b == "" || strings.EqualFold(a, b) }

// runnerIdentity is a fleet runner as group matching sees it: its owner
// (runnerOwner), reported GitHub runner id (0 when none) and name.
type runnerIdentity struct {
	owner string
	id    int64
	name  string
	// listed: GitHub's own runner list for the repo in owner has it.
	listed bool
}

// registrations is fleet with each runner where GitHub has it registered. An
// agent can report a repo for a runner GitHub has at org level: an observe
// entry is what an operator typed (#501). When the exact GitHub runner id is
// a member of a runner group of that repo's owner, GitHub's record wins and
// owner becomes the org. Never by name alone, and never when it could be
// another runner: the repo's own runner list has it, GitHub names the member
// differently (repo and org runner ids can collide, #186), or two fleet
// runners claim the id.
func (g runnerGroupsInventory) registrations(fleet []runnerIdentity) []runnerIdentity {
	claim := func(r runnerIdentity) (owner string, ok bool) {
		owner, repo, isRepo := strings.Cut(r.owner, "/")
		if r.id <= 0 || g.member(owner, r.id, r.name).key == "" || isRepo && (repo == "" || r.listed) {
			return "", false
		}
		return owner, true
	}
	claims := map[string]int{}
	for _, r := range fleet {
		if owner, ok := claim(r); ok {
			claims[runnerGroupKey(owner, r.id)]++
		}
	}
	out := slices.Clone(fleet)
	for i, r := range fleet {
		if owner, ok := claim(r); ok && claims[runnerGroupKey(owner, r.id)] == 1 {
			out[i].owner = owner
		}
	}
	return out
}

// groupMatcher is member with SPEC.md §7.3's ambiguity rules over one
// fleet, the one matcher for group labels and the runner group filter.
type groupMatcher struct {
	groups    runnerGroupsInventory
	claimed   map[string]bool
	named     map[[2]string]int
	flattened map[string]bool
}

// matcher prepares member for fleet. A name match stands for one GitHub
// runner only when nothing else can be it: no fleet runner reported the
// member's id, exactly one fleet runner without an id has that owner and
// name (a re-registration can leave an old row with the same name), and
// the owner is not also a watched repo's flattened systemd/service slug
// (owner-repo), which a repo runner's identity would carry.
func (g runnerGroupsInventory) matcher(fleet []runnerIdentity) groupMatcher {
	m := groupMatcher{groups: g, claimed: map[string]bool{}, named: map[[2]string]int{}, flattened: map[string]bool{}}
	for _, r := range fleet {
		if r.id != 0 {
			m.claimed[runnerGroupKey(r.owner, r.id)] = true
		} else {
			m.named[[2]string{r.owner, r.name}]++
		}
	}
	for _, repos := range g.watched {
		for _, repo := range repos {
			m.flattened[strings.ReplaceAll(repo, "/", "-")] = true
		}
	}
	return m
}

func (m groupMatcher) member(r runnerIdentity) runnerGroupMember {
	member := m.groups.member(r.owner, r.id, r.name)
	if r.id == 0 && member.key != "" && (m.claimed[runnerGroupKey(r.owner, m.groups.names[r.owner][r.name])] ||
		m.named[[2]string{r.owner, r.name}] != 1 || m.flattened[r.owner]) {
		return runnerGroupMember{}
	}
	return member
}

func (s *Server) runnerGroupInventory(ctx context.Context, now time.Time) (runnerGroupsInventory, error) {
	out := runnerGroupsInventory{options: []api.RunnerGroupOption{}, status: "unavailable"}
	if s.Cfg.Demo {
		return out, nil
	}
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return out, err
	}
	watch, owners := runnerGroupWatch(settings.WatchedRepos)
	if len(owners) == 0 {
		return out, nil
	}
	stored, err := s.Store.RunnerGroupSnapshots(ctx, owners)
	if err != nil {
		return out, err
	}
	out.watched = watch
	out.members = make(map[string]map[int64]runnerGroupMember, len(stored))
	out.read = make(map[string]listRead, len(stored))
	out.names = make(map[string]map[string]int64, len(stored))
	cred, err := s.pollingCredential(ctx)
	if err != nil {
		return out, err
	}
	fresh, retained := 0, 0
	pollInterval := time.Duration(cred.pollIntervalS(settings.PollIntervalS)) * time.Second
	out.poll = pollInterval
	// Allow the normal refresh interval plus one polling opportunity.
	maxAge := max(pollInterval, runnerGroupRefreshInterval) + pollInterval + runnerGroupRefreshTimeout
	if out.sync, err = s.Store.JobGitHubStatus(ctx); err != nil {
		return out, err
	}
	for _, owner := range owners {
		snapshot := stored[owner]
		if !snapshot.Verified {
			continue
		}
		retained++
		expires := out.expires(snapshot.AttemptAt, maxAge)
		current := snapshot.LastOK && cred.Problem == nil && cred.GroupKey != "" && snapshot.Credential == cred.GroupKey &&
			slices.Equal(snapshot.Watched, watch[owner]) && now.Before(expires)
		if current {
			fresh++
		}
		members, names := make(map[int64]runnerGroupMember), make(map[string]int64)
		out.members[owner], out.names[owner] = members, names
		out.read[owner] = listRead{at: snapshot.VerifiedAt, fresh: current}
		for _, group := range snapshot.Groups {
			key := runnerGroupKey(owner, group.ID)
			out.options = append(out.options, api.RunnerGroupOption{Key: key, Owner: owner, ID: group.ID, Name: group.Name})
			for id, labels := range group.Members {
				var state *store.RunnerState
				if st, ok := group.States[id]; ok {
					state = &st
				}
				members[id] = runnerGroupMember{id: id, state: state, key: key, name: group.Names[id], repos: group.Repos, labels: labels, fresh: current, verifiedAt: snapshot.VerifiedAt}
				if name := group.Names[id]; name != "" {
					if _, dup := names[name]; dup {
						names[name] = -1
					} else {
						names[name] = id
					}
				}
			}
		}
	}
	switch {
	case fresh == len(owners):
		out.status = "available"
	case fresh > 0:
		out.status = "partial"
	case retained > 0:
		out.status = "stale"
	}
	slices.SortFunc(out.options, func(a, b api.RunnerGroupOption) int { return strings.Compare(a.Key, b.Key) })
	return out, nil
}
