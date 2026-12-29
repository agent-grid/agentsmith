package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// The watch over the shutdown times (SPEC.md §3.10): the alarm when somebody
// else's loop no longer moves them on, for every listed machine, on or off, and
// in every mode. It keeps a record of its own, apart from the proof that a
// start needs (scaler_guard.go), and only reads.

const (
	stateGuardWatch = "scaler_guard_watch"

	guardUnseen   = 50 * time.Minute            // since the last renewal that was found: a missed one shows after guardMoved, and the last read may be 10 minutes old
	guardStuck    = guardEvery + 10*time.Minute // no answer at all, not even a failure
	guardAsideMin = time.Hour                   // so much is left to whoever holds a machine that is set aside
	guardNoID     = "guard_no_id"               // listed without an Azure id, so nothing can be read
)

// guardWatched is what is known of one listed machine's shutdown time.
type guardWatched struct {
	Asked time.Time `json:"asked"` // watched since
	Clock string    `json:"clock"` // HHMM in UTC, by the last good read
	Due   time.Time `json:"due"`   // when that is next, as of Read
	Read  time.Time `json:"read"`  // the last good read
	Found time.Time `json:"found"` // the read that first found this time
	// Renewed: it was seen to move, so Found dates a renewal.
	Renewed bool `json:"renewed"`
	// Still is for how long the time is known not to have moved, from good read
	// to good read. What happened after the last one is not known.
	Still time.Duration `json:"still"`
	Low   time.Time     `json:"low"` // since when too little time was left, by the reads
	// Passed: when Azure was due to turn it off, if an alarm for it was up.
	Passed time.Time `json:"passed"`

	Answer     time.Time `json:"answer"` // the last read that Azure answered, also with "none"
	Fault      string    `json:"fault"`  // Azure's code, while reads fail
	FaultSince time.Time `json:"fault_since"`
	Tried      time.Time `json:"tried"` // the last read that failed
	// Failing is for how long no read has worked, as far as this process or an
	// earlier one was up: while the server is down nobody tries.
	Failing    time.Duration `json:"failing"`
	Wrong      string        `json:"wrong"` // guard_off, guard_wrong or guard_no_id, by the last answer
	WrongSince time.Time     `json:"wrong_since"`

	Off      bool      `json:"off"` // known to be off
	OffSince time.Time `json:"off_since"`
	PowerAt  time.Time `json:"power_at"` // set aside: Azure's last answer to whether it is on

	Aside     bool `json:"aside"`     // the owner set it aside, when that could last be read
	Protected bool `json:"protected"` // and says that its shutdown time protects it
	Lost      bool `json:"lost"`      // what was seen before could not be loaded
}

type guardWatch struct {
	mu     sync.Mutex
	loaded bool
	lost   bool
	seen   map[string]guardWatched // by watchKey
	began  time.Time               // in this process
	round  bool                    // one is done in this process
}

func watchKey(m api.ScalerMachine) string { return m.MachineID + " " + strings.ToLower(m.AzureID) }

// nextAt is when clock (HHMM in UTC) is next after now.
func nextAt(clock string, now time.Time) time.Time {
	h, m := int(clock[0]-'0')*10+int(clock[1]-'0'), int(clock[2]-'0')*10+int(clock[3]-'0')
	y, mo, d := now.UTC().Date()
	due := time.Date(y, mo, d, h, m, 0, 0, time.UTC)
	if !due.After(now) {
		due = due.AddDate(0, 0, 1)
	}
	return due
}

// notLater: after the clock was set back nothing was seen later than now, so
// that neither adds to an age nor hides one.
func (w guardWatched) notLater(now time.Time) guardWatched {
	for _, t := range []*time.Time{&w.Asked, &w.Read, &w.Found, &w.Low, &w.Passed, &w.Answer, &w.FaultSince, &w.Tried, &w.WrongSince, &w.OffSince, &w.PowerAt} {
		if t.After(now) {
			*t = now
		}
	}
	return w
}

