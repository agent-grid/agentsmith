package server

import (
	"net/http"
	"slices"
	"strings"
	"unicode"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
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
	fleet, _, err := s.loadFleet(r.Context(), nil)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, runnerLabelInventory(fleet, repos, labels))
}

func runnerLabelInventory(fleet []routeMachine, repos, labels []string) api.RunnerLabels {
	out := api.RunnerLabels{Options: []string{}, ByMachine: map[string]api.RunnerLabelCounts{}}
	options := map[string]bool{}
	for _, machine := range fleet {
		var counts api.RunnerLabelCounts
		for _, runner := range machine.runners {
			var known []string
			for _, raw := range runner.knownLabels {
				if label := filterLabel(raw); label != "" {
					options[label] = true
					known = append(known, label)
				}
			}
			// Org registration alone does not establish access to a repo.
			if len(labels) == 0 || (len(repos) > 0 && !slices.Contains(repos, strings.ToLower(runner.scope))) {
				continue
			}
			if matches, _ := routing.Match(known, labels); !matches {
				continue
			}
			counts.Total++
			if !machine.serving() {
				continue
			}
			if runner.observedAt.Before(*machine.row.LastSeenAt) {
				counts.Unknown++
				continue
			}
			if runner.listener {
				counts.Online++
				if runner.busy {
					counts.Busy++
				}
				if routing.Reserved(known) {
					counts.Reserved++
				}
			}
		}
		if counts.Total > 0 {
			out.ByMachine[machine.row.ID] = counts
			out.Matching.Total += counts.Total
			out.Matching.Online += counts.Online
			out.Matching.Busy += counts.Busy
			out.Matching.Reserved += counts.Reserved
			out.Matching.Unknown += counts.Unknown
		}
	}
	for label := range options {
		out.Options = append(out.Options, label)
	}
	slices.Sort(out.Options)
	return out
}
