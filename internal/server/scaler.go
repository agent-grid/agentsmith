package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/vmcost"
)

// Start and stop of existing machines (SPEC.md §3.10): what GitHub and the
// agents say, turned into the demand and capacity internal/scaler decides on.

type scalerState struct {
	mu sync.Mutex // one decision at a time
	// asked is what jobs asked for in scalerHistory, as read at askedAt.
	asked   []store.JobAsk
	askedAt time.Time
}

func (s *Server) initScaler() {
	s.mux.HandleFunc("GET /api/ui/scaler", s.requireSession(s.handleScaler))
}

// scalerLast is the last decision, as it is stored.
type scalerLast struct {
	At          time.Time                 `json:"at"`
	Stale       bool                      `json:"stale"`
	On          int                       `json:"on"`
	USDToday    float64                   `json:"usd_today"`
	DryRunUSD   float64                   `json:"dry_run_usd_today"`
	USDLimit    float64                   `json:"usd_limit"`
	ClockBackAt *time.Time                `json:"clock_set_back_at,omitempty"`
	NoPrice     []string                  `json:"no_price"`
	NotRecorded []string                  `json:"not_recorded"`
	Machines    []api.ScalerMachineStatus `json:"machines"`
	Refusals    []api.ScalerRefusal       `json:"refusals"`
	// OnSince is since when the listed machines that are on are seen on.
	OnSince map[string]time.Time `json:"on_since"`
}

// scale makes and records one decision, for the queue sample taken at now. It
// says what went wrong in the log: a sample does not depend on it.
func (s *Server) scale(ctx context.Context, now time.Time, p waitPicture, settings api.Settings) {
	if settings.Scaler.Mode == api.ScalerOff || !s.scaler.mu.TryLock() {
		return
	}
	defer s.scaler.mu.Unlock()
	if err := s.scaleOnce(ctx, now, p, settings); err != nil && ctx.Err() == nil {
		s.Log.Warn("no scaler decision", "err", err)
	}
}

func (s *Server) scaleOnce(ctx context.Context, now time.Time, p waitPicture, settings api.Settings) error {
	var last scalerLast
	prev, err := s.Store.ScalerState(ctx, &last)
	if err != nil {
		return err
	}
	if prev != "" && now.Equal(last.At) {
		return nil // decided for this sample already
	}
	if now.Before(last.At) {
		// Waiting for that time could take days. RecordScaler dates open rows
		// back to now, and waits and idle times only look shorter.
		s.Log.Warn("the clock was set back: scaler decisions go on from now", "last", last.At)
	}
	in, err := s.scalerInput(ctx, now, p, settings)
	if err != nil {
		return err
	}
	onSince := map[string]time.Time{}
	for i := range in.Machines {
		m := &in.Machines[i]
		from, seen := last.OnSince[m.ID]
		switch {
		case !m.Listed || m.Power == scaler.Off || m.Power == scaler.PowerNotKnown && !seen:
			continue
		case !seen || from.After(now):
			from = now.UTC()
		}
		onSince[m.ID], m.OnFrom = from, from
	}
	// A dry run changes no machine, so it never calls Store.RecordMachinePower:
	// that would put money on hours nobody paid for.
	d := scaler.Decide(in)

	next := scalerLast{At: now.UTC(), Stale: d.Stale, On: d.On, USDToday: in.Spend.USD, DryRunUSD: in.DryRunUSD, ClockBackAt: last.ClockBackAt, USDLimit: settings.VMLimit.USDPerDay,
		NoPrice: nonNil(in.Spend.NoPrice), NotRecorded: nonNil(in.Spend.NotRecorded),
		Machines: []api.ScalerMachineStatus{}, Refusals: []api.ScalerRefusal{}, OnSince: onSince}
	if now.Before(last.At) {
		next.ClockBackAt = &next.At
	}
	for _, st := range d.States {
		next.Machines = append(next.Machines, api.ScalerMachineStatus{MachineID: st.Machine, State: st.State, IdleS: int64(st.Idled / time.Second)})
	}
	action := map[bool]string{false: "start", true: "stop"}
	var rows []api.ScalerAction
	secs := func(d time.Duration) *int64 { v := int64(d / time.Second); return &v }
	for _, a := range d.Actions {
		row := api.ScalerAction{At: now, MachineID: a.Machine, Action: action[a.Stop], Kind: api.ScalerDryRun, Refused: a.Refused,
			Requires: a.Requires, Demand: a.Demand, Takes: a.Takes, USDPerHour: a.USDPerHour, Steps: a.Steps}
		if a.Stop {
			row.IdleS = secs(a.Idled)
		} else {
			row.WaitedS = secs(a.Waited)
		}
		rows = append(rows, row)
	}
	for _, r := range d.Refusals {
		ref := api.ScalerRefusal{MachineID: r.Machine, Action: action[r.Stop], Reason: r.Reason, Requires: r.Requires, Detail: r.Detail}
		next.Refusals = append(next.Refusals, ref)
		if !slices.Contains(last.Refusals, ref) {
			rows = append(rows, api.ScalerAction{At: now, MachineID: r.Machine, Action: ref.Action, Kind: api.ScalerDryRun, Refused: r.Reason,
				Detail: r.Detail, Requires: r.Requires, EndedAt: &now})
		}
	}
	if d.Stale { // nothing was decided: what was in force stays, and is not new next time
		next.Refusals = append(next.Refusals, last.Refusals...)
	}
	ended := map[int64]string{}
	for _, e := range d.Ended {
		ended[e.ID] = e.How
	}
	if err := s.Store.RecordScaler(ctx, now, prev, next, rows, ended); err != nil {
		if errors.Is(err, store.ErrScalerMoved) {
			return nil // that one counts
		}
		return err
	}
	if d.Stale != last.Stale {
		s.Log.Info("scaler", "stale", d.Stale)
	}
	for _, r := range rows {
		s.Log.Info("scaler", "action", r.Action, "kind", r.Kind, "machine_id", r.MachineID, "refused", r.Refused, "detail", r.Detail, "jobs", len(r.Demand))
	}
	for _, e := range d.Ended {
		s.Log.Info("scaler", "row", e.ID, "ended", e.How)
	}
	return nil
}

