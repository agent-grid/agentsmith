package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/store"
)

func filterLabel(label string) string {
	label = strings.ToLower(strings.TrimSpace(label))
	if len(label) > 256 || strings.ContainsRune(label, ',') || strings.ContainsFunc(label, unicode.IsControl) {
		return ""
	}
	return label
}

// runnerFilter is a request's runner filters: runner_labels and
// runner_groups (SPEC.md §7.1).
type runnerFilter struct {
	labels []string
	groups map[string]bool
}

func (f runnerFilter) on() bool { return len(f.labels) > 0 || len(f.groups) > 0 }

func parseRunnerFilter(w http.ResponseWriter, r *http.Request) (runnerFilter, bool) {
	var f runnerFilter
	for _, raw := range strings.Split(r.URL.Query().Get("runner_labels"), ",") {
		if label := filterLabel(raw); label != "" && !slices.Contains(f.labels, label) {
			f.labels = append(f.labels, label)
			if len(f.labels) > 20 {
				badRequest(w, "at most 20 runner labels")
				return f, false
			}
		}
	}
	groups, msg := parseRunnerGroups(r.URL.Query().Get("runner_groups"))
	if msg != "" {
		badRequest(w, "%s", msg)
		return f, false
	}
	f.groups = groups
	return f, true
}

func (s *Server) handleRunnerLabels(w http.ResponseWriter, r *http.Request) {
	repos, ok := s.projectFilter(w, r)
	if !ok {
		return
	}
	filter, ok := parseRunnerFilter(w, r)
	if !ok {
		return
	}
	fleet, inventory, err := s.runnerFilterInputs(r.Context(), s.Now())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, runnerLabelInventory(fleet, repos, filter.labels, filter.groups, inventory))
}

func (s *Server) runnerFilterInputs(ctx context.Context, now time.Time) ([]store.RunnerLabelSnapshot, runnerGroupsInventory, error) {
	fleet, err := s.Store.RunnerLabelSnapshots(ctx, now)
	if err != nil {
		return nil, runnerGroupsInventory{}, err
	}
	inventory, err := s.runnerGroupInventory(ctx, now)
	return fleet, inventory, err
}

// scopedRunner is a fleet runner a runner filter selects: its known labels
// (the group's when GitHub reported them) and whether its live state counts.
type scopedRunner struct {
	store.RunnerLabelSnapshot
	known   []string
	current bool
}

// runnersInScope is every fleet runner the filters select, and every label
// any runner reports (the label picker's options).
func runnersInScope(fleet []store.RunnerLabelSnapshot, repos, labels []string, selected map[string]bool, groups runnerGroupsInventory) ([]scopedRunner, map[string]bool) {
	options := map[string]bool{}
	// A name match stands for one GitHub runner only when nothing else can
	// be it: no fleet runner reported the member's id, exactly one fleet
	// runner without an id has that owner and name (a re-registration can
	// leave an old row with the same name), and the owner is not also a
	// watched repo's flattened systemd/service slug (owner-repo), which a
	// repo runner's identity would carry.
	claimed := map[string]bool{}
	named := map[[2]string]int{}
	for _, runner := range fleet {
		if runner.RunnerID != 0 {
			claimed[runnerGroupKey(runnerOwner(runner), runner.RunnerID)] = true
		} else {
			named[[2]string{runnerOwner(runner), runner.Name}]++
		}
	}
	flattened := map[string]bool{}
	for _, repos := range groups.watched {
		for _, repo := range repos {
			flattened[strings.ReplaceAll(repo, "/", "-")] = true
		}
	}
	var out []scopedRunner
	for _, runner := range fleet {
		owner := runnerOwner(runner)
		member := groups.member(owner, runner.RunnerID, runner.Name)
		if runner.RunnerID == 0 && member.key != "" && (claimed[runnerGroupKey(owner, groups.names[owner][runner.Name])] ||
			named[[2]string{owner, runner.Name}] != 1 || flattened[owner]) {
			member = runnerGroupMember{}
		}
		known := inventoryLabels(options, runner.Labels)
		groupLabels := inventoryLabels(options, member.labels)
		current := runner.Current
		if len(selected) > 0 {
			if !selected[member.key] || (len(repos) > 0 && !slices.ContainsFunc(repos, func(repo string) bool {
				return slices.Contains(member.repos, repo) && slices.Contains(groups.watched[owner], repo)
			})) {
				continue
			}
			if member.labels != nil {
				known = groupLabels
			}
			current = current && member.fresh
		} else if len(labels) == 0 || (len(repos) > 0 && !slices.Contains(repos, owner)) {
			continue
		}
		if matches, _ := routing.Match(known, labels); !matches {
			continue
		}
		out = append(out, scopedRunner{RunnerLabelSnapshot: runner, known: known, current: current})
	}
	return out, options
}

// runnerOwner: the scope a runner registered with, or for a Windows
// service identity without one, its flattened service scope (an org
// runner's owner).
func runnerOwner(runner store.RunnerLabelSnapshot) string {
	if runner.Scope == "" {
		return strings.ToLower(runner.ServiceHint)
	}
	return strings.ToLower(runner.Scope)
}

func runnerLabelInventory(fleet []store.RunnerLabelSnapshot, repos, labels []string, selected map[string]bool, groups runnerGroupsInventory) api.RunnerLabels {
	out := api.RunnerLabels{Options: []string{}, GroupOptions: groups.options, GroupsStatus: groups.status, ByMachine: map[string]api.RunnerLabelCounts{}}
	runners, options := runnersInScope(fleet, repos, labels, selected, groups)
	for _, runner := range runners {
		counts := out.ByMachine[runner.MachineID]
		counts.Total++
		out.Matching.Total++
		if runner.Serving && !runner.current {
			counts.Unknown++
			out.Matching.Unknown++
		}
		if runner.Serving && runner.current && runner.Listener {
			counts.Online++
			out.Matching.Online++
			if runner.Busy {
				counts.Busy++
				out.Matching.Busy++
			}
			if routing.Reserved(runner.known) {
				counts.Reserved++
				out.Matching.Reserved++
			}
		}
		out.ByMachine[runner.MachineID] = counts
	}
	for label := range options {
		out.Options = append(out.Options, label)
	}
	slices.Sort(out.Options)
	return out
}

func inventoryLabels(options map[string]bool, labels []string) []string {
	var known []string
	for _, raw := range labels {
		if label := filterLabel(raw); label != "" {
			options[label] = true
			known = append(known, label)
		}
	}
	return known
}