// good is w after clock was read at now.
func (w guardWatched) good(clock string, now time.Time) guardWatched {
	w = w.notLater(now)
	due, gap := nextAt(clock, now), now.Sub(w.Read)
	switch passed := due.After(w.Due); {
	case w.Clock == "": // the first
		w.Found = now
	case clock != w.Clock:
		w.Found, w.Still, w.Renewed, w.Lost, w.Passed = now, 0, true, false, time.Time{}
	default:
		if passed && (w.Still > guardMoved || !w.Low.IsZero()) && (!w.Off || !w.OffSince.Before(w.Due)) {
			w.Passed = w.Due
		}
		if passed && gap > guardMoved && !w.stopped() {
			// Renewed to the same time of day, or not: one look can't tell.
			w.Asked, w.Found, w.Still, w.Renewed = now, now, 0, false
		} else {
			w.Still += gap
		}
	}
	w.Clock, w.Due, w.Read, w.Answer = clock, due, now, now
	w.Fault, w.FaultSince, w.Wrong, w.WrongSince = "", time.Time{}, "", time.Time{}
	w.Lost = w.Lost && !w.Aside
	return w
}

// bad is w after a read at now that found no time to go by. began is when this
// process began to watch.
func (w guardWatched) bad(why, detail string, began, now time.Time) guardWatched {
	w = w.notLater(now)
	if why == guardUnreadable {
		if w.Fault == "" {
			w.FaultSince, w.Failing = now, 0
			// A watch that stood still did not read either.
			if from := maxTime(maxTime(w.Answer, w.Asked), began); now.Sub(from) >= guardStuck {
				w.FaultSince, w.Failing = from, now.Sub(from)
			}
		} else if gap := now.Sub(w.Tried); gap < guardStuck {
			w.Failing += gap
		} else { // without the time in which the server was down
			w.Failing += max(0, now.Sub(maxTime(w.Tried, began)))
		}
		w.Fault, w.Tried = detail, now
		return w
	}
	if w.Wrong == "" {
		w.WrongSince = now
	}
	w.Wrong, w.Answer = why, now
	w.Fault, w.FaultSince = "", time.Time{}
	return w
}

// tried is the last read, whether it failed or not.
func (w guardWatched) tried() time.Time {
	if w.Tried.After(w.Answer) {
		return w.Tried
	}
	return w.Answer
}

// off: known to be off. Not known counts as on.
func (w guardWatched) off(now time.Time) bool {
	return w.Off && (!w.Aside || now.Sub(w.PowerAt) <= guardMoved)
}

func (w *guardWatched) setOff(off bool, now time.Time) {
	if off && !w.Off {
		w.OffSince = now
	}
	w.Off = off
}

// little is how much time must be left. For a machine that is set aside nobody
// renews it, so only this counts, and whoever holds it needs time to act.
func (w guardWatched) little(lead time.Duration) time.Duration {
	if w.Aside {
		return max(lead/2, min(guardAsideMin, lead-10*time.Minute))
	}
	return lead / 2
}

// setLow notes since when too little is left, by the last good read.
func (w *guardWatched) setLow(lead time.Duration, now time.Time) {
	if w.Clock == "" || w.Due.Sub(w.Read) >= w.little(lead) {
		w.Low = time.Time{}
	} else if w.Low.IsZero() {
		w.Low = now
	}
}

func (w guardWatched) stopped() bool { return w.Still > guardMoved }

// over is when Azure was due to turn the machine off, zero unless an alarm for
// it was up then. It is told for 40 minutes, also once the machine is off.
func (w guardWatched) over(now time.Time) time.Time {
	at := w.Passed
	if !w.Due.IsZero() && !w.Due.After(now) && (w.stopped() || !w.Low.IsZero()) && (!w.Off || !w.OffSince.Before(w.Due)) {
		at = w.Due
	}
	if at.IsZero() || now.Sub(at) > guardMoved {
		return time.Time{}
	}
	return at
}

