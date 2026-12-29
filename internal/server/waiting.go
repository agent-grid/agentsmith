package server

// Waiting jobs beside idle runners (SPEC.md §7 "Waiting jobs"): which jobs
// wait for a runner now, and why idle runners do not take them. Matching is
// internal/routing's, the same as the Routing view's. Read-side only.

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/analytics"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/store"
)

const (
	// waitingHorizon matches the live jobs list: active jobs from 72 h.
	waitingHorizon = 72 * time.Hour
	// A queue sample stands for the time up to the next one, at most this
	// long (and at most twice the poll interval, if that is longer): a gap
	// beyond it is "No data".
	queueSampleSpanMin = 2 * time.Minute
	queueSampleSpanMax = 10 * time.Minute
)

// openJobsFrom is where the live jobs list starts: waitingHorizon ago, or
// before the last successful sync while that is all that is known (SPEC.md
// §3.1 "Current or last known"), so last known jobs never age out into a zero.
func openJobsFrom(now time.Time, g api.GitHubStatus) time.Time {
	return openJobsAt(now, g).Add(-waitingHorizon)
}

// openJobsAt is the time waits are measured to: the start of the last read
// of the queue, a fast one or a full sync's (SPEC.md §3.1 "Queue read"). A
// wait is only as old as the data: it never grows, and never becomes a
// warning, while nothing new is known. Now, before any read is recorded.
func openJobsAt(now time.Time, g api.GitHubStatus) time.Time {
	at := now
	if g.Stale && g.LastSuccessAt != nil && g.LastSuccessAt.Before(now) {
		at = *g.LastSuccessAt
	}
	if g.Queue != nil && g.Queue.ReadAt != nil && g.Queue.ReadAt.Before(now) && (at.Equal(now) || g.Queue.ReadAt.After(at)) {
		at = *g.Queue.ReadAt
	}
	return at
}

// waitPicture is the live waiting picture with per-machine counts.
type waitPicture struct {
	now      api.WaitingNow
	reserved int            // online runners with a reserved label
	machine  map[string]int // machine id → idle runners that can't take (reserved left out)
	machRes  map[string]int // machine id → online runners with a reserved label
	machLbl  map[string][]string
	machWait map[string]*api.MachineWaiting // counted machines, while self-hosted jobs wait
	// consent: machine id → the consent suggestion of the oldest waiting
	// group naming it, the one source for Machine.runner_orders' command.
	consent map[string]consentSuggestion
	// The matcher's input: every counted runner (routeMachine.counted) and the
	// waiting jobs. For what is shown, never for a decision.
	runners []routing.Runner
	// serving are the runners burst decides on, by the drain's intent
	// (routeMachine.serving): those of a machine undrained locally are in
	// runners only (#682). Not narrowed by a runner filter: left out there.
	serving []routing.Runner
	jobs    []routing.Job
	queued  []routing.Job // the jobs with status queued: ready for a runner now
	// queueAt is the time waits are measured to (openJobsAt).
	queueAt time.Time
	queue   queueNow // what jobs and queued come from
	// read is what the store says of that read, for stopsHeld.
	read *api.QueueRead
	// Per runner: as loadFleet read it, and its machine.
	online []routeRunner
	hosts  []routeMachine
	// pressure is a machine's latest pressure, read once.
	pressure pressureFunc
	// machines is the fleet it was read from (loadFleet).
	machines []routeMachine
	// listing: the runners GitHub lists that no agent reports. Empty under a
	// runner filter, which selects agents' runners.
	listing fleetListing
}

type pressureFunc func(routeMachine) (pressureFacts, error)

// consentSuggestion is one WaitingConsent with its group's repo.
type consentSuggestion struct {
	api.WaitingConsent
	repo string
}

