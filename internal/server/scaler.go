package server

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	askedMu sync.Mutex
	asked   []store.JobAsk
	askedAt time.Time

	newPower func(api.ScalerAzure) (machinePower, error)
	powerMu  sync.Mutex
	power    machinePower // for powerFor; nil before the first use
	powerFor api.ScalerAzure
	renewErr error // of renew
	answered bool  // power has made a call that worked

	actMu     sync.Mutex
	base      context.Context // of the server's life, for actions
	acting    map[string]bool // machines that a goroutine works on
	refused   map[refusedKey]refusedTry
	missing   map[int64]missingVM                             // by row: Azure says that it has no such VM
	checking  func(locked bool)                               // for tests: before sendMu is taken, and right before the row is written
	written   func()                                          // for tests: the row is written, and Azure is asked next
	confirmed func()                                          // for tests: the password for a change of the costs was right
	holdOf    func(context.Context, string) (stopHold, error) // openHold, but for tests
	// noHold are the machines that no hold can be asked for now: holdsPaused, but
	// for tests that replace holdOf.
	noHold    func(ctx context.Context, now time.Time, held, open map[string]bool) (map[string]bool, error)
	sendMu    sync.Mutex // from the last check to the row, one at a time
	listsMu   sync.Mutex
	lists     map[string]*sharedList // the last fresh read, by scope
	listMax   time.Duration          // scalerSendAge, but for tests
	stops     chan struct{}          // scalerStops at once
	jobReads  chan struct{}          // across all shared Linux stop checks
	stopPause stopPause              // under actMu, shared by opt-in stops
	every     time.Duration          // scalerEvery, but for tests
	readTime  time.Duration          // scalerReadTime, but for tests
	lookTime  time.Duration          // holdLookTime, but for tests
	said      map[int64]jobSaid      // under actMu, by job id
	asks      []time.Time            // under actMu: when decisions asked for a job (mayAsk)
	wake      chan struct{}          // the queue was read
	guard     guardState
	watch     guardWatch
	decided   atomic.Int64 // when the last decision was made that had read all it needs, 0 for none
	holds     holdState
}

func (s *Server) initScaler() {
	s.scaler.newPower, s.scaler.base = newMachinePower, context.Background()
	s.scaler.acting, s.scaler.refused = map[string]bool{}, map[refusedKey]refusedTry{}
	s.scaler.missing, s.scaler.holdOf, s.scaler.noHold = map[int64]missingVM{}, s.openHold, s.holdsPaused
	s.scaler.lists, s.scaler.stops = map[string]*sharedList{}, make(chan struct{}, scalerStops)
	s.scaler.jobReads = make(chan struct{}, 4)
	s.scaler.listMax, s.scaler.every, s.scaler.readTime, s.scaler.lookTime = scalerSendAge, scalerEvery, scalerReadTime, holdLookTime
	s.scaler.said, s.scaler.wake = map[int64]jobSaid{}, make(chan struct{}, 1)
	s.scaler.holds.watch, s.scaler.holds.want, s.scaler.holds.refused = map[int64]*holdWatch{}, map[string]holdWanted{}, map[string]holdRefused{}
	s.scaler.holds.tried, s.scaler.holds.due = map[string]holdTried{}, map[string]int{}
	s.mux.HandleFunc("GET /api/ui/scaler", s.requireSession(s.handleScaler))
}

// stateReturned has the starts whose runner was seen back while the mode was
// off: no decision is stored then that would keep it (scalerLast.Returned).
const stateReturned = "scaler_returned"

// scalerLast is the last decision, as it is stored.
type scalerLast struct {
	Excluded        map[string][]string           `json:"excluded_routes,omitempty"`
	HandsOffVersion int64                         `json:"hands_off_version,omitempty"`
	Misses          map[int64]scaler.ListenerMiss `json:"listener_misses,omitempty"`
	Returned        map[int64]bool                `json:"listener_returned,omitempty"`
	Routes          scaler.RouteFacts             `json:"listener_routes,omitempty"`
	At              time.Time                     `json:"at"`
	Stale           bool                          `json:"stale"`
	On              int                           `json:"on"`
	USDToday        float64                       `json:"usd_today"`
	DryRunUSD       float64                       `json:"dry_run_usd_today"`
	USDLimit        float64                       `json:"usd_limit"`
	ClockBackAt     *time.Time                    `json:"clock_set_back_at,omitempty"`
	NoPrice         []string                      `json:"no_price"`
	NotRecorded     []string                      `json:"not_recorded"`
	Machines        []api.ScalerMachineStatus     `json:"machines"`
	Refusals        []api.ScalerRefusal           `json:"refusals"`
	LastOnRules     string                        `json:"last_on_rules,omitempty"`
	// OnSince is since when the listed machines that are on are seen on.
	OnSince map[string]time.Time `json:"on_since"`
	// Ready is since when each queued job is ready for a runner, by job id.
	Ready     map[string]time.Time  `json:"ready"`
	WrongPool []api.ScalerWrongPool `json:"wrong_pool"`
	// Unsent is unsentStops.
	Unsent map[string]time.Time `json:"unsent"`
	// StaleSince is since when the jobs were read too long ago.
	StaleSince *time.Time `json:"stale_since,omitempty"`
	// UnreadSince is since when, without a break, scaler.QueueNotRead holds a real
	// stop back. A read that fails holds it back for that reason while Stale too.
	UnreadSince *time.Time `json:"unread_since,omitempty"`
	// HeldSince is since when real starts are held back because no request is left
	// to ask for their jobs (refusedNotAsked).
	HeldSince *time.Time `json:"held_since,omitempty"`
	// Continuous refusals of a shared stop because its final read was slow.
	SlowStops map[string]time.Time `json:"slow_stops,omitempty"`
	// PowerUnknown is since when a machine's power is not known, and OffAt when
	// it was last seen off (powerSince).
	PowerUnknown map[string]time.Time `json:"power_unknown,omitempty"`
	OffAt        map[string]time.Time `json:"off_at,omitempty"`
	// OnlineAt is from when the newest list is that has a runner online.
	OnlineAt map[string]time.Time `json:"online_at,omitempty"`
	// MissedFrom is PowerUnknown of a missed stop that has its row.
	MissedFrom map[string]time.Time `json:"missed_from,omitempty"`
	// Unproven are the machines whose stops all fail for want of a proof (stillUnproven).
	Unproven unprovenStops `json:"unproven,omitempty"`
}