// watch brings the records in line with the list and the owner's rules, and
// returns them by machine id. power: also look whether each machine is on;
// without it only when a record gives a reason to.
func (s *Server) watch(ctx context.Context, set api.ScalerSettings, now time.Time, power bool) (map[string]guardWatched, error) {
	now = now.Round(0)
	owner, readErr := s.Store.HandsOff(ctx)
	if readErr != nil && !errors.Is(readErr, store.ErrHandsOffRead) {
		return nil, readErr
	}
	out, reason, err := s.watchList(ctx, set, owner, readErr == nil, now)
	if err != nil || !power && !reason {
		return out, err
	}
	on, off, err := s.machinePowers(ctx, set, now) // without the lock: many reads of the store
	if err != nil {
		return nil, err
	}
	lead := time.Duration(set.GuardLeadS) * time.Second
	w := &s.scaler.watch
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, m := range set.Machines {
		key := watchKey(m)
		r, ok := w.seen[key]
		if !ok { // taken off the list meanwhile
			r = out[m.MachineID]
		}
		r.setLow(lead, now) // it may have been read meanwhile
		// Set aside, its agent and runners may be stopped for the work itself:
		// their silence says nothing. Azure is asked instead (readGuards).
		if at, is := on[m.MachineID]; is && (!r.Aside || at.After(r.PowerAt)) {
			r.setOff(false, now)
		} else if off[m.MachineID] && !r.Aside {
			r.setOff(true, now)
		}
		if out[m.MachineID] = r; ok {
			w.seen[key] = r
		}
	}
	return out, nil
}

// watchList is watch without a look at the power. reason: a record gives one
// for it. owned: the owner's rules could be read.
func (s *Server) watchList(ctx context.Context, set api.ScalerSettings, owner store.HandsOffRecord, owned bool, now time.Time) (out map[string]guardWatched, reason bool, err error) {
	w := &s.scaler.watch
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := s.loadWatch(ctx, now); err != nil {
		return nil, false, err
	}
	out = make(map[string]guardWatched, len(set.Machines))
	lead := time.Duration(set.GuardLeadS) * time.Second
	keys := map[string]bool{}
	for _, m := range set.Machines {
		key := watchKey(m)
		keys[key] = true
		r, ok := w.seen[key]
		if !ok {
			r = guardWatched{Asked: now, Lost: w.lost}
			if m.AzureID == "" {
				r = r.bad(guardNoID, "", w.began, now)
			}
		}
		r = r.notLater(now)
		if owned {
			rule, _ := owner.Rule(m.MachineID, m.AzureID, true)
			switch {
			case rule.HandsOff && !r.Aside:
				r.PowerAt = now // what was known holds until Azure is asked
			case !rule.HandsOff && r.Aside: // the loop needs a while for its first renewal
				r.setOff(r.off(now), now)
				r.Asked, r.Found, r.Still, r.Renewed = now, now, 0, false
			}
			r.Aside, r.Protected = rule.HandsOff, rule.HandsOff && rule.ShutdownProtected
		}
		r.setLow(lead, now)
		reason = reason || r.stopped() || !r.Low.IsZero() || r.Wrong != ""
		w.seen[key], out[m.MachineID] = r, r
	}
	maps.DeleteFunc(w.seen, func(key string, _ guardWatched) bool { return !keys[key] })
	w.lost = false
	return out, reason, nil
}

// machinePowers is which machines are surely on, or were sent a start, by when
// that was seen, and which are known to be off. The others keep what was known.
func (s *Server) machinePowers(ctx context.Context, set api.ScalerSettings, now time.Time) (on map[string]time.Time, off map[string]bool, err error) {
	var p waitPicture
	if p.machines, p.listing, err = s.loadFleet(ctx, nil); err != nil {
		return nil, nil, err
	}
	s.newestLists(now, &p, false)
	open, err := s.Store.OpenScalerActions(ctx, now)
	if err != nil {
		return nil, nil, err
	}
	on, off = map[string]time.Time{}, map[string]bool{}
	f := scalerFacts{now: now, set: set, lists: p.listing.lists}
	if f.idle, err = s.Store.RunnerIdleSince(ctx, now); err != nil {
		return nil, nil, err
	}
	if f.work, err = s.Store.RunnerWork(ctx, now, now); err != nil { // a job in progress there
		return nil, nil, err
	}
	for _, rm := range p.machines {
		switch m := f.machine(rm, true); m.Power {
		case scaler.On:
			at := m.OnlineAt
			if m.AgentAt.After(at) {
				at = m.AgentAt
			}
			on[m.ID] = at
		case scaler.Off:
			off[m.ID] = true
		}
	}
	for _, a := range open {
		if a.Kind == api.ScalerAuto && a.Action == "start" && a.EndedAt == nil && a.SentAt != nil && a.StartState != store.StartUnsent && a.SentAt.After(on[a.MachineID]) {
			on[a.MachineID] = *a.SentAt
		}
	}
	return on, off, nil
}

