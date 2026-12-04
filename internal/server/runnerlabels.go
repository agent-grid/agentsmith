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
	fleet, err := s.Store.RunnerLabelSnapshots(r.Context(), s.Now())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, runnerLabelInventory(fleet, repos, labels))
}

func runnerLabelInventory(fleet []store.RunnerLabelSnapshot, repos, labels []string) api.RunnerLabels {
	out := api.RunnerLabels{Options: []string{}, ByMachine: map[string]api.RunnerLabelCounts{}}
	options := map[string]bool{}
	for _, runner := range fleet {
		var known []string
		for _, raw := range runner.Labels {
			if label := filterLabel(raw); label != "" {
				options[label] = true
				known = append(known, label)
			}
		}
		// Org registration alone does not establish access to a repo.
		if len(labels) == 0 || (len(repos) > 0 && !slices.Contains(repos, strings.ToLower(runner.Scope))) {
			continue
		}
		if matches, _ := routing.Match(known, labels); !matches {
			continue
		}
		counts := out.ByMachine[runner.MachineID]
		counts.Total++
		out.Matching.Total++
		if runner.Serving && !runner.Current {
			counts.Unknown++
			out.Matching.Unknown++
		}
		if runner.Serving && runner.Current && runner.Listener {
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