// need is what a job requires of a runner; without a repo only the labels.
type need struct {
	repo   string
	labels []string
}

func newNeed(repo string, labels []string) need {
	out := need{repo: strings.ToLower(repo)}
	for _, l := range labels {
		out.labels = append(out.labels, strings.ToLower(l))
	}
	slices.Sort(out.labels)
	out.labels = slices.Compact(out.labels)
	return out
}

// String names the requirement in the core, in rows and in the API.
func (n need) String() string {
	if n.repo == "" {
		return strings.Join(n.labels, ", ")
	}
	return n.repo + ": " + strings.Join(n.labels, ", ")
}

// meets: r is certain to take such a job.
func (n need) meets(r routing.Runner) bool {
	if fit, _ := routing.Fits(r.Labels, r.LabelsUnknown, n.labels); fit != routing.FitYes {
		return false
	}
	able, _ := routing.Access(r.Scope, r.Repos, n.repo)
	return able || n.repo == ""
}

// scalerHistory is how far back a job keeps what it asked for covered. That is
// read once in scalerHistoryEvery; what came since, at every decision.
const (
	scalerHistory      = 30 * 24 * time.Hour
	scalerHistoryEvery = time.Hour
)

// jobAsks is what jobs asked for in scalerHistory, under scaler.mu.
func (s *Server) jobAsks(ctx context.Context, now time.Time) ([]store.JobAsk, error) {
	c := &s.scaler
	if age := now.Sub(c.askedAt); age < 0 || age >= scalerHistoryEvery {
		all, err := s.Store.JobLabelSets(ctx, now.Add(-scalerHistory))
		if err != nil {
			return nil, err
		}
		c.asked, c.askedAt = all, now
	}
	// Twice as far back: a job can reach the store later than it was created.
	recent, err := s.Store.JobLabelSets(ctx, now.Add(-2*scalerHistoryEvery))
	return append(slices.Clone(c.asked), recent...), err
}

// scalerReadLimit is how old the read of the queue may be that a decision is
// made on (store.QueueStale). An older one decides nothing: no start, no
// stop. It is the read's own age: that the next sync is not overdue
// (GitHubStatus.Stale) says nothing about it.
const scalerReadLimit = store.QueueStaleAfter

