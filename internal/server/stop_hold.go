package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// The hold before a stop (SPEC.md §3.10): asked for, watched and let go here.
// AgentSmith changes no label. It only reads what GitHub says of the runners,
// and takes nobody's word that they are off.

const (
	holdTick     = 10 * time.Second // how often the holds are looked at
	holdEvery    = time.Minute      // how often GitHub is read for them, while there is any
	holdReadTime = 45 * time.Second // of such a read
	holdWantFor  = 90 * time.Second // so long after a decision its machine is still to be held
	holdLead     = time.Hour        // the least that is left until Azure's own shutdown when a hold is asked for
	holdSetLate  = 2 * time.Minute  // so long after it was asked for the labels should be off
	holdPause    = 15 * time.Minute // so long after a hold the machine is left alone
	turnsKept    = 4 * time.Hour    // so long a failed stop counts at least for whose turn it is (triedFor)
	quickKept    = time.Hour        // so long at most, when the machine was never held for it
	holdShown    = 5 * time.Minute  // so long the dashboard says why a machine can't be held; it is tried again sooner
	holdBackLate = 10 * time.Minute // so long after a hold somebody has to look where the labels are

	// The jobs are read once more right before the stop. holdLastRead is the most
	// from the beginning of that read to the stop. What is due at the same time
	// shares it.
	holdLastRead  = 20 * time.Second
	holdLookTime  = 14 * time.Second // of that read; the runner lists come after it
	holdLookShare = 8 * time.Second

	// The agent has to show the runners idle too. It looks at them before it sends
	// its list, up to 17 s in what was seen: a list counts as holdScanLag older
	// than its receipt.
	holdScanLag = 30 * time.Second
)

// holdState is what is known of the holds besides what is stored. It is in
// memory only: after a restart every wait begins again.
type holdState struct {
	mu      sync.Mutex
	began   time.Time                    // of the last read for all
	runs    map[string]map[int64]holdRun // by repository, as last read whole
	watch   map[int64]*holdWatch         // by hold
	due     map[string]int               // the machines that the last decision wants to stop, and its order
	want    map[string]holdWanted        // those of them without a hold that were checked for one
	tried   map[string]holdTried         // the machines whose last stops failed for a reason of their own
	refused map[string]holdRefused       // the machines that could not be held
	look    *holdLook
}

// holdWanted is a request for a hold, with what was checked for it. What changes
// before the hold is written down ends it.
type holdWanted struct {
	at      time.Time
	vm      string    // Azure's id of it
	guarded bool      // Azure said when it turns the VM off
	due     time.Time // that time, zero for never
}

// outdated: the settings, or the time that is left, are not those that were checked,
// or the clock was set back since.
func (w holdWanted) outdated(set api.ScalerSettings, machine string, now time.Time) bool {
	i := slices.IndexFunc(set.Machines, func(m api.ScalerMachine) bool { return m.MachineID == machine })
	return i < 0 || !strings.EqualFold(set.Machines[i].AzureID, w.vm) ||
		now.Before(w.at) || set.GuardLeadS != 0 && (!w.guarded || !w.due.IsZero() && w.due.Sub(now) < holdLead)
}

type holdRefused struct {
	at  time.Time
	why holdWhy
}

// holdWatch is the wait of one hold.
type holdWatch struct {
	began   time.Time  // when the hold was asked for, or the server restarted
	on      time.Time  // when the last read began that showed other labels, zero once one showed them off
	off     time.Time  // the end of the first whole read since which every one shows the labels off, zero for none
	last    time.Time  // when the last of those reads began
	repos   [][]string // which repositories may use each runner, by those reads
	why     holdWhy    // why the labels do not count as off
	again   holdWhy    // why the wait began again
	block   holdWhy    // why there is no stop although the wait may be over
	unclear bool       // so does the agent
	woken   bool       // a decision was asked for when it was over
	gone    map[string]time.Time
}

// restart begins the wait again.
func (w *holdWatch) restart(why holdWhy) {
	if w.why = why; !w.off.IsZero() {
		w.off, w.again = time.Time{}, why
	}
}

// access is which repositories may use each runner.
func (v holdVerdict) access() [][]string {
	repos := make([][]string, len(v.listeners))
	for i, l := range v.listeners {
		repos[i] = l.Repos
	}
	return repos
}

// admitsOthers: the runners can get jobs of other repositories than in the reads
// before, which nobody looked at then.
func (w *holdWatch) admitsOthers(v holdVerdict) bool {
	return !slices.EqualFunc(v.access(), w.repos, slices.Equal[[]string])
}

// saw adds a read to the wait. Only whole ones that show the labels off, each
// not long after the one before, make it up.
func (w *holdWatch) saw(r *holdRead, v holdVerdict) {
	switch {
	case v.on.Why != "":
		if w.on = (time.Time{}); v.labels {
			w.on = r.began
		}
		w.restart(v.on)
		return
	case r.ended.Before(r.began):
		w.restart(holdWhy{holdClockBack, ""})
		return
	case w.off.IsZero():
	case r.began.Before(w.last):
		w.restart(holdWhy{holdClockBack, ""})
	case r.began.Sub(w.last) > store.QueueStaleAfter:
		w.restart(holdWhy{holdReadGap, ""})
	case w.admitsOthers(v):
		w.restart(holdWhy{holdReposChanged, ""})
	}
	if w.off.IsZero() {
		w.off, w.woken = r.ended, false
	}
	w.on, w.last, w.repos, w.why, w.block = time.Time{}, r.began, v.access(), holdWhy{}, v.block
}

// notSet: GitHub still showed other labels holdSetLate after the hold was asked for.
func (w *holdWatch) notSet() bool { return !w.on.IsZero() && w.on.Sub(w.began) >= holdSetLate }

