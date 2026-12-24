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
	snapshots, err := s.Store.RunnerLabelSnapshots(ctx, now)
	if err != nil {
		return nil, runnerGroupsInventory{}, err
	}
	inventory, err := s.runnerGroupInventory(ctx, now)
	if err != nil {
		return nil, runnerGroupsInventory{}, err
	}
	fleet := placeRunners(snapshots, inventory)
	return fleet, inventory, s.proveFilterLabels(ctx, now, fleet)
}

// filterRunner is a fleet runner a runner filter looks at, where GitHub has
// it registered: owner and, for an org runner, member. Labels are the ones
// that count: its group membership's or its repo's runner list's, an empty
// set included; for one AgentSmith registered, those it was given. Any
// other's are unknown: then Labels are those the agent reports and its past
// jobs prove (SPEC.md §3.5).
type filterRunner struct {
	store.RunnerLabelSnapshot
	owner   string
	member  runnerGroupMember
	unknown bool
}

func placeRunners(fleet []store.RunnerLabelSnapshot, groups runnerGroupsInventory) []filterRunner {
	ids := make([]runnerIdentity, len(fleet))
	for i, r := range fleet {
		ids[i] = runnerIdentity{owner: runnerOwner(r), id: r.RunnerID, name: r.Name, listed: r.Listed}
	}
	ids = groups.registrations(ids)
	match := groups.matcher(ids)
	out := make([]filterRunner, len(fleet))
	for i, r := range fleet {
		f := filterRunner{RunnerLabelSnapshot: r, owner: ids[i].owner, member: match.member(ids[i])}
		switch {
		case f.member.labels != nil:
			f.Labels = f.member.labels
		case r.LabelsRead:
		case r.Managed:
			f.Labels = addLabels(defaultRunnerLabels(r.Host), r.Labels)
		default:
			f.unknown = true
		}
		out[i] = f
	}
	return out
}

// proveFilterLabels adds what past jobs prove to the runners whose labels are
// unknown, and reads the jobs for no other. A runner without a registration
// (Scope "", at most a service hint, which establishes none) proves nothing.
func (s *Server) proveFilterLabels(ctx context.Context, now time.Time, fleet []filterRunner) error {
	need := func(r filterRunner) bool { return r.unknown && r.Scope != "" }
	var ids []string
	for _, r := range fleet {
		if need(r) && !slices.Contains(ids, r.MachineID) {
			ids = append(ids, r.MachineID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	sets, err := s.jobLabelSets(ctx, ids, now)
	if err != nil {
		return err
	}
	for i := range fleet {
		if r := &fleet[i]; need(*r) {
			for _, x := range sets[r.MachineID] {
				if ranOn(x, routeRunner{name: r.Name, githubID: r.RunnerID, scope: r.owner}) {
					r.Labels = addLabels(r.Labels, x.Labels)
				}
			}
		}
	}
	return nil
}

// scopedRunner is a fleet runner a runner filter selects, with its known
// labels.
type scopedRunner struct {
	store.RunnerLabelSnapshot
	known []string
	// lastKnown: it is in scope through a runner group whose evidence is not
	// fresh, so its membership is the last verified one. Its state is the
	// agent's either way.
	lastKnown  bool
	verifiedAt time.Time // when that membership was verified; zero when not known
}

// runnersInScope is every fleet runner the filters select, and every label
// any runner is known to have (the label picker's options). The maybe ones
// (labels not known, and not all proven) are returned apart: not in scope,
// only counted beside it.
func runnersInScope(fleet []filterRunner, repos, labels []string, selected map[string]bool, groups runnerGroupsInventory) (in, maybe []scopedRunner, options map[string]bool) {
	options = map[string]bool{}
	for _, runner := range fleet {
		member := runner.member
		known := inventoryLabels(options, runner.Labels)
		lastKnown := false
		viaGroup := slices.ContainsFunc(repos, func(repo string) bool {
			return slices.Contains(member.repos, repo) && slices.Contains(groups.watched[runner.owner], repo)
		})
		if len(selected) > 0 {
			if !selected[member.key] || (len(repos) > 0 && !viaGroup) {
				continue
			}
			lastKnown = !member.fresh
		} else if len(labels) == 0 {
			continue
		} else if len(repos) > 0 && !slices.Contains(repos, runner.owner) {
			// In these projects through its group only.
			if !viaGroup {
				continue
			}
			lastKnown = !member.fresh
		}
		sr := scopedRunner{RunnerLabelSnapshot: runner.RunnerLabelSnapshot, known: known, lastKnown: lastKnown, verifiedAt: member.verifiedAt}
		switch fit, _ := routing.Fits(known, runner.unknown, labels); fit {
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
	var asOf []time.Time
	runners, maybe, options := runnersInScope(fleet, repos, labels, selected, groups)
	for _, runner := range runners {
		counts := out.ByMachine[runner.MachineID]
		counts.Total++
		out.Matching.Total++
		if runner.lastKnown {
			counts.MembershipLastKnown++
			out.Matching.MembershipLastKnown++
			asOf = append(asOf, runner.verifiedAt)
		}
		// The state is the agent's report: unknown only when its machine's
		// last runner scan failed.
		unknown := runner.MachineCurrent && !runner.Current
		if unknown {
			counts.Unknown++
			out.Matching.Unknown++
		}
		// A drain undone on the machine itself holds nothing, whatever the
		// intent says: its runners are counted by what they do, and as
		// offline once the machine is (#655).
		serving := runner.Serving || (runner.Overridden && runner.MachineCurrent)
		if serving && runner.Current && runner.Listener {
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
		online := serving && runner.Current && runner.Listener
		// Held on purpose, each runner once and in the Overview's order
		// (api.Counts): every page reads the same numbers. A failed scan
		// says nothing of a runner, on a draining machine too: unknown,
		// never held.
		switch {
		case unknown || online:
		case runner.Draining && !runner.Overridden:
			counts.Draining++
			out.Matching.Draining++
		case runner.MachineStopped:
			counts.MachineStopped++
			out.Matching.MachineStopped++
		case runner.Stopped:
			counts.Stopped++
			out.Matching.Stopped++
		}
		out.ByMachine[runner.MachineID] = counts
	}
	// The oldest membership counted; not said when one's time is not known.
	if len(asOf) > 0 {
		if t := slices.MinFunc(asOf, time.Time.Compare); !t.IsZero() {
			out.MembershipAsOf = &t
		}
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