// scalerInput is the demand and the capacity now. Demand is only what the last
// sync read from GitHub.
func (s *Server) scalerInput(ctx context.Context, now time.Time, p waitPicture, settings api.Settings) (in scaler.Input, err error) {
	set := settings.Scaler
	gh, err := s.Store.JobGitHubStatus(ctx)
	if err != nil {
		return in, err
	}
	second := func(n int) time.Duration { return time.Duration(n) * time.Second }
	in = scaler.Input{Now: now, Stale: store.QueueStale(gh.Queue, now), StopsHeld: store.QueueHoldsStops(gh.Queue, now), Settings: scaler.Settings{
		DryRun: true, StartEnabled: set.StartEnabled, Wait: second(set.WaitS), Idle: second(set.IdleS), StartTime: second(set.AssumedStart),
		MaxOn: set.MaxOn, Step: set.Step, MaxUSDPerDay: settings.VMLimit.USDPerDay, MinOn: map[string]int{}}}
	needs := map[string]need{}
	add := func(n need) string { needs[n.String()] = n; return n.String() }
	// A wait is as long as it was at that read: it is not counted on to now.
	since := max(now.Sub(p.queueAt), 0)
	if p.queueAt.IsZero() {
		since = 0
	}
	for _, j := range p.queued {
		if !routing.Hosted(j.Labels) {
			in.Demand = append(in.Demand, scaler.Demand{ID: strconv.FormatInt(j.ID, 10), Since: j.CreatedAt.Add(since), Requires: add(newNeed(j.Repo, j.Labels)),
				// Without labels every runner fits, but it may be meant for a group of others.
				StopOnly: j.EarlierRead || len(j.Labels) == 0})
		}
	}
	for _, m := range set.MinOn {
		k := add(newNeed("", m.Labels))
		in.Settings.MinOn[k] = max(in.Settings.MinOn[k], m.On)
	}

	// What jobs asked for lately: a machine that serves it is needed. Labels
	// that no job asked for keep none on.
	asked := map[string]bool{}
	history, err := s.jobAsks(ctx, now)
	if err != nil {
		if ctx.Err() != nil {
			return in, err
		}
		s.Log.Warn("could not read what jobs asked for: no machine is stopped", "err", err)
		in.HistoryUnknown = true
	}
	for _, a := range history {
		if !routing.Hosted(a.Labels) {
			asked[add(newNeed(a.Repo, a.Labels))] = true
		}
	}

	f := scalerFacts{now: now, set: set, lists: p.listing.lists, idle: nil}
	if f.idle, err = s.Store.RunnerIdleSince(ctx); err != nil {
		return in, err
	}
	if f.work, err = s.Store.RunnerWork(ctx, now, now.Add(-in.Settings.Idle)); err != nil {
		return in, err
	}
	var ids, silent []string
	listed := map[string]bool{}
	for _, m := range set.Machines {
		listed[m.MachineID] = true
	}
	runners := map[string][]routing.Runner{} // machine id → runners, as its Slots
	for _, rm := range p.machines {
		m := f.machine(rm, listed[rm.row.ID])
		if m.Listed {
			ids = append(ids, m.ID)
			if usd, ok := vmcost.Prices(settings.VMPrices).ComputeUSDPerHour(rm.row.DisplayName); ok {
				m.USDPerHour = &usd
			}
			// The record takes a silent machine for off after two minutes. While
			// GitHub does not say so too, its hours count as missing.
			if m.Power != scaler.Off && !rm.current {
				silent = append(silent, m.ID)
			}
		}
		for _, r := range rm.runners {
			runners[m.ID] = append(runners[m.ID], r.routing(m.ID))
		}
		in.Machines = append(in.Machines, m)
	}
	// Runners of machines without an agent take jobs too.
	other := scaler.Machine{Power: scaler.On}
	for _, r := range p.listing.noAgent {
		if r.fresh {
			other.Slots = append(other.Slots, scaler.Slot{Online: true, Free: !r.busy})
			runners[""] = append(runners[""], r.routing())
		}
	}
	in.Machines = append(in.Machines, other)
	for i := range in.Machines {
		m := &in.Machines[i]
		for j := range m.Slots {
			m.Slots[j].Serves = map[string]bool{}
			for k, n := range needs {
				if !n.meets(runners[m.ID][j]) {
					continue
				}
				m.Slots[j].Serves[k] = true
				if asked[k] && m.Listed && m.Slots[j].Online && !slices.Contains(m.Covers, k) {
					m.Covers = append(m.Covers, k)
				}
			}
		}
	}

	spend, err := s.Store.VMComputeToday(ctx, now, ids)
	if err != nil {
		if ctx.Err() != nil {
			return in, err
		}
		s.Log.Warn("could not read what the machines cost today: none is started", "err", err)
	}
	for _, id := range silent {
		if !slices.Contains(spend.NotRecorded, id) {
			spend.NotRecorded = append(spend.NotRecorded, id)
		}
	}
	in.Spend = scaler.Spend{USD: spend.USD, NoPrice: spend.NoPrice, NotRecorded: spend.NotRecorded, Failed: err != nil}
	for i := range in.Machines {
		slices.Sort(in.Machines[i].Covers) // the first one missing is the one named
	}
	if in.DryRunUSD, err = s.Store.ScalerDryRunUSD(ctx, vmcost.DayStart(now), now); err != nil {
		return in, err
	}
	open, err := s.Store.OpenScalerActions(ctx, now.Add(-scaler.FailedHold))
	if err != nil {
		return in, err
	}
	for _, a := range open {
		in.Open = append(in.Open, scaler.Open{ID: a.ID, Machine: a.MachineID, Stop: a.Action == "stop", DryRun: a.Kind == api.ScalerDryRun,
			At: a.At, Demand: a.Demand, Takes: a.Takes, Failed: a.EndedAt != nil})
	}
	return in, nil
}