// waitingPicture reads the waiting jobs and the runners that count and
// classifies them (internal/routing). With a project filter (SPEC §7.1)
// only the repos' jobs wait, like the Live jobs list; every counted runner
// is still classified against them, and reserved runners stay fleet-wide.
func (s *Server) waitingPicture(ctx context.Context, now time.Time, repos ...string) (waitPicture, error) {
	out := waitPicture{machine: map[string]int{}, machRes: map[string]int{}, machLbl: map[string][]string{}, consent: map[string]consentSuggestion{}}
	status, err := s.Store.JobGitHubStatus(ctx)
	if err != nil {
		return out, err
	}
	out.now.Stale, out.now.AsOf = status.Stale, status.LastSuccessAt
	q, err := s.queue(ctx, now, status, repos...)
	if err != nil {
		return out, err
	}
	jobs, queued := q.Waiting, q.Ready
	out.now.PendingJobs, out.queueAt, out.queue, out.read = q.Pending, openJobsAt(now, status), q, status.Queue
	step(ctx, "waiting_jobs")
	machines, listing, err := s.loadFleet(ctx, nil)
	if err != nil {
		return out, err
	}
	step(ctx, "waiting_fleet")
	out.machines, out.listing = machines, listing
	var runners []routing.Runner
	var online []routeRunner
	var hosts []routeMachine // per runner, its machine
	for _, m := range machines {
		if !m.counted() {
			continue
		}
		for _, r := range m.runners {
			if r.listener {
				runners = append(runners, r.routing(m.row.ID))
				if m.serving() {
					out.serving = append(out.serving, r.routing(m.row.ID))
				}
				online = append(online, r)
				hosts = append(hosts, m)
			}
		}
	}
	facts, err := s.Store.ProvisionFacts(ctx)
	if err != nil {
		return out, err
	}
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return out, err
	}
	roleCheck := func(role, repo string) (string, error) {
		return s.roleProblem(ctx, role, repo, settings.WatchedRepos)
	}
	open, err := s.Store.OpenOrders(ctx)
	if err != nil {
		return out, err
	}
	inProgress := map[[2]string]bool{} // machine id, repo
	for _, o := range open {
		inProgress[[2]string{o.MachineID, strings.ToLower(o.Repo)}] = true
	}
	out.runners, out.jobs, out.queued, out.online, out.hosts = runners, jobs, queued, online, hosts
	press := map[string]pressureFacts{}
	out.pressure = func(m routeMachine) (pressureFacts, error) {
		if p, ok := press[m.row.ID]; ok {
			return p, nil
		}
		latest, err := s.Store.LatestSample(ctx, m.row.ID)
		if err != nil {
			return pressureFacts{}, err
		}
		var samples []store.UtilSample
		if latest != nil {
			if samples, err = s.utilSamples(ctx, m.row.ID, latest.T.Add(-memUnknownWindow), latest.T); err != nil {
				return pressureFacts{}, err
			}
		}
		p := machinePressure(m.row.Host, latest, samples, now)
		press[m.row.ID] = p
		return p, nil
	}
	w, err := out.classify()
	if err != nil {
		return out, err
	}
	step(ctx, "waiting_routing")
	out.reserved = w.Reserved
	for i := range out.now.Groups {
		ag := &out.now.Groups[i]
		if err := consentFor(ag, machines, facts, out.pressure, roleCheck, inProgress); err != nil {
			return out, err
		}
		for _, c := range ag.Consent { // groups come oldest first
			if _, ok := out.consent[c.MachineID]; !ok {
				out.consent[c.MachineID] = consentSuggestion{c, strings.ToLower(ag.Repo)}
			}
		}
	}
	if slices.ContainsFunc(w.Groups, fleetGroup) {
		if out.machWait, err = machineWaiting(w.Groups, runners, hosts, out.pressure); err != nil {
			return out, err
		}
		if status.Stale {
			for _, mw := range out.machWait {
				mw.Stale, mw.AsOf = true, status.LastSuccessAt
			}
		}
	}
	for i, r := range runners {
		if l := routing.ReservedLabel(r.Labels); l != "" {
			out.machRes[r.MachineID]++
			out.machLbl[r.MachineID] = addSorted(out.machLbl[r.MachineID], l)
		}
		if c := w.Class[i]; c == routing.IdleLabels || c == routing.IdleScope {
			out.machine[r.MachineID]++
		}
	}
	return out, nil
}