// readySince is since when each queued job is ready for a runner: from when it
// was first seen queued, never from its creation. GitHub does not say when a job
// left "pending".
func readySince(last scalerLast, now time.Time, stale bool, queued []routing.Job) map[string]time.Time {
	out := map[string]time.Time{}
	if stale { // what is missing now may only not have been read
		maps.Copy(out, last.Ready)
	}
	for _, j := range queued {
		id := strconv.FormatInt(j.ID, 10)
		since, seen := last.Ready[id]
		if !seen {
			since = j.ReadAt // the read that saw it
		}
		if since.IsZero() {
			since = now
		}
		if since.After(now) {
			since = now
		}
		out[id] = since.UTC()
	}
	return out
}

// scale makes and records one decision, unless one is being made. It says what
// went wrong in the log.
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
		return nil // decided already
	}
	if now.Before(last.At) {
		// Waiting for that time could take days. RecordScaler dates open rows
		// back to now, and waits and idle times only look shorter.
		s.Log.Warn("the clock was set back: scaler decisions go on from now", "last", last.At)
	}
	in, d, not, refused, detail, err := s.decide(ctx, now, p, settings, last)
	if err != nil {
		return err
	}
	onSince, unknown, offAt, onlineAt, missedFrom := map[string]time.Time{}, map[string]time.Time{}, map[string]time.Time{}, map[string]time.Time{}, map[string]time.Time{}
	for _, m := range in.Machines {
		if !m.UnknownFrom.IsZero() {
			unknown[m.ID] = m.UnknownFrom
			if last.MissedFrom[m.ID].Equal(m.UnknownFrom) {
				missedFrom[m.ID] = m.UnknownFrom
			}
		}
		if !m.OffAt.IsZero() {
			offAt[m.ID] = m.OffAt
		}
		if m.Listed && !m.OnlineAt.IsZero() {
			onlineAt[m.ID] = m.OnlineAt
		}
		if !m.OnFrom.IsZero() {
			onSince[m.ID] = m.OnFrom
		}
	}
	live := func(stop bool) bool { return stop && in.Settings.Stops || !stop && in.Settings.Starts }
	kind := func(stop bool) string {
		if live(stop) {
			return api.ScalerAuto
		}
		return api.ScalerDryRun
	}

	next := scalerLast{Excluded: in.ExcludedRoutes(), HandsOffVersion: in.HandsOffVersion, At: now.UTC(), Stale: d.Stale, On: d.On, USDToday: in.Spend.USD, DryRunUSD: in.DryRunUSD, ClockBackAt: last.ClockBackAt, USDLimit: settings.VMLimit.USDPerDay,
		Misses: d.Misses, Returned: d.Returned, Routes: in.Routes, LastOnRules: lastOnRules(settings.Scaler),
		NoPrice: nonNil(in.Spend.NoPrice), NotRecorded: nonNil(in.Spend.NotRecorded),
		Machines: []api.ScalerMachineStatus{}, Refusals: []api.ScalerRefusal{}, OnSince: onSince, PowerUnknown: unknown, OffAt: offAt, OnlineAt: onlineAt, MissedFrom: missedFrom,
		Ready: readySince(last, now, in.Stale, p.queued), WrongPool: []api.ScalerWrongPool{}}
	for _, m := range d.Mismatch {
		next.WrongPool = append(next.WrongPool, api.ScalerWrongPool{Requires: m.Requires, Jobs: m.Demand, Machines: m.Machines})
	}
	if now.Before(last.At) {
		next.ClockBackAt = &next.At
	}
	for _, st := range d.States {
		next.Machines = append(next.Machines, api.ScalerMachineStatus{MachineID: st.Machine, State: st.State, IdleS: int64(st.Idled / time.Second), USDPerHour: st.USDPerHour})
	}
	action := map[bool]string{false: "start", true: "stop"}
	var rows, act []api.ScalerAction
	secs := func(d time.Duration) *int64 { v := int64(d / time.Second); return &v }
	newRow := func(a scaler.Action) api.ScalerAction {
		row := api.ScalerAction{At: now, MachineID: a.Machine, Action: action[a.Stop], Kind: kind(a.Stop), Refused: a.Refused,
			Requires: a.Requires, Demand: a.Demand, Takes: a.Takes, USDPerHour: a.USDPerHour, Steps: a.Steps, Detail: a.Room}
		if a.Stop {
			since := now.Add(-a.Idled)
			idle := in.Settings.Idle
			for _, m := range in.Machines {
				if m.ID == a.Machine {
					idle = m.IdleWait(in.Settings)
					break
				}
			}
			due := since.Add(idle)
			row.IdleS, row.IdleSince, row.DueAt = secs(a.Idled), &since, &due
		} else {
			row.WaitedS = secs(a.Waited)
		}
		return row
	}
	for _, a := range d.Actions {
		row := newRow(a)
		if live(a.Stop) {
			act = append(act, row) // written when it is sent
		} else {
			row.Detail = cmp.Or(row.Detail, detail)
			rows = append(rows, row)
		}
	}
	tries := map[string]refusedTry{} // by machine: the dropped stop, if there was one
	refuse := func(ref api.ScalerRefusal, row api.ScalerAction) {
		next.Refusals = append(next.Refusals, ref)
		told := slices.Contains(last.Refusals, ref)
		if missedStop(ref) {
			told = false
			if try := refused[refusedKey{ref.MachineID, true}]; try.why.Reason == scaler.PowerUnknown {
				tries[ref.MachineID], told = try, try.told
			}
			// A dropped stop that has its row says nothing of a silence that began
			// after it: when that lasts, it is another missed stop.
			if from, ok := unknown[ref.MachineID]; ok && !told {
				_, told = missedFrom[ref.MachineID]
				missedFrom[ref.MachineID] = from
			}
		}
		if !told {
			row.Refused, row.Detail, row.EndedAt = ref.Reason, ref.Detail, &now
			rows = append(rows, row)
		}
	}
	for _, r := range append(d.Refusals, refusedNow(refused, d.Actions)...) {
		// A previous last check can't say what a restart would cost now.
		if r.Reason != scaler.LastOn {
			r.Detail = cmp.Or(r.Detail, refusedDetail(refused, r))
		}
		if r.Stop && r.Reason == scaler.PowerUnknown { // no list from after its last start or stop
			r.Detail = cmp.Or(r.Detail, scalerListOld)
		}
		refuse(api.ScalerRefusal{MachineID: r.Machine, Action: action[r.Stop], Reason: r.Reason, Requires: r.Requires, Detail: r.Detail},
			api.ScalerAction{At: now, MachineID: r.Machine, Action: action[r.Stop], Kind: kind(r.Stop), Requires: r.Requires})
	}
	for _, n := range not { // the row says all that it would have been
		refuse(api.ScalerRefusal{MachineID: n.Machine, Action: action[n.Stop], Reason: n.why, Requires: n.Requires}, newRow(n.Action))
	}
	next.Unsent = s.unsentStops(last, now, act)
	if in.Settings.Stops && slices.ContainsFunc(d.Refusals, func(r scaler.Refusal) bool { return r.Stop && r.Reason == scaler.QueueNotRead }) {
		if next.UnreadSince = last.UnreadSince; next.UnreadSince == nil || next.UnreadSince.After(now) {
			next.UnreadSince = &next.At
		}
	}
	if d.Stale { // nothing was decided: what was in force stays, and is not new next time
		missed := slices.Clone(next.Refusals)
		for _, r := range last.Refusals {
			// Which stops are missed is said again by each decision.
			if missedStop(r) || r.Action == "stop" && slices.ContainsFunc(missed, func(m api.ScalerRefusal) bool { return missedStop(m) && m.MachineID == r.MachineID }) {
				continue
			}
			// Of a read that fails or is paused, decide has said again what it holds back.
			if r.Reason != scaler.Stale && r.Reason != refusedLists && !(r.Reason == scaler.QueueNotRead && p.readDown()) {
				next.Refusals = append(next.Refusals, r)
			}
		}
		if next.StaleSince = last.StaleSince; next.StaleSince == nil || next.StaleSince.After(now) {
			next.StaleSince = &next.At
		}
		next.HeldSince = last.HeldSince
	} else if in.Settings.Starts && slices.ContainsFunc(not, func(n notDone) bool { return !n.Stop && n.why == refusedNotAsked }) {
		if next.HeldSince = last.HeldSince; next.HeldSince == nil || next.HeldSince.After(now) {
			next.HeldSince = &next.At
		}
	}
	if in.Settings.Stops {
		next.SlowStops, next.Unproven = slowStopTimes(last, next, settings.Scaler), s.stillUnproven(ctx, last, now, in, d, refused)
	}
	ended := map[int64]store.ScalerEnd{}
	for _, e := range d.Ended {
		ended[e.ID] = store.ScalerEnd{How: e.How, Covers: d.Short[e.ID]}
	}
	if err := s.Store.RecordScaler(ctx, now, prev, next, rows, ended); err != nil {
		if errors.Is(err, store.ErrScalerMoved) {
			return nil // that one counts
		}
		return err
	}
	s.stopsTold(tries)
	if in.StopsHeld == "" && !in.Incomplete { // stops are held while the jobs are stale too
		s.scaler.decided.Store(now.Unix())
		if err := s.dropHolds(ctx, d); err != nil {
			s.Log.Warn("holds that no stop needs could not be ended", "err", err)
		}
	} else {
		s.stopsDue(d, false)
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
	if n, err := s.Store.MarkScalerLostJobs(ctx, now); err != nil {
		s.Log.Warn("could not look for jobs lost at a stop", "err", err)
	} else if n > 0 {
		s.Log.Warn("scaler: a job was lost at a stop", "stops", n)
	}
	s.act(act)
	s.observeStarts(ctx)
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
	// scalerShort: jobs of a repo watched for less may not have asked yet for
	// all they need.
	scalerShort = 7 * 24 * time.Hour
)