// scalerFacts is what is read once for all machines.
type scalerFacts struct {
	now   time.Time
	set   api.ScalerSettings
	lists map[string]listRead
	idle  map[[2]string]time.Time
	work  []store.RunnerWork
}

// Why it is not known whether a machine works (ScalerRefusal.detail).
const (
	scalerSilent      = "agent_silent"
	scalerNoRunners   = "no_runners"
	scalerNotListed   = "runner_not_listed" // GitHub's list lacks one, or was not read
	scalerListOld     = "list_old"
	scalerNeverIdle   = "idle_not_shown"
	scalerNoneRunning = "no_listener"
)

// machine is one machine without what it serves and costs. That it is off, idle
// or free of a hold needs a current list from GitHub with every runner the
// agent knows; the agent alone can only make it busier.
func (f scalerFacts) machine(rm routeMachine, listed bool) scaler.Machine {
	m := scaler.Machine{ID: rm.row.ID, Listed: listed, Draining: rm.draining}
	why, online, working, listeners := "", false, false, 0
	atWork := false // GitHub says so
	// The last time the agent called, also when the server refused it.
	var called time.Time
	if rm.row.LastSeenAt != nil {
		called = *rm.row.LastSeenAt
	}
	if r := rm.row.Rejected; r != nil && r.LastAt.After(called) {
		called = r.LastAt
	}
	// seenOff: every list was read after that, and it has been silent since.
	seenOff := !called.IsZero() && f.now.Sub(called) > store.OnlineAfter
	for _, r := range rm.runners {
		list, read := f.lists[strings.ToLower(r.scope)]
		current := read && list.fresh && r.listed
		if !current {
			if why = scalerNotListed; read && r.listed {
				why = scalerListOld
			}
		}
		up := r.listener && !r.stopped
		idleSince, idle := f.idle[[2]string{rm.row.ID, r.rootHash}]
		// A list read before the runner was up says nothing about it now.
		notYet := idle && !list.at.After(idleSince)
		m.Slots = append(m.Slots, scaler.Slot{Online: current && r.ghOnline && up,
			Free: up && !r.busy && !(current && (r.ghBusy || !r.ghOnline && !notYet))})
		online = online || current && r.ghOnline
		atWork = atWork || r.listed && r.ghBusy
		working = working || r.busy
		m.OffersUnknown = m.OffersUnknown || !current || r.unknown != "" || !strings.Contains(r.scope, "/") && len(r.repos) == 0
		m.Reserved = m.Reserved || routing.Reserved(r.labels)
		for _, l := range r.labels {
			if slices.ContainsFunc(f.set.HoldLabels, func(h string) bool { return strings.EqualFold(h, l) }) {
				m.Hold = l
			}
		}
		if !list.at.After(called) {
			seenOff = false
		}
		if r.listener {
			listeners++
		}
		// One GitHub has online may work, whether the agent sees it or not.
		if r.listener || current && r.ghOnline {
			if !idle && why == "" {
				why = scalerNeverIdle
			}
			if idle && idleSince.After(m.IdleFrom) {
				m.IdleFrom = idleSince
			}
		}
	}
	for _, w := range f.work {
		if w.MachineID != rm.row.ID && !slices.ContainsFunc(rm.runners, func(r routeRunner) bool {
			repo, org := routing.Scope(r.scope, w.Repo)
			return (repo || org) && strings.EqualFold(r.name, w.Runner)
		}) {
			continue
		}
		if atWork = atWork || w.Running; w.EndedAt.After(m.IdleFrom) {
			m.IdleFrom = w.EndedAt
		}
	}
	switch {
	case !rm.current && len(rm.runners) > 0 && why == "" && !online && seenOff && !atWork:
		m.Power = scaler.Off
		return m
	case !rm.current && !online:
		return m // PowerNotKnown
	}
	m.Power = scaler.On
	switch {
	case !rm.current:
		m.BusyWhy = scalerSilent
	case working || atWork:
		m.Busy = scaler.Working
	case len(rm.runners) == 0:
		m.BusyWhy = scalerNoRunners
	case why != "":
		m.BusyWhy = why
	case listeners == 0:
		m.BusyWhy = scalerNoneRunning
	default:
		m.Busy = scaler.Idle
	}
	return m
}