// fleetGroup: self-hosted jobs that name labels, the only ones matched.
func fleetGroup(g routing.Group) bool { return !g.Hosted && len(g.Labels) > 0 }

// classify fills now from the picture's runners and jobs, all but the
// consent suggestions.
func (p *waitPicture) classify() (routing.Waiting, error) {
	w := routing.Classify(p.runners, p.jobs)
	p.now = api.WaitingNow{Stale: p.now.Stale, AsOf: p.now.AsOf, PendingJobs: p.now.PendingJobs, Jobs: w.Jobs(), LabelsUnknown: unknownLabels(p.online), Groups: []api.WaitingGroup{}, ReservedLabels: []string{}}
	waits := longestWaits(p.jobs, p.queueAt, jobGroup)
	for _, g := range w.Groups {
		ag := api.WaitingGroup{LongestWaitS: waits[routing.GroupKey(g.Repo, g.Labels)], Stale: p.now.Stale, Repo: g.Repo, Labels: nonNil(g.Labels), Jobs: g.Jobs,
			OldestCreatedAt: g.Oldest, Hosted: g.Hosted, Eligible: g.Eligible, EligibleBusy: g.EligibleBusy,
			Possible: g.Possible, PossibleBusy: g.PossibleBusy,
			PossibleLabelsUnknown: g.PossibleUnknown, PossibleLabelsUnknownBusy: g.PossibleUnknownBusy}
		if err := explainGroup(&ag, g, p.runners, p.hosts, p.pressure, p.listing); err != nil {
			return w, err
		}
		p.now.Groups = append(p.now.Groups, ag)
	}
	for _, r := range p.runners {
		if l := routing.ReservedLabel(r.Labels); l != "" {
			p.now.ReservedLabels = addSorted(p.now.ReservedLabels, l)
		}
	}
	p.now.IdleRunners = len(w.Class) - w.Count("")
	p.now.IdleCanTake = w.Count(routing.IdleCanTake)
	p.now.IdlePossibleLabelsUnknown = w.Count(routing.IdleUnknown)
	p.now.IdlePossible = w.Count(routing.IdlePossible) + p.now.IdlePossibleLabelsUnknown
	if slices.ContainsFunc(w.Groups, fleetGroup) {
		p.now.IdleCantTakeReserved = w.Count(routing.IdleReserved)
	}
	p.now.IdleCantTakeLabels, p.now.IdleCantTakeScope = w.Count(routing.IdleLabels), w.Count(routing.IdleScope)
	p.now.IdleCantTake = p.now.IdleCantTakeReserved + p.now.IdleCantTakeLabels + p.now.IdleCantTakeScope
	return w, nil
}

// scoped is the picture for the runners a runner filter selects (SPEC.md
// §7.4): the same waiting jobs, matched against those runners only. Each
// group keeps the fleet's consent suggestions, which are about its machines,
// and says how many runners outside the selection can or might take it. Only now,
// runners and jobs are the selection's: the per-machine facts are left out.
func (p waitPicture) scoped(sc *overviewScope) (waitPicture, error) {
	in := map[[2]string]bool{}
	for _, r := range sc.runners {
		in[[2]string{r.MachineID, r.RootHash}] = true
	}
	out := waitPicture{now: api.WaitingNow{Stale: p.now.Stale, AsOf: p.now.AsOf}, jobs: p.jobs, queueAt: p.queueAt, pressure: p.pressure, machines: p.machines}
	for i, r := range p.online {
		if m := p.hosts[i]; in[[2]string{m.row.ID, r.rootHash}] {
			out.runners, out.online, out.hosts = append(out.runners, p.runners[i]), append(out.online, r), append(out.hosts, m)
		}
	}
	w, err := out.classify()
	if err != nil {
		return out, err
	}
	out.reserved, out.now.Scoped = w.Reserved, true
	// The same jobs give the same groups in the same order.
	for i := range out.now.Groups {
		g, fleet := &out.now.Groups[i], p.now.Groups[i]
		g.EligibleOutside, g.Consent = fleet.Eligible-g.Eligible, fleet.Consent
		g.Outside = &api.WaitingOutside{EligibleNoAgent: fleet.EligibleNoAgent - g.EligibleNoAgent, Possible: fleet.Possible - g.Possible,
			ListUnknown: len(fleet.NoAgentUnknown) > 0 || (fleet.NoAgentStale && fleet.NoAgentAsOf != nil)}
	}
	return out, nil
}