// over: the wait is over, and the last read that says so is not old.
func (w *holdWatch) over(now time.Time) bool {
	return !w.off.IsZero() && now.Sub(w.off) >= scaler.StopHoldWait && !store.ReadTooOld(w.last, now, store.QueueStaleAfter)
}

// holdReason is ScalerHold.Reason: why the hold ended, and which of its runners
// GitHub no longer has. Of is the detail of the reason that holdTooLong has as its own.
type holdReason struct {
	Why    string   `json:"why"`
	Detail string   `json:"detail,omitempty"`
	Of     string   `json:"of,omitempty"`
	Gone   []string `json:"gone,omitempty"`
}

func readHoldReason(raw string) (r holdReason) {
	_ = json.Unmarshal([]byte(raw), &r) // an older or empty one says nothing
	return r
}

func (r holdReason) String() string {
	raw, _ := json.Marshal(r)
	return string(raw)
}

// endHold lets the machine's runners go, unless a stop was sent under the hold
// and may still turn the machine off, and notes in h that it did, when and why.
func (s *Server) endHold(ctx context.Context, h *store.ScalerHold, why holdWhy) error {
	now, noted, up := s.Now(), holdReason{Why: why.Why, Detail: why.Detail}, holdWhy{}
	if why.Why == holdTooLong {
		up = s.heldUp(h.ID, now)
	}
	if up.Why == why.Detail { // else it changed just now
		noted.Of = up.Detail
	}
	reason := noted.String()
	err := s.Store.ReleaseHold(ctx, h.ID, now, reason)
	if errors.Is(err, store.ErrHoldSent) {
		return nil
	}
	if err == nil {
		h.Phase, h.PhaseAt, h.Reason = store.HoldRelease, now, reason
		if slices.Contains(upElsewhere, up.Why) {
			s.stopHeldUp(h.MachineID)
		} else {
			s.stopTried(h.MachineID, why, true)
		}
		s.Log.Info("scaler hold ended", "hold", h.ID, "machine_id", h.MachineID, "why", why.Why, "detail", why.Detail)
	}
	return err
}

// storedWork is why the machine must not be stopped by the jobs that are stored
// since h was asked for, Why "" for no reason. access as in store.HeldWork.
func (s *Server) storedWork(ctx context.Context, h store.ScalerHold, access []store.StopListener) (why holdWhy, err error) {
	work, err := s.Store.HeldWork(ctx, h, access)
	switch {
	case err != nil || work.Repo == "":
		return why, err
	case work.Given:
		return holdWhy{holdRunnerBusy, work.Repo}, nil
	case work.Ended:
		return holdWhy{holdJobEnded, work.Repo}, nil
	}
	return holdWhy{holdJobWaits, work.Repo}, nil
}

// stopHold is the hold that a stop is sent under.
type stopHold struct {
	id  int64 // 0 without one, or while its wait is not over
	ask bool  // without one, and one may be asked for
	// look reads the jobs once more, and when that began. check judges them with
	// the runner lists, which are read after it, and adds the runners to c.
	look  func(ctx context.Context, client *github.Client) (began time.Time, read *holdRead, err error)
	check func(ctx context.Context, read *holdRead, p waitPicture, fresh map[string][]runnerNow, c *store.ScalerCheck) bool
}

// openHold is the hold under which the machine may be stopped now. Who owns the
// machine's runners puts it on; AgentSmith believes only what GitHub shows.
func (s *Server) openHold(ctx context.Context, machine string) (stopHold, error) {
	holds, err := s.Store.ScalerHolds(ctx)
	if err != nil {
		return stopHold{}, err
	}
	now, c := s.Now(), &s.scaler.holds
	if i := slices.IndexFunc(holds, func(h store.ScalerHold) bool { return h.MachineID == machine }); i >= 0 {
		h := holds[i]
		off, over, err := s.holdOver(ctx, h, now)
		if err != nil || !over {
			return stopHold{}, err
		}
		return stopHold{id: h.ID,
			look: func(ctx context.Context, client *github.Client) (time.Time, *holdRead, error) {
				return s.lookAtHolds(ctx, client, h.ID)
			},
			check: func(ctx context.Context, read *holdRead, p waitPicture, fresh map[string][]runnerNow, check *store.ScalerCheck) bool {
				return s.checkHold(ctx, h, off, read, p, fresh, check)
			}}, nil
	}
	ended, err := s.Store.EndedHolds(ctx, now.Add(-holdPause))
	if err != nil {
		return stopHold{}, err
	}
	set, err := s.Store.ScalerSettings(ctx)
	if err != nil {
		return stopHold{}, err
	}
	_, left := ended[machine]
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case left || c.paused(machine, s.Now()):
		return stopHold{}, nil
	case len(holds) >= set.MaxHeld: // it keeps its turn, and nothing is asked in vain
		s.refuseHold(machine, holdWhy{holdEnough, ""})
		return stopHold{}, nil
	}
	return stopHold{ask: true}, nil
}

// holdsPaused are the machines, other than the held ones, for which no hold can be
// asked for now: it was refused or one ended a short time ago, or one is not closed
// (openHold).
func (s *Server) holdsPaused(ctx context.Context, now time.Time, held, open map[string]bool) (map[string]bool, error) {
	ended, err := s.Store.EndedHolds(ctx, now.Add(-holdPause))
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for id := range open {
		out[id] = !held[id]
	}
	for id := range ended {
		out[id] = !held[id]
	}
	c := &s.scaler.holds
	c.mu.Lock()
	defer c.mu.Unlock()
	now = s.Now() // one can have been refused since the decision began
	for id := range c.refused {
		if c.paused(id, now) {
			out[id] = !held[id]
		}
	}
	return out, nil
}

