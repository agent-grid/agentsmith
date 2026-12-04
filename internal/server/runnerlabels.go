package server

import (
	"net/http"
	"slices"
	"strings"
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

func (s *Server) handleRunnerLabels(w http.ResponseWriter, r *http.Request) {
	repos, ok := s.projectFilter(w, r)
	if !ok {
		return
	}
	var labels []string
	for _, raw := range strings.Split(r.URL.Query().Get("runner_labels"), ",") {
		if label := filterLabel(raw); label != "" && !slices.Contains(labels, label) {
			labels = append(labels, label)
			if len(labels) > 20 {
				badRequest(w, "at most 20 runner labels")
				return
			}
		}
	}
	groups, msg := parseRunnerGroups(r.URL.Query().Get("runner_groups"))
	if msg != "" {
		badRequest(w, "%s", msg)
		return
	}
	now := s.Now()
	fleet, err := s.Store.RunnerLabelSnapshots(r.Context(), now)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	inventory, err := s.runnerGroupInventory(r.Context(), now)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, runnerLabelInventory(fleet, repos, labels, groups, inventory))
}

func runnerLabelInventory(fleet []store.RunnerLabelSnapshot, repos, labels []string, selected map[string]bool, groups runnerGroupsInventory) api.RunnerLabels {
	out := api.RunnerLabels{Options: []string{}, GroupOptions: groups.options, GroupsStatus: groups.status, ByMachine: map[string]api.RunnerLabelCounts{}}
	options := map[string]bool{}
	for _, runner := range fleet {
		owner := strings.ToLower(runner.Scope)
		member := groups.members[owner][runner.RunnerID]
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
		counts := out.ByMachine[runner.MachineID]
		counts.Total++
		out.Matching.Total++
		if runner.Serving && !current {
			counts.Unknown++
			out.Matching.Unknown++
		}
		if runner.Serving && current && runner.Listener {
			counts.Online++
			out.Matching.Online++
			if runner.Busy {
				counts.Busy++
				out.Matching.Busy++
			}
			if routing.Reserved(known) {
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
