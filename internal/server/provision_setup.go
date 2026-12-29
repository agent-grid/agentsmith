package server

// The Get started checklist and the "Make it run" helpers (SPEC.md §3.5
// steps 7 and "Get started checklist").

import (
	"context"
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
	if out.Pools, err = s.repoPools(ctx, repo); err != nil {
		s.internalError(w, r, err)
		return
	}
	var ms []api.ProvisionMachineState
	for _, p := range out.Pools {
		ms = append(ms, api.ProvisionMachineState{OS: p.OS, Arch: p.Arch})
	}
	// The role of the repo's latest request (ci by default): the line is
	// never bare defaults, which would also match a release runner.
	labels := []string{runnername.DefaultRole}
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
		// Only label words that pass the rules reach the copyable YAML.
		var valid []string
		for _, l := range latest.Labels {
			if runnername.Label(l) {
				valid = append(valid, l)
			}
		}
		if len(valid) > 0 {
			labels = valid
		}
	}
	out.RunsOn = runsOn(ms, labels)
	line := "[self-hosted, " + strings.Join(labels, ", ") + "]"
	if len(out.RunsOn) > 0 {
		line = out.RunsOn[0]
	}
	out.YAML = helloYAML(line)
	writeJSON(w, http.StatusOK, out)
}

// repoPools groups the repo's fleet runners (scoped to the repo) by their
// machine's OS and arch: the capability pools a job can ask for. A runner
// without GitHub's default labels is in none: such a line never reaches it.
func (s *Server) repoPools(ctx context.Context, repo string) ([]api.RunnerPool, error) {
	machines, err := s.Store.ListMachines(ctx)
	if err != nil {
		return nil, err
	}
	host := map[string]api.Host{}
	for _, m := range machines {
		host[m.ID] = m.Host
	}
	runners, err := s.registeredRows(ctx)
	if err != nil {
		return nil, err
	}
	gh, err := s.Store.GitHubRunners(ctx, repo)
	if err != nil {
		return nil, err
	}
	// GitHub's labels go first, when its list has the runner.
	bare := func(r store.RunnerRow, h api.Host) bool {
		if !r.NoDefaultLabels {
			return false
		}
		labels := r.Labels
		if i := slices.IndexFunc(gh, func(g store.GitHubRunnerRow) bool { return strings.EqualFold(g.Name, r.Name) }); i >= 0 {
			labels = gh[i].Labels
		}
		ok, _ := routing.Match(labels, runnername.GitHubLabels(h.OS, h.Arch))
		return !ok
	}
	count := map[[2]string]int{}
	for _, r := range runners {
		h, ok := host[r.MachineID]
		if !ok || !strings.EqualFold(r.Scope, repo) || bare(r, h) {
			continue
		}
		count[[2]string{strings.ToLower(h.OS), strings.ToLower(h.Arch)}]++
	}
	out := []api.RunnerPool{}
	for k, n := range count {
		out = append(out, api.RunnerPool{OS: k[0], Arch: k[1], Runners: n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OS+out[i].Arch < out[j].OS+out[j].Arch })
	return out, nil
}
