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

func (s *Server) runnerFilterInputs(ctx context.Context, now time.Time) ([]filterRunner, runnerGroupsInventory, error) {
	fleet, err := s.Store.RunnerLabelSnapshots(ctx, now)
	if err != nil {
		return nil, runnerGroupsInventory{}, err
	}
	inventory, err := s.runnerGroupInventory(ctx, now)
	if err != nil {
		return nil, runnerGroupsInventory{}, err
	}
	proven, err := s.filterLabels(ctx, now, fleet)
	return proven, inventory, err
}

// filterRunner is a fleet runner a runner filter looks at. Without labels
// from GitHub (its runner list, or a runner group's membership) they are not
// known: Labels then are those its past jobs prove (SPEC.md §3.5).
type filterRunner struct {
	store.RunnerLabelSnapshot
	unknown bool
}

func (s *Server) filterLabels(ctx context.Context, now time.Time, fleet []store.RunnerLabelSnapshot) ([]filterRunner, error) {
	out := make([]filterRunner, len(fleet))
	var ids []string
	for i, r := range fleet {
		out[i] = filterRunner{RunnerLabelSnapshot: r, unknown: !r.LabelsRead && !r.Managed}
		if r.Managed && !r.LabelsRead {
			out[i].Labels = addLabels(defaultRunnerLabels(r.Host), r.Labels)
		}
		if out[i].unknown && !slices.Contains(ids, r.MachineID) {
			ids = append(ids, r.MachineID)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	sets, err := s.jobLabelSets(ctx, ids, now)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if r := &out[i]; r.unknown {
			for _, x := range sets[r.MachineID] {
				if ranOn(x, routeRunner{name: r.Name, githubID: r.RunnerID, scope: runnerOwner(r.RunnerLabelSnapshot)}) {
					r.Labels = addLabels(r.Labels, x.Labels)
				}
			}
		}
	}
	return out, nil
}

// scopedRunner is a fleet runner a runner filter selects: its known labels
// (the group's when GitHub reported them) and whether its live state counts.
type scopedRunner struct {
	store.RunnerLabelSnapshot
	known   []string
	current bool
}

// runnersInScope is every fleet runner the filters select, and every label
// any runner is known to have (the label picker's options). The maybe ones
// (labels not known, and not all proven) are returned apart: not in scope,
// only counted beside it.
func runnersInScope(fleet []filterRunner, repos, labels []string, selected map[string]bool, groups runnerGroupsInventory) (in, maybe []scopedRunner, options map[string]bool) {
	options = map[string]bool{}
	ids := make([]runnerIdentity, len(fleet))
	for i, runner := range fleet {
		ids[i] = runnerIdentity{owner: runnerOwner(runner.RunnerLabelSnapshot), id: runner.RunnerID, name: runner.Name, listed: runner.Listed}
	}
	ids = groups.registrations(ids)
	match := groups.matcher(ids)
	for i, runner := range fleet {
		owner := ids[i].owner
		member := match.member(ids[i])
		known := inventoryLabels(options, runner.Labels)
		groupLabels := inventoryLabels(options, member.labels)
		current := runner.Current
		if len(selected) > 0 {
			if !selected[member.key] || (len(repos) > 0 && !slices.ContainsFunc(repos, func(repo string) bool {
				return slices.Contains(member.repos, repo) && slices.Contains(groups.watched[owner], repo)
			})) {
				continue
			}
			current = current && member.fresh
		} else if len(labels) == 0 {
			continue
		} else if len(repos) > 0 && !slices.Contains(repos, owner) {
			// In these projects through its group only, so as current as the
			// group's evidence is.
			if !slices.ContainsFunc(repos, func(repo string) bool { return slices.Contains(member.repos, repo) }) {
				continue
			}
			current = current && member.fresh
		}
		// An org runner's labels are its group membership's: no repo list has
		// it, and agents don't report the labels of runners they only observe.
		unknown := runner.unknown
		if member.labels != nil {
			known, unknown = groupLabels, false
		}
		sr := scopedRunner{RunnerLabelSnapshot: runner.RunnerLabelSnapshot, known: known, current: current}
		switch fit, _ := routing.Fits(known, unknown, labels); fit {
		case routing.FitYes:
			in = append(in, sr)
		case routing.FitUnknown:
			maybe = append(maybe, sr)
		}
	}
	return in, maybe, options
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

func runnerLabelInventory(fleet []filterRunner, repos, labels []string, selected map[string]bool, groups runnerGroupsInventory) api.RunnerLabels {
	out := api.RunnerLabels{Options: []string{}, GroupOptions: groups.options, GroupsStatus: groups.status, ByMachine: map[string]api.RunnerLabelCounts{}}
	runners, maybe, options := runnersInScope(fleet, repos, labels, selected, groups)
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
	for _, runner := range maybe {
		counts := out.ByMachine[runner.MachineID]
		counts.LabelsUnknown++
		out.Matching.LabelsUnknown++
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