// paused: the machine was refused a short time ago, for what a while can change. One
// that only found no place is not: another one would get the next. Under mu.
func (c *holdState) paused(machine string, now time.Time) bool {
	r, ok := c.refused[machine]
	age := now.Sub(r.at)
	return ok && age >= 0 && age < refusedPause && !slices.Contains(allReasons, r.why.Why)
}

// refuseHold notes why the machine is not held. Under mu.
func (s *Server) refuseHold(machine string, why holdWhy) {
	c := &s.scaler.holds
	if last := c.refused[machine]; last.why != why || s.Now().Sub(last.at) >= holdShown { // not every minute
		s.Log.Info("a machine can't be held before its stop", "machine_id", machine, "why", why.Why, "detail", why.Detail)
	}
	c.refused[machine] = holdRefused{s.Now(), why}
}

// withdraw ends the request for a hold of the machine, and what is still being
// checked for one, until the next decision. Under mu.
func (c *holdState) withdraw(machine string) {
	delete(c.want, machine)
	delete(c.due, machine)
}

// holdTried is how stops of a machine failed.
type holdTried struct {
	at    time.Time // the last time
	times int       // in a row, without a hold between them
	slow  bool      // one was held for it, or sent
	alone bool      // the read for it and others was cut (nextToHold)
	other time.Time // when a hold last came to nothing for what GitHub or the server did (stopHeldUp)
}

// Why a stop comes to nothing without anything being wrong with the machine. A
// machine is not tried later for the first ones, nor for its place in a full row.
var (
	allReasons  = []string{holdEnough, holdSwitchedOff, holdQueueSlow}
	workReasons = []string{holdJobWaits, holdApproval, holdJobEnded, holdRunDeleted, holdRunnerBusy}
	elsewhere   = []string{holdStopped, holdClockBack, refusedLogin, scaler.MinOn, scaler.LastOn, scaler.HistoryUnknown}
	// upElsewhere are why a hold got no further because GitHub could not be read, or
	// for something with the server.
	upElsewhere = []string{holdReadFailed, holdTooSlow, holdReadGap, holdClockBack, holdRestarted, refusedTooMuch}
	// lastReasons stay until somebody changes something, and each costs a read.
	lastReasons = []string{holdRepoRunner, holdOwnLabels, holdGroupOpen, holdNotWatched, holdTooBig, scaler.NoJobLabels, scaler.HeldAlready}
	// ownReasons are why a decision drops a stop for what the machine itself is like.
	ownReasons = []string{scaler.BusyUnknown, scaler.PowerUnknown, scaler.OffersUnknown, scaler.Draining, scaler.Reserved, scaler.Held}
)

// stopTried notes that a stop of the machine came to nothing, unless that was not
// about the machine. slow: a hold or the stop itself did. That costs a quarter of an
// hour and counts at once, but not when work came. A quick refusal counts from the
// second in a row (triedFor): a job or a failed read can come at any moment. One
// for lastReasons counts like a slow failure: many such machines would otherwise be
// first again before each had its turn.
func (s *Server) stopTried(machine string, why holdWhy, slow bool) {
	c := &s.scaler.holds
	c.mu.Lock()
	defer c.mu.Unlock()
	s.noteTried(machine, why, slow, false)
}

// noteTried is stopTried under mu. cut: the read for it did not get to everything.
func (s *Server) noteTried(machine string, why holdWhy, slow, cut bool) {
	if slices.Contains(allReasons, why.Why) || slices.Contains(elsewhere, why.Why) || slow && slices.Contains(workReasons, why.Why) ||
		why.Why == holdNotWanted && !slices.Contains(ownReasons, why.Detail) || azureOut(why) {
		return
	}
	c := &s.scaler.holds
	t := c.tried[machine]
	t.at, t.times = s.Now(), t.times+1
	t.slow = t.slow || slow || slices.Contains(lastReasons, why.Why)
	t.alone = t.alone || cut
	c.tried[machine] = t
}

// azureOut: Azure, or the server's access to it, failed for every machine alike.
func azureOut(why holdWhy) bool {
	return (why.Why == refusedAzure || why.Why == guardUnreadable) && slices.Contains([]string{"", azureCredential, azureUnavailable, azureRateLimited}, why.Detail)
}

// stopHeldUp notes a hold that came to nothing for upElsewhere. The first in turnsKept
// does not count for whose turn it is. The next does: it may be about this machine
// after all, such as a repository that can't always be read, and the others wait.
func (s *Server) stopHeldUp(machine string) {
	c := &s.scaler.holds
	c.mu.Lock()
	defer c.mu.Unlock()
	now, t := s.Now(), c.tried[machine]
	if !t.other.IsZero() && now.Sub(t.other) < turnsKept {
		t.at, t.times, t.slow = now, t.times+1, true
	}
	t.other = now
	c.tried[machine] = t
}

// holdTurns says for which machines a hold is asked for, and when a stop of each
// last failed (triedFor).
func (s *Server) holdTurns() (asked map[string]bool, tried map[string]holdTried) {
	c := &s.scaler.holds
	c.mu.Lock()
	defer c.mu.Unlock()
	now := s.Now() // what came since the decision began counts too
	asked = map[string]bool{}
	for id, w := range c.want {
		age := now.Sub(w.at)
		asked[id] = age >= 0 && age <= holdWantFor
	}
	for id, t := range c.tried {
		if t.at.After(now) { // the clock was set back
			t.at = now
			c.tried[id] = t
		}
	}
	return asked, maps.Clone(c.tried)
}