// maxCapabilityRows caps Overview.capability.
const maxCapabilityRows = 20

// setCapability fills the Overview's label sets (SPEC.md §7 "Runners by what
// jobs ask for") from the waiting picture's runners and jobs and the
// window's job records, of which those that ran on the fleet are demand, and
// what those jobs used.
func setCapability(out *api.Overview, wait waitPicture, records []store.JobRecord, usage map[int64]api.JobUsageStats) {
	var window []routing.Job
	for _, j := range records {
		if j.RanOn == api.RanOnFleet {
			window = append(window, routing.Job{Repo: j.Repo, Labels: j.Labels, CreatedAt: j.CreatedAt})
		}
	}
	at := func(t time.Time) *time.Time {
		if t.IsZero() {
			return nil
		}
		return &t
	}
	sets, unlabelled := routing.Capabilities(wait.runners, wait.jobs, window)
	both := sets // with the runners without an agent: the same sets in the same order
	if len(wait.listing.noAgent) > 0 {
		both, _ = routing.Capabilities(wait.listing.withNoAgent(wait.runners), wait.jobs, window)
	}
	if wait.now.Scoped {
		// What the rest of the fleet runs is not about the selected runners:
		// counted, not listed, unless a job waits for it.
		n := len(sets)
		sets = slices.DeleteFunc(slices.Clone(sets), func(c routing.Capability) bool { return c.Waiting == 0 && c.Runners == 0 && c.Possible == 0 })
		out.CapabilityUnmatched, both = n-len(sets), sets
	}
	out.Capability, out.CapabilityUnlabelled = []api.LabelCapability{}, unlabelled
	out.CapabilityMore = max(len(sets)-maxCapabilityRows, 0)
	used := analytics.LabelUsage(records, usage)
	waits := longestWaits(wait.jobs, wait.queueAt, func(j routing.Job) string { return routing.LabelKey(j.Labels) })
	for i, c := range sets[:min(len(sets), maxCapabilityRows)] {
		ask := routing.AskOf(c.Labels)
		out.Capability = append(out.Capability, api.LabelCapability{Stale: wait.now.Stale, Labels: c.Labels,
			Ask:     api.WaitingAsk{OS: ask.OS, Arch: ask.Arch, Labels: nonNil(ask.Extra)},
			Runners: c.Runners, Busy: c.Busy, Possible: c.Possible, PossibleBusy: c.PossibleBusy,
			Waiting: c.Waiting, OldestCreatedAt: at(c.Oldest), LongestWaitS: waits[routing.LabelKey(c.Labels)],
			WaitingRunners: c.WaitingRunners, WaitingPossible: c.WaitingPossible, WaitingPossibleBusy: c.WaitingPossibleBusy,
			WaitingUnmatched:      c.WaitingUnmatched,
			PossibleLabelsUnknown: c.PossibleUnknown, PossibleLabelsUnknownBusy: c.PossibleUnknownBusy,
			WaitingLabelsUnknown: c.WaitingUnknown, WaitingLabelsUnknownBusy: c.WaitingUnknownBusy,
			IdleCanTake: c.IdleCanTake, TakeableSince: at(c.TakeableSince), Jobs: c.Jobs,
			Usage: used[routing.LabelKey(c.Labels)].Demand()})
		wait.listing.noAgentCapability(&out.Capability[i], c, both[i], wait.now.Stale)
	}
}

// addSorted adds l to a sorted list once.
func addSorted(list []string, l string) []string {
	i, found := slices.BinarySearch(list, l)
	if found {
		return list
	}
	return slices.Insert(list, i, l)
}

