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
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/runnername"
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
	snapshotAt int64 // receipt time of a complete current inventory
	rootHash   string
	name       string
	githubID   int64  // 0 when the agent could not read it
	scope      string // where GitHub has it registered, as far as we know
	// reported: the repo the agent reports instead, when GitHub's record
	// says scope (registrations); "" when they agree.
	reported string
	// repos: for an org runner, the watched repos its runner group is
	// verified to allow (routing.Access); nil without fresh evidence.
	repos    []string
	group    string    // its runner group (runnerGroupKey), "" without that evidence
	accessAt time.Time // when GitHub verified this runner's group and repository access
	// possible: an org runner whose access to the repo at hand is not
	// verified (set by loadRouteFleet).
	possible bool
	// hinted: scope was resolved from a flattened Windows service hint
	// (ResolvedWindowsRunners), not reported as a registration.
	hinted   bool
	managed  bool
	listener bool
	busy     bool
	stopped  bool     // on purpose: it takes no job until someone enables it
	labels   []string // GitHub's; with unknown set, only the proven ones
	// unknown: why its labels could not be read (api.Labels*), "" when
	// they are known. They are never guessed (routing.Fits).
	unknown string
	// ghLabels are labels when GitHub gave them, else nil.
	ghLabels []string
	// renamed: the list has its name, but not surely as this runner: under another
	// id, as it may have registered again, or for more than one without an id.
	renamed bool
	// maybeOld: the repo's list has its name under another id, from before it was
	// registered again, and the agent does not say that its labels are all it has.
	maybeOld bool
	// listed: GitHub's list of its scope has it, online and busy as it was then.
	listed, ghOnline, ghBusy bool
}

// routing is the runner as the matcher sees it.
func (r routeRunner) routing(machineID string) routing.Runner {
	return routing.Runner{MachineID: machineID, Scope: r.scope, Labels: r.labels, LabelsUnknown: r.unknown != "", Busy: r.busy, Repos: r.repos}
}

// routeMachine is one machine and its runners.
type routeMachine struct {
	row      store.MachineRow
	current  bool
	draining bool // the intent: what the scaler, burst and routing go by
	// undrained: that drain was undone on the machine itself and holds nothing.
	// Only counted reads it (#682).
	undrained bool
	drained   bool
	runners   []routeRunner
}

// serving reports whether the machine's runners can take a job now, by the
// drain's intent: for what decides (the scaler, burst, routing, runner orders).
func (m routeMachine) serving() bool { return m.current && !m.draining }

// counted is serving for what the pages show: a machine whose drain was undone
// on the machine itself counts too, as in every other count (#678, #682).
func (m routeMachine) counted() bool { return m.serving() || m.current && m.undrained }

// routeFleet is what routing reads once per request.
type routeFleet struct {
	machines []routeMachine
	unplaced [][]string // labels of GitHub-listed runners no machine reports
}

// managedLabels are the labels of a runner AgentSmith registered, for when
// GitHub's are not read: those it was given, with GitHub's defaults unless it was
// registered without them (SPEC.md §3.2). Never a guess for others.
func managedLabels(h api.Host, noDefaults bool, given []string) []string {
	if noDefaults {
		return slices.Clone(given)
	}
	return addLabels(runnername.GitHubLabels(h.OS, h.Arch), given)
}

