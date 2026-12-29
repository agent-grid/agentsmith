package server

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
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
}

// next is g after clock was read at now.
func (g guardSeen) next(clock string, now time.Time) guardSeen {
	// Only the wall clock: the monotonic one that time.Now adds hides that the
	// clock was set back, and stands still while the host sleeps.
	now = now.Round(0)
	due := nextAt(clock, now)
	out := guardSeen{Clock: clock, Due: due, Read: now, Since: g.Since, Moved: g.Moved}
	gap := now.Sub(g.Read)
	switch {
	case gap < 0 || gap > guardMoved, // the clock was set back, or nobody looked for too long
		clock != g.Clock && due.Before(g.Due),          // moved back by somebody
		clock != g.Clock && due.Sub(g.Due) > guardJump: // the same, to before now: so it is due tomorrow
		out.Since, out.Moved = now, time.Time{}
	case clock != g.Clock:
		out.Moved = g.Read
	case !due.Equal(g.Due): // the same time a day later: it passed, and nobody renewed it
		out.Since, out.Moved = time.Time{}, time.Time{} // stale until it moves, not waiting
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
	reads  map[string]*sync.Mutex // one read of a VM at a time, so that none is noted after a later one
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

	now, clock, why, detail := s.askShutdown(ctx, power, vmID)
	if ctx.Err() != nil {
		return seen, cmp.Or(why, guardUnreadable), detail // the server stops: that is no fault of the guard
	}
	s.watchRead(vmID, clock, why, detail, now)
	if why == guardUnreadable {
		return seen, why, detail // says nothing about the time
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	s.loadGuard(ctx)
	if why != "" {
		delete(g.seen, key) // whatever comes after it has to prove itself again
	} else {
		seen = g.seen[key].next(clock, now)
		g.seen[key] = seen
	}
	s.saveGuard(ctx)
	return seen, why, ""
}

// askShutdown asks Azure for the VM's shutdown time. why is "" when there is one.
func (s *Server) askShutdown(ctx context.Context, power machinePower, vmID string) (now time.Time, clock, why, detail string) {
	now = s.Now() // before the request: a time that passes during it is not taken for tomorrow's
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
	return now, schedule.Clock, why, detail
}

// readShutdown reads it for the watch only.
func (s *Server) readShutdown(ctx context.Context, power machinePower, vmID string) (_ guardSeen, why, detail string) {
	now, clock, why, detail := s.askShutdown(ctx, power, vmID)
	if ctx.Err() == nil {
		s.watchRead(vmID, clock, why, detail, now)
	}
	return guardSeen{}, why, detail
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
	if set.GuardLeadS == 0 {
		s.forgetWatch(ctx)
		return
	}
	seen, err := s.watch(ctx, set, s.Now(), true)
	if err != nil && ctx.Err() == nil {
		s.Log.Warn("could not bring the watch over the shutdown times up to date", "err", err)
	}
	defer s.watchDone(ctx, set)
	power, err := s.scaler.azurePower(set.Azure, s.Now())
	if err != nil { // the alert azure_sign_in says so
		for _, m := range set.Machines {
			s.watchRead(m.AzureID, "", guardUnreadable, azureCredential, s.Now())
		}
		return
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
			read := s.readGuard
			if set.Mode == api.ScalerOff { // for the watch alone: no start needs a proof
				read = s.readShutdown
			}
			if _, why, detail := read(ctx, power, m.AzureID); why != "" && ctx.Err() == nil {
				s.Log.Warn("scaler guard", "machine_id", m.MachineID, "why", why, "detail", detail)
			}
			if seen[m.MachineID].Aside {
				s.watchPower(ctx, power, m)
			}
		})
	}
	all.Wait()
	if set.Mode == api.ScalerOff {
		return
	}
	g := &s.scaler.guard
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

// holdTooLate is why no hold may be asked for now: Azure's own shutdown is so near
// that it could fall into the hold or the return of the labels, or nobody can say
// when it is. Without guard_lead_s the time isn't read, and with no shutdown there
// is nothing to fall into. due is that time, zero for none.
func (s *Server) holdTooLate(ctx context.Context, power machinePower, vmID string, set api.ScalerSettings) (due time.Time, why, detail string) {
	if set.GuardLeadS == 0 {
		return due, "", ""
	}
	seen, why, detail := s.readGuard(ctx, power, vmID)
	switch {
	case why == guardOff:
		return due, "", ""
	case why == "" && seen.Due.Sub(s.Now()) < holdLead+holdWantFor+holdReadTime: // the hold can be asked for so much later
		return due, guardShort, ""
	}
	return seen.Due, why, detail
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