// recordQueueSample stores one queue sample at now. The poller calls it
// after a cycle that read the live runs, so the count is GitHub's.
func (s *Server) recordQueueSample(ctx context.Context, now time.Time) error {
	p, err := s.waitingPicture(ctx, now)
	if err != nil {
		return err
	}
	if err := s.watchReleaseWaits(ctx, p); err != nil && ctx.Err() == nil {
		s.Log.Warn("could not note how long release jobs wait", "err", err)
	}
	q := store.QueueSample{T: now, Waiting: p.now.Jobs, IdleCantTake: p.now.IdleCantTake, OldestWaitS: longestWait(p.jobs, p.queueAt)}
	// Per repo, so a project filter can sum its repos' waits: watched repos
	// only (jobs of a repo unwatched in the last 72 h still count in the
	// fleet row, but get no row of their own).
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return err
	}
	watched := store.CanonicalJobRepos(settings.WatchedRepos)
	perRepo := map[string]store.QueueSample{}
	for _, g := range p.now.Groups {
		k := strings.ToLower(g.Repo)
		if !slices.Contains(watched, k) {
			continue
		}
		r := perRepo[k]
		r.T, r.Waiting = now, r.Waiting+g.Jobs
		if w := g.LongestWaitS; w != nil && (r.OldestWaitS == nil || *w > *r.OldestWaitS) {
			r.OldestWaitS = w
		}
		perRepo[k] = r
	}
	if settings.Burst.Mode != api.BurstOff {
		gh, err := s.Store.JobGitHubStatus(ctx)
		if err != nil {
			return err
		}
		b, err := s.burstNow(ctx, p.serving, p.listing, p.queued, settings, gh, now)
		if err != nil {
			return err
		}
		// Not decided is unknown, never a stored 0.
		if b.Reason != api.BurstReasonStale {
			q.BurstWanted, q.BurstUnserved = &b.Wanted, b.Unserved
		}
	}
	if err := s.Store.AddQueueSample(ctx, q, perRepo); err != nil {
		return err
	}
	s.wakeScaler()
	if settings.Scaler.Mode == api.ScalerOff {
		// A start can end before a matching runner appears. The scaler
		// no longer makes decisions, but the queue still has its lists.
		s.observeStarts(ctx)
	}
	return nil
}

// queueSampleSpan is how long one queue sample stands for.
func queueSampleSpan(pollIntervalS int) time.Duration {
	return min(max(2*time.Duration(pollIntervalS)*time.Second, queueSampleSpanMin), queueSampleSpanMax)
}

// queueSeries fills each point's waiting fields from the queue samples
// (oldest first). A sample stands for [t, next sample), at most span and
// never past now; a bucket it overlaps takes the most of each value. A
// bucket no sample covers keeps nulls: no data, never 0.
func queueSeries(points []api.OverviewPt, samples []store.QueueSample, bucket, span time.Duration, now time.Time) {
	if len(points) == 0 {
		return
	}
	for i, q := range samples {
		if !q.T.Before(now) {
			// Only presets include a reading exactly at the last edge.
			if q.T.Equal(now) {
				queuePeak(&points[len(points)-1], q)
			}
			return
		}
		end := minTime(q.T.Add(span), now)
		if i+1 < len(samples) {
			end = minTime(end, samples[i+1].T)
		}
		first := max(int(q.T.Sub(points[0].T)/bucket), 0)
		for pi := first; pi < len(points) && points[pi].T.Before(end); pi++ {
			queuePeak(&points[pi], q)
		}
	}
}

func queuePeak(p *api.OverviewPt, q store.QueueSample) {
	if p.WaitingJobs == nil || q.Waiting > *p.WaitingJobs {
		p.WaitingJobs = new(q.Waiting)
	}
	if p.IdleCantTake == nil || q.IdleCantTake > *p.IdleCantTake {
		p.IdleCantTake = new(q.IdleCantTake)
	}
	oldest := 0.0
	if q.OldestWaitS != nil {
		oldest = float64(*q.OldestWaitS)
	}
	if p.WaitingOldestS == nil || oldest > *p.WaitingOldestS {
		p.WaitingOldestS = &oldest
	}
}

