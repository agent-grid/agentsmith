package server

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// The guard of a start (SPEC.md §3.10): the machine's own shutdown time in
// Azure turns it off when everything of ours has stopped. Somebody else's loop
// keeps moving that time on, and this only reads it. The schedule holds just a
// time of day, so one that nobody renews any more looks good again every day.
// What proves the loop is that the time was seen to move forward.

const (
	guardEvery = 5 * time.Minute  // between two reads of every listed machine's time
	guardFresh = time.Minute      // how old a read may be right before a start
	guardJump  = 6 * time.Hour    // a move further on is somebody's change, not a renewal
	guardMoved = 40 * time.Minute // since the time last moved: one renewal of a loop of 15 minutes may fail, not two

	stateGuard = "scaler_guard"
)

// Why the guard refuses a start.
const (
	guardUnreadable = "guard_unreadable" // detail: Azure's code
	guardOff        = "guard_off"        // no schedule, or not enabled
	guardWrong      = "guard_wrong"      // not a daily shutdown of this VM in UTC
	guardShort      = "guard_short"      // less than guard_lead_s left
	guardWaiting    = "guard_waiting"    // not watched for long enough to have seen a renewal
	guardStale      = "guard_stale"      // watched, and it did not move
)

// guardWords is why, for the end of a sentence about the machine.
var guardWords = map[string]string{
	guardUnreadable: "its shutdown time in Azure can't be read",
	guardOff:        "it has no shutdown time in Azure, or that is turned off",
	guardWrong:      "its shutdown time in Azure is not a daily one in UTC for this machine",
	guardShort:      "too little time is left until Azure shuts it down",
	guardWaiting:    "waiting to see its shutdown time in Azure renewed once, which takes up to about 20 minutes",
	guardStale:      "its shutdown time in Azure was not renewed in the last 40 minutes",
}

// guardSeen is what was seen of one VM's shutdown time.
type guardSeen struct {
	Clock string    `json:"clock"` // HHMM in UTC
	Due   time.Time `json:"due"`   // when that is next, as of Read
	Read  time.Time `json:"read"`
	Since time.Time `json:"since"` // watched without a break since; zero: it passed unrenewed
	// Moved is the read before the one that found a later time: the earliest
	// that the renewal can have been. Zero: none was seen.
	Moved time.Time `json:"moved"`
	// Found is the read that found it: the latest that the renewal can have been.
	Found time.Time `json:"found"`
}

// next is g after clock was read at now.
func (g guardSeen) next(clock string, now time.Time) guardSeen {
	// Only the wall clock: the monotonic one that time.Now adds hides that the
	// clock was set back, and stands still while the host sleeps.
	now = now.Round(0)
	h, m := int(clock[0]-'0')*10+int(clock[1]-'0'), int(clock[2]-'0')*10+int(clock[3]-'0')
	y, mo, d := now.UTC().Date()
	due := time.Date(y, mo, d, h, m, 0, 0, time.UTC)
	if !due.After(now) {
		due = due.AddDate(0, 0, 1)
	}
	out := guardSeen{Clock: clock, Due: due, Read: now, Since: g.Since, Moved: g.Moved, Found: g.Found}
	gap := now.Sub(g.Read)
	switch {
	case gap < 0 || gap > guardMoved, // the clock was set back, or nobody looked for too long
		clock != g.Clock && due.Before(g.Due),          // moved back by somebody
		clock != g.Clock && due.Sub(g.Due) > guardJump: // the same, to before now: so it is due tomorrow
		out.Since, out.Moved, out.Found = now, time.Time{}, time.Time{}
	case clock != g.Clock:
		out.Moved, out.Found = g.Read, now
	case !due.Equal(g.Due): // the same time a day later: it passed, and nobody renewed it
		out.Since, out.Moved, out.Found = time.Time{}, time.Time{}, time.Time{} // stale until it moves, not waiting
	}
	return out
}

// why is what is wrong with g now, "" for nothing.
func (g guardSeen) why(now time.Time, lead time.Duration) string {
	switch {
	case now.Before(g.Read): // the clock was set back since
		return guardWaiting
	case g.Due.Sub(now) < lead:
		return guardShort
	case !g.Moved.IsZero() && now.Sub(g.Moved) <= guardMoved:
		return ""
	case g.Moved.IsZero() && now.Sub(g.Since) <= guardMoved:
		return guardWaiting
	}
	return guardStale
}

// guardState is what was seen, by lower-case resource id, also stored: a
// restart of the server must not make every machine wait for a renewal.
type guardState struct {
	mu     sync.Mutex
	loaded bool
	seen   map[string]guardSeen
	faults map[string]guardFault  // of the last read; not stored, the first read after a restart finds it again
	reads  map[string]*sync.Mutex // one read of a VM at a time, so that none is noted after a later one
}

type guardFault struct {
	why, detail string
	since       time.Time
}