// loadWatch is called with watch.mu held. A store that can't be read is an
// error; a record that makes no sense was lost, and that is told.
func (s *Server) loadWatch(ctx context.Context, now time.Time) error {
	w := &s.scaler.watch
	if w.began.IsZero() || w.began.After(now) {
		w.began = now
	}
	if w.loaded {
		return nil
	}
	var seen map[string]guardWatched
	found, err := s.Store.GetState(ctx, stateGuardWatch, &seen)
	if err != nil && !found {
		return err
	}
	if err != nil {
		s.Log.Warn("what was seen of the shutdown times makes no sense, so the watch begins anew", "err", err)
		seen, w.lost = nil, true
	}
	if seen == nil {
		seen = map[string]guardWatched{}
	}
	// While the server was down nobody asked Azure for the power either.
	for key, r := range seen {
		last := r.tried()
		if r.PowerAt.After(last) {
			last = r.PowerAt
		}
		if r.Aside && now.After(last) {
			r.PowerAt = r.PowerAt.Add(now.Sub(last))
			seen[key] = r
		}
	}
	w.seen, w.loaded = seen, true
	return nil
}

// saveWatch is called without the lock, and only by guardLoop.
func (s *Server) saveWatch(ctx context.Context, seen map[string]guardWatched) {
	if err := s.Store.PutState(ctx, stateGuardWatch, seen); err != nil && ctx.Err() == nil {
		s.Log.Warn("could not store the watch over the shutdown times", "err", err)
	}
}

// watchRead notes what a read of the VM's shutdown time found.
func (s *Server) watchRead(vmID, clock, why, detail string, now time.Time) {
	w := &s.scaler.watch
	w.mu.Lock()
	defer w.mu.Unlock()
	now = now.Round(0)
	for key, r := range w.seen { // none before the first round, or when it is not listed
		if _, vm, _ := strings.Cut(key, " "); vm == "" || vm != strings.ToLower(vmID) {
			continue
		}
		if why == "" {
			w.seen[key] = r.good(clock, now)
		} else {
			w.seen[key] = r.bad(why, detail, w.began, now)
		}
	}
}

// watchPower asks Azure whether a machine that is set aside is on.
func (s *Server) watchPower(ctx context.Context, power machinePower, m api.ScalerMachine) {
	now := s.Now().Round(0)
	callCtx, cancel := context.WithTimeout(ctx, azureCall)
	defer cancel()
	vm, err := power.Read(callCtx, m.AzureID)
	if err != nil {
		return // after 40 minutes it counts as on
	}
	w := &s.scaler.watch
	w.mu.Lock()
	defer w.mu.Unlock()
	if r, ok := w.seen[watchKey(m)]; ok && r.Aside {
		r.setOff(vm.Power == vmDeallocated || vm.Power == vmStopped, now)
		r.PowerAt = now
		w.seen[watchKey(m)] = r
	}
}

// watchDone ends a round.
func (s *Server) watchDone(ctx context.Context, set api.ScalerSettings) {
	if ctx.Err() != nil {
		return
	}
	if _, err := s.watch(ctx, set, s.Now(), false); err != nil {
		s.Log.Warn("could not judge the shutdown times", "err", err)
	}
	w := &s.scaler.watch
	w.mu.Lock()
	w.round = w.loaded
	loaded, seen := w.loaded, maps.Clone(w.seen)
	w.mu.Unlock()
	if loaded {
		s.saveWatch(ctx, seen)
	}
}

// forgetWatch: without guard_lead_s nothing is watched.
func (s *Server) forgetWatch(ctx context.Context) {
	w := &s.scaler.watch
	w.mu.Lock()
	had := s.loadWatch(ctx, s.Now().Round(0)) == nil && len(w.seen) > 0
	clear(w.seen)
	w.mu.Unlock()
	if had {
		s.saveWatch(ctx, map[string]guardWatched{})
	}
}

// watchGroup is machines of one alert, in the order of the list.
type watchGroup struct {
	machines []api.ScalerAlertMachine
	first    time.Time // the earliest that goes with them
}

func (g *watchGroup) add(id, name string, at time.Time) {
	g.machines = append(g.machines, api.ScalerAlertMachine{ID: id, Name: name})
	if !at.IsZero() && (g.first.IsZero() || at.Before(g.first)) {
		g.first = at
	}
}