// maxScalerRows is how many rows ScalerStatus carries.
const maxScalerRows = 100

func (s *Server) handleScaler(w http.ResponseWriter, r *http.Request) {
	out, err := s.scalerStatus(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) scalerStatus(ctx context.Context) (api.ScalerStatus, error) {
	out := api.ScalerStatus{NoPrice: []string{}, NotRecorded: []string{}, Machines: []api.ScalerMachineStatus{}, Refusals: []api.ScalerRefusal{}}
	set, err := s.Store.ScalerSettings(ctx)
	if err != nil {
		return out, err
	}
	out.Mode, out.MaxOn = set.Mode, set.MaxOn
	if out.Actions, err = s.Store.ScalerActions(ctx, maxScalerRows); err != nil {
		return out, err
	}
	var last scalerLast
	prev, err := s.Store.ScalerState(ctx, &last)
	if err != nil || set.Mode == api.ScalerOff {
		return out, err
	}
	// The queue as it is read now: a decision made on a read since grown old
	// no longer stands.
	gh, err := s.Store.JobGitHubStatus(ctx)
	if err != nil {
		return out, err
	}
	now := s.Now()
	if out.Stale = store.QueueStale(gh.Queue, now); gh.Queue != nil && gh.Queue.ReadAt != nil {
		out.QueueReadAt, out.QueueAgeS = gh.Queue.ReadAt, secondsSince(now, *gh.Queue.ReadAt)
	}
	if prev == "" {
		return out, nil
	}
	rows, err := s.Store.ListMachines(ctx)
	if err != nil {
		return out, err
	}
	names := map[string]string{}
	for _, r := range rows {
		names[r.ID] = r.DisplayName
	}
	out.AsOf, out.Stale, out.On, out.USDToday, out.Refusals = &last.At, out.Stale || last.Stale, last.On, last.USDToday, last.Refusals
	out.DryRunUSD, out.ClockBackAt = last.DryRunUSD, last.ClockBackAt
	out.USDLimit, out.NoPrice, out.NotRecorded = last.USDLimit, last.NoPrice, last.NotRecorded
	prices, err := s.Store.VMPrices(ctx)
	if err != nil {
		return out, err
	}
	for _, m := range last.Machines {
		i := slices.IndexFunc(set.Machines, func(c api.ScalerMachine) bool { return c.MachineID == m.MachineID })
		if i < 0 {
			continue // left the list since
		}
		m.Name, m.Region, m.OS = names[m.MachineID], set.Machines[i].Region, set.Machines[i].OS
		if usd, ok := prices.ComputeUSDPerHour(m.Name); ok {
			m.USDPerHour = &usd
		}
		out.Machines = append(out.Machines, m)
	}
	return out, nil
}
