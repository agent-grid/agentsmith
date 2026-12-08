package server

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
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
	key           string
	repos, labels []string
	fresh         bool
}

type runnerGroupsInventory struct {
	options []api.RunnerGroupOption
	status  string
	members map[string]map[int64]runnerGroupMember
	// names: owner → runner name → GitHub runner id, -1 when two members
	// share the name (never matched).
	names   map[string]map[string]int64
	watched map[string][]string
}

// member is the group membership of a fleet runner: by its GitHub runner id
// when the agent reported one, else by its name in the owner, the rule
// runnerMatchesJob uses for jobs. A reported id never falls back to the
// name, so a name match can't override a conflicting id.
func (g runnerGroupsInventory) member(owner string, id int64, name string) runnerGroupMember {
	if id == 0 && name != "" {
		id = g.names[owner][name]
	}
	if id <= 0 {
		return runnerGroupMember{}
	}
	return g.members[owner][id]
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
	out.names = make(map[string]map[string]int64, len(stored))
	cred, err := s.pollingCredential(ctx)
	if err != nil {
		return out, err
	}
	fresh, retained := 0, 0
	pollInterval := time.Duration(settings.PollIntervalS) * time.Second
	// Allow the normal refresh interval plus one polling opportunity.
	maxAge := max(pollInterval, runnerGroupRefreshInterval) + pollInterval + runnerGroupRefreshTimeout
	for _, owner := range owners {
		snapshot := stored[owner]
		if !snapshot.Verified {
			continue
		}
		retained++
		current := snapshot.LastOK && cred.Problem == nil && cred.GroupKey != "" && snapshot.Credential == cred.GroupKey &&
			slices.Equal(snapshot.Watched, watch[owner]) && now.Before(snapshot.AttemptAt.Add(maxAge))
		if current {
			fresh++
		}
		members, names := make(map[int64]runnerGroupMember), make(map[string]int64)
		out.members[owner], out.names[owner] = members, names
		for _, group := range snapshot.Groups {
			key := runnerGroupKey(owner, group.ID)
			out.options = append(out.options, api.RunnerGroupOption{Key: key, Owner: owner, ID: group.ID, Name: group.Name})
			for id, labels := range group.Members {
				members[id] = runnerGroupMember{key: key, repos: group.Repos, labels: labels, fresh: current}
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