// loadFleet reads every live machine and its runners. A repo runner's
// labels come from GitHub's runner list for that repo when it lists the
// runner (read for ghRepos, or for every repo scope when ghRepos is nil);
// an org runner's from its runner group membership (SPEC.md §7.3's
// matcher), which GitHub's repo lists never include; one AgentSmith
// registered has those it was registered with. Any other runner's labels are
// unknown, with those its past jobs prove (proveLabels). With fresh evidence the membership also
// gives the repos an org runner is verified to serve. A flattened Windows
// service scope is resolved by the store (ResolvedWindowsRunners), never
// kept as a registration. The listing holds the GitHub-listed runners no
// machine reports: with ghRepos nil, also those without an agent (listNoAgent).
func (s *Server) loadFleet(ctx context.Context, ghRepos []string) ([]routeMachine, fleetListing, error) {
	var listing fleetListing
	machines, err := s.Store.ListMachines(ctx)
	if err != nil {
		return nil, listing, err
	}
	facts, err := s.Store.ProvisionFacts(ctx)
	if err != nil {
		return nil, listing, err
	}
	now := s.Now()
	reg, err := s.registeredRunners(ctx, now)
	if err != nil {
		return nil, listing, err
	}
	snap, ids := reg.rows, reg.ids
	match := reg.groups.matcher(ids)
	// A flattened Windows service hint is never a registration: its repo is
	// the store's resolution (the Runner labels page's and job
	// attribution's), else unknown.
	resolved, err := s.Store.ResolvedWindowsRunners(ctx, now)
	if err != nil {
		return nil, listing, err
	}
	hinted := make([]bool, len(snap))
	for i, r := range snap {
		if r.ServiceHint != "" {
			snap[i].Scope, hinted[i] = resolved[[2]string{r.MachineID, r.RootHash}], true
		}
	}
	all := ghRepos == nil
	var watched []string
	if all {
		seen := map[string]bool{}
		st, err := s.Store.Settings(ctx)
		if err != nil {
			return nil, listing, err
		}
		// A watched repo without a fleet runner can still have others.
		for _, k := range store.CanonicalJobRepos(st.WatchedRepos) {
			seen[k] = true
			watched, ghRepos = append(watched, k), append(ghRepos, k)
		}
		for _, r := range snap {
			if k := strings.ToLower(r.Scope); strings.Contains(k, "/") && !seen[k] {
				seen[k] = true
				ghRepos = append(ghRepos, k)
			}
		}
	}
	// A resolved hint's repo is read too, for its labels.
	for i, r := range snap {
		if k := strings.ToLower(r.Scope); hinted[i] && strings.Contains(k, "/") && !slices.ContainsFunc(ghRepos, func(x string) bool { return strings.EqualFold(x, k) }) {
			ghRepos = append(ghRepos, k)
		}
	}
	gh := map[string]map[string]store.GitHubRunnerRow{} // repo → name → row
	ghID := map[string]map[int64]string{}               // repo → id → lower-case name
	for _, repo := range ghRepos {
		rows, err := s.Store.GitHubRunners(ctx, repo)
		if err != nil {
			return nil, listing, err
		}
		byName, byID := map[string]store.GitHubRunnerRow{}, map[int64]string{}
		for _, g := range rows {
			byName[strings.ToLower(g.Name)] = g
			byID[g.ID] = strings.ToLower(g.Name)
		}
		gh[strings.ToLower(repo)], ghID[strings.ToLower(repo)] = byName, byID
	}
	byMachine := map[string][]int{} // machine id → indexes in snap
	for i, r := range snap {
		byMachine[r.MachineID] = append(byMachine[r.MachineID], i)
	}
	why := labelsUnknownReasons{s: s, groups: reg.groups, refused: map[string]string{}}
	placed := map[string]bool{} // repo + "\x00" + name
	agents := make([]agentRunner, len(snap))
	var out []routeMachine
	for _, m := range machines {
		rm := routeMachine{row: m, current: m.Current(now), draining: facts[m.ID].Draining, undrained: facts[m.ID].Undrained}
		if rm.draining {
			if rm.drained, err = s.Store.DrainReady(ctx, m.ID, now); err != nil {
				return nil, listing, err
			}
		}
		for _, i := range byMachine[m.ID] {
			r := snap[i]
			var labels, repos []string
			var group string
			var accessAt time.Time
			var listed, online, busy, renamed, maybeOld bool
			scope, name := strings.ToLower(r.Scope), strings.ToLower(r.Name)
			agents[i] = agentRunner{scope: scope, id: ids[i].id, name: name}
			if n, byID := ghID[scope][ids[i].id]; byID && sameName(n, name) {
				name = n
			}
			g, known := gh[scope][name] // known: GitHub gave its labels, none included
			if known {
				placed[scope+"\x00"+name] = true
				agents[i].placed = g.ID
				labels = g.Labels
				listed, online, busy = true, strings.EqualFold(g.Status, "online"), g.Busy
				if ids[i].id != 0 && g.ID != ids[i].id {
					// Registered again since the list was read: those labels were the
					// old registration's. AgentSmith knows the new one's if it made it.
					known = !r.Managed
					maybeOld = !r.Managed || !r.NoDefaultLabels
				}
			} else if scope != "" && !strings.Contains(scope, "/") {
				// An org runner: GitHub's labels for its group membership.
				g := match.member(ids[i])
				agents[i].placed = g.id
				labels, known = g.labels, g.labels != nil
				if known && g.state != nil {
					listed, online, busy = true, g.state.Online, g.state.Busy
				}
				renamed = !listed && reg.groups.hasName(ids[i].owner, ids[i].name)
				// Access is only ever taken from fresh evidence: stale
				// membership or repo access leaves the runner possible.
				if g.fresh {
					repos, group = g.repos, g.key
					accessAt = g.verifiedAt
				}
			}
			var ghLabels []string
			if known {
				ghLabels = labels
			}
			unknown := ""
			if !known {
				labels = slices.Clone(r.Labels) // what the agent reports is true, not all
				if r.Managed {
					labels = managedLabels(m.Host, r.NoDefaultLabels, r.Labels)
				} else if unknown, err = why.reason(ctx, scope, len(ids[i].owner) > 0); err != nil {
					return nil, listing, err
				}
			}
			rm.runners = append(rm.runners, routeRunner{snapshotAt: r.SnapshotAt, rootHash: r.RootHash, name: r.Name, scope: r.Scope, reported: reg.reported[i], managed: r.Managed,
				listener: r.Listener, busy: r.Busy, stopped: r.Stopped, labels: labels, unknown: unknown, repos: repos, group: group, accessAt: accessAt, hinted: hinted[i], githubID: ids[i].id, ghLabels: ghLabels,
				listed: listed, renamed: renamed, maybeOld: maybeOld, ghOnline: online, ghBusy: busy})
		}
		out = append(out, rm)
	}
	// Only runners whose repo was read: another repo's list was not, so its
	// runners are not unknown, and no caller asks about them. One without a
	// registration can't be matched to a job.
	if err := s.proveLabels(ctx, now, out, func(scope string) bool {
		_, read := gh[scope]
		return scope != "" && (read || !strings.Contains(scope, "/"))
	}); err != nil {
		return nil, listing, err
	}
	listing.unplaced = map[string][][]string{}
	for repo, byName := range gh {
		for name, g := range byName {
			if !placed[repo+"\x00"+name] {
				listing.unplaced[repo] = append(listing.unplaced[repo], g.Labels)
			}
		}
	}
	if all && !s.Cfg.Demo {
		if err := s.listNoAgent(ctx, now, &listing, agents, watched, gh, reg.groups); err != nil {
			return nil, listing, err
		}
	}
	return out, listing, nil
}