// newlyWatched are the watched repos with less than scalerShort of history.
func (s *Server) newlyWatched(ctx context.Context, now time.Time, watched []string) (out []string, err error) {
	for _, repo := range store.CanonicalJobRepos(watched) {
		info, err := s.Store.JobRepo(ctx, repo)
		if err != nil {
			return nil, err
		}
		if info.FirstPoll == nil || now.Sub(*info.FirstPoll) < scalerShort {
			out = append(out, repo)
		}
	}
	return out, nil
}

// jobAsks is what jobs asked for in scalerHistory.
func (s *Server) jobAsks(ctx context.Context, now time.Time) ([]store.JobAsk, error) {
	c := &s.scaler
	c.askedMu.Lock()
	defer c.askedMu.Unlock()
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

// stopsHeld is why no machine may be stopped at now on the queue read, in words.
// While the fast read is paused only full syncs read the queue, and they list
// only the runs of the last 24 hours: a re-run of an older one is not seen. So
// a pause holds at once, in words of its own. When the fast read fails instead,
// QueueHoldsStops holds once its last lists are over 90 s old, and says that it
// failed.
func (p waitPicture) stopsHeld(now time.Time) string {
	if p.read != nil && p.read.PauseReason != "" {
		return "the queue read is paused"
	}
	return store.QueueHoldsStops(p.read, now)
}

// readFails: the last fast read of the queue failed.
func (p waitPicture) readFails() bool { return p.read != nil && p.read.Failed }

// readDown: no fast read reads the queue, because the last one failed or
// because it is paused. Full syncs then make the queue new for a moment now
// and then; what holds the stops is the same before and after each (#673).
func (p waitPicture) readDown() bool {
	return p.readFails() || p.read != nil && p.read.PauseReason != ""
}

// scalerInput is the demand and the capacity now. Demand is only what the last
// read of the queue saw (Server.queue), and what askJob found out since.
func (s *Server) scalerInput(ctx context.Context, now time.Time, p waitPicture, settings api.Settings, last scalerLast) (in scaler.Input, err error) {
	set := settings.Scaler
	second := func(n int) time.Duration { return time.Duration(n) * time.Second }
	in = scaler.Input{Now: now, Stale: p.queue.Stale, StopsHeld: p.stopsHeld(now), Settings: scaler.Settings{
		Starts: set.StartEnabled, Stops: set.StopEnabled, Wait: second(set.WaitS), Idle: second(set.IdleS), StartTime: second(set.AssumedStart),
		MaxOn: set.MaxOn, Step: set.Step, MaxUSDPerDay: settings.VMLimit.USDPerDay, MinOn: map[string]int{}}}
	in.Misses, in.Returned = last.Misses, map[int64]bool{}
	if _, err := s.Store.GetState(ctx, stateReturned, &in.Returned); err != nil {
		return in, err
	}
	if in.Returned == nil {
		in.Returned = map[int64]bool{}
	}
	maps.Copy(in.Returned, last.Returned)
	// Before the holds: one that is written in between is then in both, never in neither.
	asksHold, triedStop := s.holdTurns()
	held, open, err := s.heldLabels(ctx, p)
	if err != nil {
		return in, err
	}
	paused, err := s.scaler.noHold(ctx, now, held, open)
	if err != nil {
		return in, err
	}
	needs := map[string]need{}
	ambiguous := map[string]bool{}
	add := func(n need) string {
		key := n.String()
		// A single label containing the separator must never grant a
		// shared start by looking like two approved labels.
		if strings.Contains(n.repo, ": ") || slices.ContainsFunc(n.labels, func(l string) bool { return strings.Contains(l, ", ") }) {
			ambiguous[key] = true
		}
		needs[key] = n
		return key
	}
	ready := readySince(last, now, in.Stale, p.queued)
	said := s.jobsSaid()
	for _, a := range said {
		if a.state == jobTaken && !a.got.After(s.Now()) { // later than now: the clock was set back
			in.Taken = append(in.Taken, scaler.Taken{Requires: a.requires, At: a.got})
		}
	}
	roomUncertain := p.read == nil || p.readDown()
	var oldest time.Time
	since := map[string]time.Time{}
	for _, j := range p.queued {
		a, asked := said[j.ID]
		asked = asked && a.state != jobReady && !j.ReadAt.After(a.at)
		if routing.Hosted(j.Labels) || asked && a.state != jobHeld {
			continue
		}
		// A remembered approval wait cannot stand in for a current queue
		// read or supply evidence for a cap stop after it goes stale.
		// Its age is as of now: the reads of this decision may have taken long.
		if j.EarlierRead || asked && !recent(s.Now(), a.at) {
			roomUncertain = true
		}
		w := scaler.Demand{ID: strconv.FormatInt(j.ID, 10), Since: ready[strconv.FormatInt(j.ID, 10)], Requires: add(newNeed(j.Repo, j.Labels)),
			// Without labels every runner fits, but it may be meant for a group of others.
			StopOnly: j.EarlierRead || asked || len(j.Labels) == 0, Held: asked, Unknown: len(j.Labels) == 0}
		if just := now.Add(-scaler.JustReady); asked && w.Since.After(just) {
			w.Since = just // it is handed out to nobody right now
		}
		in.Demand = append(in.Demand, w)
		from := j.CreatedAt
		if from.IsZero() || from.After(w.Since) {
			from = w.Since
		}
		since[w.ID] = from
		if in.CanStart(w) && (oldest.IsZero() || from.Before(oldest)) {
			oldest = from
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
		in.HistoryUnknown, in.Incomplete = true, true
	}
	for _, a := range history {
		if !routing.Hosted(a.Labels) {
			asked[add(newNeed(a.Repo, a.Labels))] = true
		}
	}

	f := scalerFacts{now: now, set: set, lists: p.listing.lists, idle: nil}
	if f.idle, err = s.Store.RunnerIdleSince(ctx, now); err != nil {
		return in, err
	}
	// A job ending outside the pool window can still reset a longer
	// machine clock. Read once for the longest configured wait.
	owner, readErr := s.Store.HandsOff(ctx)
	if readErr != nil && !errors.Is(readErr, store.ErrHandsOffRead) {
		return in, readErr
	}
	in.HandsOffVersion, in.Incomplete = owner.Version, in.Incomplete || readErr != nil
	longest := in.Settings.Idle
	for _, rule := range owner.Machines {
		longest = max(longest, second(rule.IdleS))
	}
	if f.work, err = s.Store.RunnerWork(ctx, now, now.Add(-longest)); err != nil {
		return in, err
	}
	// Before the open actions: a send that writes its row and ends in between is
	// then in both, never in neither.
	s.scaler.actMu.Lock()
	acting := maps.Clone(s.scaler.acting)
	s.scaler.actMu.Unlock()
	if in.Open, in.Known, err = s.scalerOpen(ctx, now); err != nil {
		return in, err
	}
	// A start that ends can release a job that nothing may start for now. Its
	// spent replacement still counts.
	for _, o := range in.Open {
		for _, id := range o.Takes {
			if from, ok := since[id]; ok && (oldest.IsZero() || from.Before(oldest)) {
				oldest = from
			}
		}
	}
	// Read completions after open actions so a concurrent confirmation
	// cannot slip between the two reads.
	if !oldest.IsZero() {
		if in.Woken, in.Replace, err = s.Store.ScalerWoken(ctx, oldest, in.Settings.Starts); err != nil {
			return in, err
		}
	}
	var ids, silent []string
	listed := map[string]bool{}
	vm := map[string]string{}
	wake := map[string][]string{}
	for _, m := range set.Machines {
		vm[m.MachineID] = m.AzureID
		listed[m.MachineID] = true
		wake[m.MachineID] = m.LinuxWakeLabels
	}
	// The triggering job may have left the queue before the first heartbeat.
	// Restricted routes have no commas or colons in their work labels.
	for _, o := range in.Open {
		if wake[o.Machine] != nil && !o.Stop && !o.Failed {
			if repo, labels, ok := strings.Cut(o.Requires, ": "); ok {
				add(newNeed(repo, strings.Split(labels, ", ")))
			}
		}
	}
	runners := map[string][]routing.Runner{} // machine id → runners, as its Slots
	for _, rm := range p.machines {
		m, pending := f.machine(rm, listed[rm.row.ID]).After(in.Known[rm.row.ID])
		m.WakeLabels, m.Leaving = wake[m.ID], held[m.ID]
		m.HoldOpen, m.Asked, m.Tried = open[m.ID], asksHold[m.ID], s.triedFor(m, triedStop[m.ID])
		if in.Settings.Stops && paused[m.ID] {
			m.CantStop = refusedNoHold // so that another one is chosen
		}
		if m.Listed && in.Settings.Starts && len(in.Demand) > 0 {
			m.RoomUnknown = roomUncertain || !roomRoutes(now, rm, in.Demand, needs, ambiguous)
			m.RoomServes = roomServes(now, rm, in.Demand, needs, ambiguous)
		}
		if m.WakeLabels != nil {
			if rm.current && rm.row.LastSeenAt != nil {
				m.Heartbeat = rm.row.LastSeenAt.Truncate(time.Second)
			}
			if rm.row.Host.OS == "linux" {
				m.Wake = map[string]bool{}
			}
			if facts := f.routeFacts(rm, m, needs, in.Open, last.Routes[m.ID], acting[m.ID]); len(facts) > 0 {
				if in.Routes == nil {
					in.Routes = scaler.RouteFacts{}
				}
				in.Routes[m.ID] = facts
			}
			for i, o := range in.Open {
				if o.Machine == m.ID && !o.Failed && !o.Stop && !o.Confirmed.IsZero() {
					miss := f.listenerMiss(rm, m, needs[o.Requires], in.Routes[m.ID][o.Requires])
					// Lists can finish in a later second than the decision.
					// Check their dates against the clock after reading them.
					miss.ObservedAt = s.Now()
					in.Open[i].Miss = miss
				}
			}
			m.MissingListener = m.Wake == nil || len(m.Slots) == 0
			for j, r := range rm.runners {
				slot := &m.Slots[j]
				slot.Disabled = r.stopped
				slot.Working = slot.Working || rm.current && r.busy
				if !slot.Online && !(slot.Disabled && slot.Offline && !slot.Working) {
					m.MissingListener = true
				}
			}
		}
		if m.Listed {
			rule, why := owner.Rule(m.ID, vm[m.ID], scalerLive(set))
			m.HandsOff, m.IdleFloor = readErr != nil || why != "", second(rule.IdleS)
			ids = append(ids, m.ID)
			if usd, ok := vmcost.Prices(settings.VMPrices).ComputeUSDPerHour(rm.row.DisplayName); ok {
				m.USDPerHour = &usd
			}
			// The record takes a silent machine for off after two minutes. While
			// GitHub does not say so too, its hours count as missing. A start or
			// stop that nothing contradicts yet is in the record itself.
			if m.Power != scaler.Off && !rm.current && !pending {
				silent = append(silent, m.ID)
			}
		}
		for _, r := range rm.runners {
			runners[m.ID] = append(runners[m.ID], r.routing(m.ID))
		}
		in.Machines = append(in.Machines, m)
	}
	// What a listed machine offers a new repo counts as asked for. That only
	// matters while none could be started again: a job that waits starts one.
	short, err := s.newlyWatched(ctx, now, settings.WatchedRepos)
	if err != nil {
		return in, err
	}
	for _, m := range in.Machines {
		repos := short
		if m.WakeLabels != nil {
			// Each listener on a shared host may be the last of its kind,
			// including those that haven't had a job in the history window.
			repos = settings.WatchedRepos
		}
		for i, r := range runners[m.ID] {
			for _, repo := range repos {
				if n := newNeed(repo, r.Labels); m.Listed && m.Slots[i].Online && n.meets(r) {
					asked[add(n)] = true
				}
			}
		}
	}
	// Runners of machines without an agent take jobs too.
	other := scaler.Machine{Power: scaler.On}
	for _, r := range p.listing.noAgent {
		if r.fresh {
			other.Slots = append(other.Slots, scaler.Slot{Online: !r.old, Free: !r.busy})
			runners[""] = append(runners[""], r.routing())
		}
	}
	in.Machines = append(in.Machines, other)
	for i := range in.Machines {
		m := &in.Machines[i]
		for j := range m.Slots {
			m.Slots[j].Kind = newNeed("", runners[m.ID][j].Labels).String()
			m.Slots[j].Serves, m.Slots[j].Near = map[string]bool{}, map[string]bool{}
			if m.Slots[j].Disabled || onlyStopHold(runners[m.ID][j].Labels) {
				continue // still in the roster and every stop check, but cannot take work
			}
			for k, n := range needs {
				if r := runners[m.ID][j]; !n.meets(r) {
					if n.repo != "" && routing.Explain(r, routing.Group{Repo: n.repo, Labels: n.labels}).Reason == routing.WhyLabels {
						m.Slots[j].Near[k] = true
					}
					continue
				}
				m.Slots[j].Serves[k] = true
				if m.Wake != nil && !ambiguous[k] && n.linuxWake(m.WakeLabels) {
					m.Wake[k] = true
				}
				if asked[k] && m.Listed && m.Slots[j].Online && !slices.Contains(m.Covers, k) {
					m.Covers = append(m.Covers, k)
				}
			}
		}
	}

	day := vmcost.DayStart(now, s.Zone)
	var gone []string // disconnected, still in the list: what they cost today counts
	for id := range listed {
		if !slices.Contains(ids, id) {
			gone = append(gone, id)
		}
	}
	spend, err := s.Store.VMComputeToday(ctx, day, now, ids, gone)
	if err != nil {
		if ctx.Err() != nil {
			return in, err
		}
		s.Log.Warn("could not read what the machines cost today: none is started", "err", err)
		in.Incomplete = true
	}
	// Never invent an on event from a failed request. While its power is
	// uncertain use the existing full-day bound for missing charge data.
	for _, o := range in.Open {
		if o.PendingRequest && !o.Failed && !o.Stop && listed[o.Machine] {
			silent = append(silent, o.Machine)
		}
	}
	for _, id := range silent {
		if !slices.Contains(spend.NotRecorded, id) {
			spend.NotRecorded = append(spend.NotRecorded, id)
		}
	}
	in.Spend = scaler.Spend{Since: day, USD: spend.USD, NoPrice: spend.NoPrice, NotRecorded: spend.NotRecorded,
		StartSeconds: spend.StartSeconds, GoneUSD: spend.GoneUSD, Failed: err != nil}
	for i := range in.Machines {
		slices.Sort(in.Machines[i].Covers) // the first one missing is the one named
	}
	if !set.StartEnabled { // for real, only what is really paid counts
		if in.DryRunUSD, err = s.Store.ScalerDryRunUSD(ctx, day, now); err != nil {
			return in, err
		}
	}
	return in, nil
}

// scalerOpen is what is under way and what failed lately, and what Azure last
// said, or was asked, of each machine's power.
func (s *Server) scalerOpen(ctx context.Context, now time.Time) (out []scaler.Open, known map[string]scaler.Known, err error) {
	open, err := s.Store.OpenScalerActions(ctx, now.Add(-scaler.FailedHold))
	if err != nil {
		return nil, nil, err
	}
	for _, a := range open {
		if a.EndedAt != nil && a.Ended != scaler.EndFailed {
			continue
		}
		o := scaler.Open{ID: a.ID, Machine: a.MachineID, Stop: a.Action == "stop", DryRun: a.Kind == api.ScalerDryRun,
			At: a.At, Requires: a.Requires, Demand: a.Demand, Takes: a.Takes, Failed: a.EndedAt != nil,
			PendingRequest: a.RequestID != "" && (a.ConfirmedAt == nil || startPowerBlocked(a)), Released: a.StartReleased}
		if a.SentAt != nil {
			o.Sent = *a.SentAt
		}
		if a.ConfirmedAt != nil {
			o.Confirmed = *a.ConfirmedAt
		}
		if a.EndedAt != nil {
			o.Ended = *a.EndedAt
		}
		out = append(out, o)
	}
	powers, err := s.Store.ScalerPowers(ctx, now)
	if err != nil {
		return nil, nil, err
	}
	known = map[string]scaler.Known{}
	for id, p := range powers {
		known[id] = scaler.Known{Off: p.OffAt, Started: p.StartedAt}
	}
	return out, known, nil
}

// scalerFacts is what is read once for all machines.
type scalerFacts struct {
	now   time.Time
	set   api.ScalerSettings
	lists map[string]listRead
	idle  map[[2]string]time.Time
	work  []store.RunnerWork
}

// listenerMiss requires the inventory from this very heartbeat, verified
// access and complete lists. A different busy listener cannot prove that
// the route came back. A partial read cannot prove that it did not. served is
// routeFacts of this route: a full sync that lost a registration also lost its
// labels and access, and only what it was known to serve says that it matters.
func (f scalerFacts) listenerMiss(rm routeMachine, m scaler.Machine, route need, served map[string]bool) scaler.ListenerMiss {
	var none scaler.ListenerMiss
	if m.Power != scaler.On || m.Heartbeat.IsZero() || route.repo == "" || m.Wake == nil {
		return none
	}
	miss := scaler.ListenerMiss{Report: m.Heartbeat}
	for i, r := range rm.runners {
		scope := strings.ToLower(r.scope)
		list := f.lists[scope]
		if r.snapshotAt != m.Heartbeat.Unix() || !list.checked && !list.deferred || !list.fresh || list.old || list.noAccess ||
			!recent(f.now, list.at) || r.githubID == 0 || r.renamed {
			return none
		}
		meets := route.meets(r.routing(m.ID))
		was, recorded := served[r.key()]
		recorded = recorded && !r.listed // GitHub's last word on it
		if !r.routeKnown() && !(recorded && m.Slots[i].Gone) {
			return none
		}
		if recorded {
			meets = was
		}
		miss.Deferred = miss.Deferred || list.deferred
		if !meets {
			continue
		}
		// A listed listener still starting, an assignment, or conflicting
		// signals do not establish absence. Gone covers a lost registration.
		if r.busy || r.listed && (r.listener || r.ghOnline || r.ghBusy) || !r.listed && !m.Slots[i].Gone {
			return none
		}
		miss.Listeners = append(miss.Listeners, r.key())
		at := list.at
		if miss.Oldest.IsZero() || at.Before(miss.Oldest) {
			miss.Oldest = at
		}
		if at.After(miss.Newest) {
			miss.Newest = at
		}
	}
	slices.Sort(miss.Listeners)
	return miss
}

// key is one registration of one runner folder.
func (r routeRunner) key() string {
	return strings.ToLower(r.scope) + "#" + strconv.FormatInt(r.githubID, 10) + "/" + r.rootHash
}

// routeKnown: its labels and, for an org runner, its access are known now. That
// its group allows no watched repository is known too.
func (r routeRunner) routeKnown() bool {
	return r.unknown == "" && (strings.Contains(r.scope, "/") || len(r.repos) > 0 || !r.accessAt.IsZero())
}

// routeFacts is which registrations of a shared machine serve each route that
// may start it, as GitHub last listed them. What a registration that is no
// longer listed served is kept only while a start for that route is under way or
// being sent (acting). It names the listener a start was made for and never
// makes a machine eligible.
func (f scalerFacts) routeFacts(rm routeMachine, m scaler.Machine, needs map[string]need, open []scaler.Open, last map[string]map[string]bool, acting bool) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for route, n := range needs {
		if n.repo == "" || !n.linuxWake(m.WakeLabels) {
			continue
		}
		keep := acting || slices.ContainsFunc(open, func(o scaler.Open) bool {
			return o.Machine == m.ID && o.Requires == route && !o.Stop && !o.DryRun && !o.Failed
		})
		facts := map[string]bool{}
		for _, r := range rm.runners {
			if r.githubID == 0 {
				continue
			}
			if r.listed && r.routeKnown() && f.lists[strings.ToLower(r.scope)].fresh {
				facts[r.key()] = n.meets(r.routing(m.ID))
			} else if was, ok := last[route][r.key()]; ok && keep {
				// GitHub can have said since that it no longer serves this.
				facts[r.key()] = was && (r.ghLabels == nil || !r.routeKnown() || n.meets(r.routing(m.ID)))
			}
		}
		if len(facts) > 0 {
			out[route] = facts
		}
	}
	return out
}

// Why it is not known whether a machine works (ScalerRefusal.detail).
const (
	scalerSilent      = "agent_silent"
	scalerNoRunners   = "no_runners"
	scalerNotListed   = "runner_not_listed" // GitHub's list lacks one, or was not read
	scalerListOld     = "list_old"
	scalerNeverIdle   = "idle_not_shown"
	scalerNoneRunning = "no_listener"
	scalerRefused     = "agent_refused" // by this server, for its version
	scalerJobRuns     = "job_in_progress"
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
	m.ReportAt = called.Truncate(time.Second)
	if r := rm.row.Rejected; r != nil && r.LastAt.After(called) {
		called = r.LastAt
	}
	// Whole seconds, as what the scaler did is stored: a call in the same second
	// does not count as later.
	m.AgentAt = called.Truncate(time.Second)
	agentIdle, clock := rm.current, time.Time{}
	// seenOff: every list was read after that, and it has been silent since.
	seenOff := !called.IsZero() && f.now.Sub(called) > store.OnlineAfter
	for _, r := range rm.runners {
		list, read := f.lists[strings.ToLower(r.scope)]
		current := read && list.fresh && !list.old && r.listed
		if !current {
			if why = scalerNotListed; read && r.listed {
				why = scalerListOld
			}
		}
		up := r.listener && !r.stopped
		idleSince, idle := f.idle[[2]string{rm.row.ID, r.rootHash}]
		// A list read before the runner was up says nothing about it now.
		notYet := idle && !list.at.After(idleSince)
		slot := scaler.Slot{Online: current && r.ghOnline && up, Working: current && r.ghBusy, AgentWorking: rm.current && r.busy, Offline: current && !r.ghOnline,
			Free: up && !r.busy && !(current && (r.ghBusy || !r.ghOnline && !notYet))}
		if current {
			slot.ListAt = list.at.Truncate(time.Second)
		}
		// A full list from after the agent's last word on a listener that no
		// longer has it: GitHub can give it nothing. Asked only of the peers
		// of a shared start and of what a starting machine has to spare. A stop
		// still needs the registration itself.
		absent, at := read && list.fresh && !list.old && !r.listed, list.at.Truncate(time.Second)
		switch {
		case r.stopped:
			slot.Gone = true
		case !rm.current:
			slot.Gone = absent && at.After(called)
		case r.listener:
			slot.Gone = absent && idle && at.After(idleSince)
		default:
			slot.Gone = absent
		}
		if absent && slot.Gone && !r.renamed && (r.githubID != 0 || r.name != "") && (rm.current || at.After(called)) {
			slot.AbsentAt = at
		}
		m.Slots = append(m.Slots, slot)
		if r.listed && r.ghOnline && at.After(m.OnlineAt) {
			m.OnlineAt = at
		}
		online = online || current && r.ghOnline
		atWork = atWork || r.listed && r.ghBusy
		working = working || r.busy
		m.OffersUnknown = m.OffersUnknown || !current || list.noAccess || r.unknown != "" || !strings.Contains(r.scope, "/") && len(r.repos) == 0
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
			if agentIdle = agentIdle && idle; idleSince.After(clock) {
				clock = idleSince
			}
		}
		agentIdle = agentIdle && !r.busy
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
		has := slices.IndexFunc(rm.runners, func(r routeRunner) bool {
			repo, org := routing.Scope(r.scope, w.Repo)
			return (repo || org) && strings.EqualFold(r.name, w.Runner)
		})
		if w.MachineID != rm.row.ID && has < 0 {
			continue
		}
		if has >= 0 && w.StartedAt.After(m.Slots[has].JobAt) {
			m.Slots[has].JobAt = w.StartedAt
		}
		if atWork = atWork || w.Running; w.EndedAt.After(m.IdleFrom) {
			m.IdleFrom = w.EndedAt
		}
		if agentIdle = agentIdle && !w.Running; w.EndedAt.After(clock) {
			clock = w.EndedAt
		}
	}
	if agentIdle && listeners > 0 {
		m.AgentIdle = clock
	}
	switch {
	case !rm.current && len(rm.runners) > 0 && why == "" && !online && seenOff && !atWork:
		m.Power = scaler.Off
		return m
	case !rm.current && !online: // PowerNotKnown
		switch r := rm.row.Rejected; {
		case r != nil && !r.LastAt.Before(called) && f.now.Sub(called) <= store.OnlineAfter: // it still calls
			m.BusyWhy = scalerRefused
		case len(rm.runners) == 0:
			m.BusyWhy = scalerNoRunners
		case atWork:
			m.BusyWhy = scalerJobRuns
		default: // or the list is from before the agent's last call
			m.BusyWhy = cmp.Or(why, scalerListOld)
		}
		return m
	}
	m.Power, m.AgentBusy = scaler.On, rm.current && working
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
	out := api.ScalerStatus{WrongPool: []api.ScalerWrongPool{}, NoPrice: []string{}, NotRecorded: []string{}, Machines: []api.ScalerMachineStatus{}, Refusals: []api.ScalerRefusal{}}
	set, err := s.Store.ScalerSettings(ctx)
	if err != nil {
		return out, err
	}
	out.Mode, out.MaxOn, out.StopEnabled, out.StartEnabled = set.Mode, set.MaxOn, set.StopEnabled, set.StartEnabled
	out.TagChecked = scalerLive(set)
	if out.Alerts, err = s.scalerMessages(ctx, s.Now()); err != nil {
		return out, err
	}
	owner, ownerErr := s.Store.HandsOff(ctx)
	out.Alerts = append(out.Alerts, s.exclusionAlerts(ctx, s.Now(), true)...)
	out.Alerts = append(out.Alerts, s.handsOffAlerts(ctx, set, owner, ownerErr, true)...)
	if out.Alerts == nil {
		out.Alerts = []api.ScalerAlert{}
	}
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
	if last.WrongPool != nil {
		out.WrongPool = last.WrongPool
	}
	out.DryRunUSD, out.ClockBackAt = last.DryRunUSD, last.ClockBackAt
	out.USDLimit, out.NoPrice, out.NotRecorded = last.USDLimit, last.NoPrice, last.NotRecorded
	prices, err := s.Store.VMPrices(ctx)
	if err != nil {
		return out, err
	}
	holds, err := s.holdStatus(ctx, now)
	if err != nil {
		return out, err
	}
	for _, m := range last.Machines {
		if (ownerErr != nil || last.HandsOffVersion != owner.Version) && (m.State == scaler.StateWouldStop || m.State == scaler.StateWouldStart) {
			m.State = scaler.StatePowerOdd
		}
		i := slices.IndexFunc(set.Machines, func(c api.ScalerMachine) bool { return c.MachineID == m.MachineID })
		if i < 0 {
			continue // left the list since
		}
		m.Name, m.Region, m.OS = names[m.MachineID], set.Machines[i].Region, set.Machines[i].OS
		m.Hold = holds[m.MachineID]
		m.USDPerHour = nil // show the current price, even if removed since the decision
		if usd, ok := prices.ComputeUSDPerHour(m.Name); ok {
			m.USDPerHour = &usd
		}
		out.Machines = append(out.Machines, m)
	}
	return out, nil
}