// Machine pressure (SPEC.md §7 "Waiting jobs"): the honest cause when the
// runners that match are busy and slow rather than missing.
const (
	pressureMemPct    = 90.0    // memory used, % of host.mem_total
	pressureSwapBytes = 1 << 30 // with at least this much swap in use
	// pressureLoadPct: the 5-minute load above all of the machine's cores.
	// Saturated means overloaded, not busy: a machine running jobs on most
	// of its cores is busy, and its runners are simply taken.
	pressureLoadPct = 100.0
)

type pressureFacts struct {
	codes           []string
	disk, mem, load *float64
	swap            *uint64
	diskMount       string
}

// fullDisk is a machine's fullest disk by used ÷ total. mount is "" when only
// the agent home's volume is known and unnamed (an older agent, or a home on
// a filesystem the list leaves out). home: the disk holds the agent home, so
// every sample's DiskUsed is its history.
type fullDisk struct {
	mount string
	pct   float64
	free  uint64
	home  bool
}

// fullestDisk reads the fullest disk from a sample; ok is false when the
// sample has no disk reading at all.
func fullestDisk(l *api.Sample) (out fullDisk, ok bool) {
	if l == nil {
		return out, false
	}
	// The listed disk that is the home's volume: the same size, and of
	// several, the nearest use (the two readings are moments apart).
	home := -1
	gap := func(d api.DiskMount) uint64 { return max(d.Used, l.DiskUsed) - min(d.Used, l.DiskUsed) }
	for i, d := range l.Disks {
		if d.Total == l.DiskTotal && (home < 0 || gap(d) < gap(l.Disks[home])) {
			home = i
		}
	}
	add := func(d api.DiskMount, home bool) {
		if d.Total == 0 {
			return
		}
		if pct := min(100, float64(d.Used)/float64(d.Total)*100); !ok || pct > out.pct {
			out, ok = fullDisk{mount: d.Mount, pct: pct, free: d.Total - min(d.Used, d.Total), home: home}, true
		}
	}
	for i, d := range l.Disks {
		add(d, i == home)
	}
	if home < 0 {
		add(api.DiskMount{Total: l.DiskTotal, Used: l.DiskUsed}, true)
	}
	return out, ok
}

// machinePressure reads a machine's latest sample: its fullest disk at or above
// attnDiskWarn, or the 5-minute load above pressureLoadPct % of its cores; and
// from samples, those up to it, whether it is short of memory at now (memShort).
// A machine without a load average (Windows: null) is never load_high, and
// its load_pct stays null.
func machinePressure(h api.Host, l *api.Sample, samples []store.UtilSample, now time.Time) pressureFacts {
	p := pressureFacts{codes: []string{}}
	if l == nil {
		return p
	}
	if d, ok := fullestDisk(l); ok {
		p.disk, p.diskMount = &d.pct, d.mount
		if d.pct >= attnDiskWarn {
			p.codes = append(p.codes, api.PressureDisk)
		}
	}
	if h.MemTotal > 0 {
		v := min(100, float64(l.MemUsed)/float64(h.MemTotal)*100)
		swap := l.SwapUsed
		p.mem, p.swap = &v, &swap
	}
	if memShort(h.MemTotal, samples, now) {
		p.codes = append(p.codes, api.PressureMemory)
	}
	if h.Cores > 0 && l.Load5 != nil {
		v := *l.Load5 / float64(h.Cores) * 100
		p.load = &v
		if v > pressureLoadPct {
			p.codes = append(p.codes, api.PressureLoad)
		}
	}
	return p
}

