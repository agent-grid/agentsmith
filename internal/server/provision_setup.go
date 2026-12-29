package server

// The Get started checklist and the "Make it run" helpers (SPEC.md §3.5
// steps 7 and "Get started checklist").

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/runnername"
	"github.com/agent-grid/agentsmith/internal/store"
)

const (
	helloPath = ".github/workflows/agentsmith-hello.yml"
	helloName = "agentsmith hello"
)

// helloYAML is the copyable test workflow: one job on the repo's capability
// line (SPEC.md §3.5) that prints the machine and the runner name. It runs
// only on workflow_dispatch, so committing it doesn't run it a second time.
func helloYAML(runsOn string) string {
	return `name: agentsmith hello
on: workflow_dispatch
jobs:
  hello:
    runs-on: ` + runsOn + `
    steps:
      - run: uname -a && echo "runner: $RUNNER_NAME"
`
}

func (s *Server) initProvisionSetup() {
	s.mux.HandleFunc("GET /api/ui/repos/{owner}/{repo}/test-workflow", s.requireSession(s.handleTestWorkflow))
	s.mux.HandleFunc("POST /api/ui/setup/dismiss", s.requireSession(s.handleSetupDismiss))
}

// setupState is Overview.setup. Completing all four steps stores
// setup_done, so the checklist never shows again (even if the only machine
// is later revoked).
func (s *Server) setupState(ctx context.Context, github bool) (api.SetupState, error) {
	var out api.SetupState
	var done bool
	if _, err := s.Store.GetSetting(ctx, store.SettingSetupDone, &done); err != nil {
		return out, err
	}
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return out, err
	}
	f, err := s.Store.SetupFacts(ctx, settings.WatchedRepos)
	if err != nil {
		return out, err
	}
	out = api.SetupState{GitHub: github, Machine: f.Machine, Runners: f.Runners || f.Job, Job: f.Job, ProvisionAllowed: f.ProvisionAllowed, Done: done}
	if !done && out.GitHub && out.Machine && out.Runners && out.Job && !s.Cfg.Demo {
		if err := s.Store.PutSetting(ctx, store.SettingSetupDone, true); err != nil {
			return out, err
		}
		out.Done = true
	}
	return out, nil
}

// handleSetupDismiss: POST /api/ui/setup/dismiss; 204.
func (s *Server) handleSetupDismiss(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.PutSetting(r.Context(), store.SettingSetupDone, true); err != nil {
		s.internalError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleTestWorkflow: GET /api/ui/repos/{owner}/{repo}/test-workflow.
func (s *Server) handleTestWorkflow(w http.ResponseWriter, r *http.Request) {
	repo := pathRepo(r)
	if repo == "" {
		notFound(w)
		return
	}
	ctx := r.Context()
	out := api.TestWorkflow{Path: helloPath, Pools: []api.RunnerPool{},
		RunURL: "https://github.com/" + repo + "/actions/workflows/agentsmith-hello.yml"}
	var err error
	if out.Exists, err = s.Store.WorkflowSeen(ctx, repo, helloName); err != nil {
		s.internalError(w, r, err)
		return
	}
	if out.Busiest, err = s.Store.BusiestJob(ctx, repo, s.Now().Add(-30*24*time.Hour)); err != nil {
		s.internalError(w, r, err)
		return
	}
	// A runner with the role of the repo's latest request is suggested by it.
	var roles []string
	if reqs, err := s.Store.RecentProvisionRequests(ctx, repo, time.Time{}); err != nil {
		s.internalError(w, r, err)
		return
	} else if n := len(reqs); n > 0 {
		latest := reqs[0]
		for _, q := range reqs {
			if q.CreatedAt.After(latest.CreatedAt) {
				latest = q
			}
		}
		roles = latest.Labels
	}
	if out.RunsOn, out.Pools, err = s.repoLines(ctx, repo, roles); err != nil {
		s.internalError(w, r, err)
		return
	}
	// No line rather than one that no runner takes: its job would wait forever.
	if out.RunsOn = nonNil(out.RunsOn); len(out.RunsOn) > 0 {
		out.YAML = helloYAML(out.RunsOn[0])
	}
	writeJSON(w, http.StatusOK, out)
}

// repoLines are the runs-on values that reach the repo's own runners (scoped to
// the repo), each once: those an online one takes first. Every line is made of
// labels one of them has; a runner none can be made for gives none. pools are
// all these runners by their machine's OS and arch.
func (s *Server) repoLines(ctx context.Context, repo string, roles []string) (lines []string, pools []api.RunnerPool, err error) {
	fleet, err := s.loadRouteFleet(ctx, repo)
	if err != nil {
		return nil, nil, err
	}
	count, online := map[[2]string]int{}, map[string]bool{}
	for _, m := range fleet.machines {
		h := m.row.Host
		for _, r := range m.runners {
			if !strings.EqualFold(r.scope, repo) {
				continue
			}
			count[[2]string{strings.ToLower(h.OS), strings.ToLower(h.Arch)}]++
			// An older agent can't say that a runner has no default labels, so for one
			// registered again no line until GitHub's list has it.
			if l := runnerLine(h, r.labels, roles); l != "" && !r.maybeOld {
				online[l] = online[l] || m.serving() && r.listener
			}
		}
	}
	lines = slices.SortedFunc(maps.Keys(online), func(a, b string) int {
		if online[a] != online[b] {
			if online[a] {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	pools = []api.RunnerPool{}
	for k, n := range count {
		pools = append(pools, api.RunnerPool{OS: k[0], Arch: k[1], Runners: n})
	}
	sort.Slice(pools, func(i, j int) bool { return pools[i].OS+pools[i].Arch < pools[j].OS+pools[j].Arch })
	return lines, pools, nil
}

// runnerLine is the runs-on value for a runner with these labels: its role,
// one of roles when it has that, after GitHub's default labels when it has them
// all. "" without a role, as bare defaults would also match a release runner,
// and for a release runner. Only GitHub's own words and labels that pass the
// rules get into it, because people copy it into a workflow.
func runnerLine(h api.Host, labels, roles []string) string {
	if routing.Reserved(labels) {
		return ""
	}
	has := func(want ...string) bool { ok, _ := routing.Match(labels, want); return ok }
	known := slices.Concat(roles, []string{runnername.DefaultRole}, labels)
	role := runnername.Legacy // of a runner from before roles, when it has no other
	if i := slices.IndexFunc(known, func(l string) bool { return has(l) && runnername.RoleLabel(l) == nil }); i >= 0 {
		role = known[i]
	} else if !has(role) {
		return ""
	}
	line := []string{role}
	if d := runnername.GitHubLabels(h.OS, h.Arch); len(d) == 3 && has(d...) {
		line = append(d, role)
	}
	return "[" + strings.Join(line, ", ") + "]"
}