// readGuard reads the VM's shutdown time and notes it. why is "" when there is
// one to judge.
func (s *Server) readGuard(ctx context.Context, power machinePower, vmID string) (seen guardSeen, why, detail string) {
	g, key := &s.scaler.guard, strings.ToLower(vmID)
	g.mu.Lock()
	if g.reads == nil {
		g.reads = map[string]*sync.Mutex{}
	}
	one := g.reads[key]
	if one == nil {
		one = new(sync.Mutex)
		g.reads[key] = one
	}
	g.mu.Unlock()
	one.Lock()
	defer one.Unlock()

	now := s.Now() // before the request: a time that passes during it is not taken for tomorrow's
	callCtx, cancel := context.WithTimeout(ctx, azureCall)
	defer cancel()
	schedule, err := power.Schedule(callCtx, vmID)
	switch {
	case err != nil && powerCode(err) != azureNotFound:
		why, detail = guardUnreadable, powerCode(err)
	case err != nil || !schedule.Enabled:
		why = guardOff
	case schedule.Clock == "":
		why = guardWrong
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if ctx.Err() != nil {
		return seen, cmp.Or(why, guardUnreadable), detail // the server stops: that is no fault of the guard
	}
	if why == "" {
		delete(g.faults, key)
	} else {
		if g.faults == nil {
			g.faults = map[string]guardFault{}
		}
		fault := guardFault{why, detail, now.Round(0)}
		if old, ok := g.faults[key]; ok && old.why == why && !now.Before(old.since) {
			fault.since = old.since
		}
		g.faults[key] = fault
	}
	if why == guardUnreadable {
		return seen, why, detail // says nothing about the time
	}
	s.loadGuard(ctx)
	if why != "" {
		delete(g.seen, key) // whatever comes after it has to prove itself again
	} else {
		seen = g.seen[key].next(schedule.Clock, now)
		g.seen[key] = seen
	}
	s.saveGuard(ctx)
	return seen, why, ""
}

// loadGuard is called with guard.mu held, as is saveGuard. What can't be read
// was not seen.
func (s *Server) loadGuard(ctx context.Context) {
	g := &s.scaler.guard
	if g.loaded {
		return
	}
	g.seen = nil
	if _, err := s.Store.GetState(ctx, stateGuard, &g.seen); err != nil {
		s.Log.Warn("could not read what was seen of the shutdown times", "err", err)
		g.seen = nil
	}
	if g.seen == nil {
		g.seen = map[string]guardSeen{}
	}
	g.loaded = ctx.Err() == nil
}

func (s *Server) saveGuard(ctx context.Context) {
	if err := s.Store.PutState(ctx, stateGuard, s.scaler.guard.seen); err != nil && ctx.Err() == nil {
		s.Log.Warn("could not store what was seen of the shutdown times", "err", err)
	}
}

// guardLoop keeps looking at the shutdown times, so that a start finds the
// proof there and does not have to wait for it.
func (s *Server) guardLoop(ctx context.Context) {
	tick := time.NewTicker(guardEvery)
	defer tick.Stop()
	for {
		s.readGuards(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// readGuards reads the shutdown time of every listed machine, on or off.
func (s *Server) readGuards(ctx context.Context) {
	set, err := s.Store.ScalerSettings(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.Log.Warn("could not read the scaler settings", "err", err)
		}
		return
	}
	g := &s.scaler.guard
	g.mu.Lock()
	for key := range g.faults { // one that comes back to the list begins anew
		if set.Mode == api.ScalerOff || set.GuardLeadS == 0 || !slices.ContainsFunc(set.Machines, func(m api.ScalerMachine) bool { return strings.ToLower(m.AzureID) == key }) {
			delete(g.faults, key)
		}
	}
	g.mu.Unlock()
	if set.Mode == api.ScalerOff || set.GuardLeadS == 0 {
		return
	}
	power, err := s.scaler.azurePower(set.Azure, s.Now())
	if err != nil {
		return // the alert azure_sign_in says so
	}
	var all sync.WaitGroup
	room := make(chan struct{}, 4) // calls at once
	for _, m := range set.Machines {
		if m.AzureID == "" {
			continue
		}
		all.Go(func() {
			room <- struct{}{}
			defer func() { <-room }()
			if _, why, detail := s.readGuard(ctx, power, m.AzureID); why != "" && ctx.Err() == nil {
				s.Log.Warn("scaler guard", "machine_id", m.MachineID, "why", why, "detail", detail)
			}
		})
	}
	all.Wait()
	g.mu.Lock()
	defer g.mu.Unlock()
	// Not at once: one that is about to be listed (scalerGates) is seen here
	// first, and has to be known still when it is tried again.
	for key, seen := range g.seen {
		if s.Now().Sub(seen.Read) > guardMoved {
			delete(g.seen, key) // it proves nothing any more; stored with the next read
		}
	}
}

// startGuard checks one start. nil checks nothing.
type startGuard struct {
	s     *Server
	power machinePower
	vmID  string
	lead  time.Duration
	seen  guardSeen
}

func (s *Server) newStartGuard(power machinePower, vmID string, set api.ScalerSettings) *startGuard {
	if set.GuardLeadS == 0 {
		return nil
	}
	return &startGuard{s: s, power: power, vmID: vmID, lead: time.Duration(set.GuardLeadS) * time.Second}
}

// check is why the machine may not be started, "" when it may. It asks Azure
// unless it just did.
func (g *startGuard) check(ctx context.Context) (why, detail string) {
	if g == nil {
		return "", ""
	}
	if age := g.s.Now().Sub(g.seen.Read); age < 0 || age > guardFresh/2 {
		if g.seen, why, detail = g.s.readGuard(ctx, g.power, g.vmID); why != "" {
			return why, detail
		}
	}
	return g.seen.why(g.s.Now(), g.lead), ""
}

// expired: what check found no longer holds, or is too old to say. It asks
// nobody, so it can go right before the call.
func (g *startGuard) expired() bool {
	if g == nil {
		return false
	}
	now := g.s.Now()
	age := now.Sub(g.seen.Read)
	return age < 0 || age > guardFresh || g.seen.why(now, g.lead) != ""
}

// ends is whether Azure is going to turn the machine off, as of the last read:
// too little time is left, or it was surely not renewed for guardMoved. why
// dates a renewal as early as it can have been, to refuse a start; here that
// would be a false alarm whenever a few reads fail.
func (g guardSeen) ends(lead time.Duration) bool {
	last := cmp.Or(g.Found, g.Moved, g.Since) // no Found: stored by a server before it had that
	return g.Due.Sub(g.Read) < lead || g.Read.Sub(last) > guardMoved
}

// setAside is which machines the owner set aside, by id: they are never started,
// and nobody has to renew their shutdown time meanwhile. None when the owner's
// rules can't be read.
func (s *Server) setAside(ctx context.Context, machines []api.ScalerMachine) (map[string]bool, error) {
	aside := map[string]bool{}
	owner, err := s.Store.HandsOff(ctx)
	if errors.Is(err, store.ErrHandsOffRead) {
		return aside, nil
	} else if err != nil {
		return nil, err
	}
	for _, m := range machines {
		rule, _ := owner.Rule(m.MachineID, m.AzureID, true)
		aside[m.MachineID] = rule.HandsOff
	}
	return aside, nil
}

// guardAlerts is what a person has to know of the machines that are on (by id):
// Azure is about to turn them off with their jobs, because nobody renews their
// time, or it would never turn them off.
func (s *Server) guardAlerts(ctx context.Context, set api.ScalerSettings, on map[string]time.Time, now time.Time, name func(string) string, add func(code, severity, machine string, since *time.Time, format string, args ...any)) error {
	if set.GuardLeadS == 0 {
		return nil
	}
	aside, err := s.setAside(ctx, set.Machines)
	if err != nil {
		return err
	}
	g := &s.scaler.guard
	g.mu.Lock()
	defer g.mu.Unlock()
	s.loadGuard(ctx)
	var ends, missing []string // machine ids
	var due, since time.Time   // the earliest of each
	var words string           // of the first one missing
	for _, m := range set.Machines {
		if _, ok := on[m.MachineID]; !ok || aside[m.MachineID] {
			continue
		}
		key := strings.ToLower(m.AzureID)
		seen, watched := g.seen[key]
		f, faulty := g.faults[key]
		// Half of what a start needs: a machine that is on may come closer. An
		// old read says nothing: it may have been renewed since.
		if age := now.Sub(seen.Read); watched && age >= 0 && age <= guardMoved && seen.ends(time.Duration(set.GuardLeadS)*time.Second/2) {
			if ends = append(ends, m.MachineID); due.IsZero() || seen.Due.Before(due) {
				due = seen.Due
			}
			continue
		}
		// One read that fails is none; that there is no schedule is an answer.
		if faulty && (f.why != guardUnreadable || now.Sub(f.since) >= scalerOdd) {
			if missing = append(missing, m.MachineID); words == "" {
				if words = guardWords[f.why]; f.detail != "" {
					words += " (" + f.detail + ")"
				}
			}
			if since.IsZero() || f.since.Before(since) {
				since = f.since
			}
		}
	}
	about := func(ids []string) (machine, subject, verb string) {
		if len(ids) == 1 {
			return ids[0], name(ids[0]), "is"
		}
		names := make([]string, len(ids))
		for i, id := range ids {
			names[i] = name(id)
		}
		return "", machineCount(len(ids)) + " (" + strings.Join(names, ", ") + ")", "are"
	}
	if len(ends) > 0 {
		machine, subject, _ := about(ends)
		add("guard_ends", mcp.SeverityCritical, machine, nil, "Azure turns off %s, with any job there, from %s UTC on: its shutdown time is not being renewed, or is too close. Repair the loop that renews it, or move the time on in Azure.", subject, due.UTC().Format("15:04"))
	}
	if len(missing) > 0 {
		machine, subject, verb := about(missing)
		add("guard_missing", mcp.SeverityWarning, machine, &since, "%s %s on, and nothing is known to turn that off should AgentSmith stop: %s.", subject, verb, words)
	}
	return nil
}
