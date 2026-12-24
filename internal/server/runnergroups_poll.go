package server

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

const (
	runnerGroupRefreshInterval = 5 * time.Minute
	runnerGroupRefreshTimeout  = 30 * time.Second
	runnerGroupRequestLimit    = 250     // per poll cycle, within the shared GitHub budget
	maxGroupLabelBytes         = 2 << 20 // per owner
)

func runnerGroupWatch(repos []string) (map[string][]string, []string) {
	watch := map[string][]string{}
	var owners []string
	for _, repo := range store.CanonicalJobRepos(repos) {
		owner, _, ok := strings.Cut(repo, "/")
		if !ok || !validRepo(repo) {
			continue
		}
		if _, found := watch[owner]; !found {
			owners = append(owners, owner)
		}
		watch[owner] = append(watch[owner], repo)
	}
	for _, repos := range watch {
		slices.Sort(repos)
	}
	slices.Sort(owners)
	return watch, owners
}

func (s *Server) refreshRunnerGroups(ctx context.Context, client *github.Client, cred pollCredential, repos []string, pollInterval time.Duration) {
	public := map[string]bool{} // what this refresh reads
	defer func() {
		if ctx.Err() != nil {
			return
		}
		if err := s.saveVisibility(ctx, repos, public); err != nil {
			s.Log.Warn("could not save which repositories are public")
		}
	}()
	watch, owners := runnerGroupWatch(repos)
	if len(owners) == 0 {
		return
	}
	stored, err := s.Store.RunnerGroupSnapshots(ctx, owners)
	if err != nil {
		s.Log.Warn("could not read runner group refresh state")
		return
	}
	// Oldest attempts first so many watched organizations share a bounded
	// cycle. Leave job polling's error and success state independent.
	slices.SortStableFunc(owners, func(a, b string) int { return stored[a].AttemptAt.Compare(stored[b].AttemptAt) })
	groupClient := *client
	if cred.Source == api.SourceApp {
		groupClient.Auth = appAuth{s: s, connectionID: cred.GroupKey}
	}
	refreshCtx, cancel := context.WithTimeout(ctx, runnerGroupRefreshTimeout)
	defer cancel()
	limit, err := s.hourlyLimit(ctx, cred)
	if err != nil {
		s.Log.Warn("could not read the GitHub request limit")
		return
	}
	requests := 0
	groupClient.BeforeRequest = func(ctx context.Context, path string) error {
		if requests >= runnerGroupRequestLimit {
			return github.ErrPagination
		}
		if err := client.BeforeRequest(ctx, path); err != nil {
			return err
		}
		requests++
		return nil
	}
	for _, owner := range owners {
		if refreshCtx.Err() != nil || requests >= runnerGroupRequestLimit {
			break
		}
		now := s.Now()
		// GitHub's own counter for /orgs is used up: only these reads wait. The
		// last complete snapshots age out normally.
		if b, err := s.readGitHubBudget(ctx, cred.BudgetKey); err != nil || b.familyPause(now, "/orgs/"+owner) != nil {
			break
		}
		last := stored[owner]
		if last.Credential == cred.GroupKey && slices.Equal(last.Watched, watch[owner]) &&
			now.Before(last.AttemptAt.Add(max(pollInterval, runnerGroupRefreshInterval))) {
			continue
		}
		groups, err := discoverRunnerGroups(refreshCtx, &groupClient, owner, watch[owner], public)
		if ctx.Err() != nil {
			return
		}
		if err := s.Store.SaveRunnerGroups(ctx, owner, store.RunnerGroupSnapshot{
			AttemptAt: now, Watched: watch[owner], Credential: cred.GroupKey, LastOK: err == nil, Groups: groups,
		}); err != nil {
			s.Log.Warn("could not save runner group refresh")
		}
		// A shared quota pause applies to all owners. The last complete
		// snapshots for owners we didn't reach will age out normally.
		// An edit, so a pause that starts here keeps its resume time.
		var pause *githubPause
		err = s.editGitHubBudget(ctx, cred.BudgetKey, func(b *githubBudget) error {
			pause = b.pause(s.Now(), limit, cred.rateFloor())
			return nil
		})
		if err != nil || pause != nil {
			break
		}
	}
}

