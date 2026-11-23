package server

// Routing, read-only (SPEC.md §3.5 "Routing: see where jobs can run"): per
// workflow job, which fleet runners GitHub could give it to and why a
// machine can't take it; per job, why it landed where it did. GitHub sends a
// job to a runner whose labels include all of the job's runs-on labels
// (case-insensitive), scoped to the repo or, through a runner group, its org.

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

const (
	routingWindow  = 30 * 24 * time.Hour
	routingMaxJobs = 5000 // newest jobs read for the label sets
	routingMaxRows = 200  // workflow jobs per repo
	// placementSampleWithin is how far from a job's creation a machine
	// sample may be to count for "idle at the time".
	placementSampleWithin = 2 * time.Minute
	// placementWaitedAfter: a queue at least this long with no idle
	// eligible runner reads as "waited: all busy".
	placementWaitedAfter = time.Minute
)

// routeRunner is one runner a machine reports, with its labels as GitHub
// matches them.
type routeRunner struct {
	name    string
	org     bool // owner-scoped: an org runner
	managed bool
	labels  []string
}

// routeMachine is one machine and its runners for a repo.
type routeMachine struct {
	row      store.MachineRow
	current  bool
	draining bool
	drained  bool
	runners  []routeRunner
}

// routeFleet is what routing reads once per request.
type routeFleet struct {
	machines []routeMachine
	unplaced [][]string // labels of GitHub-listed runners no machine reports
}

// hasAll reports whether have holds every label of want, case-insensitive,
// and the labels it lacks.
func hasAll(have, want []string) (bool, []string) {
	var missing []string
	for _, w := range want {
		if !slices.ContainsFunc(have, func(h string) bool { return strings.EqualFold(h, w) }) {
			missing = append(missing, w)
		}
	}
	return len(missing) == 0, missing
}

// hostedLabels reports whether a label set names a GitHub-hosted image and
// not self-hosted.
func hostedLabels(labels []string) bool {
	if len(labels) == 0 || slices.ContainsFunc(labels, func(l string) bool { return strings.EqualFold(l, "self-hosted") }) {
		return false
	}
	for _, l := range labels {
		l = strings.ToLower(l)
		for _, p := range []string{"ubuntu-", "windows-", "macos-"} {
			if strings.HasPrefix(l, p) {
				return true
			}
		}
	}
	return false
}

// defaultRunnerLabels are the labels GitHub gives every self-hosted runner.
func defaultRunnerLabels(h api.Host) []string {
	return []string{"self-hosted", runnerOSLabel(h.OS), runnerArchLabel(h.Arch)}
}

// loadRouteFleet reads machines, their runners for repo (repo-scoped, and
// org runners of its owner) and GitHub's runner list. GitHub's labels win
// for a runner it lists; otherwise the snapshot's plus the defaults.
func (s *Server) loadRouteFleet(ctx context.Context, repo string) (routeFleet, error) {
	var out routeFleet
	machines, err := s.Store.ListMachines(ctx)
	if err != nil {
		return out, err
	}
	facts, err := s.Store.ProvisionFacts(ctx)
	if err != nil {
		return out, err
	}
	snap, err := s.Store.AllRunners(ctx)
	if err != nil {
		return out, err
	}
	gh, err := s.Store.GitHubRunners(ctx, repo)
	if err != nil {
		return out, err
	}
	ghByName := map[string]store.GitHubRunnerRow{}
	for _, g := range gh {
		ghByName[strings.ToLower(g.Name)] = g
	}
	byMachine := map[string][]store.RunnerRow{}
	for _, r := range snap {
		byMachine[r.MachineID] = append(byMachine[r.MachineID], r)
	}
	now := s.Now()
	placed := map[string]bool{}
	owner := repoOwner(repo)
	for _, m := range machines {
		rm := routeMachine{row: m, current: m.Current(now), draining: facts[m.ID].Draining}
		if rm.draining {
			if rm.drained, err = s.Store.DrainReady(ctx, m.ID, now); err != nil {
				return out, err
			}
		}
		for _, r := range byMachine[m.ID] {
			repoScoped, org := strings.EqualFold(r.Scope, repo), strings.EqualFold(r.Scope, owner)
			if !repoScoped && !org {
				continue
			}
			labels := append(defaultRunnerLabels(m.Host), r.Labels...)
			if g, ok := ghByName[strings.ToLower(r.Name)]; ok && repoScoped {
				placed[strings.ToLower(r.Name)] = true
				if len(g.Labels) > 0 {
					labels = g.Labels
				}
			}
			rm.runners = append(rm.runners, routeRunner{name: r.Name, org: org, managed: r.Managed, labels: labels})
		}
		out.machines = append(out.machines, rm)
	}
	for _, g := range gh {
		if !placed[strings.ToLower(g.Name)] {
			out.unplaced = append(out.unplaced, g.Labels)
		}
	}
	return out, nil
}

// routeLine is one machine's line for a label set: the first reason that
// applies (no runner, label mismatch, offline, draining, org runner).
func routeLine(m routeMachine, labels []string) api.RoutingMachine {
	line := api.RoutingMachine{MachineID: m.row.ID, Machine: m.row.DisplayName}
	var repoMatch, orgMatch int
	var closest []string
	closestSet := false
	for _, r := range m.runners {
		ok, missing := hasAll(r.labels, labels)
		switch {
		case ok && r.org:
			orgMatch++
		case ok:
			repoMatch++
		}
		if !ok && (!closestSet || len(missing) < len(closest)) {
			closest, closestSet = missing, true
		}
	}
	switch {
	case len(m.runners) == 0:
		line.Reason = api.RoutingNoRunner
	case repoMatch == 0 && orgMatch == 0:
		line.Reason, line.MissingLabels = api.RoutingLabelMismatch, closest
	case !m.current:
		line.Reason, line.OfflineSince = api.RoutingOffline, m.row.LastSeenAt
	case m.drained:
		line.Reason = api.RoutingDrained
	case m.draining:
		line.Reason = api.RoutingDraining
	case repoMatch > 0:
		line.EligibleRunners = repoMatch
	default:
		line.Reason, line.PossibleRunners = api.RoutingOrgRunner, orgMatch
	}
	return line
}