// explainGroup fills a self-hosted group's ask, matching machines, idle
// reasons and cause, from routing.Explain per runner, and then the runners
// without an agent.
func explainGroup(ag *api.WaitingGroup, g routing.Group, runners []routing.Runner, hosts []routeMachine,
	pressureOf pressureFunc, listing fleetListing) error {
	switch {
	case g.Hosted:
		ag.Cause = api.WaitingHosted
		return nil
	case len(g.Labels) == 0:
		ag.Cause = api.WaitingNoLabels
		return nil
	}
	ask := routing.AskOf(g.Labels)
	ag.Ask = &api.WaitingAsk{OS: ask.OS, Arch: ask.Arch, Labels: nonNil(ask.Extra)}
	idle := map[string]int{} // idle key → index in ag.Idle
	for i, r := range runners {
		m := hosts[i]
		why := routing.Explain(r, g)
		if why.Reason == routing.WhyCanTake || why.Reason == routing.WhyPossible || why.Reason == routing.WhyUnknown {
			list := &ag.Matching
			if why.Reason != routing.WhyCanTake {
				list = &ag.PossibleMatching
			}
			k := slices.IndexFunc(*list, func(x api.WaitingMachine) bool { return x.MachineID == m.row.ID })
			if k < 0 {
				p, err := pressureOf(m)
				if err != nil {
					return err
				}
				k = len(*list)
				*list = append(*list, api.WaitingMachine{MachineID: m.row.ID, Machine: m.row.DisplayName,
					Pressure: p.codes, DiskPct: p.disk, DiskMount: p.diskMount, MemPct: p.mem, SwapUsed: p.swap, LoadPct: p.load})
			}
			(*list)[k].Runners++
			if r.Busy {
				(*list)[k].Busy++
			}
			if why.Reason == routing.WhyUnknown {
				(*list)[k].LabelsUnknown++
			}
			if l := routing.ReservedLabel(r.Labels); l != "" && why.Reason == routing.WhyCanTake {
				(*list)[k].Reserved++
				(*list)[k].ReservedLabels = addSorted((*list)[k].ReservedLabels, l)
			}
			if why.Reason == routing.WhyCanTake {
				continue
			}
		}
		if l := routing.ReservedLabel(r.Labels); (why.Reason == routing.WhyPossible || why.Reason == routing.WhyUnknown) && l != "" {
			i := slices.IndexFunc(ag.ReservedPossible, func(x api.WaitingReserved) bool { return x.MachineID == m.row.ID })
			if i < 0 {
				i = len(ag.ReservedPossible)
				ag.ReservedPossible = append(ag.ReservedPossible, api.WaitingReserved{MachineID: m.row.ID, Machine: m.row.DisplayName})
			}
			ag.ReservedPossible[i].Runners++
			if why.Reason == routing.WhyUnknown {
				ag.ReservedPossible[i].LabelsUnknown++
			}
			ag.ReservedPossible[i].Labels = addSorted(ag.ReservedPossible[i].Labels, l)
		}
		if r.Busy {
			continue
		}
		addIdle(&ag.Idle, idle, idleOf(why, r, m))
	}
	sortIdle(ag.Idle)
	listing.noAgentGroup(ag, g, ag.Stale)
	ag.Cause = groupCause(*ag)
	return nil
}

// knownWord is w when it is one of words, else "": host.os and host.arch
// are agent text, so only the known label words pass (security review).
func knownWord(w string, words []string) string {
	if slices.Contains(words, w) {
		return w
	}
	return ""
}

func idleOf(why routing.Why, r routing.Runner, m routeMachine) api.WaitingIdle {
	it := api.WaitingIdle{Reason: why.Reason, Runners: 1, OS: knownWord(runnerOSLabel(m.row.Host.OS), routing.OSWords),
		Arch: knownWord(runnerArchLabel(m.row.Host.Arch), routing.ArchWords)}
	if why.Reason != routing.WhyLabels {
		it.Lacks = why.Missing
	}
	switch why.Reason {
	case routing.WhyScope:
		it.Scope = r.Scope
	case routing.WhyLabels:
		it.Missing = why.Missing
	case routing.WhyReserved, routing.WhyUnknown:
		// Of a runner whose labels are not known: a proven reserved label, so
		// it is never read as spare.
		it.ReservedLabel = routing.ReservedLabel(r.Labels)
	}
	return it
}