// triedFor is when a stop of m last failed, by t, as long as that counts for whose
// turn it is. Quick refusals do for quickKept, or until the machine has worked: each
// takes a minute, and the others only have to get their turn.
// After a slow failure both have to be over: each can take a quarter of an hour, so
// for those that stay idle no time is long enough for every other one to get its turn.
func (s *Server) triedFor(m scaler.Machine, t holdTried) time.Time {
	if t.times == 0 {
		return time.Time{}
	}
	age, worked := s.Now().Sub(t.at), m.Busy == scaler.Working || m.IdleFrom.After(t.at)
	if age >= turnsKept && worked || !t.slow && (age >= quickKept || worked) {
		c := &s.scaler.holds
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.tried[m.ID] == t {
			delete(c.tried, m.ID)
		}
		return time.Time{}
	}
	if !t.slow && t.times < 2 {
		return time.Time{}
	}
	return t.at
}

// stopsDue notes which machines d wants to stop, and in which order. A request for
// a hold of another one ends, also while it is still being checked (wantHold). Of a
// decision that had not read all it needs only the stops count.
func (s *Server) stopsDue(d scaler.Decision, complete bool) {
	c := &s.scaler.holds
	c.mu.Lock()
	defer c.mu.Unlock()
	due := map[string]int{}
	for _, a := range d.Actions {
		if a.Stop {
			due[a.Machine] = len(due)
		}
	}
	if !complete {
		n := len(due)
		for id, i := range c.due {
			if _, ok := due[id]; !ok {
				due[id] = n + i
			}
		}
	}
	c.due = due
	maps.DeleteFunc(c.want, func(id string, _ holdWanted) bool { return !c.isDue(id) })
}

// isDue: the last decision wants to stop the machine. Under mu.
func (c *holdState) isDue(machine string) bool {
	_, ok := c.due[machine]
	return ok
}

// wantHold is that the machine has no hold and nothing else speaks against its stop.
// The checks take a while: a newer decision can want something else by now, or an
// earlier request was refused.
func (s *Server) wantHold(machine string, w holdWanted) {
	c := &s.scaler.holds
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.isDue(machine) || c.paused(machine, s.Now()) {
		return
	}
	w.at = s.Now()
	c.want[machine] = w
}

// holdOver: the wait of h is over, which began at off, and the machine's agent
// shows every runner idle since.
func (s *Server) holdOver(ctx context.Context, h store.ScalerHold, now time.Time) (off time.Time, over bool, err error) {
	c := &s.scaler.holds
	c.mu.Lock()
	w := c.watch[h.ID]
	if h.Phase == store.HoldWanted && w != nil && w.over(now) && w.block.Why == "" {
		off, over = w.off, true
	}
	c.mu.Unlock()
	if !over {
		return off, false, nil
	}
	over, err = s.agentIdle(ctx, h.MachineID, off.Add(scaler.StopHoldWait))
	c.mu.Lock()
	w.unclear = !over
	c.mu.Unlock()
	return off, over, err
}

// agentIdle: the machine's own agent shows that no runner has a job, by a look at
// them after since. A runner that it can't see into has one for all we know. A
// list that is current is at most store.OnlineAfter old.
func (s *Server) agentIdle(ctx context.Context, machine string, since time.Time) (bool, error) {
	now := s.Now()
	list, runners, err := s.Store.RunnerList(ctx, machine, now)
	if err != nil || !list.Current || list.AsOf == nil || list.AsOf.Add(-holdScanLag).Before(since) {
		return false, err
	}
	idle, err := s.Store.RunnerIdleSince(ctx, now)
	if err != nil {
		return false, err
	}
	for _, r := range runners { // idle lacks those that are busy, down or not known
		if _, ok := idle[[2]string{machine, r.RootHash}]; !ok && !r.StoppedOnPurpose() {
			return false, nil
		}
	}
	return len(runners) > 0, nil
}

// holdLook is the last read of the jobs before a stop, for every hold whose wait
// was over when it began.
type holdLook struct {
	began time.Time
	holds map[int64]bool
	done  chan struct{}
	read  *holdRead
}

// lookAtHolds reads once more, or shares a read that began when the wait of this
// hold was over too. Nothing of it comes from a cache. nil: the hold is not proven
// any more.
func (s *Server) lookAtHolds(ctx context.Context, client *github.Client, id int64) (time.Time, *holdRead, error) {
	c := &s.scaler.holds
	c.mu.Lock()
	now := s.Now()
	if w := c.watch[id]; w == nil || !w.over(now) {
		c.mu.Unlock()
		return now, nil, nil
	}
	l := c.look
	if l == nil || !l.holds[id] || now.Before(l.began) || now.Sub(l.began) > holdLookShare {
		l = &holdLook{began: now, holds: map[int64]bool{}, done: make(chan struct{})}
		for id, w := range c.watch {
			l.holds[id] = w.over(now)
		}
		c.look = l
		own, before := *client, c.runs
		own.ETags = nil
		s.scaler.actMu.Lock()
		base := s.scaler.base // no one machine's: others wait for it too
		s.scaler.actMu.Unlock()
		s.goBackground(func() {
			defer close(l.done)
			ctx, cancel := context.WithTimeout(base, s.scaler.lookTime)
			defer cancel()
			machines, _, _, err := s.heldMachines(ctx)
			if err != nil {
				s.Log.Warn("the holds could not be read before a stop", "err", err)
				return
			}
			machines = slices.DeleteFunc(machines, func(m heldMachine) bool { return !l.holds[m.ID] })
			l.read = s.readHolds(ctx, &own, 4, machines, before)
		})
	}
	c.mu.Unlock()
	select {
	case <-l.done:
	case <-ctx.Done():
		return now, nil, ctx.Err()
	}
	if l.read == nil {
		return now, nil, errors.New("the holds could not be read")
	}
	return l.read.jobsBegan, l.read, nil
}