// routingFor builds the Routing of repo, optionally one workflow and job.
func (s *Server) routingFor(ctx context.Context, repo, workflow, job string) (api.Routing, error) {
	now := s.Now().UTC()
	out := api.Routing{Repo: repo, AsOf: now, Items: []api.RoutingJob{}}
	jobs, err := s.Store.QueryJobs(ctx, store.JobQuery{Repo: repo, Workflow: workflow, Name: job, From: now.Add(-routingWindow), To: now, Limit: routingMaxJobs})
	if err != nil {
		return out, err
	}
	fleet, err := s.loadRouteFleet(ctx, repo)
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
		out.Items = append(out.Items, routeJob(fleet, j.Workflow, j.Name, j.Labels))
		if len(out.Items) == routingMaxRows {
			break
		}
	}
	sort.SliceStable(out.Items, func(a, b int) bool {
		x, y := out.Items[a], out.Items[b]
		if x.Workflow != y.Workflow {
			return x.Workflow < y.Workflow
		}
		return x.Job < y.Job
	})
	return out, nil
}

func routeJob(fleet routeFleet, workflow, name string, labels []string) api.RoutingJob {
	rj := api.RoutingJob{Workflow: workflow, Job: name, Labels: labels, Hosted: hostedLabels(labels),
		Machines: []api.RoutingMachine{}, Rules: []string{}}
	for _, m := range fleet.machines {
		line := routeLine(m, labels)
		rj.EligibleRunners += line.EligibleRunners
		rj.PossibleRunners += line.PossibleRunners
		rj.Machines = append(rj.Machines, line)
	}
	for _, l := range fleet.unplaced {
		if ok, _ := hasAll(l, labels); ok {
			rj.UnplacedEligible++
		}
	}
	// Machines with eligible runners first, then by name.
	sort.SliceStable(rj.Machines, func(a, b int) bool {
		return rj.Machines[a].EligibleRunners > rj.Machines[b].EligibleRunners
	})
	return rj
}

// placementFor explains one job from recorded facts (SPEC.md §3.5).
func (s *Server) placementFor(ctx context.Context, j store.JobRecord) (api.Placement, error) {
	p := api.Placement{JobID: j.ID, Labels: j.Labels, QueueS: j.QueueS, RanOn: j.RanOn, Runner: j.RunnerName, RunnerID: j.RunnerID,
		MachineID: j.MachineID, Machine: j.MachineName, IdleApproximate: true}
	if p.Labels == nil {
		p.Labels = []string{}
	}
	fleet, err := s.loadRouteFleet(ctx, j.Repo)
	if err != nil {
		return p, err
	}
	// Eligible runners for its labels, and how many were idle at the sample
	// nearest its creation (per machine: at most its eligible runners).
	idle, sampled := 0, false
	for _, m := range fleet.machines {
		line := routeLine(m, j.Labels)
		if line.EligibleRunners == 0 {
			continue
		}
		p.Eligible += line.EligibleRunners
		on, busy, err := s.Store.SampleNear(ctx, m.row.ID, j.CreatedAt, placementSampleWithin)
		if err != nil {
			return p, err
		}
		if on != nil && busy != nil {
			sampled = true
			idle += min(max(*on-*busy, 0), line.EligibleRunners)
		}
	}
	if sampled {
		p.Idle = &idle
	}
	switch {
	case j.RanOn == api.RanOnHosted:
		p.Reason = api.PlacementHosted
	case j.RanOn == api.RanOnFleet:
		p.Reason = api.PlacementMatched
		for _, m := range fleet.machines {
			if m.row.ID != j.MachineID {
				continue
			}
			for _, r := range m.runners {
				if strings.EqualFold(r.name, j.RunnerName) && !r.managed {
					p.Reason = api.PlacementObserved
				}
			}
		}
		if p.Reason == api.PlacementMatched && p.Idle != nil && *p.Idle == 0 && p.Eligible > 0 &&
			j.QueueS != nil && *j.QueueS >= placementWaitedAfter.Seconds() {
			p.Reason = api.PlacementWaitedBusy
		}
	default:
		p.Reason = api.PlacementUnknown
	}
	return p, nil
}

func (s *Server) initRouting() {
	s.mux.HandleFunc("GET /api/ui/repos/{owner}/{repo}/routing", s.requireSession(s.handleRouting))
	s.mux.HandleFunc("GET /api/ui/jobs/{id}/placement", s.requireSession(s.handlePlacement))
}

// handleRouting: GET /api/ui/repos/{owner}/{repo}/routing.
func (s *Server) handleRouting(w http.ResponseWriter, r *http.Request) {
	repo := pathRepo(r)
	if repo == "" {
		notFound(w)
		return
	}
	out, err := s.routingFor(r.Context(), repo, "", "")
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handlePlacement: GET /api/ui/jobs/{id}/placement.
func (s *Server) handlePlacement(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		notFound(w)
		return
	}
	jobs, err := s.Store.QueryJobs(r.Context(), store.JobQuery{ID: id, Limit: 1})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if len(jobs) == 0 {
		notFound(w)
		return
	}
	p, err := s.placementFor(r.Context(), jobs[0])
	if errors.Is(err, store.ErrNotFound) {
		notFound(w)
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}