func (g watchGroup) names() string {
	names := make([]string, len(g.machines))
	for i, m := range g.machines {
		names[i] = m.Name
	}
	return strings.Join(names, ", ")
}

// subject is "build-1" or "2 machines (build-1, build-2)".
func (g watchGroup) subject() string {
	if len(g.machines) == 1 {
		return g.machines[0].Name
	}
	return machineCount(len(g.machines)) + " (" + g.names() + ")"
}

func (g watchGroup) pick(one, more string) string {
	if len(g.machines) == 1 {
		return one
	}
	return more
}

func utcClock(t time.Time) string { return t.UTC().Format("15:04") + " UTC" }

// turnsOff begins a sentence about what Azure does at t.
func turnsOff(t, now time.Time) string {
	if t.After(now) {
		return "Azure turns off"
	}
	return "Azure was due to turn off"
}

func hoursMinutes(d time.Duration) string {
	if d < time.Hour {
		return fmt.Sprintf("%d min", int(d.Minutes()))
	}
	return fmt.Sprintf("%d h %d min", int(d.Hours()), int(d.Minutes())%60)
}

// guardVerdict is what the watch found.
type guardVerdict struct {
	alerts []api.ScalerAlert
	note   []api.ScalerAlert // guard_watch, for the settings card only
	named  map[string]bool   // machines that a guard alert names
	unread map[string]string // those that guard_unread names, and why
	signIn bool              // Azure refused the sign-in for a read of a shutdown time
}