// loadRouteFleet reads machines and their runners for repo: repo-scoped,
// and org runners of its owner, with loadFleet's labels.
func (s *Server) loadRouteFleet(ctx context.Context, repo string) (routeFleet, error) {
	machines, listing, err := s.loadFleet(ctx, []string{repo})
	if err != nil {
		return routeFleet{}, err
	}
	out := routeFleet{unplaced: listing.unplaced[strings.ToLower(repo)]}
	for _, m := range machines {
		rm := m
		rm.runners = nil
		for _, r := range m.runners {
			able, possible := routing.Access(r.scope, r.repos, repo)
			if !able && !possible {
				continue
			}
			r.possible = possible
			rm.runners = append(rm.runners, r)
		}
		out.machines = append(out.machines, rm)
	}
	return out, nil
}

// routeLine is one machine's line for a label set: the first reason that
// applies (no runner, label mismatch, offline, draining, stopped on purpose,
// org runner whose group access is not verified, labels not known). Such runners are counted
// beside eligible ones too, as possible.
func routeLine(m routeMachine, labels []string) api.RoutingMachine {
	line := api.RoutingMachine{MachineID: m.row.ID, Machine: m.row.DisplayName}
	var match, possible, unknown int // unknown: of possible, for their labels
	stopped := false                 // one that would match or might is stopped on purpose
	var closest []string
	closestSet := false
	for _, r := range m.runners {
		fit, missing := routing.Fits(r.labels, r.unknown != "", labels)
		switch {
		case fit != routing.FitNo && r.stopped:
			stopped = true
		case fit == routing.FitUnknown:
			possible++
			unknown++
		case fit == routing.FitYes && r.possible:
			possible++
		case fit == routing.FitYes:
			match++
		}
		if fit == routing.FitNo && (!closestSet || len(missing) < len(closest)) {
			closest, closestSet = missing, true
		}
	}
	switch {
	case len(m.runners) == 0:
		line.Reason = api.RoutingNoRunner
	case match == 0 && possible == 0 && !stopped:
		line.Reason, line.MissingLabels = api.RoutingLabelMismatch, closest
	case !m.current:
		line.Reason, line.OfflineSince = api.RoutingOffline, m.row.LastSeenAt
	case m.drained:
		line.Reason = api.RoutingDrained
	case m.draining:
		line.Reason = api.RoutingDraining
	case match > 0:
		line.EligibleRunners, line.PossibleRunners, line.PossibleLabelsUnknown = match, possible, unknown
	case possible == 0:
		line.Reason = api.RoutingStopped
	default:
		line.Reason, line.PossibleRunners, line.PossibleLabelsUnknown = api.RoutingOrgRunner, possible, unknown
		if unknown == possible {
			line.Reason = api.RoutingLabelsUnknown
		}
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
	var runners []routeRunner
	for _, m := range fleet.machines {
		runners = append(runners, m.runners...)
	}
	out.LabelsUnknown = unknownLabels(runners)
	if out.RunnerList, err = s.runnerListProblem(ctx, repo); err != nil {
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
	rj := api.RoutingJob{Workflow: workflow, Job: name, Labels: labels, Hosted: routing.Hosted(labels),
		Machines: []api.RoutingMachine{}, Rules: []string{}}
	for _, m := range fleet.machines {
		line := routeLine(m, labels)
		rj.EligibleRunners += line.EligibleRunners
		rj.PossibleRunners += line.PossibleRunners
		rj.PossibleLabelsUnknown += line.PossibleLabelsUnknown
		rj.Machines = append(rj.Machines, line)
	}
	for _, l := range fleet.unplaced {
		if ok, _ := routing.Match(l, labels); ok {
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
	// nearest the start of its wait (per machine: at most its eligible runners).
	idle, sampled := 0, false
	for _, m := range fleet.machines {
		line := routeLine(m, j.Labels)
		if line.EligibleRunners == 0 {
			continue
		}
		p.Eligible += line.EligibleRunners
		on, busy, err := s.Store.SampleNear(ctx, m.row.ID, j.WaitsSince(), placementSampleWithin)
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
				// Capability names repeat across repos (#191): the name
				// counts only for a runner in the job's repo, by #194's rule.
				if strings.EqualFold(r.name, j.RunnerName) && !r.managed && scopeFits(r.scope, j.Repo) {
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
	job, ok := s.pathJob(w, r)
	if !ok {
		return
	}
	if job.Conclusion == "skipped" { // it never asked for a runner
		notFound(w)
		return
	}
	p, err := s.placementFor(r.Context(), job)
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

// scopeFits is store.runnerScopeFits in Go (#194): a runner can have run a
// job of repo unless its scope is a well-formed owner/repo of another repo.
// An unknown scope (empty, malformed, a bare owner or the systemd unit form)
// still fits, the cautious side for an observed runner.
func scopeFits(scope, repo string) bool {
	owner, name, ok := strings.Cut(scope, "/")
	known := ok && owner != "" && name != "" && !strings.Contains(name, "/") &&
		strings.Trim(scope, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._/-") == ""
	return !known || strings.EqualFold(scope, repo)
}
