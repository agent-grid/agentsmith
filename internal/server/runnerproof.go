package server

// Unknown labels (SPEC.md §3.5): when GitHub's record of a runner's labels
// can't be read, the jobs it ran prove some of them, and nothing is guessed.

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/store"
)

// labelProofTTL is how long a machine's job label sets are reused. The read
// covers up to 30 days of its jobs, and the Overview is polled.
const labelProofTTL = time.Minute

type labelProof struct {
	mu        sync.Mutex
	byMachine map[string]machineProof
}

type machineProof struct {
	at   time.Time
	sets []store.RunnerJobLabels
}

// jobLabelSets is Store.RunnerJobLabels over the Routing window, at most
// labelProofTTL old, with one query for all the machines that need reading.
// The lock is never held across the query, so requests that find their
// machines here don't wait for one that reads; two that miss at once both
// read. Expired entries are dropped, so the cache holds only the machines
// read in the last labelProofTTL.
func (s *Server) jobLabelSets(ctx context.Context, machines []string, now time.Time) (map[string][]store.RunnerJobLabels, error) {
	out := map[string][]store.RunnerJobLabels{}
	var read []string
	s.proof.mu.Lock()
	for id, p := range s.proof.byMachine {
		if now.Before(p.at) || now.Sub(p.at) >= labelProofTTL {
			delete(s.proof.byMachine, id)
		}
	}
	for _, id := range machines {
		if p, ok := s.proof.byMachine[id]; ok {
			out[id] = p.sets
		} else {
			read = append(read, id)
		}
	}
	s.proof.mu.Unlock()
	if len(read) == 0 {
		return out, nil
	}
	sets, err := s.Store.RunnerJobLabels(ctx, read, now.Add(-routingWindow))
	if err != nil {
		return nil, err
	}
	for _, x := range sets {
		out[x.MachineID] = append(out[x.MachineID], x)
	}
	s.proof.mu.Lock()
	defer s.proof.mu.Unlock()
	if s.proof.byMachine == nil {
		s.proof.byMachine = map[string]machineProof{}
	}
	for _, id := range read {
		s.proof.byMachine[id] = machineProof{at: now, sets: out[id]}
	}
	return out, nil
}