// addIdle counts it into list, merged with an entry of the same reason and
// facts. Lacks is no such fact: the entry keeps the labels all its runners lack.
func addIdle(list *[]api.WaitingIdle, index map[string]int, it api.WaitingIdle) {
	k := strings.Join([]string{it.Reason, it.OS, it.Arch, strings.ToLower(it.Scope), strings.ToLower(strings.Join(it.Missing, ",")), strings.ToLower(it.ReservedLabel)}, "\x00")
	if i, ok := index[k]; ok {
		e := &(*list)[i]
		e.Runners++
		e.Lacks = slices.DeleteFunc(e.Lacks, func(l string) bool {
			return !slices.ContainsFunc(it.Lacks, func(x string) bool { return strings.EqualFold(x, l) })
		})
		return
	}
	index[k] = len(*list)
	*list = append(*list, it)
}

// sortIdle: most runners first, then by reason, so the main cause leads.
func sortIdle(list []api.WaitingIdle) {
	slices.SortStableFunc(list, func(a, b api.WaitingIdle) int {
		if a.Runners != b.Runners {
			return b.Runners - a.Runners
		}
		return strings.Compare(a.Reason, b.Reason)
	})
}

func groupCause(g api.WaitingGroup) string {
	able, busy := g.Eligible+g.EligibleNoAgent, g.EligibleBusy+g.EligibleBusyNoAgent
	switch {
	case able == 0 && g.Possible > 0 && g.PossibleLabelsUnknown == g.Possible:
		return api.WaitingRunnerLabels
	case able == 0 && g.Possible > 0:
		return api.WaitingOrgOnly
	case able == 0:
		return api.WaitingNoMatch
	case busy < able:
		return api.WaitingIdleMatch
	}
	for _, m := range g.Matching {
		if len(m.Pressure) > 0 {
			return api.WaitingSaturated
		}
	}
	return api.WaitingBusy
}

// machineWaiting is each serving machine's part in the jobs waiting now:
// runners that can take some self-hosted group, and idle ones that can take
// none, explained against the oldest group they are registered for (else
// the oldest), so a Machines row reads like the attention row.
func machineWaiting(groups []routing.Group, runners []routing.Runner, hosts []routeMachine,
	pressureOf pressureFunc) (map[string]*api.MachineWaiting, error) {
	var fleet []routing.Group // oldest first
	for _, g := range groups {
		if !g.Hosted && len(g.Labels) > 0 {
			fleet = append(fleet, g)
		}
	}
	out := map[string]*api.MachineWaiting{}
	index := map[string]map[string]int{}
	for i, r := range runners {
		m := hosts[i]
		mw := out[m.row.ID]
		if mw == nil {
			mw = &api.MachineWaiting{Pressure: []string{}, Idle: []api.WaitingIdle{}}
			out[m.row.ID], index[m.row.ID] = mw, map[string]int{}
		}
		match, possible, unknown := false, false, false
		for _, g := range fleet {
			switch routing.Explain(r, g).Reason {
			case routing.WhyCanTake:
				match = true
			case routing.WhyPossible:
				possible = true
			case routing.WhyUnknown:
				unknown = true
			}
		}
		if match {
			mw.MatchRunners++
			if r.Busy {
				mw.MatchBusy++
			}
			continue
		}
		if possible || unknown {
			mw.PossibleRunners++
			if r.Busy {
				mw.PossibleBusy++
			}
			if !possible {
				mw.PossibleLabelsUnknown++
			}
		}
		if r.Busy || possible || unknown {
			continue
		}
		against := fleet[0]
		for _, g := range fleet {
			if repo, org := routing.Scope(r.Scope, g.Repo); repo || org {
				against = g
				break
			}
		}
		addIdle(&mw.Idle, index[m.row.ID], idleOf(routing.Explain(r, against), r, m))
	}
	for id, mw := range out {
		sortIdle(mw.Idle)
		if mw.MatchRunners+mw.PossibleRunners > 0 {
			for i := range runners {
				if hosts[i].row.ID == id {
					p, err := pressureOf(hosts[i])
					if err != nil {
						return nil, err
					}
					mw.Pressure = p.codes
					break
				}
			}
		}
	}
	return out, nil
}
