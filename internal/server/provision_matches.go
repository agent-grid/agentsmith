package server

import (
	"context"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/runnername"
	"github.com/agent-grid/agentsmith/internal/store"
)

// "These jobs could run on the new runners" (SPEC.md §3.5). A role label
// protects in one direction only: a job asking for the role can't land on
// runners without it, but GitHub gives a runner every job whose labels it
// all carries, so a job asking for [self-hosted, Linux] lands on a new
// [self-hosted, Linux, ARM64, ci] runner too. What keeps a repo's release
// jobs off these runners is what those jobs ask for, plus repo scope. So
// before submit the dialog lists the repo's jobs whose latest label set is
// a subset of the new runners' full label set, using the routing matcher.
// It sees only jobs that ran in the routing window: the owner still checks
// workflows that haven't run.

const maxJobMatches = 50

func (s *Server) initProvisionMatches() {
	s.mux.HandleFunc("GET /api/ui/repos/{owner}/{repo}/job-matches", s.requireSession(s.handleJobMatches))
}

// handleJobMatches: GET …/job-matches?label=ci&platform=linux/arm64&platform=darwin/arm64.
func (s *Server) handleJobMatches(w http.ResponseWriter, r *http.Request) {
	repo := pathRepo(r)
	if repo == "" {
		notFound(w)
		return
	}
	q := r.URL.Query()
	label := q.Get("label")
	if label == "" {
		label = runnername.DefaultRole
	}
	if runnername.RoleLabel(label) != nil {
		badRequest(w, "invalid role label")
		return
	}
	var platforms [][2]string
	for _, p := range q["platform"] {
		goos, goarch, ok := strings.Cut(p, "/")
		if _, valid := runnername.Prefix(goos, goarch); !ok || !valid || len(platforms) >= 8 {
			badRequest(w, "platform must be os/arch, e.g. linux/arm64")
			return
		}
		platforms = append(platforms, [2]string{strings.ToLower(goos), strings.ToLower(goarch)})
	}
	out, err := s.jobMatches(r.Context(), repo, label, platforms)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// runnerLabelSet is a new runner's full label set on one platform.
func runnerLabelSet(goos, goarch, role string) []string {
	return []string{"self-hosted", runnerOSLabel(goos), runnerArchLabel(goarch), role}
}

// jobMatches lists the repo's workflow jobs (latest label set per workflow
// and job, seen in the routing window) that new runners with role on these
// platforms could take.
func (s *Server) jobMatches(ctx context.Context, repo, role string, platforms [][2]string) (api.JobMatches, error) {
	now := s.Now().UTC()
	out := api.JobMatches{Repo: repo, WindowDays: int(routingWindow.Hours() / 24), Items: []api.JobMatch{}}
	jobs, err := s.Store.QueryJobs(ctx, store.JobQuery{Repo: repo, From: now.Add(-routingWindow), To: now, Limit: routingMaxJobs})
	if err != nil {
		return out, err
	}
	seen := map[[2]string]bool{}
	for _, j := range jobs { // newest first: the first label set is the latest
		key := [2]string{j.Workflow, j.Name}
		if seen[key] || len(j.Labels) == 0 {
			continue
		}
		seen[key] = true
		for _, p := range platforms {
			have := runnerLabelSet(p[0], p[1], role)
			if ok, _ := routing.Match(have, j.Labels); !ok {
				continue
			}
			m := api.JobMatch{Workflow: j.Workflow, Job: j.Name, Labels: j.Labels, RunnerLabels: have}
			for _, n := range append([]string{j.Workflow, j.Name}, j.Labels...) {
				if w := runnername.ReleaseLane(n); w != "" {
					m.ReleaseWord = w
					out.ReleaseLane = true
					break
				}
			}
			out.Items = append(out.Items, m)
			break
		}
	}
	// Release-lane jobs first, then by workflow and job.
	sort.SliceStable(out.Items, func(a, b int) bool {
		x, y := out.Items[a], out.Items[b]
		if (x.ReleaseWord != "") != (y.ReleaseWord != "") {
			return x.ReleaseWord != ""
		}
		if x.Workflow != y.Workflow {
			return x.Workflow < y.Workflow
		}
		return x.Job < y.Job
	})
	if len(out.Items) > maxJobMatches {
		out.Items = out.Items[:maxJobMatches]
	}
	return out, nil
}

// platformsOf is each chosen machine's OS/arch, once.
func platformsOf(chosen []provMachine) [][2]string {
	var out [][2]string
	for _, m := range chosen {
		p := [2]string{strings.ToLower(m.row.Host.OS), strings.ToLower(m.row.Host.Arch)}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}