// proveLabels adds to each runner whose labels are unknown those that the
// jobs it ran in the Routing window prove. need picks the scopes to prove.
func (s *Server) proveLabels(ctx context.Context, now time.Time, machines []routeMachine, need func(scope string) bool) error {
	unknown := func(r routeRunner) bool { return r.unknown != "" && need(strings.ToLower(r.scope)) }
	var ids []string
	for _, m := range machines {
		if slices.ContainsFunc(m.runners, unknown) {
			ids = append(ids, m.row.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	sets, err := s.jobLabelSets(ctx, ids, now)
	if err != nil {
		return err
	}
	for _, m := range machines {
		for i := range m.runners {
			if r := &m.runners[i]; unknown(*r) {
				for _, x := range sets[m.row.ID] {
					if ranOn(x, *r) {
						r.labels = addLabels(r.labels, x.Labels)
					}
				}
			}
		}
	}
	return nil
}

// ranOn reports whether x's jobs, attributed to r's machine, ran on r: the
// same GitHub runner id, or the same name when either side has no id (a
// re-registered runner keeps its name, not its id or its labels), and a repo
// r serves (names and ids repeat across repos, #191).
func ranOn(x store.RunnerJobLabels, r routeRunner) bool {
	if repo, org := routing.Scope(r.scope, x.Repo); !repo && !org {
		return false
	}
	sameName := x.RunnerName != "" && strings.EqualFold(x.RunnerName, r.name)
	if x.RunnerID != 0 && r.githubID != 0 {
		return x.RunnerID == r.githubID && (sameName || x.RunnerName == "" || r.name == "")
	}
	return sameName
}

// addLabels adds the labels have lacks, case-insensitive.
func addLabels(have, more []string) []string {
	for _, l := range more {
		if ok, _ := routing.Match(have, []string{l}); !ok {
			have = append(have, l)
		}
	}
	return have
}

// unknownLabels counts the runners whose labels are not known by scope and
// reason, most first.
func unknownLabels(runners []routeRunner) []api.LabelsUnknown {
	var out []api.LabelsUnknown
	for _, r := range runners {
		if r.unknown == "" {
			continue
		}
		i := slices.IndexFunc(out, func(x api.LabelsUnknown) bool { return x.Reason == r.unknown && strings.EqualFold(x.Scope, r.scope) })
		if i < 0 {
			i = len(out)
			out = append(out, api.LabelsUnknown{Scope: r.scope, Reason: r.unknown})
		}
		out[i].Runners++
	}
	slices.SortStableFunc(out, func(a, b api.LabelsUnknown) int { return b.Runners - a.Runners })
	return out
}

// labelsUnknownReasons says why a runner's labels could not be read, reading
// the watch list and each repo's runner list state once.
type labelsUnknownReasons struct {
	s       *Server
	groups  runnerGroupsInventory
	watched []string
	loaded  bool
	refused map[string]string    // repo → reason
	readAt  map[string]time.Time // repo → when its list was read, of those not_listed
}

// reason is for a runner registered at scope (lower-case); identified is
// false for one whose registration the agent could not read at all.
func (w *labelsUnknownReasons) reason(ctx context.Context, scope string, identified bool) (string, error) {
	if scope == "" || !identified {
		return api.LabelsNoScope, nil
	}
	if !strings.Contains(scope, "/") {
		if _, read := w.groups.members[scope]; !read {
			return api.LabelsGroupsUnread, nil
		}
		return api.LabelsNotInGroups, nil
	}
	if r, ok := w.refused[scope]; ok {
		return r, nil
	}
	if !w.loaded {
		st, err := w.s.Store.Settings(ctx)
		if err != nil {
			return "", err
		}
		w.watched, w.loaded = st.WatchedRepos, true
	}
	reason := api.LabelsNotWatched
	if store.JobWatched(w.watched, scope) {
		var last runnerPollStatus
		found, err := w.s.Store.GetState(ctx, runnerPollStatusKey+scope, &last)
		switch {
		case err != nil:
			return "", err
		case !found:
			reason = api.LabelsListNotRead
		case last.Error != "":
			reason = api.LabelsListRefused
		default:
			reason = api.LabelsNotListed
			if w.readAt == nil {
				w.readAt = map[string]time.Time{}
			}
			w.readAt[scope] = last.CheckedAt
		}
	}
	w.refused[scope] = reason
	return reason, nil
}

// runnerListProblem is GitHub's last refusal to list repo's runners, or nil.
// Only the HTTP status leaves the server, never GitHub's text.
func (s *Server) runnerListProblem(ctx context.Context, repo string) (*api.RunnerListProblem, error) {
	var last runnerPollStatus
	if _, err := s.Store.GetState(ctx, runnerPollStatusKey+strings.ToLower(repo), &last); err != nil || last.Error == "" {
		return nil, err
	}
	return &api.RunnerListProblem{CheckedAt: last.CheckedAt, HTTPStatus: last.Status}, nil
}

// describeRunners adds to a machine's runners what the fleet matching knows
// of them: where GitHub has them registered, their labels, and why those are
// unknown.
func describeRunners(runners []api.Runner, machineID string, fleet []routeMachine) {
	for _, m := range fleet {
		if m.row.ID != machineID {
			continue
		}
		for i := range runners {
			r := &runners[i]
			k := slices.IndexFunc(m.runners, func(x routeRunner) bool { return x.rootHash == r.RootHash })
			if k < 0 {
				continue
			}
			x := m.runners[k]
			if x.reported != "" {
				r.GitHubScope = x.scope
			}
			switch {
			case x.unknown != "":
				r.LabelsUnknown, r.ProvenLabels = x.unknown, x.labels
			case !x.managed && r.GitHubLabels == nil:
				r.GitHubLabels = x.labels // its runner group membership's
			}
		}
	}
}