// discoverRunnerGroups also notes in public which of repos are public and which
// are not, as far as it gets.
func discoverRunnerGroups(ctx context.Context, client *github.Client, owner string, repos []string, public map[string]bool) ([]store.RunnerGroup, error) {
	// Verify canonical owner/name before using the owner-relative GitHub
	// visibility query. A renamed or inaccessible watch entry is incomplete.
	var orgRepos []string
	for _, repo := range repos {
		metadata, err := client.Repo(ctx, repo)
		if err != nil {
			return nil, err
		}
		if metadata.ID <= 0 || !strings.EqualFold(metadata.FullName, repo) {
			return nil, github.ErrDecode
		}
		if is, known := publicRepo(metadata); known {
			public[repo] = is
		}
		switch metadata.Owner.Type {
		case "Organization":
			orgRepos = append(orgRepos, repo)
		case "User":
			// Repositories owned by a user cannot have organization groups.
		default:
			return nil, github.ErrDecode
		}
	}
	if len(orgRepos) == 0 {
		return nil, nil
	}
	list, err := client.RunnerGroups(ctx, owner, "")
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, nil
	}
	groups := make([]store.RunnerGroup, 0, len(list))
	index := make(map[int64]int, len(list))
	for _, group := range list {
		if group.Inherited == nil || len(group.Name) > 256 || strings.TrimSpace(group.Name) == "" ||
			strings.ContainsFunc(group.Name, unicode.IsControl) {
			return nil, github.ErrDecode
		}
		index[group.ID] = -1
		if *group.Inherited {
			// These runners register to the enterprise. Their IDs cannot
			// verify a local organization registration.
			continue
		}
		index[group.ID] = len(groups)
		groups = append(groups, store.RunnerGroup{ID: group.ID, Name: group.Name})
	}
	if len(groups) == 0 {
		return nil, nil
	}
	for _, repo := range orgRepos {
		_, name, _ := strings.Cut(repo, "/")
		visible, err := client.RunnerGroups(ctx, owner, name)
		if err != nil {
			return nil, err
		}
		for _, group := range visible {
			pos, known := index[group.ID]
			if !known || group.Inherited == nil || *group.Inherited != (pos < 0) ||
				(pos >= 0 && group.Name != groups[pos].Name) {
				return nil, github.ErrPagination
			}
			if pos >= 0 {
				groups[pos].Repos = append(groups[pos].Repos, repo)
			}
		}
	}
	memberIDs := map[int64]bool{}
	labelBytes := 0
	for i := range groups {
		group := &groups[i]
		members, err := client.RunnerGroupMembers(ctx, owner, group.ID)
		if err != nil {
			return nil, err
		}
		group.Members = make(map[int64][]string, len(members))
		group.Names = make(map[int64]string, len(members))
		group.States = make(map[int64]store.RunnerState, len(members))
		for _, member := range members {
			if memberIDs[member.ID] || len(member.Labels) > maxRunnerLabels {
				// A runner can only belong to one group. A move during the
				// refresh can produce two sightings; retry the whole owner.
				return nil, github.ErrDecode
			}
			memberIDs[member.ID] = true
			var labels []string
			if member.Labels != nil {
				labels = make([]string, 0, len(member.Labels))
			}
			for _, raw := range member.Labels {
				label := filterLabel(raw.Name)
				if label == "" {
					return nil, github.ErrDecode
				}
				labelBytes += len(label) + 1
				if labelBytes > maxGroupLabelBytes {
					return nil, github.ErrPagination
				}
				labels = append(labels, label)
			}
			group.Members[member.ID] = labels
			group.States[member.ID] = store.RunnerState{OS: member.OS, Online: strings.EqualFold(member.Status, "online"), Busy: member.Busy}
			if member.Name != "" {
				group.Names[member.ID] = member.Name
			}
		}
	}
	return groups, nil
}