// checkHold judges the last read with the runner lists that were read after it.
// Whatever speaks against the stop is noted: a machine that must not be stopped
// is let go at once.
func (s *Server) checkHold(ctx context.Context, h store.ScalerHold, off time.Time, read *holdRead, p waitPicture, fresh map[string][]runnerNow, check *store.ScalerCheck) bool {
	settings, err := s.Store.Settings(ctx)
	if err != nil || read == nil {
		return false
	}
	look := *read
	look.runners = fresh
	m := heldMachine{ScalerHold: h}
	for _, x := range p.machines {
		if x.row.ID == h.MachineID {
			m.agent = x.runners
		}
	}
	v := m.judge(&look, watchedRepos(settings))
	idle, err := s.agentIdle(ctx, h.MachineID, off.Add(scaler.StopHoldWait))
	if err != nil {
		return false
	}
	if v.end.Why != "" {
		if err := s.endHold(ctx, &h, v.end); err != nil {
			s.Log.Warn("a hold could not be ended", "hold", h.ID, "err", err)
		}
		return false
	}
	c := &s.scaler.holds
	c.mu.Lock()
	defer c.mu.Unlock()
	w := c.watch[h.ID]
	if w == nil || !w.off.Equal(off) {
		return false // the wait began again meanwhile
	}
	switch { // it can only end the wait, never make it longer: a read for all may be under way
	case v.on.Why != "":
		w.restart(v.on)
	case w.admitsOthers(v):
		w.restart(holdWhy{holdReposChanged, ""})
	}
	w.block, w.unclear = v.block, !idle
	if w.off.IsZero() || w.block.Why != "" || w.unclear {
		return false
	}
	for _, l := range v.listeners {
		i := slices.IndexFunc(check.Listeners, func(x store.StopListener) bool { return x.Root == l.Root })
		if i < 0 {
			check.Listeners = append(check.Listeners, l)
			continue
		}
		x := &check.Listeners[i]
		x.Repos, x.Labels = slices.Concat(x.Repos, l.Repos), slices.Concat(x.Labels, l.Labels)
	}
	return true
}

func watchedRepos(settings api.Settings) map[string]bool {
	out := map[string]bool{}
	for _, repo := range store.CanonicalJobRepos(settings.WatchedRepos) {
		out[repo] = true
	}
	return out
}

// heldMachines are the machines whose hold is not over, and those that are to be
// held now, with what their agents report.
func (s *Server) heldMachines(ctx context.Context) (machines []heldMachine, settings api.Settings, now time.Time, err error) {
	if settings, err = s.Store.Settings(ctx); err != nil {
		return nil, settings, now, err
	}
	holds, err := s.Store.ScalerHolds(ctx)
	if err != nil {
		return nil, settings, now, err
	}
	c := &s.scaler.holds
	c.mu.Lock()
	now = s.Now() // not before a request that came meanwhile
	for id := range c.watch {
		if !slices.ContainsFunc(holds, func(h store.ScalerHold) bool { return h.ID == id }) {
			delete(c.watch, id)
		}
	}
	for _, h := range holds {
		if c.watch[h.ID] == nil {
			c.watch[h.ID] = &holdWatch{began: now, why: holdWhy{holdLabelsOn, ""}, again: holdWhy{holdRestarted, ""}, gone: map[string]time.Time{}}
		}
		delete(c.want, h.MachineID)
	}
	for id, w := range c.want {
		if age := now.Sub(w.at); age < 0 || age > holdWantFor {
			delete(c.want, id)
		}
	}
	// In the order of the decision, for the free places (nextToHold).
	for _, id := range slices.SortedFunc(maps.Keys(c.want), func(a, b string) int { return cmp.Or(cmp.Compare(c.due[a], c.due[b]), cmp.Compare(a, b)) }) {
		holds = append(holds, store.ScalerHold{MachineID: id, Since: now})
	}
	if len(holds) == 0 {
		c.runs = nil
	}
	c.mu.Unlock()
	if len(holds) == 0 {
		return nil, settings, now, nil
	}
	fleet, _, err := s.loadFleet(ctx, nil)
	if err != nil {
		return nil, settings, now, err
	}
	for _, h := range holds {
		m := heldMachine{ScalerHold: h}
		for _, x := range fleet {
			if x.row.ID == h.MachineID {
				m.agent = x.runners
			}
		}
		if m.ID == 0 {
			m.Roster = toHold(m.agent)
		}
		machines = append(machines, m)
	}
	return machines, settings, now, nil
}

// toHold are a machine's runners as its agent reports them, for the read that
// says their labels. One that is only guessed to be registered somewhere has no
// scope: another runner there can have its name.
func toHold(agent []routeRunner) (roster []scaler.Listener) {
	for _, a := range agent {
		l := scaler.Listener{Scope: a.scope, ID: a.githubID, Name: a.name}
		if a.hinted {
			l.Scope = ""
		}
		roster = append(roster, l)
	}
	return roster
}

