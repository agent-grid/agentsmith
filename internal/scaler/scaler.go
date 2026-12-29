// Package scaler decides which machines of a fixed list to start and stop
// (SPEC.md §3.10). It knows only demand and capacity: what waits, what it
// requires, and what each machine offers. Where those come from, and what a
// requirement means, is the caller's. No I/O, and no clock of its own.
package scaler

import (
	"cmp"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

const (
	// StartTimeout is how long a real start may take before it has failed, and
	// how long demand waits for one in a dry run without an assumed start time.
	StartTimeout = 10 * time.Minute
	// WrongPoolStarts: work that a machine that is on would take, were it not
	// for its labels, may still start a machine. It is reported either way.
	// The one place that decides it.
	WrongPoolStarts = true
	// FailedHold keeps a machine that did not come on from being chosen again.
	FailedHold = time.Hour
	// LateOffline is how long GitHub may still show a runner online after its
	// machine went off.
	LateOffline = 5 * time.Minute
	// JustReady is how long work that became ready holds back every machine that
	// fits it: it may be handed out right now.
	JustReady = time.Minute
)

// Why a machine is not started or not stopped.
const (
	Stale          = "jobs_stale"     // the demand was not read recently: nothing is decided
	Held           = "held"           // someone holds the machine
	HandsOff       = "hands_off"      // the owner has not delegated this machine
	Reserved       = "reserved"       // kept for one kind of work
	WakeLabels     = "wake_labels"    // not a requirement that may start this machine
	RouteCovered   = "route_covered"  // a matching listener is free or on its way
	HoldOpen       = "hold_open"      // the hold before a stop of it is not closed: its labels may be missing
	Draining       = "draining"       // someone is taking it out of service
	BusyUnknown    = "busy_unknown"   // nobody can say that it is idle
	PowerUnknown   = "power_unknown"  // nobody can say that it is off
	OffersUnknown  = "offers_unknown" // what it offers could not be read
	PriceUnknown   = "price_unknown"
	StartFailed    = "start_failed" // it did not come on lately
	StopFailed     = "stop_failed"  // it did not go off lately
	NotIdle        = "not_idle"     // it works, or not idle for long enough
	WorkWaits      = "work_waits"   // it could take work that waits
	NotListed      = "not_listed"
	Stopping       = "stopping"   // it is being stopped: no capacity, and started only once it is off
	NoMachine      = "no_machine" // no listed machine that is off meets the requirement
	MaxOn          = "max_on"
	MaxUSD         = "max_usd"
	NoLimitSet     = "no_limit_set"    // no daily limit on the money
	SpendUnknown   = "spend_unknown"   // what the day cost so far has no upper bound; Detail names the machines
	MinOn          = "min_on"          // the set minimum for a requirement
	HistoryUnknown = "history_unknown" // what work asked for lately could not be read
	QueueNotRead   = "queue_not_read"  // jobs may wait that are not known of; Detail says why
	LastOn         = "last_on"         // the last one on for a requirement, and none could be started again
)

// Power is whether a machine is on. The zero value is not known.
type Power int

const (
	PowerNotKnown Power = iota
	On
	Off
)

// Busy is whether a machine works. The zero value is not known, and that always
// blocks a stop.
type Busy int

const (
	BusyNotKnown Busy = iota
	Working
	Idle
)

// Settings are the rules.
type Settings struct {
	// Starts and Stops are for real; without them a start never brings a machine
	// on and a stop never turns one off. Only with Starts can a machine that was
	// stopped come back.
	Starts, Stops bool
	Wait, Idle    time.Duration
	StartTime     time.Duration // assumed; 0: not known
	MaxOn, Step   int
	MaxUSDPerDay  float64        // 0: not set, and nothing is started
	MinOn         map[string]int // requirement → machines that stay on for it
}

// Demand is one piece of work that waits.
type Demand struct {
	ID       string
	Since    time.Time // when it became ready to be done
	Requires string
	// StopOnly: that it still waits is not confirmed, or what it requires is not
	// known. It starts nothing, but no machine that serves it is stopped.
	StopOnly bool
	// Held indicates a positive answer that the run cannot be assigned.
	// An earlier or failed read cannot make that claim.
	Held bool
	// Unknown: what it requires is not known. It then holds back one machine of
	// each Kind that might do.
	Unknown bool
}

// Slot does one piece of work at a time.
type Slot struct {
	Serves       map[string]bool // the requirements it meets for certain
	Near         map[string]bool // those it would meet but for its labels
	Kind         string          // slots of one kind offer the same
	Online       bool            // work would reach it now
	Free         bool            // as far as known it could take work now
	Disabled     bool            // positively stopped on purpose
	Offline      bool            // confirmed offline on a current registration list
	Gone         bool            // stopped or no longer registered, so never spare capacity
	Working      bool            // the list at ListAt says so
	AgentWorking bool            // a worker on this listener in the current agent report
	ListAt       time.Time       // when the list that says so was read
	AbsentAt     time.Time       // when a full list was read that no longer has it, zero for none
	JobAt        time.Time       // when the job it has in progress began, zero for none known
}

// Machine is the capacity of one machine. Machines that are not Listed only
// count for what they serve.
type Machine struct {
	ID        string
	Listed    bool
	Power     Power
	Busy      Busy
	BusyWhy   string        // for BusyNotKnown, and for PowerNotKnown
	IdleFrom  time.Time     // for Idle
	IdleFloor time.Duration // owner minimum, never shortens the pool wait
	HandsOff  bool          // no new action, including in the dry run
	OnFrom    time.Time     // since when it is seen on
	// UnknownFrom is since when its power is not known. OffAt is when it was last
	// seen off, while that power is not known and nothing says that it is on again.
	UnknownFrom, OffAt time.Time
	// StopMissed: that a stop is missed for it is recorded already.
	StopMissed bool
	// AgentAt is the last call of its agent, and OnlineAt the newest list that
	// has a runner of it online: what speaks for it being on (Input.Known).
	AgentAt, OnlineAt time.Time
	// ReportAt is its agent's last call that the server didn't refuse.
	ReportAt time.Time
	// AgentIdle is since when its agent alone shows it idle, whatever a list
	// says; zero when it does not.
	AgentIdle time.Time
	AgentBusy bool // its agent alone shows it at work
	Draining  bool
	// Leaving: its runners are held for a stop, or that stop was sent. It is no
	// capacity for anyone else, but what needs it still holds its own stop.
	Leaving bool
	// HoldOpen: a hold before a stop is not closed, also when it is over and the
	// labels are on their way back.
	HoldOpen bool
	// Asked: a hold for a stop is being asked for. Tried is when a stop of it last
	// failed for a reason of its own, zero when that doesn't count any more. Both
	// only say whose turn it is (stopTurns).
	Asked    bool
	Tried    time.Time
	Hold     string // what holds it, "" for nothing
	Reserved bool
	// CantStart and CantStop: why the last try was refused, until it is tried
	// again.
	CantStart, CantStop string
	// OffersUnknown: Slots leave out something that could not be read.
	OffersUnknown bool
	// RoomUnknown prevents a negative routing inference from incomplete
	// evidence. Lack of a proven match alone does not prove incompatibility.
	RoomUnknown bool
	// RoomServes: the waiting requirements it surely serves once on. Another
	// machine makes room only for one of them.
	RoomServes map[string]bool
	// WakeLabels nil leaves starts unrestricted. Otherwise Wake lists the
	// requirements authorized by those labels, in addition to normal fit.
	WakeLabels      []string
	Wake            map[string]bool
	Heartbeat       time.Time // latest accepted, current heartbeat on a restricted machine
	MissingListener bool      // an expected listener on a restricted machine is missing
	Slots           []Slot
	Covers          []string // what work asked for lately and this machine serves: it must stay possible
	USDPerHour      *float64 // nil: not known
}

// Known is what the cloud last said, or was asked, of a machine's power: Off
// when it said that it is off, Started when it was last asked to start it.
type Known struct{ Off, Started time.Time }

// After is m with what is known of its power. Nothing from before the last
// change counts: a machine that went off stays off, and one that was started is
// no capacity, until its agent or a later list says otherwise. pending: neither
// did yet. For LateOffline a list alone is not believed, but then the machine is
// not known to be off either.
func (m Machine) After(k Known) (out Machine, pending bool) {
	at, off := k.Off, true
	if k.Started.After(k.Off) {
		at, off = k.Started, false
	}
	if at.IsZero() {
		return m, false
	}
	m.Slots = slices.Clone(m.Slots)
	if m.AgentAt.After(at) {
		for i := range m.Slots {
			after := m.Slots[i].ListAt.After(at)
			m.Slots[i].Online, m.Slots[i].Working = m.Slots[i].Online && after, m.Slots[i].Working && after
		}
		return m, false
	}
	believed := func(list time.Time) bool {
		return list.After(at) && (k.Off.IsZero() || list.Sub(k.Off) > LateOffline)
	}
	for i := range m.Slots {
		if !believed(m.Slots[i].ListAt) {
			m.Slots[i].Online, m.Slots[i].Free, m.Slots[i].Working = false, false, false
		}
	}
	if believed(m.OnlineAt) {
		return m, false
	}
	switch {
	case off && !m.OnlineAt.After(at):
		m.Power, m.BusyWhy = Off, ""
	case m.Power == On:
		m.Power, m.BusyWhy = PowerNotKnown, ""
	}
	m.Busy, m.IdleFrom, m.AgentIdle = BusyNotKnown, time.Time{}, time.Time{}
	return m, true
}

func (m Machine) serves(req string) bool {
	return slices.ContainsFunc(m.Slots, func(s Slot) bool { return s.Serves[req] })
}

func (m Machine) MayWake(req string) bool {
	return m.WakeLabels == nil || m.Wake[req]
}

// serving: work for req would reach it now.
func (m Machine) serving(req string) bool {
	return !m.HandsOff && m.listening(req)
}

func (m Machine) listening(req string) bool {
	return m.Power == On && !m.Draining && slices.ContainsFunc(m.Slots, func(s Slot) bool { return s.Online && s.Serves[req] })
}

// Open is a start or stop decided earlier that is not over.
type Open struct {
	ID       int64
	Requires string // the route for which the machine was started
	Sent     time.Time
	Machine  string
	Stop     bool
	DryRun   bool
	At       time.Time
	Demand   []string  // what caused the start
	Takes    []string  // what the machine would have done of it
	Failed   bool      // it had no effect; kept for FailedHold
	Ended    time.Time // of a failed one: At can be hours before
	// Confirmed is when the cloud said that a real start worked. Until then
	// nothing here says that it failed.
	Confirmed time.Time
	// A single-request start cannot be settled by a runner sighting alone.
	PendingRequest, Released bool
	// Miss is evidence about this shared start's route, or zero if incomplete.
	Miss ListenerMiss
}

// ListenerMiss identifies the matching listeners and dates the observations
// from both sources. For multiple scopes even the oldest new read must be
// at least a minute after the newest one from the first observation.
type ListenerMiss struct {
	Report, Oldest, Newest time.Time
	Listeners              []string
	ObservedAt             time.Time
	Deferred               bool // a routine sync can preserve a first miss, never prove one
}

// RouteFacts is which listeners served a route when GitHub last listed them:
// machine → route → listener → served.
type RouteFacts map[string]map[string]map[string]bool

// Expired releases the demand, not the reservation for the machine. Only
// a confirmed start has a known outcome from which to count the deadline.
func (o Open) Expired(now time.Time) bool {
	// A released claim does not shorten a late confirmation's own clock.
	return !o.Stop && !o.DryRun && !o.Failed && !o.Confirmed.IsZero() && !now.Before(o.due())
}

// AwaitingListeners names shared starts that can still benefit from an
// early check. A disabled service can disappear even on a machine where
// all other listeners are online.
func (in Input) AwaitingListeners() map[string]bool {
	out := map[string]bool{}
	for _, o := range in.Open {
		if o.Stop || o.Failed || o.DryRun || o.Confirmed.IsZero() || o.Expired(in.Now) {
			continue
		}
		for _, m := range in.Machines {
			if m.ID == o.Machine && m.Listed && m.WakeLabels != nil && m.Power == On &&
				m.Heartbeat.After(o.Confirmed) {
				if _, came, _ := in.returned(m, o); !came {
					out[m.ID] = true
				}
			}
		}
	}
	return out
}

// ReleasedStarts has the jobs that the send transaction may pass over, by open
// row: those of a late start without a runner. Check once more for a runner
// returning meanwhile: the jobs it covers are not passed over.
func (in Input) ReleasedStarts() map[int64][]string {
	out := map[int64][]string{}
	for _, o := range in.Open {
		if !o.Expired(in.Now) && !o.Released {
			continue
		}
		var kept []string
		for _, m := range in.Machines {
			if m.Listed && m.ID == o.Machine {
				m, _ = m.After(in.Known[m.ID])
				kept = in.keeps(m, o)
			}
		}
		for _, id := range o.Takes {
			if !slices.Contains(kept, id) {
				out[o.ID] = append(out[o.ID], id)
			}
		}
	}
	return out
}

// keeps is the jobs that the late start o of machine m still covers while it is
// open: none before its runner is back.
func (in Input) keeps(m Machine, o Open) []string {
	covered, came, all := in.returned(m, o)
	switch {
	case m.Power != On || !came && !all:
		return nil
	case all:
		return o.Takes
	}
	return covered
}

// Late: a real start takes longer than it may. It is not over: the machine still
// counts as on, but no longer as capacity to come.
func (o Open) Late(now time.Time) bool {
	return !o.Stop && !o.DryRun && (o.Released || !now.Before(o.due()))
}

// due is when a real start is late.
func (o Open) due() time.Time {
	if o.Confirmed.After(o.At) {
		return o.Confirmed.Add(StartTimeout)
	}
	return o.At.Add(StartTimeout)
}

// How a start or stop ended.
const (
	EndOn      = "on"               // the machine came on, and work reaches it
	EndDone    = "done"             // closed without evidence of a runner for every job
	EndFailed  = "failed"           // the machine did not come on
	EndMissing = "listener_missing" // stored as failed with this reason
	EndOff     = "off"              // the machine went off
	EndWork    = "work"             // the machine worked again
	EndGone    = "gone"             // the cloud has no such machine any more
)

// ErrShort is the error of a start that ended on without a listener for each of
// its jobs: it covers only those it keeps.
const ErrShort = "listeners_short"

// End closes an Open.
type End struct {
	ID  int64
	How string
}

// Input is what one decision is made from. Demand is confirmed by its source;
// with Stale it is not recent, and nothing is decided.
type Input struct {
	// over has the starts that no longer wait for a job held for an approval
	// (Decide).
	over            []int64
	HandsOffVersion int64
	Now             time.Time
	Stale           bool
	Settings        Settings
	Demand          []Demand
	// Misses holds the first of consecutive complete observations, by action.
	Misses map[int64]ListenerMiss
	// Returned: by action, that a listener for its route was back since it was
	// sent, by an earlier decision.
	Returned map[int64]bool
	// Taken has the jobs that a runner took, by GitHub's own answer about each.
	Taken []Taken
	// Routes is kept with the decision for the next one; nothing is decided
	// from it directly.
	Routes RouteFacts
	// Woken names successful assignments and spent replacements.
	Woken map[string]bool
	// Replace maps a job that lost its listener to the machine it must not wake again.
	Replace map[string]string
	// HistoryUnknown: Covers may be short, so no machine is stopped.
	HistoryUnknown bool
	// Incomplete: something could not be read. What that holds back is said where
	// it is missing; here it only marks a decision that did not have everything.
	Incomplete bool
	// StopsHeld is why no machine is stopped although the queue is current
	// (store.QueueHoldsStops): jobs may wait that Demand lacks. "" for none.
	StopsHeld string
	Machines  []Machine
	Open      []Open
	Known     map[string]Known // by machine id
	Spend     Spend
	// DryRunUSD is what the starts of the dry run would have cost today, an
	// estimate. It counts against the limit, or a dry run would never reach it.
	DryRunUSD float64
}

// CanStart requires current demand with a known route past the wait limit.
func (in Input) CanStart(w Demand) bool {
	return w.ID != "" && !w.StopOnly && !w.Unknown && !w.Held && in.Now.Sub(w.Since) > in.Settings.Wait
}

// LongWait holds ordinary stops across the pool, even when a read
// failed to confirm a previously seen job. A known held run is exempt.
func (in Input) LongWait(w Demand) bool {
	return !w.Held && !w.Unknown && in.Now.Sub(w.Since) > in.Settings.Wait &&
		slices.ContainsFunc(in.Machines, func(m Machine) bool {
			return m.Listed && !m.HandsOff && m.WakeLabels == nil && m.serves(w.Requires)
		})
}

// ExcludedRoutes groups waiting work by eligible route. A peer outside
// this pool is still a way out if it is serving that route.
func (in Input) ExcludedRoutes() map[string][]string {
	if in.Stale || in.HandsOffVersion == 0 {
		return nil
	}
	out := map[string][]string{}
	seen := map[string]bool{}
	for _, w := range in.Demand {
		if !in.CanStart(w) || seen[w.Requires] {
			continue
		}
		seen[w.Requires] = true
		var excluded []string
		for _, m := range in.Machines {
			if !m.serves(w.Requires) {
				continue
			}
			// The owner can exclude power changes while a listener
			// still serves jobs. That exclusion is not why the job waits.
			if m.listening(w.Requires) || !m.HandsOff && m.Listed && m.MayWake(w.Requires) {
				excluded = nil
				break
			}
			if m.Listed && m.HandsOff && m.MayWake(w.Requires) {
				excluded = append(excluded, m.ID)
			}
		}
		for _, id := range excluded {
			out[id] = append(out[id], w.Requires)
		}
	}
	return out
}

// Action is one machine to start or stop. With Refused set to Held it is what
// would be done without the hold.
type Action struct {
	Machine    string
	Stop       bool
	Room       string // stop making room: binding limit, with the waiting job in Demand
	Refused    string
	Requires   string        // start: what the demand that waited longest requires
	Demand     []string      // start: all that waited over the limit for it
	Takes      []string      // start: what this machine would take of it
	Waited     time.Duration // start: the longest wait
	Idled      time.Duration // stop
	USDPerHour *float64
	Steps      []api.ScalerEstimate // start: one and two machines at a time
}

// Refusal is what was not done and why. Machine is "" where it is about none.
type Refusal struct {
	Machine  string `json:"machine_id,omitempty"`
	Stop     bool   `json:"stop,omitempty"`
	Reason   string `json:"reason"`
	Requires string `json:"requires,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// What a listed machine is, in State.State.
const (
	StateOff        = "off"
	StateStarting   = "starting"
	StateWouldStart = "would_start" // dry run: decided to start
	StateStopping   = "stopping"
	StateWouldStop  = "would_stop" // dry run: decided to stop
	StateIdle       = "idle"
	StateBusy       = "busy"
	StateDraining   = "draining"
	StateBusyOdd    = "busy_unknown"
	StatePowerOdd   = "power_unknown"
)

// Mismatch is work that waits while machines that are on have a free slot for it
// but for its labels.
type Mismatch struct {
	Requires string
	Demand   []string
	Machines []string
}

// State is one listed machine after the decision.
type State struct {
	Machine    string
	State      string
	Idled      time.Duration
	USDPerHour *float64
}

// Taken is a job that was no longer waiting for a runner at At, as it had one.
type Taken struct {
	Requires string
	At       time.Time
}

// Decision is what to do now.
type Decision struct {
	Stale    bool
	Actions  []Action
	Refusals []Refusal
	Ended    []End
	// Short has the jobs that a start which ended on still covers, when it lacks
	// a listener for others of its Takes.
	Short    map[int64][]string
	Misses   map[int64]ListenerMiss
	Returned map[int64]bool // for the next Input
	Mismatch []Mismatch
	States   []State
	On       int // listed machines on, or not known to be off
}

// Decide is the whole decision. An approval can take days, so a released start
// does not wait for one if that alone keeps its machine on. Whether it does
// depends on every other start and stop: such a start is over only in a decision
// that really stops its machine. They are tried in the order of the stops, so
// the dearer of two machines goes.
func Decide(in Input) Decision {
	out := decide(in)
	if in.Stale || !in.Settings.Stops {
		return out
	}
	open, order := slices.Clone(in.Open), stopOrder(in.Machines)
	at := func(o Open) int { return slices.IndexFunc(order, func(m Machine) bool { return m.ID == o.Machine }) }
	slices.SortStableFunc(open, func(a, b Open) int { return cmp.Compare(at(a), at(b)) })
	for _, o := range open {
		if o.Stop || o.Failed || !o.Released || out.ended(o.ID) ||
			!slices.ContainsFunc(in.Demand, func(w Demand) bool { return w.Held && slices.Contains(o.Takes, w.ID) }) {
			continue
		}
		next := in
		next.over = append(slices.Clone(in.over), o.ID)
		// One more that is over must not keep the machine of an earlier one on.
		if try := decide(next); !slices.ContainsFunc(in.Open, func(x Open) bool {
			return slices.Contains(next.over, x.ID) && !(try.ended(x.ID) && try.stops(x.Machine))
		}) {
			in, out = next, try
		}
	}
	return out
}

func (d Decision) ended(id int64) bool {
	return slices.ContainsFunc(d.Ended, func(e End) bool { return e.ID == id })
}

func (d Decision) stops(machine string) bool {
	return slices.ContainsFunc(d.Actions, func(a Action) bool { return a.Stop && a.Machine == machine })
}

func decide(in Input) Decision {
	d := newDecider(in)
	if in.Stale {
		d.out.Stale = true
	} else {
		d.start()
		d.stop()
		d.makeRoom()
	}
	d.states()
	return d.out
}

func newDecider(in Input) *decider {
	d := &decider{in: in, started: map[string]Open{}, stopped: map[string]bool{}, failed: map[string]bool{}, stopFailed: map[string]bool{}, stopping: map[string]bool{}}
	d.in.Machines = slices.Clone(in.Machines)
	for i, m := range d.in.Machines {
		d.in.Machines[i], _ = m.After(in.Known[m.ID])
	}
	d.settle()
	d.spend()
	d.hold()
	return d
}

// Recheck is why machine id may not be started for req, or stopped, right now;
// Reason "" when it may. in is read again right before the act; whether the
// demand behind a start still waits is the caller's to ask. An earlier try of
// the same act does not count.
func Recheck(in Input, id string, stop bool, req string) Refusal {
	in.Open = slices.DeleteFunc(slices.Clone(in.Open), func(o Open) bool { return o.Machine == id && o.Stop == stop && !o.Failed })
	d := newDecider(in)
	no := func(reason, detail string) Refusal {
		return Refusal{Machine: id, Stop: stop, Reason: reason, Requires: req, Detail: detail}
	}
	m, listed := d.machine(id)
	if !listed {
		return no(NotListed, "")
	}
	if in.Stale {
		return no(Stale, "")
	}
	if stop {
		if due, why := CantStop(m, in.Settings, in.Now); why != "" {
			return no(why, m.stopDetail(why))
		} else if !due {
			return no(NotIdle, "")
		}
		if why, what, detail := d.keep(m); why != "" {
			return Refusal{Machine: id, Stop: true, Reason: why, Requires: what, Detail: detail}
		}
		return Refusal{}
	}
	if d.noStart.Reason != "" {
		return d.noStart
	}
	if d.stopping[id] {
		return no(Stopping, "")
	}
	if why := d.cantStart(m, req); why != "" {
		return no(why, "")
	}
	if why := d.peerHold(m, req); why != "" {
		return no(why, "")
	}
	if m.Hold != "" {
		return no(Held, "")
	}
	if d.out.On >= in.Settings.MaxOn {
		return no(MaxOn, "")
	}
	if d.spent+d.hourly+*m.USDPerHour > in.Settings.MaxUSDPerDay {
		return no(MaxUSD, "")
	}
	return Refusal{}
}

type decider struct {
	in         Input
	out        Decision
	started    map[string]Open // machines being started, by id
	stopped    map[string]bool // machines that are being stopped, or would be off by now
	failed     map[string]bool
	stopFailed map[string]bool
	stopping   map[string]bool // of stopped, those really being stopped: on until that is confirmed
	hourly     float64         // what the machines on and being started cost an hour
	spent      float64         // an upper bound of what the day cost so far
	held       map[string]bool // machines kept for work that waits
	claims     map[string]bool // assignments still pending or settled successfully now
	noStart    Refusal         // why nothing at all is started; Reason "" when that is not so
	blocked    []blockedWake   // otherwise eligible starts refused solely for a cap
}

func (d *decider) machine(id string) (Machine, bool) {
	i := slices.IndexFunc(d.in.Machines, func(m Machine) bool { return m.Listed && m.ID == id })
	if i < 0 {
		return Machine{}, false
	}
	return d.in.Machines[i], true
}

// settle ends what is over. While the demand is stale nothing is known to be
// gone, so only what the machines say counts.
func (d *decider) settle() {
	d.claims = map[string]bool{}
	waits := map[string]bool{}
	for _, w := range d.in.Demand {
		waits[w.ID] = true
	}
	for _, o := range d.in.Open {
		m, listed := d.machine(o.Machine)
		how, late := "", o.Expired(d.in.Now)
		covered, came, all := d.in.returned(m, o)
		// The next list tells whether its listeners are still free.
		taken := d.in.mayBeTaken(m, o)
		wasBack := d.in.Returned[o.ID] || listed && m.Power == On && m.wasBack(o)
		// Its only replacement is spent: releasing it would not start another.
		for _, id := range o.Takes {
			if from := d.in.Replace[id]; from != "" && (from != o.Machine || d.in.Woken[id]) && !slices.Contains(covered, id) {
				covered = append(covered, id)
			}
		}
		// An old read can still list a job that a listener has by now. And only
		// the assignments of a released start limit each job to one alternative.
		unsure := d.in.Stale || slices.ContainsFunc(d.in.Demand, func(w Demand) bool {
			return (w.StopOnly && !w.Held || o.Released && !d.in.Woken[w.ID]) && slices.Contains(o.Takes, w.ID) && !slices.Contains(covered, w.ID) &&
				!(w.Held && slices.Contains(d.in.over, o.ID))
		})
		// Some of its listeners are back and others are not. Those that are keep
		// their jobs.
		endShort := func() string {
			if !slices.ContainsFunc(o.Takes, func(id string) bool { return waits[id] }) {
				return EndOn // no job is left that could run short
			}
			if d.out.Short == nil {
				d.out.Short = map[int64][]string{}
			}
			d.out.Short[o.ID] = append([]string{}, covered...)
			return EndOn
		}
		switch {
		case o.Failed:
			failed := d.failed
			if o.Stop {
				failed = d.stopFailed
			}
			failed[o.Machine] = failed[o.Machine] || d.in.Now.Sub(o.Ended) < FailedHold
			continue
		case o.DryRun && (o.Stop && d.in.Settings.Stops || !o.Stop && d.in.Settings.Starts):
			how = EndDone // decided before the real thing was switched on
		case o.Stop && !o.DryRun:
			// Whoever stops it says when it is over.
			d.stopped[o.Machine], d.stopping[o.Machine] = true, true
		case !o.Stop && !o.DryRun:
			// Keep following an unconfirmed call or a silent machine.
			// A confirmed running machine can fail to provide a listener.
			switch {
			case o.PendingRequest:
			// Only the request follower can settle the cloud operation.
			case !listed && o.Expired(d.in.Now):
				how = EndDone
			case !listed || m.Power != On || taken:
			case all:
				how = EndOn
			case m.WakeLabels != nil && !o.Confirmed.IsZero() && d.missing(o):
				how, d.failed[o.Machine] = EndMissing, true
			case late && !slices.ContainsFunc(m.Slots, func(s Slot) bool {
				return s.ListAt.Before(o.due()) && (d.in.Stale || s.AbsentAt.Before(o.due()))
			}):
				switch {
				// One whose jobs were released already keeps none open for a
				// runner that is gone again: each has its one alternative.
				case !came && (!wasBack || o.Released):
					how, d.failed[o.Machine] = EndFailed, true
				case !unsure:
					how = endShort()
				}
			}
		case listed && (m.HandsOff || o.Stop && m.IdleFloor > d.in.Settings.Idle && (m.IdleFrom.IsZero() || d.in.Now.Sub(m.IdleFrom) < m.IdleFloor)):
			how = EndDone // obsolete preview, never a real action
		case o.Stop && listed && m.Power == Off:
			how = EndOff
		case o.Stop && listed && (m.Busy == Working || m.Busy == Idle && m.IdleFrom.After(o.At)):
			how = EndWork
		case !listed:
			how = EndDone
		case o.Stop:
			d.stopped[o.Machine] = true
		case m.Power == On:
			// On is not enough: until work reaches it, or it is late, the start
			// still covers its demand. It can be long ago when someone turns the
			// machine on: the time counts from then.
			since := o.At
			if m.OnFrom.After(since) {
				since = m.OnFrom
			}
			switch {
			case taken:
			case all:
				how = EndOn
			case d.in.Now.Sub(since) < StartTimeout:
			case !came && !wasBack:
				how = EndFailed
			case !unsure:
				how = endShort()
			}
		case !d.in.Stale && d.in.Now.Sub(o.At) >= d.window()+m.IdleWait(d.in.Settings) && !slices.ContainsFunc(o.Takes, func(id string) bool { return waits[id] }):
			how = EndDone
		}
		// A late request with an unknown outcome still owns its jobs.
		// Include successes here until they enter the stored history.
		if !o.Stop && (how == EndOn || how == "") {
			claimed := o.Takes
			if _, ok := d.out.Short[o.ID]; ok {
				claimed = covered
			} else if how == "" && (late || o.Released) {
				claimed = d.in.keeps(m, o)
			}
			for _, id := range claimed {
				d.claims[id] = true
			}
		}
		if how != "" {
			d.out.Ended = append(d.out.Ended, End{o.ID, how})
		} else if !o.Stop {
			d.started[o.Machine] = o
			if wasBack {
				if d.out.Returned == nil {
					d.out.Returned = map[int64]bool{}
				}
				d.out.Returned[o.ID] = true
			}
		}
	}
	for _, m := range d.in.Machines {
		if m.Listed && (m.Power != Off || d.started[m.ID].Machine != "" || d.stopping[m.ID]) {
			d.out.On++
			if m.USDPerHour != nil {
				d.hourly += *m.USDPerHour
			}
		}
	}
}

// Only the final observation of a decision is saved. Recomputing while
// refreshing the queue cannot turn one observation into two.
func (d *decider) missing(o Open) bool {
	cur := o.Miss
	now := cmp.Or(cur.ObservedAt, d.in.Now)
	if d.in.Stale || !cur.Report.After(o.Confirmed) || !cur.Oldest.After(o.Confirmed) ||
		cur.Report.After(now) || cur.Newest.After(now) || len(cur.Listeners) == 0 {
		return false
	}
	prev := d.in.Misses[o.ID]
	if !slices.Equal(cur.Listeners, prev.Listeners) || cur.Report.Before(prev.Report) || cur.Oldest.Before(prev.Oldest) {
		if cur.Deferred {
			return false
		}
		prev = cur
	}
	if !cur.Deferred && cur.Report.Sub(prev.Report) >= time.Minute && cur.Oldest.Sub(prev.Newest) >= time.Minute {
		return true
	}
	if d.out.Misses == nil {
		d.out.Misses = make(map[int64]ListenerMiss)
	}
	d.out.Misses[o.ID] = prev
	return false
}

// returned is what became of the jobs that o was sent for, on its machine m.
// Each one that still waits needs a listener of its own that is back and could
// take it now: one at work, even on another of these jobs, says nothing of the
// next. covered has those, and the jobs that left the queue. came: a listener
// for the start's own route is back, or one for a job that waits. all: nothing
// more is expected. The route survives job reassignment and restarts.
func (in Input) returned(m Machine, o Open) (covered []string, came, all bool) {
	after := cmp.Or(o.Sent, o.At)
	back := func(req string) bool {
		return slices.ContainsFunc(m.Slots, func(s Slot) bool { return (req == "" || s.Serves[req]) && m.back(s, after) })
	}
	free, waiting := in.freeFor(m, o)
	got := match(free, waiting)
	for _, id := range o.Takes {
		if got[id] || !slices.ContainsFunc(waiting, func(w Demand) bool { return w.ID == id }) {
			covered = append(covered, id)
		}
	}
	came = back(o.Requires)
	all = came
	if m.WakeLabels == nil {
		came = came || len(got) > 0
		all = len(waiting) > 0 || m.AgentBusy || back("") || o.DryRun && m.Busy == Working
	}
	return covered, came, all && len(got) == len(waiting)
}

// freeFor is the listeners of m that are back since o was sent and free, and the
// jobs of o that still wait.
func (in Input) freeFor(m Machine, o Open) (free []Slot, waiting []Demand) {
	after := cmp.Or(o.Sent, o.At)
	for _, s := range m.Slots {
		if s.Online && !s.Working && !s.AgentWorking && !s.JobAt.After(after) && m.back(s, after) {
			free = append(free, s)
		}
	}
	for _, w := range in.Demand {
		if slices.Contains(o.Takes, w.ID) {
			waiting = append(waiting, w)
		}
	}
	// GitHub hands out the oldest first, more or less.
	slices.SortStableFunc(waiting, func(a, b Demand) int { return cmp.Or(a.Since.Compare(b.Since), cmp.Compare(a.ID, b.ID)) })
	return free, waiting
}

// mayBeTaken: a job of o counts on a listener that is free by a list from before
// GitHub said that a runner took another job, and that may be this one.
func (in Input) mayBeTaken(m Machine, o Open) bool {
	free, waiting := in.freeFor(m, o)
	sure := slices.DeleteFunc(slices.Clone(free), func(s Slot) bool {
		return slices.ContainsFunc(in.Taken, func(t Taken) bool { return s.Serves[t.Requires] && !s.ListAt.After(t.At) })
	})
	return len(sure) < len(free) && len(match(sure, waiting)) < len(match(free, waiting))
}

// wasBack: a list from after o was sent has a listener for its route.
func (m Machine) wasBack(o Open) bool {
	after := cmp.Or(o.Sent, o.At)
	return slices.ContainsFunc(m.Slots, func(s Slot) bool { return s.Serves[o.Requires] && s.ListAt.After(after) && m.back(s, after) })
}

// WasBack: a list from after the start o was sent has a listener for its route
// back, on its machine.
func (in Input) WasBack(o Open) bool {
	return slices.ContainsFunc(in.Machines, func(m Machine) bool {
		m, _ = m.After(in.Known[m.ID])
		return m.Listed && m.ID == o.Machine && m.Power == On && m.wasBack(o)
	})
}

// Back: the listener that start id was made for is or was back, whether or not
// each of its jobs has one.
func (in Input) Back(id int64) bool {
	return slices.ContainsFunc(in.Open, func(o Open) bool {
		return o.ID == id && slices.ContainsFunc(in.Machines, func(m Machine) bool {
			_, came, _ := in.returned(m, o)
			return m.ID == o.Machine && (came || in.Returned[id])
		})
	})
}

// back: s is a listener that was seen after the start at after.
func (m Machine) back(s Slot, after time.Time) bool {
	if m.WakeLabels != nil {
		return m.Heartbeat.After(after) && s.Online && s.ListAt.After(after)
	}
	return s.Online || s.Working || s.AgentWorking
}

// match gives as many jobs as possible a slot of their own. A job that has one
// can move to another slot, but never loses it to a job further on in the list.
func match(slots []Slot, jobs []Demand) map[string]bool {
	holder := make([]int, len(slots))
	for i := range holder {
		holder[i] = -1
	}
	var place func(j int, tried []bool) bool
	place = func(j int, tried []bool) bool {
		for i, s := range slots {
			if tried[i] || !s.Serves[jobs[j].Requires] {
				continue
			}
			tried[i] = true
			if holder[i] < 0 || place(holder[i], tried) {
				holder[i] = j
				return true
			}
		}
		return false
	}
	got := map[string]bool{}
	for j, w := range jobs {
		if place(j, make([]bool, len(slots))) {
			got[w.ID] = true
		}
	}
	return got
}

// window is how long demand waits for a machine being started.
func (d *decider) window() time.Duration {
	if !d.in.Settings.Starts && d.in.Settings.StartTime > 0 {
		return d.in.Settings.StartTime
	}
	return StartTimeout
}

// spare is a slot that can take one more piece of work.
type spare struct {
	Slot
	used bool
}

func take(slots []*spare, req string) bool {
	for _, s := range slots {
		if !s.used && s.Serves[req] {
			s.used = true
			return true
		}
	}
	return false
}

func (d *decider) refuse(r Refusal) {
	if !slices.Contains(d.out.Refusals, r) {
		d.out.Refusals = append(d.out.Refusals, r)
	}
}

func (d *decider) start() {
	set := d.in.Settings
	covered := d.claims
	var free []*spare
	for _, m := range d.in.Machines {
		if m.HandsOff {
			continue
		}
		if o, ok := d.started[m.ID]; ok && m.Listed {
			if o.Late(d.in.Now) {
				continue
			}
			// A count alone loses which slots are spoken for when they
			// serve different labels. Replay the assignments still waiting.
			free = append(free, d.pendingSlots(m, o)...)
			continue
		}
		for _, s := range m.Slots {
			if m.Power == On && !m.Draining && !m.Leaving && s.Free && !s.Gone && !d.stopping[m.ID] {
				free = append(free, &spare{Slot: s})
			}
		}
	}
	var need []Demand
	for _, w := range d.in.Demand {
		if d.in.CanStart(w) && !covered[w.ID] && !d.in.Woken[w.ID] {
			need = append(need, w)
			covered[w.ID] = true
		}
	}
	slices.SortStableFunc(need, func(a, b Demand) int { return cmp.Or(a.Since.Compare(b.Since), cmp.Compare(a.ID, b.ID)) })
	// No speculative spare (online or still coming up) vetoes an
	// ordinary wake after the wait limit. The caller checks the job
	// directly. Shared routes retain their stricter spare rule.
	need = slices.DeleteFunc(need, func(w Demand) bool {
		ordinary := slices.ContainsFunc(d.in.Machines, func(m Machine) bool {
			return m.Listed && !m.HandsOff && m.ID != d.in.Replace[w.ID] && m.WakeLabels == nil && m.Power != On && d.started[m.ID].Machine == "" && m.serves(w.Requires)
		})
		return !ordinary && take(free, w.Requires)
	})
	near := d.mismatch()
	if !WrongPoolStarts {
		need = slices.DeleteFunc(need, func(w Demand) bool { return near[w.Requires] })
	}
	// The step is one ceiling across all requirements in this decision.
	for len(need) > 0 && len(d.out.Actions) < set.Step {
		need = d.trigger(need, set.Step-len(d.out.Actions))
	}
}

// mismatch reports the demand over the limit that no free slot takes, but that
// one would if it were not for its labels, and returns those requirements. That
// a machine is being started for it makes no difference.
func (d *decider) mismatch() map[string]bool {
	var free []*spare
	for _, m := range d.in.Machines {
		for _, s := range m.Slots {
			if m.Power == On && !m.HandsOff && !m.Draining && !m.Leaving && s.Free && !d.stopping[m.ID] {
				free = append(free, &spare{Slot: s})
			}
		}
	}
	near := map[string]bool{}
	at := map[string]int{} // requirement → in d.out.Mismatch
	for _, w := range d.in.Demand {
		if !d.in.CanStart(w) || take(free, w.Requires) {
			continue
		}
		if i, seen := at[w.Requires]; seen {
			d.out.Mismatch[i].Demand = append(d.out.Mismatch[i].Demand, w.ID)
			continue
		}
		mm := Mismatch{Requires: w.Requires, Demand: []string{w.ID}}
		for _, m := range d.in.Machines {
			if m.ID != "" && m.Power == On && !m.HandsOff && !m.Draining && !m.Leaving && !d.stopping[m.ID] && slices.ContainsFunc(m.Slots, func(s Slot) bool { return s.Free && s.Near[w.Requires] }) {
				mm.Machines = append(mm.Machines, m.ID)
			}
		}
		if len(mm.Machines) > 0 {
			at[w.Requires], near[w.Requires] = len(d.out.Mismatch), true
			d.out.Mismatch = append(d.out.Mismatch, mm)
		}
	}
	return near
}

// trigger starts machines for what waited longest and returns the demand that
// has nothing to do with it. What these don't take starts the next ones at the
// next decision, whether or not these are on by then.
func (d *decider) trigger(need []Demand, remaining int) []Demand {
	set, req := d.in.Settings, need[0].Requires
	if d.noStart.Reason != "" {
		d.refuse(d.noStart)
		return nil
	}
	// Jobs on the same route can have different replacement choices.
	except := d.in.Replace[need[0].ID]
	others := slices.DeleteFunc(slices.Clone(need), func(w Demand) bool {
		return w.Requires == req && d.in.Replace[w.ID] == except
	})
	cands := d.candidates(req, except)
	if len(cands) == 0 {
		return others
	}
	// A shared machine wakes alone. Apply that cap before charging for
	// the step so a second, impossible selection cannot raise a limit alert.
	if i := slices.IndexFunc(cands, func(m Machine) bool { return m.WakeLabels != nil }); i >= 0 {
		cands = cands[:max(1, i)]
	}
	room, limit := len(cands), ""
	if n := set.MaxOn - d.out.On; n < room {
		room, limit = max(n, 0), MaxOn
	}
	hourly := d.hourly
	for i, m := range cands[:room] {
		if hourly += *m.USDPerHour; d.spent+hourly > set.MaxUSDPerDay {
			room, limit = i, MaxUSD
			break
		}
	}
	chosen := cands[:min(room, remaining)]
	if len(chosen) == 0 {
		d.refuse(Refusal{Reason: limit, Requires: req})
		if set.Starts && (limit == MaxOn || limit == MaxUSD) && d.in.LongWait(need[0]) && cands[0].RoomServes[req] {
			d.blocked = append(d.blocked, blockedWake{need[0], limit, *cands[0].USDPerHour})
		}
		return others
	}
	var mine []Demand
	others = nil
	for _, w := range need {
		if (chosen[0].WakeLabels == nil || w.Requires == req) && slices.ContainsFunc(chosen, func(m Machine) bool {
			return m.ID != d.in.Replace[w.ID] && m.serves(w.Requires)
		}) {
			mine = append(mine, w)
		} else {
			others = append(others, w)
		}
	}
	ids := make([]string, len(mine))
	for i, w := range mine {
		ids[i] = w.ID
	}
	steps := []api.ScalerEstimate{d.estimate(1, cands[:room], mine), d.estimate(2, cands[:room], mine)}
	left := mine
	for _, m := range chosen {
		takes, rest := d.in.fill(m, left)
		if len(takes) == 0 {
			continue
		}
		first := left[slices.IndexFunc(left, func(w Demand) bool { return w.ID == takes[0] })]
		a := Action{Machine: m.ID, Requires: first.Requires, Demand: ids, Takes: takes, Waited: d.in.Now.Sub(first.Since), USDPerHour: m.USDPerHour, Steps: steps}
		if m.Hold != "" {
			a.Refused = Held
		}
		left = rest
		d.out.Actions = append(d.out.Actions, a)
		d.started[m.ID] = Open{Machine: m.ID, Requires: a.Requires, DryRun: !set.Starts, At: d.in.Now, Demand: ids, Takes: a.Takes}
		d.out.On++
		d.hourly += *m.USDPerHour
	}
	if room < min(remaining, len(cands)) && slices.ContainsFunc(left, func(w Demand) bool { return w.Requires == req }) {
		d.refuse(Refusal{Reason: limit, Requires: req})
	}
	return others
}

// fill gives each slot of m one piece of the demand, the first first.
func (in Input) fill(m Machine, demand []Demand) (takes []string, left []Demand) {
	var slots []*spare
	for _, s := range m.Slots {
		slots = append(slots, &spare{Slot: s})
	}
	for _, w := range demand {
		if m.ID != in.Replace[w.ID] && take(slots, w.Requires) {
			takes = append(takes, w.ID)
		} else {
			left = append(left, w)
		}
	}
	return takes, left
}

// Assignments replays a new start against the final inventory and queue.
// Give the directly checked job a slot first. A stale sibling must not be
// claimed permanently just because another job justified the start.
func (in Input) Assignments(m Machine, takes []string, trigger, req string) []string {
	var waiting []Demand
	for _, id := range takes {
		i := slices.IndexFunc(in.Demand, func(w Demand) bool { return w.ID == id })
		if i < 0 || in.Woken[id] || !in.CanStart(in.Demand[i]) {
			continue
		}
		w := in.Demand[i]
		if m.WakeLabels != nil && w.Requires != req {
			continue
		}
		if id == trigger {
			waiting = slices.Insert(waiting, 0, w)
		} else {
			waiting = append(waiting, w)
		}
	}
	current, _ := in.fill(m, waiting)
	return current
}

// pendingSlots is what a machine being started has to spare: its listeners
// without those that its still-waiting jobs need, by the route they serve. One
// already doing work, or that no work can reach, is never additional capacity.
func (d *decider) pendingSlots(m Machine, o Open) []*spare {
	var slots []*spare
	for _, s := range m.Slots {
		if !s.Disabled && !s.Working && !s.Gone && (!s.Online || s.Free) {
			slots = append(slots, &spare{Slot: s})
		}
	}
	for _, id := range o.Takes {
		for _, w := range d.in.Demand {
			if w.ID == id && take(slots, w.Requires) {
				break
			}
		}
	}
	return slots
}

// A shared pool waits until an available listener actually becomes busy.
// Recheck uses the same rule if a peer freed up after planning.
func (d *decider) peerHold(candidate Machine, req string) string {
	return d.peerHoldAfter(candidate, req, "")
}

// When testing a restart, never count the machine being stopped as
// available. The empty machine ID groups registrations without an agent.
func (d *decider) peerHoldAfter(candidate Machine, req, stopping string) string {
	if candidate.WakeLabels == nil {
		return ""
	}
	for _, m := range d.in.Machines {
		if m.ID == candidate.ID || m.HandsOff || m.Draining || m.Leaving || d.stopping[m.ID] || !m.serves(req) ||
			stopping != "" && (m.ID == stopping || d.stopped[m.ID]) {
			continue
		}
		if o, ok := d.started[m.ID]; ok && !o.Late(d.in.Now) {
			// Once the listener for its route is back, the start holds only the
			// slots that its other jobs leave.
			_, came, _ := d.in.returned(m, o)
			if stopping == "" && (o.Requires == req && !came || take(d.pendingSlots(m, o), req)) {
				return RouteCovered
			}
			continue
		}
		for _, s := range m.Slots {
			if !s.Serves[req] || s.Disabled || s.Working || s.Gone {
				continue
			}
			if stopping == "" && m.Power == On && s.Free {
				return RouteCovered
			}
			// An offline registration on a fresh list offers no current
			// capacity. A stale or incomplete read cannot establish that.
			if s.Offline {
				continue
			}
			// It looks free, but no current list confirms it. The check of the
			// restart would wait for it (above), so the stop can't count on that.
			if m.Power == On && s.Free && !s.Online {
				return BusyUnknown
			}
			if m.ID != "" && (m.Power == PowerNotKnown || m.Power == On && m.Busy == BusyNotKnown) {
				return BusyUnknown
			}
		}
	}
	return ""
}

// candidates are the machines to start for req, in order: the cheapest first,
// and those someone holds after all others.
func (d *decider) candidates(req, except string) []Machine {
	var out []Machine
	refused, starting := false, false
	for _, m := range d.in.Machines {
		if !m.Listed || m.ID == except || !m.serves(req) && !m.OffersUnknown {
			continue
		}
		if o := d.started[m.ID]; o.Machine != "" {
			if starting = starting || !o.Late(d.in.Now); o.Late(d.in.Now) {
				refused = true
				d.refuse(Refusal{Machine: m.ID, Reason: StartFailed, Requires: req})
			}
			continue
		}
		if m.Power == On && !d.stopping[m.ID] {
			continue
		}
		why := d.cantStart(m, req)
		if d.stopping[m.ID] {
			why = Stopping
		} else if why == "" {
			why = d.peerHold(m, req)
		}
		if why != "" {
			refused = true
			d.refuse(Refusal{Machine: m.ID, Reason: why, Requires: req})
			continue
		}
		// In a dry run a hold is a row, what would be done without it.
		if why := m.CantStart; why != "" || m.Hold != "" && d.in.Settings.Starts {
			refused = true
			d.refuse(Refusal{Machine: m.ID, Reason: cmp.Or(why, Held), Requires: req})
			continue
		}
		out = append(out, m)
	}
	if len(out) == 0 && !refused && !starting {
		d.refuse(Refusal{Reason: NoMachine, Requires: req})
	}
	slices.SortStableFunc(out, func(a, b Machine) int {
		held := func(m Machine) int {
			if m.Hold != "" {
				return 1
			}
			return 0
		}
		return cmp.Or(held(a)-held(b), cmp.Compare(*a.USDPerHour, *b.USDPerHour), cmp.Compare(a.ID, b.ID))
	})
	return out
}

// cantStart is why a machine that is not on can't be started for req, a hold
// aside.
func (d *decider) cantStart(m Machine, req string) string {
	switch {
	case m.HandsOff:
		return HandsOff
	case m.Power != Off:
		return PowerUnknown
	case m.HoldOpen:
		return HoldOpen
	case m.Draining:
		return Draining
	case m.OffersUnknown || !m.serves(req):
		return OffersUnknown
	case m.Reserved:
		return Reserved
	case !m.MayWake(req):
		return WakeLabels
	case d.failed[m.ID]:
		return StartFailed
	case m.USDPerHour == nil:
		return PriceUnknown
	}
	return ""
}

func (m Machine) IdleWait(set Settings) time.Duration { return max(m.IdleFloor, set.Idle) }

// UnknownKept is for how long the power of a machine may be unknown before a
// stop counts as missed. An agent or a list is late now and then.
const UnknownKept = 10 * time.Minute

// CantStop is why a machine may not be stopped, whatever the others do; "" when
// it may, and also while it is off, busy or not idle for long enough: due is
// false then. One of unknown power is never due, however long that lasts. The
// same check goes right before a real stop, on a machine read again.
func CantStop(m Machine, set Settings, now time.Time) (due bool, why string) {
	switch {
	case m.Power == Off || m.Power == PowerNotKnown && !m.OffAt.IsZero():
		return false, ""
	case m.HandsOff:
		return false, HandsOff
	case m.Draining:
		return false, Draining
	case m.Power != On:
		return false, PowerUnknown
	case m.Busy == Working:
		return false, ""
	case m.Busy != Idle:
		return false, BusyUnknown
	case now.Sub(m.IdleFrom) < m.IdleWait(set):
		return false, ""
	case m.OffersUnknown || m.MissingListener:
		return false, OffersUnknown
	case m.Reserved:
		return false, Reserved
	case m.Hold != "":
		return false, Held
	}
	return true, ""
}

func (m Machine) stopDetail(reason string) string {
	if reason == BusyUnknown || reason == PowerUnknown {
		return m.BusyWhy
	}
	return ""
}

func (d *decider) stop() {
	for _, m := range stopTurns(d.in.Machines) {
		if !m.Listed || d.stopped[m.ID] || d.started[m.ID].Machine != "" {
			continue
		}
		due, why := CantStop(m, d.in.Settings, d.in.Now)
		if why == PowerUnknown && d.in.Now.Sub(m.UnknownFrom) < UnknownKept && !m.StopMissed && m.CantStop != PowerUnknown {
			continue
		}
		if why == Held && !d.in.Settings.Stops {
			due = true // recorded as what would be done without the hold
		} else if why != "" {
			d.refuse(Refusal{Machine: m.ID, Stop: true, Reason: why, Detail: m.stopDetail(why)})
		}
		if !due {
			continue
		}
		why, req, detail := d.keep(m)
		if why == WorkWaits {
			continue
		}
		if why = cmp.Or(why, m.CantStop); why != "" {
			d.refuse(Refusal{Machine: m.ID, Stop: true, Reason: why, Requires: req, Detail: detail})
			continue
		}
		a := Action{Machine: m.ID, Stop: true, Idled: d.in.Now.Sub(m.IdleFrom), USDPerHour: m.USDPerHour}
		if m.Hold != "" {
			a.Refused = Held
		}
		d.out.Actions = append(d.out.Actions, a)
		d.stopped[m.ID] = true
		d.stopping[m.ID] = d.in.Settings.Stops
	}
}

// stopTurns is the machines in the order in which a stop is tried. One whose hold
// is under way goes on, and then one for which a hold is asked for: another choice
// would end that, and none would get through its wait. Of the others, and of those
// asked for, first come those that did not fail, and then the one that waited
// longest: several that can't be stopped must not take turns among themselves for
// ever.
func stopTurns(machines []Machine) []Machine {
	order := stopOrder(machines)
	rank := func(m Machine) int {
		switch {
		case m.Leaving:
			return 0
		case m.Asked:
			return 1
		}
		return 2
	}
	slices.SortStableFunc(order, func(a, b Machine) int {
		if c := cmp.Compare(rank(a), rank(b)); c != 0 || a.Leaving {
			return c
		}
		return a.Tried.Compare(b.Tried) // zero is the earliest
	})
	return order
}

// stopOrder is the machines by what a stop saves: the cheapest last, those without
// a price first.
func stopOrder(machines []Machine) []Machine {
	order := slices.Clone(machines)
	slices.SortStableFunc(order, func(a, b Machine) int {
		usd := func(m Machine) float64 {
			if m.USDPerHour == nil {
				return -1e18
			}
			return -*m.USDPerHour
		}
		return cmp.Or(cmp.Compare(usd(a), usd(b)), cmp.Compare(b.ID, a.ID))
	})
	return order
}

// hold normally keeps one free slot per job, preferring machines that would
// stay on anyway, and last one that is on its way off. An overdue job can no
// longer rely on a spare.
func (d *decider) hold() {
	d.held = map[string]bool{}
	type place struct {
		Slot
		machine string
		work    int // index into d.in.Demand, -1 for none
	}
	var places []place
	order := stopTurns(d.in.Machines)
	slices.Reverse(order)
	rank := func(m Machine) int {
		if m.Leaving {
			return 2
		}
		if can, _ := CantStop(m, d.in.Settings, d.in.Now); m.Listed && can {
			return 1
		}
		return 0
	}
	for r := range 3 {
		for _, m := range order {
			if rank(m) != r || m.Power != On || m.HandsOff || m.Draining || d.stopping[m.ID] {
				continue
			}
			for _, s := range m.Slots {
				if s.Free {
					places = append(places, place{s, m.ID, -1})
				}
			}
		}
	}
	// give finds work i a place, moving other work to another place that does if
	// it has to.
	var give func(i int, tried []bool) bool
	give = func(i int, tried []bool) bool {
		for _, free := range []bool{true, false} {
			for p := range places {
				at := &places[p]
				if tried[p] || (at.work < 0) != free || !at.Serves[d.in.Demand[i].Requires] {
					continue
				}
				tried[p] = true
				if free || give(at.work, tried) {
					places[p].work = i
					return true
				}
			}
		}
		return false
	}
	// Even a job which already woke a machine can still be waiting.
	if slices.ContainsFunc(d.in.Demand, d.in.LongWait) {
		for _, m := range order {
			if m.WakeLabels == nil {
				d.held[m.ID] = true
			}
		}
	}
	for i, w := range d.in.Demand {
		switch {
		case d.in.Now.Sub(w.Since) < JustReady:
			for _, m := range d.in.Machines {
				d.held[m.ID] = d.held[m.ID] || m.serves(w.Requires)
			}
		case w.Unknown:
			kinds := map[string]bool{}
			for _, p := range places {
				if p.Serves[w.Requires] && !kinds[p.Kind] {
					kinds[p.Kind], d.held[p.machine] = true, true
				}
			}
		default:
			give(i, make([]bool, len(places)))
		}
	}
	for _, p := range places {
		if p.work >= 0 {
			d.held[p.machine] = true
		}
	}
}

// keep is why m, idle and free to stop, stays on, and for which requirement.
func (d *decider) keep(m Machine) (why, req, detail string) {
	if d.held[m.ID] {
		return WorkWaits, "", ""
	}
	return d.stopGuard(m)
}

func (d *decider) stopGuard(m Machine) (why, req, detail string) {
	switch {
	case d.stopFailed[m.ID]:
		return StopFailed, "", ""
	case d.in.StopsHeld != "":
		return QueueNotRead, "", d.in.StopsHeld
	case d.in.HistoryUnknown:
		return HistoryUnknown, "", ""
	}
	return d.needed(m)
}

// needed is why the others can't do without m, and for which requirement.
func (d *decider) needed(m Machine) (why, req, detail string) {
	on := func(req string) (n int) {
		for _, o := range d.in.Machines {
			if o.ID != m.ID && !o.Leaving && !o.HoldOpen && !d.stopped[o.ID] && o.serving(req) {
				n++
			}
		}
		return n
	}
	reqs := make([]string, 0, len(d.in.Settings.MinOn))
	for req := range d.in.Settings.MinOn {
		reqs = append(reqs, req)
	}
	slices.Sort(reqs)
	for _, req := range reqs {
		if m.serving(req) && on(req) < d.in.Settings.MinOn[req] {
			return MinOn, req, ""
		}
	}
	// Keep the first refusal, but only blame the limit if raising it
	// would make a restart possible for every uncovered requirement.
	for _, need := range m.Covers {
		if on(need) != 0 {
			continue
		}
		if ok, reason := d.startable(m, need); !ok {
			if why == "" {
				why, req, detail = LastOn, need, reason
			}
			if reason != MaxUSD {
				return LastOn, req, ""
			}
		}
	}
	return why, req, detail
}

// startable: once m is off, a listed machine could be started for req, m itself
// included. MaxUSD only when at least one could start but for the daily limit.
func (d *decider) startable(m Machine, req string) (ok bool, detail string) {
	set := d.in.Settings
	if !set.Starts || d.noStart.Reason != "" || d.out.On-1 >= set.MaxOn {
		return false, ""
	}
	hourly := d.hourly
	if m.USDPerHour != nil {
		hourly -= *m.USDPerHour
	}
	for _, o := range d.in.Machines {
		if !o.Listed || o.Hold != "" || d.started[o.ID].Machine != "" {
			continue
		}
		if o.ID == m.ID || d.stopped[o.ID] {
			o.Power = Off
		}
		if o.ID == m.ID {
			o.HoldOpen = false // its own ends after this stop, unlike one that got stuck
		}
		if d.cantStart(o, req) != "" {
			continue
		}
		if m.WakeLabels != nil || o.WakeLabels != nil {
			if o.CantStart != "" && o.CantStart != MaxUSD || d.peerHoldAfter(o, req, m.ID) == BusyUnknown {
				continue
			}
		}
		if d.spent+hourly+*o.USDPerHour <= set.MaxUSDPerDay {
			if o.CantStart == MaxUSD && (m.WakeLabels != nil || o.WakeLabels != nil) {
				continue
			}
			return true, ""
		}
		// A refusal on the last try can itself still hold the machine back.
		if (o.CantStart == "" || o.CantStart == MaxUSD) && (m.CantStop == "" || m.CantStop == LastOn) {
			detail = MaxUSD
		}
	}
	return false, detail
}

func (d *decider) states() {
	for _, m := range d.in.Machines {
		if !m.Listed {
			continue
		}
		s := State{Machine: m.ID, USDPerHour: m.USDPerHour}
		o, started := d.started[m.ID]
		switch {
		case started && o.DryRun && m.Power != On:
			s.State = StateWouldStart
		case started:
			s.State = StateStarting
		case d.stopping[m.ID]:
			s.State = StateStopping
		case m.Power == Off:
			s.State = StateOff
		case m.Power == PowerNotKnown:
			s.State = StatePowerOdd
		case m.Draining:
			s.State = StateDraining
		case m.Busy == Working:
			s.State = StateBusy
		case m.Busy == BusyNotKnown:
			s.State = StateBusyOdd
		case d.stopped[m.ID]:
			s.State, s.Idled = StateWouldStop, max(d.in.Now.Sub(m.IdleFrom), 0)
		default:
			s.State, s.Idled = StateIdle, max(d.in.Now.Sub(m.IdleFrom), 0)
		}
		d.out.States = append(d.out.States, s)
	}
}