// guardAlerts is what a person has to know of the shutdown times. Each listed
// machine is in the first alert that fits, and in no other.
func (s *Server) guardAlerts(ctx context.Context, set api.ScalerSettings, now time.Time, name func(string) string) (guardVerdict, error) {
	v := guardVerdict{named: map[string]bool{}, unread: map[string]string{}}
	if set.GuardLeadS == 0 {
		if len(set.Machines) > 0 {
			v.note = []api.ScalerAlert{{Code: "guard_watch", Severity: mcp.SeverityInfo, Text: "Shutdown times: none watched, as guard_lead_s is 0. No alarm comes when they are no longer renewed."}}
		}
		return v, nil
	}
	seen, err := s.watch(ctx, set, now, false)
	if err != nil {
		return v, err
	}
	now = now.Round(0)
	lead := time.Duration(set.GuardLeadS) * time.Second
	s.scaler.watch.mu.Lock()
	round, began := s.scaler.watch.round, s.scaler.watch.began
	s.scaler.watch.mu.Unlock()
	// Before the first round of this process a fault is judged as of the last
	// read: the server may have been down since. Not for long, as that round
	// may never end.
	asOf := func(r guardWatched) time.Time {
		if round || r.Wrong == guardNoID || now.Sub(began) >= guardStuck {
			return now
		}
		return r.tried()
	}

	var late, short, over, silent watchGroup                   // at: Azure's time
	aside := map[time.Duration]*watchGroup{}                   // by how much has to be left
	loop := false                                              // machines that are on are not renewed
	var endsSince, silentSince, endsRead, silentRead time.Time // the last two: by an old read
	earliest := func(at *time.Time, t time.Time) {
		if !t.IsZero() && (at.IsZero() || t.Before(*at)) {
			*at = t
		}
	}
	missing := map[string]*watchGroup{}
	missingAt, missingSev := time.Time{}, mcp.SeverityWarning
	unread := map[string]*watchGroup{} // by cause
	unreadAside := watchGroup{}
	unreadAt, unreadSev := time.Time{}, mcp.SeverityWarning
	into := func(groups map[string]*watchGroup, key, id string, at time.Time) {
		if groups[key] == nil {
			groups[key] = &watchGroup{}
		}
		groups[key].add(id, name(id), at)
	}
	var renewed, asideNotes int
	var wait, last time.Time // when the watch of the newest without a result began; the oldest good read
	waiting, unknown := 0, 0
	var notes []string

	for _, m := range set.Machines {
		id := m.MachineID
		r := seen[id]
		off := r.off(now)
		// A shutdown time is good only by a read that this process made and that
		// did not fail since.
		blind := r.Fault != "" || r.Lost || r.Answer.Before(began)
		if blind || r.Wrong != "" { // it may be told under another code
			unjudged(ctx, "guard_missing", id)
		}
		if r.Fault == azureCredential {
			v.signIn = true
		}
		if r.Wrong != guardNoID {
			earliest(&last, r.Answer)
		}
		if r.Aside {
			asideNotes++
			switch {
			case r.Wrong == guardOff:
				notes = append(notes, name(id)+" (no shutdown time in Azure)")
			case r.Wrong != "":
				notes = append(notes, name(id)+" (no usable shutdown time)")
			case r.Clock == "":
				notes = append(notes, name(id)+" (not read yet)")
			case r.stopped() && off:
				notes = append(notes, name(id)+" (off, not renewed)")
			case off:
				notes = append(notes, name(id)+" (off)")
			case !r.Due.After(now):
				notes = append(notes, name(id)+" (Azure was due to turn it off at "+utcClock(r.Due)+")")
			case r.stopped():
				notes = append(notes, name(id)+" (not renewed, Azure turns it off at "+utcClock(r.Due)+")")
			default:
				notes = append(notes, name(id)+" (Azure turns it off at "+utcClock(r.Due)+")")
			}
		}
		// Without a schedule Azure turns nothing off, whatever its last time was.
		if timed := r.Clock != "" && r.Wrong != guardOff; timed {
			passed := r.over(now)
			risk := !off && (!r.Low.IsZero() || r.stopped() && !r.Aside)
			if risk || !passed.IsZero() {
				switch {
				case !passed.IsZero():
					over.add(id, name(id), passed)
				case r.Aside:
					little := r.little(lead)
					if aside[little] == nil {
						aside[little] = &watchGroup{}
					}
					aside[little].add(id, name(id), r.Due)
				case r.stopped():
					late.add(id, name(id), r.Due)
				default:
					short.add(id, name(id), r.Due)
				}
				switch {
				case r.stopped() && !r.Aside:
					loop = true
					earliest(&endsSince, r.Found)
				case !r.Low.IsZero():
					earliest(&endsSince, r.Low)
				default:
					earliest(&endsSince, passed)
				}
				if r.Fault != "" || now.Sub(r.Read) >= guardStuck {
					earliest(&endsRead, r.Read)
				}
				v.named[id] = true
				continue
			}
			if r.stopped() && !r.Aside { // and off
				silent.add(id, name(id), r.Due)
				earliest(&silentSince, r.Found)
				if r.Fault != "" || now.Sub(r.Read) >= guardStuck {
					earliest(&silentRead, r.Read)
				}
				v.named[id] = true
				continue
			}
		}
		// The owner can turn the time off on purpose for a machine set aside.
		if r.Wrong != "" && (!r.Aside || r.Wrong != guardOff || r.Protected && !off) {
			into(missing, r.Wrong, id, r.WrongSince)
			earliest(&missingAt, r.WrongSince)
			if !off && asOf(r).Sub(r.WrongSince) >= guardMoved && (!r.Aside || r.Wrong != guardOff) {
				missingSev = mcp.SeverityCritical
			}
			v.named[id] = true
			continue
		}
		heard := r.Asked
		for _, t := range []time.Time{r.Answer, began} { // before that nobody asked
			if t.After(heard) {
				heard = t
			}
		}
		cause, since, at, failing := "", time.Time{}, now, r.Failing
		// Nobody tries any more either.
		if idle := min(now.Sub(r.Tried), now.Sub(began)); idle >= guardStuck {
			failing += idle
		}
		switch {
		case r.Aside && off: // whatever its time, Azure has nothing to turn off
		case r.Fault == azureCredential: // azure_sign_in says so
		case r.Fault != "" && (failing >= scalerOdd || now.Sub(heard) >= guardStuck):
			cause, since, at = r.Fault, r.FaultSince, asOf(r)
		case r.Fault == "" && r.Wrong != guardNoID && now.Sub(heard) >= guardStuck:
			cause, since, failing = "stuck", heard, now.Sub(heard)
		case r.Lost && !r.Aside:
			cause, since = "lost", r.Asked
		}
		if cause != "" {
			into(unread, cause, id, since)
			earliest(&unreadAt, since)
			critical := r.Lost && !r.Aside
			switch {
			case r.Aside:
				unreadAside.add(id, name(id), since)
				critical = failing >= guardMoved || r.Clock != "" && r.Wrong != guardOff && r.Due.Sub(at) < r.little(lead)
			case r.Renewed:
				critical = critical || at.Sub(r.Found) >= guardUnseen
			default:
				critical = critical || at.Sub(r.Asked) >= guardMoved
			}
			if critical {
				unreadSev = mcp.SeverityCritical
			}
			v.named[id], v.unread[id] = true, cause
			continue
		}
		if blind && !(r.Aside && off) {
			unjudged(ctx, alarmGuard, id)
		}
		if r.Aside {
			continue
		}
		switch {
		case r.Renewed && now.Sub(r.Found) <= guardUnseen:
			renewed++
		case !r.Renewed && now.Sub(r.Asked) <= guardUnseen:
			waiting++
			if r.Asked.After(wait) {
				wait = r.Asked
			}
		default: // Azure refuses the sign-in, which azure_sign_in says
			unjudged(ctx, alarmGuard, id)
			unknown++
		}
	}

	add := func(code, severity string, since time.Time, machines []api.ScalerAlertMachine, text ...string) {
		a := api.ScalerAlert{Code: code, Severity: severity, Machines: machines, Text: strings.Join(text, " ")}
		if !since.IsZero() {
			a.Since = &since
		}
		if len(machines) == 1 {
			a.MachineID, a.Machine = machines[0].ID, machines[0].Name
		}
		v.alerts = append(v.alerts, a)
	}
	oldText := func(read time.Time) []string {
		if read.IsZero() {
			return nil
		}
		return []string{"No read has worked since; last read at " + utcClock(read) + "."}
	}
	var text []string
	var ends []api.ScalerAlertMachine
	due := over.first
	var soon time.Time
	if g := late; len(g.machines) > 0 {
		text = append(text, fmt.Sprintf("%s %s, with any job there, from %s on: %s not being renewed. Repair the loop that renews %s, or move the time on in Azure.",
			turnsOff(g.first, now), g.subject(), utcClock(g.first), g.pick("its shutdown time is", "their shutdown times are"), g.pick("it", "them")))
		ends = append(ends, g.machines...)
		earliest(&soon, g.first)
	}
	if g := short; len(g.machines) > 0 {
		text = append(text, fmt.Sprintf("%s %s, with any job there, from %s on: too little time is left, though %s renewed. Check how far ahead the loop sets it, or move the time on in Azure.",
			turnsOff(g.first, now), g.subject(), utcClock(g.first), g.pick("its shutdown time may be", "their shutdown times may be")))
		ends = append(ends, g.machines...)
		earliest(&soon, g.first)
	}
	for _, little := range slices.Sorted(maps.Keys(aside)) {
		g := aside[little]
		text = append(text, fmt.Sprintf("Set aside: %s. %s %s at %s, in the middle of someone's work. Whoever holds %s moves the shutdown time in Azure to more than %s from now, or releases it.",
			g.names(), turnsOff(g.first, now), g.pick("the machine", "the first"), utcClock(g.first), g.pick("it", "one"), hoursMinutes(little)))
		ends = append(ends, g.machines...)
		earliest(&soon, g.first)
	}
	if g := over; len(g.machines) > 0 {
		text = append(text, fmt.Sprintf("Azure has turned off %s, or was due to, at %s.", g.subject(), utcClock(g.first)))
		ends = append(ends, g.machines...)
	}
	if !soon.IsZero() {
		due = soon
	}
	if loop && len(silent.machines) > 0 { // one cause, one alert
		text = append(text, fmt.Sprintf("Also not renewed: %s off (%s).", silent.pick("1 machine that is", fmt.Sprintf("%d machines that are", len(silent.machines))), silent.names()))
		ends = append(ends, silent.machines...)
		earliest(&endsRead, silentRead)
		silent = watchGroup{}
	}
	if len(ends) > 0 {
		add("guard_ends", mcp.SeverityCritical, endsSince, ends, append(text, oldText(endsRead)...)...)
		v.alerts[len(v.alerts)-1].DueAt = &due
	}
	if g := silent; len(g.machines) > 0 {
		add("guard_silent", mcp.SeverityCritical, silentSince, g.machines, append([]string{fmt.Sprintf("The %s of %s, off now, %s since %s. Repair the loop that renews %s, before a machine is started that Azure soon turns off.",
			g.pick("shutdown time", "shutdown times"), g.subject(), g.pick("has not moved", "have not moved, the first"), utcClock(silentSince), g.pick("it", "them"))}, oldText(silentRead)...)...)
	}
	if len(unread) > 0 {
		var machines []api.ScalerAlertMachine
		text = nil
		for _, cause := range slices.Sorted(maps.Keys(unread)) {
			g := unread[cause]
			machines = append(machines, g.machines...)
			switch cause {
			case azureForbidden:
				text = append(text, fmt.Sprintf("Azure does not let AgentSmith read the shutdown time of %s. Check its right on %s, and that %s. This says nothing about the loop.",
					g.subject(), g.pick("its schedule", "their schedules"), g.pick("the schedule still exists", "the schedules still exist")))
			case "stuck":
				text = append(text, fmt.Sprintf("AgentSmith has not read the shutdown time of %s since %s. Check the log of its server.", g.subject(), utcClock(g.first)))
			case "lost":
				text = append(text, fmt.Sprintf("What was seen of the shutdown time of %s could not be loaded, so the watch began anew at %s. This ends when a renewal is seen.", g.subject(), utcClock(g.first)))
			default:
				text = append(text, fmt.Sprintf("The shutdown time of %s can't be read in Azure since %s (%s).", g.subject(), utcClock(g.first), cause))
			}
		}
		if len(unreadAside.machines) > 0 {
			text = append(text, "Set aside: "+unreadAside.names()+".")
		}
		add("guard_unread", unreadSev, unreadAt, machines, append(text, "So nobody can tell here whether Azure is about to turn a machine off.")...)
	}
	if len(missing) > 0 {
		var machines []api.ScalerAlertMachine
		text = nil
		for _, why := range slices.Sorted(maps.Keys(missing)) {
			g := missing[why]
			machines = append(machines, g.machines...)
			words := guardWords[why]
			if why == guardNoID {
				words = "it has no Azure id in the settings, so its shutdown time can't be read"
			}
			text = append(text, fmt.Sprintf("Nothing is known to turn off %s should AgentSmith stop: %s.", g.subject(), words))
		}
		add("guard_missing", missingSev, missingAt, machines, text...)
	}

	// For the settings card only: that it is quiet is no proof that it watches.
	total := len(set.Machines) - asideNotes
	note := "none watched, no machine is listed."
	if len(set.Machines) > 0 {
		note = fmt.Sprintf("%d of %d renewed", renewed, total)
		if last.IsZero() {
			note += ", not read yet."
		} else {
			note += ", last read " + utcClock(last) + "."
		}
		if waiting > 0 {
			note += fmt.Sprintf(" %s watched since %s, first result by %s.", machineCount(waiting), utcClock(wait), utcClock(wait.Add(guardUnseen)))
		}
		if unknown > 0 {
			note += fmt.Sprintf(" Not known for %s: no good read for too long.", machineCount(unknown))
		}
		if len(notes) > 0 {
			note += " Set aside: " + strings.Join(notes, ", ") + "."
		}
	}
	v.note = []api.ScalerAlert{{Code: "guard_watch", Severity: mcp.SeverityInfo, Text: "Shutdown times: " + note}}
	return v, nil
}

// guardSummary is a guard alert for MCP: names don't belong in a summary (§5.5).
func guardSummary(a api.ScalerAlert, now time.Time) string {
	n, since := machineCount(len(a.Machines)), ""
	if a.Since != nil {
		since = " since " + utcClock(*a.Since)
	}
	switch a.Code {
	case "guard_ends":
		if a.DueAt != nil && !a.DueAt.After(now) {
			return fmt.Sprintf("Shutdown time not moved on for %s. Azure was due to turn off the first at %s.", n, utcClock(*a.DueAt))
		}
		if a.DueAt != nil {
			return fmt.Sprintf("Shutdown time not moved on for %s. Azure turns off the first at %s.", n, utcClock(*a.DueAt))
		}
	case "guard_silent":
		return fmt.Sprintf("Shutdown time of %s, off now, not renewed%s.", n, since)
	case "guard_unread":
		return fmt.Sprintf("Shutdown time of %s not readable%s.", n, since)
	}
	return fmt.Sprintf("No usable shutdown time in Azure for %s%s.", n, since)
}