// holdLoop looks after the holds.
func (s *Server) holdLoop(ctx context.Context) {
	tick := time.NewTicker(holdTick)
	defer tick.Stop()
	for {
		if err := s.followHolds(ctx); err != nil && ctx.Err() == nil {
			s.Log.Warn("the holds before a stop could not be looked after", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// followHolds lets go what is not to be stopped any more, reads GitHub for the
// other holds, and asks for a decision when the wait of one is over.
func (s *Server) followHolds(ctx context.Context) error {
	machines, settings, now, err := s.heldMachines(ctx)
	if err != nil || len(machines) == 0 {
		return err
	}
	slow := s.queueInterval(ctx) > store.QueueStaleAfter
	var read, asks []heldMachine
	for _, m := range machines {
		var why holdWhy
		switch {
		case m.Phase == store.HoldRelease:
		case m.Phase == store.HoldSent: // ReleaseHold knows whether it is over
			why = holdWhy{holdStopped, ""}
		case !stopsReally(settings.Scaler, m.MachineID):
			why = holdWhy{holdSwitchedOff, ""}
		case slow:
			why = holdWhy{holdQueueSlow, ""}
		case m.ID == 0 && m.ofRepo() != "": // known without a read
			why = holdWhy{holdRepoRunner, m.ofRepo()}
		case m.ID != 0 && now.Sub(m.Since) >= store.HoldSendFor:
			why = holdWhy{holdTooLong, s.heldUp(m.ID, now).Why}
		case m.ID != 0 && store.Ahead(m.Since, now):
			why = holdWhy{holdClockBack, ""}
		}
		if why.Why != "" && m.ID == 0 {
			s.cantHold(m.MachineID, why, false)
			continue
		}
		if why.Why != "" {
			if err := s.endHold(ctx, &m.ScalerHold, why); err != nil {
				return err
			}
		}
		if m.ID == 0 {
			asks = append(asks, m)
			continue
		}
		read = append(read, m)
	}
	read = append(read, s.nextToHold(asks, read, settings.Scaler.MaxHeld-openHolds(machines))...)
	if err := s.readForHolds(ctx, read, watchedRepos(settings)); err != nil {
		return err
	}
	c := &s.scaler.holds
	for _, m := range read {
		if m.Phase != store.HoldWanted {
			continue
		}
		_, over, err := s.holdOver(ctx, m.ScalerHold, s.Now())
		if err != nil {
			return err
		}
		c.mu.Lock()
		if w := c.watch[m.ID]; w != nil && over && !w.woken {
			w.woken = true
			s.wakeScaler()
		}
		c.mu.Unlock()
	}
	return nil
}

// nextToHold are those of asks, in their order, for which GitHub is read now. No more
// than there are places: one read makes only so many requests, and those for which
// there is no place would use them up. If it was cut all the same, those it was not
// whole for are each read alone the next time, without a hold that waits for its
// proof. Nobody overtakes such a one: a wait is over after a quarter of an hour.
func (s *Server) nextToHold(asks, held []heldMachine, places int) (next []heldMachine) {
	c := &s.scaler.holds
	c.mu.Lock()
	defer c.mu.Unlock()
	busy := slices.ContainsFunc(held, func(m heldMachine) bool { return m.Phase == store.HoldWanted })
	for i, m := range asks {
		if len(next) >= places {
			for _, m := range asks[i:] {
				if s.refuseHold(m.MachineID, holdWhy{holdEnough, ""}); places <= 0 {
					delete(c.want, m.MachineID) // it is no longer before those that were not asked for
				}
			}
			break
		}
		alone := c.tried[m.MachineID].alone
		if alone && (busy || len(next) > 0) {
			break
		}
		if next = append(next, m); alone {
			break
		}
	}
	return next
}

// ofRepo is the first runner of the machine that belongs to a repository, "" for none.
func (m heldMachine) ofRepo() string {
	for _, l := range m.Roster {
		if strings.Contains(l.Scope, "/") {
			return l.Name
		}
	}
	return ""
}

// openHolds is how many of the machines have a hold that is not closed. Until
// then a machine is no capacity, or its labels may still be missing.
func openHolds(machines []heldMachine) (n int) {
	for _, m := range machines {
		if m.ID != 0 {
			n++
		}
	}
	return n
}

// dropHolds lets go the machines that d, a decision which had read all it needs,
// does not want to stop any more. First those for which a hold is only asked for:
// askHold looks at them again before and after it writes one down, so none slips
// through between the two. One from before the clock was set back ends for that
// (followHolds).
func (s *Server) dropHolds(ctx context.Context, d scaler.Decision) error {
	s.stopsDue(d, true)
	holds, err := s.Store.ScalerHolds(ctx)
	for _, h := range holds {
		if h.Phase != store.HoldWanted || store.Ahead(h.Since, s.Now()) || slices.ContainsFunc(d.Actions, func(a scaler.Action) bool { return a.Stop && a.Machine == h.MachineID }) {
			continue
		}
		why := holdWhy{holdNotWanted, ""}
		for _, r := range d.Refusals {
			if r.Stop && r.Machine == h.MachineID {
				why.Detail = r.Reason
			}
		}
		if why.Detail == "" { // most likely a job that needs it
			if work, e := s.storedWork(ctx, h, nil); work.Why != "" {
				why = work
			} else {
				err = errors.Join(err, e)
			}
		}
		err = errors.Join(err, s.endHold(ctx, &h, why))
	}
	return err
}

// stopsReally: the settings let the scaler stop the machine.
func stopsReally(set api.ScalerSettings, machine string) bool {
	return set.Mode != api.ScalerOff && set.StopEnabled && slices.ContainsFunc(set.Machines, func(m api.ScalerMachine) bool { return m.MachineID == machine })
}

// cantHold remembers why the machine is not held. It is asked for again later.
// cut as in noteTried.
func (s *Server) cantHold(machine string, why holdWhy, cut bool) {
	c := &s.scaler.holds
	c.mu.Lock()
	defer c.mu.Unlock()
	s.noteTried(machine, why, false, cut)
	c.withdraw(machine)
	s.refuseHold(machine, why)
}

// readForHolds reads GitHub once for all machines, not more often than every
// holdEvery, and acts on what it says of each.
func (s *Server) readForHolds(ctx context.Context, machines []heldMachine, watched map[string]bool) error {
	machines = slices.DeleteFunc(slices.Clone(machines), func(m heldMachine) bool { return m.Phase == store.HoldSent })
	c := &s.scaler.holds
	c.mu.Lock()
	age, before := s.Now().Sub(c.began), c.runs
	c.mu.Unlock()
	if len(machines) == 0 || age >= 0 && age < holdEvery {
		return nil
	}
	cred, ok, err := s.scalerCredential(ctx)
	if err != nil || !ok {
		return err // no read either: the waits begin again
	}
	client, err := s.newFastClient(cred, func(int) {})
	if err != nil {
		return err
	}
	readCtx, cancel := context.WithTimeout(ctx, holdReadTime)
	r := s.readHolds(readCtx, client, 2, machines, before)
	r.cut = readCtx.Err() != nil
	for _, why := range r.failed {
		r.cut = r.cut || why.Why == refusedTooMuch
	}
	cancel()
	r.waits = slices.ContainsFunc(machines, func(m heldMachine) bool { return m.Phase == store.HoldWanted })
	runs := map[string]map[int64]holdRun{}
	maps.Copy(runs, r.runs)
	for repo := range r.failed { // what it saw is judged, but the next read has to see it again
		if delete(runs, repo); before[repo] != nil {
			runs[repo] = before[repo]
		}
	}
	c.mu.Lock()
	c.began, c.runs = r.began, runs
	c.mu.Unlock()
	var errs []error
	for _, m := range machines {
		switch {
		case m.ID == 0:
			err = s.askHold(ctx, m, r, watched)
		case m.Phase == store.HoldRelease:
			err = s.closeHold(ctx, m, r)
		default:
			err = s.watchHold(ctx, m, r, watched)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

var (
	// errCantHold: the settings don't allow the hold any more.
	errCantHold = errors.New("the machine can't be held now")
	// errHoldOutdated: nobody wants it any more, or it has to be checked anew.
	errHoldOutdated = errors.New("the request for the hold is outdated")
)

// askHold asks for the hold of a machine that is due for a stop, with the labels
// that r shows, unless something speaks against the stop already. The settings
// can have changed during the read, and others may just have been held.
func (s *Server) askHold(ctx context.Context, m heldMachine, r *holdRead, watched map[string]bool) error {
	for i, l := range m.Roster {
		if n, ok := r.runner(l); ok {
			m.Roster[i].ID, m.Roster[i].Name, m.Roster[i].Labels = n.id, n.name, n.labels
		}
	}
	v := m.judge(r, watched)
	why := v.end
	if z := r.lookSize(m); z.tooBig() { // before what was not read for that (reposFor)
		why.set(holdTooBig, z.String())
	}
	why.set(v.on.Why, v.on.Detail)
	why.set(v.block.Why, v.block.Detail)
	if r.cut && r.waits { // the next reads would be cut too, and the wait of the other one never end
		why.set(refusedTooMuch, "")
	}
	c := &s.scaler.holds
	if why.Why != "" {
		s.cantHold(m.MachineID, why, r.cut && slices.Contains([]string{holdReadFailed, holdTooSlow, refusedTooMuch}, why.Why))
		return nil
	}
	var checked holdWanted
	h, err := s.Store.AskHold(ctx, m.MachineID, m.Roster, s.Now(), func(set api.ScalerSettings, open int) error {
		c.mu.Lock()
		w, wanted := c.want[m.MachineID]
		checked = w
		c.mu.Unlock()
		switch {
		case !stopsReally(set, m.MachineID):
			why = holdWhy{holdSwitchedOff, ""}
		case open >= set.MaxHeld:
			why = holdWhy{holdEnough, ""}
		case !wanted || w.outdated(set, m.MachineID, s.Now()):
			return errHoldOutdated
		default:
			return nil
		}
		return errCantHold
	})
	if errors.Is(err, errCantHold) {
		s.cantHold(m.MachineID, why, false)
		return nil
	}
	c.mu.Lock()
	if !errors.Is(err, errHoldOutdated) || c.want[m.MachineID] == checked { // not a newer one
		delete(c.want, m.MachineID)
	}
	due := c.isDue(m.MachineID)
	if err == nil {
		delete(c.refused, m.MachineID)
		t := c.tried[m.MachineID]
		if t.alone = false; !t.slow { // what was quickly refused before is over
			t = holdTried{other: t.other}
		}
		if c.tried[m.MachineID] = t; t == (holdTried{}) {
			delete(c.tried, m.MachineID)
		}
		c.watch[h.ID] = &holdWatch{began: h.PhaseAt, why: holdWhy{holdLabelsOn, ""}, gone: map[string]time.Time{}}
	}
	c.mu.Unlock()
	if errors.Is(err, errHoldOutdated) || errors.Is(err, store.ErrHoldOpen) || errors.Is(err, store.ErrHandsOff) {
		return nil // the next decision knows
	}
	if err != nil {
		return err
	}
	s.Log.Info("scaler hold asked for", "hold", h.ID, "machine_id", h.MachineID, "runners", len(h.Roster))
	if !due { // it was dropped or refused before the hold could be seen
		return s.endHold(ctx, &h, holdWhy{holdNotWanted, ""})
	}
	return nil
}

// watchHold adds a read to the wait of a hold, or ends the hold.
func (s *Server) watchHold(ctx context.Context, m heldMachine, r *holdRead, watched map[string]bool) error {
	v := m.judge(r, watched)
	if v.end.Why == "" { // what other reads stored counts too, as from before a restart
		var err error
		if v.end, err = s.storedWork(ctx, m.ScalerHold, v.listeners); err != nil {
			return err
		}
	}
	if v.end.Why != "" {
		return s.endHold(ctx, &m.ScalerHold, v.end)
	}
	c := &s.scaler.holds
	c.mu.Lock()
	defer c.mu.Unlock()
	c.watch[m.ID].saw(r, v)
	return nil
}

// closeHold closes a hold that ended once r shows every runner with the labels it
// had. One that GitHub no longer has is done after two reads in a row without it:
// a single one can miss it. r has to begin StopHoldSettle after the end at least:
// until then stop-hold can still come. When the end lies ahead, the clock was set
// back. Such a hold doesn't wait: the keeper takes no answer that has one.
func (s *Server) closeHold(ctx context.Context, m heldMachine, r *holdRead) error {
	c := &s.scaler.holds
	c.mu.Lock()
	gone, back := c.watch[m.ID].gone, true
	var names []string
	for _, l := range m.Roster {
		if _, read := r.runners[strings.ToLower(l.Scope)]; !read {
			back = false
			continue
		}
		key := strings.ToLower(l.Scope) + ":" + strconv.FormatInt(l.ID, 10)
		n, listed := r.runner(l)
		first, missed := gone[key]
		switch {
		case listed:
			delete(gone, key)
			back = back && hasBack(n.labels, l.Labels)
		case !missed || r.began.Before(first):
			gone[key], back = r.ended, false
		default:
			names = append(names, l.Name)
		}
	}
	c.mu.Unlock()
	if age := r.began.Sub(m.PhaseAt); !back || age >= 0 && age < scaler.StopHoldSettle {
		return nil
	}
	reason := readHoldReason(m.Reason)
	reason.Gone = names
	for _, name := range names {
		s.Log.Warn("a held runner is no longer registered at GitHub", "hold", m.ID, "machine_id", m.MachineID, "runner", name)
	}
	if err := s.Store.CloseHold(ctx, m.ID, s.Now(), reason.String()); err != nil {
		return err
	}
	s.Log.Info("scaler hold closed", "hold", m.ID, "machine_id", m.MachineID, "why", reason.Why)
	return nil
}

// hasBack: the runner has every label from before, and is not held.
func hasBack(now, before []string) bool {
	has := func(l string) bool {
		return slices.ContainsFunc(now, func(x string) bool { return strings.EqualFold(x, l) })
	}
	return !has(scaler.StopHoldLabel) && !slices.ContainsFunc(before, func(l string) bool { return !has(l) })
}

// waitsFor is what keeps the stop back at now, nothing while the time runs.
func (w *holdWatch) waitsFor(now time.Time) holdWhy {
	switch {
	case w.off.IsZero():
		return w.why
	case w.block.Why != "":
		return w.block
	case w.over(now) && w.unclear:
		return holdWhy{holdAgentUnclear, ""}
	}
	return holdWhy{}
}

// heldUp is what keeps the stop of a hold back or, while its time runs, why that
// began again. Why "" for neither.
func (s *Server) heldUp(id int64, now time.Time) holdWhy {
	c := &s.scaler.holds
	c.mu.Lock()
	defer c.mu.Unlock()
	if w := c.watch[id]; w != nil {
		return cmp.Or(w.waitsFor(now), w.again)
	}
	return holdWhy{}
}

// holdNotSet: nobody took the labels off for the hold, as the last read shows.
func (s *Server) holdNotSet(id int64) bool {
	c := &s.scaler.holds
	c.mu.Lock()
	defer c.mu.Unlock()
	w := c.watch[id]
	return w != nil && w.notSet()
}

// holdStatus is, by machine, what it waits for before its stop, why it was let
// go, or why it can't be held.
func (s *Server) holdStatus(ctx context.Context, now time.Time) (map[string]*api.ScalerHold, error) {
	holds, err := s.Store.ScalerHolds(ctx)
	if err != nil {
		return nil, err
	}
	ended, err := s.Store.EndedHolds(ctx, now.Add(-holdPause))
	if err != nil {
		return nil, err
	}
	out := map[string]*api.ScalerHold{}
	c := &s.scaler.holds
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, r := range c.refused {
		if age := now.Sub(r.at); age >= 0 && age < holdShown {
			out[id] = &api.ScalerHold{Phase: "refused", Since: r.at.UTC(), Why: r.why.Why, Detail: r.why.Detail}
		}
	}
	for id, h := range ended {
		out[id] = letGo(h)
	}
	for _, h := range holds {
		if h.Phase == store.HoldRelease {
			out[h.MachineID] = letGo(h) // it can be older
			continue
		}
		x := &api.ScalerHold{Phase: h.Phase, Since: h.PhaseAt}
		out[h.MachineID] = x
		w := c.watch[h.ID]
		if h.Phase != store.HoldWanted || w == nil {
			continue
		}
		why := w.waitsFor(now)
		x.WaitS = int64(scaler.StopHoldWait / time.Second)
		x.Why, x.Detail, x.Again, x.AgainDetail = why.Why, why.Detail, w.again.Why, w.again.Detail
		if !w.off.IsZero() {
			off := w.off.UTC()
			x.OffAt, x.OffS = &off, max(0, *secondsSince(now, off))
		}
	}
	return out, nil
}

// letGo is a hold that ended, for the dashboard.
func letGo(h store.ScalerHold) *api.ScalerHold {
	why, until := readHoldReason(h.Reason), h.PhaseAt.Add(holdPause)
	return &api.ScalerHold{Phase: h.Phase, Since: h.PhaseAt, Why: why.Why, Detail: why.Detail, Gone: why.Gone, Until: &until}
}
