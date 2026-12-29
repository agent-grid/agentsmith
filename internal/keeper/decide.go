package keeper

import (
	"cmp"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Hold.Phase. A closed hold is not in the answer.
const (
	PhaseHold     = "hold"
	PhaseStopSent = "stop_sent"
	PhaseRelease  = "release"
)

// Holds is the answer of the MCP tool scaler_holds (SPEC.md §5.5 "Holds before
// a stop"): every hold that is not closed.
type Holds struct {
	AsOf           time.Time `json:"as_of"`
	Complete       bool      `json:"complete"`         // the list is whole
	LastDecisionAt time.Time `json:"last_decision_at"` // zero until the scaler decided once
	HoldLabel      string    `json:"hold_label"`       // the one its proof looks for
	Holds          []Hold    `json:"holds"`
}

type Hold struct {
	ID        string    `json:"id"` // a number as text; a later hold has a higher one
	MachineID string    `json:"machine_id"`
	Phase     string    `json:"phase"`
	Since     time.Time `json:"since"`   // start of the phase; for PhaseHold when it was asked for
	Runners   []Runner  `json:"runners"` // with the labels to restore
}

// number is the hold's place in time, 0 when the id is not one.
func (h Hold) number() int64 {
	n, err := strconv.ParseInt(h.ID, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != h.ID {
		return 0
	}
	return n
}

const (
	// maxAnswerAge is how old an answer may be when something is written.
	maxAnswerAge = time.Minute
	// maxSkew is how far the time of an answer may be from ours when it comes.
	// So it is good for at least 30 seconds more, and all that is written with
	// it ends within them (limits).
	maxSkew = 30 * time.Second
	// maxHoldAge: the server sends no stop under a hold asked for longer ago
	// (store.HoldSendFor).
	maxHoldAge = 15 * time.Minute
	// aloneFor is how long nothing explains a held machine before its labels
	// go back: maxHoldAge, and 5 minutes for a stop sent at its very end to
	// show at the cloud.
	aloneFor = 20 * time.Minute
	// settledFor is how long the cloud must have said the same.
	settledFor = time.Minute
)

// recent reports whether there is a whole answer that came just now. Without one
// the server counts as silent.
func (h *Holds) recent(now time.Time) bool {
	return h != nil && h.Complete && !h.AsOf.IsZero() && now.Sub(h.AsOf).Abs() <= maxSkew
}

// understood reports whether every hold says something this version knows. A
// server that says anything else is not silent: it may be about to stop a machine.
func (h *Holds) understood() bool {
	if h.Holds == nil {
		return false // no list is not an empty one
	}
	machines, numbers := map[string]bool{}, map[int64]bool{}
	for _, x := range h.Holds {
		n := x.number()
		if n == 0 || numbers[n] || !machineRE.MatchString(x.MachineID) || machines[x.MachineID] || x.Since.IsZero() || x.Since.After(h.AsOf) ||
			(x.Phase != PhaseHold && x.Phase != PhaseStopSent && x.Phase != PhaseRelease) {
			return false
		}
		// A runner without its scope or id could be one of ours unseen.
		// And no hold is for a machine without runners.
		if len(x.Runners) == 0 || slices.ContainsFunc(x.Runners, func(r Runner) bool {
			return r.GitHubID <= 0 || r.Name == "" || !anyScopeRE.MatchString(r.Scope) || r.Labels == nil || slices.Contains(r.Labels, "")
		}) {
			return false
		}
		machines[x.MachineID], numbers[n] = true, true
	}
	return true
}

// anyScopeRE also takes a repository, which the server may hold runners of.
var anyScopeRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,99}(/[A-Za-z0-9._-]{1,100})?$`)

// elapsed is the time from one look at our clock to a later one. The monotonic
// clock stands still while the host sleeps, the other one can be set: the longer
// time counts.
func elapsed(from, to time.Time) time.Duration {
	return max(to.Sub(from), to.Round(0).Sub(from.Round(0)))
}

// Codes of a Report.
const (
	NoAnswer       = "no_answer"       // the server gave no whole, recent answer
	BadAnswer      = "bad_answer"      // it did, with something this version doesn't know
	HoldLabel      = "hold_label"      // the server looks for another hold label than the file has
	NotListed      = "not_listed"      // a hold for a machine that is not in the file; check --online names the hold
	NotRead        = "not_read"        // GitHub did not show the runners
	RosterDiffers  = "roster_differs"  // the runners are not those of the file
	LabelsChanged  = "labels_changed"  // a label that is neither normal nor ours
	DefaultLabel   = "default_label"   // a runner has a label that GitHub set itself: it can't be held
	HeldEnough     = "held_enough"     // max_held machines are held
	HoldOld        = "hold_old"        // asked for too long ago for a stop
	HeldAlone      = "held_alone"      // held, and no hold explains it
	WriteFailed    = "write_failed"    // a label was not written: GitHub gave no clear yes, or the round was over first
	GitHubFailed   = "github_failed"   // the runner list could not be read
	StillHeld      = "still_held"      // a runner that is not in the file has our hold label
	ListRefused    = "list_refused"    // the file is gone or not valid any more
	RestartNeeded  = "restart_needed"  // another sign-in, address, hold label or switch in the file
	CloudNotRead   = "cloud_not_read"  // held alone long enough, but the cloud does not say what the machine does
	NoDecision     = "no_decision"     // the server has not decided for 15 minutes: no shutdown time is moved
	ShutdownUnfit  = "shutdown_unfit"  // Azure has no daily shutdown in UTC for the VM, or it is off
	ShutdownFailed = "shutdown_failed" // the shutdown time was not read, or its move not confirmed
	AlarmFailed    = "alarm_failed"    // the outside alarm did not take the ping
)

// Report is what somebody should know. It changes nothing.
type Report struct {
	Machine string `json:"machine_id"` // "" for all of them
	Code    string `json:"code"`
}

// Write sets the labels of one runner.
type Write struct {
	MachineID string   `json:"machine_id"`
	Runner    Runner   `json:"runner"` // as in the file
	Hold      bool     `json:"hold"`   // false: back to normal
	Labels    []string `json:"labels"` // the whole new list
}

// Input is everything a round knows.
type Input struct {
	File  File
	Holds *Holds              // nil without an answer
	Unfit bool                // there was one, in a form that can't be read
	Seen  map[string][]Runner // by machine: what GitHub shows. No entry, or nil: not read
	// Strays is how many other runners are marked: their machine was
	// taken out of the file too early.
	Strays int
	Power  map[string]Reading // by machine: the cloud's word, read this round. No entry: not known
	// Asked is when Holds was asked for, so AsOf is no earlier. Zero: Now.
	Asked time.Time
	// Now is time.Now() as it is: with its monotonic reading the waits below
	// don't end early when somebody sets the clock.
	Now time.Time
	// Alone is that of the round before. It may be lost: then the wait begins
	// again.
	Alone map[string]Alone
}

// Reading is what the cloud said of a machine, and when it was asked.
type Reading struct {
	State    string
	From, To time.Time // before the request and after the answer
}

// Alone is the wait of a held machine that no hold explains.
type Alone struct {
	// For is what waited (File.waitKey). Anything else under the same
	// machine_id waits for itself.
	For   string
	Since time.Time
	// Power is running or deallocated and what every read said from the first
	// one, over at PowerSince, to the last one, begun at PowerLast; or "".
	Power                 string
	PowerSince, PowerLast time.Time
}

// waitKey names all that a wait is about: which runners get which labels back in
// place of which, on which VM. The order of runners and labels says nothing.
func (f File) waitKey(m Machine) string {
	runners := slices.Clone(m.Runners)
	for i, r := range runners {
		runners[i].Scope = strings.ToLower(r.Scope)
		runners[i].Labels = slices.Sorted(maps.Keys(labelSet(r.Labels)))
	}
	slices.SortFunc(runners, func(a, b Runner) int {
		return cmp.Or(cmp.Compare(a.Scope, b.Scope), cmp.Compare(a.GitHubID, b.GitHubID))
	})
	key, err := json.Marshal([]any{f.HoldLabel, m.ID, strings.ToLower(m.AzureID), runners})
	if err != nil {
		panic(err) // strings and numbers only
	}
	return string(key)
}

// next is the wait after one more read of the cloud.
func (a Alone) next(key string, said Reading, now time.Time) Alone {
	if a.Since.IsZero() || a.For != key {
		a = Alone{For: key, Since: now}
	}
	switch {
	case said.State != cloudRunning && said.State != cloudDeallocated:
		a.Power, a.PowerSince = "", time.Time{}
	case said.State != a.Power:
		a.Power, a.PowerSince = said.State, said.To
	}
	a.PowerLast = said.From
	return a
}

func (a Alone) over(now time.Time) bool {
	return now.Sub(a.Since) >= aloneFor && a.Power != "" && a.PowerLast.Sub(a.PowerSince) >= settledFor
}

type Decision struct {
	Writes  []Write
	Reports []Report
	Alone   map[string]Alone // for the next round
}

// view compares what GitHub shows of a machine with the file.
type view struct {
	read    bool
	differs bool // a runner is gone, has another name, or is one too many
	taken   bool // a runner has our hold label, also with others or one that is not in the file
	// Runners of the file by index, by their labels. One in neither is normal
	// or gone.
	held, other []int
	fixed       bool
}

// marked: the runner has our hold label, alone or with others. That makes its
// machine count as held. Only a runner with that label alone is put back.
func (f File) marked(r Runner) bool { return labelSet(r.Labels)[fold(f.HoldLabel)] }

func (f File) view(m Machine, seen []Runner) view {
	isHeld := func(r Runner) bool { return sameLabels(r.Labels, []string{f.HoldLabel}) }
	v := view{read: seen != nil, differs: len(seen) != len(m.Runners), taken: slices.ContainsFunc(seen, f.marked)}
	for i, want := range m.Runners {
		at := slices.IndexFunc(seen, func(r Runner) bool { return sameID(r, want) })
		if at < 0 {
			v.differs = true
			continue
		}
		v.fixed = v.fixed || seen[at].Fixed
		switch {
		case !sameRunner(seen[at], want):
			v.differs = true
		case isHeld(seen[at]):
			v.held = append(v.held, i)
		case !sameLabels(seen[at].Labels, want.Labels):
			v.other = append(v.other, i)
		}
	}
	return v
}

func sameRunner(a, b Runner) bool { return sameID(a, b) && a.Name == b.Name }

// sameID: GitHub's id is unique only in its scope.
func sameID(a, b Runner) bool { return a.GitHubID == b.GitHubID && strings.EqualFold(a.Scope, b.Scope) }

// sameLabels: GitHub keeps no order and compares without case.
func sameLabels(a, b []string) bool {
	return maps.Equal(labelSet(a), labelSet(b))
}

// fold gives two texts the same form exactly when strings.EqualFold, which the
// server compares labels with, calls them equal.
func fold(s string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			least = min(least, next)
		}
		return least
	}, s)
}

func labelSet(labels []string) map[string]bool {
	out := make(map[string]bool, len(labels))
	for _, l := range labels {
		out[fold(l)] = true
	}
	return out
}

// sameRoster: the hold names the runners of the file with the same normal
// labels. Otherwise one of the two is out of date, and nothing is touched.
func sameRoster(m Machine, runners []Runner) bool {
	if len(runners) != len(m.Runners) {
		return false
	}
	for _, want := range m.Runners {
		if !slices.ContainsFunc(runners, func(r Runner) bool { return sameRunner(r, want) && sameLabels(r.Labels, want.Labels) }) {
			return false
		}
	}
	return true
}

// namesRunnerOf reports whether the hold of another machine has a runner of m:
// the server and the file disagree on where it runs.
func namesRunnerOf(h Hold, m Machine) bool {
	return h.MachineID != m.ID && slices.ContainsFunc(h.Runners, func(r Runner) bool {
		return slices.ContainsFunc(m.Runners, func(own Runner) bool { return sameID(r, own) })
	})
}

// age is how long ago the holds were asked for.
func (in Input) age(now time.Time) time.Duration {
	if in.Asked.IsZero() {
		return elapsed(in.Now, now)
	}
	return elapsed(in.Asked, now)
}

// inTime: a stop can still be sent under the hold, by the server's clock and
// by ours. Its clock went on at least since it was asked.
func (in Input) inTime(h Hold, now time.Time) bool {
	return in.Holds.AsOf.Sub(h.Since)+in.age(now) <= maxHoldAge && now.Sub(h.Since) <= maxHoldAge
}

// asks reports whether the answer has a hold for the machine.
func (in Input) asks(machine string) bool {
	return in.unusable() == "" && slices.ContainsFunc(in.Holds.Holds, func(h Hold) bool { return h.MachineID == machine })
}

// expired reports whether what was decided with is older than an answer may be.
// The limits of a round leave that to a sleep or a clock that was set.
func (in Input) expired(now time.Time) bool {
	return in.age(now).Abs() > maxAnswerAge || in.Holds.recent(in.Now) && now.Sub(in.Holds.AsOf).Abs() > maxAnswerAge
}

// stands reports whether a write may still be sent now: the answer has not
// expired, and a stop can still follow a hold.
func (in Input) stands(w Write, now time.Time) bool {
	if in.expired(now) {
		return false
	}
	return !w.Hold || in.Holds != nil && slices.ContainsFunc(in.Holds.Holds, func(h Hold) bool {
		return h.MachineID == w.MachineID && in.inTime(h, now)
	})
}

// unusable is why nothing may be done with the server's answer, or "".
func (in Input) unusable() string {
	switch {
	case in.Unfit:
		return BadAnswer
	case !in.Holds.recent(in.Now) || in.age(in.Now) > maxAnswerAge:
		return NoAnswer
	case !in.Holds.understood():
		return BadAnswer
	case in.Holds.HoldLabel != in.File.HoldLabel:
		return HoldLabel
	}
	return ""
}

// Decide is the table of SPEC.md §3.12. It keeps nothing that a restart may not
// lose: the server's holds and GitHub's labels say what is left to do.
func Decide(in Input) Decision {
	out := Decision{Alone: map[string]Alone{}}
	report := func(machine, code string) {
		if r := (Report{machine, code}); !slices.Contains(out.Reports, r) {
			out.Reports = append(out.Reports, r)
		}
	}

	holds := map[string]Hold{}
	switch code := in.unusable(); code {
	case NoAnswer:
		report("", code)
	case BadAnswer, HoldLabel:
		// A server that is there but doesn't agree with us may be stopping any
		// machine: nothing is written, and every wait begins again.
		report("", code)
		return out
	default:
		for _, h := range in.Holds.Holds {
			holds[h.MachineID] = h
		}
	}
	asked := slices.SortedFunc(maps.Values(holds), func(a, b Hold) int { return cmp.Compare(a.number(), b.number()) })

	machines, views, crossed := map[string]Machine{}, map[string]view{}, map[string]bool{}
	taken := in.Strays // machines held by us, and those that may be
	for _, m := range in.File.Machines {
		v := in.File.view(m, in.Seen[m.ID])
		machines[m.ID], views[m.ID] = m, v
		crossed[m.ID] = slices.ContainsFunc(asked, func(h Hold) bool { return namesRunnerOf(h, m) })
		if !v.read || v.taken {
			taken++
		}
	}

	// The oldest hold first gets what max_held leaves.
	admitted := map[string]bool{}
	for _, h := range asked {
		m, listed := machines[h.MachineID]
		if !listed {
			report("", NotListed) // the name is the server's word: it goes into no log
			continue
		}
		v := views[m.ID]
		if h.Phase != PhaseHold || crossed[m.ID] || !sameRoster(m, h.Runners) || !v.read || v.differs || v.fixed || len(v.other) > 0 || !in.inTime(h, in.Now) {
			continue
		}
		if v.taken {
			admitted[m.ID] = true
		} else if taken < in.File.MaxHeld {
			admitted[m.ID] = true
			taken++
		}
	}

	for _, m := range in.File.Machines {
		v := views[m.ID]
		hold, open := holds[m.ID]
		if open && hold.Phase == PhaseStopSent {
			continue
		}
		if crossed[m.ID] || open && !sameRoster(m, hold.Runners) {
			report(m.ID, RosterDiffers)
			continue
		}
		back := open && hold.Phase == PhaseRelease
		if last, waiting := in.Alone[m.ID]; !open && (len(v.held) > 0 || !v.read && waiting) {
			// The cloud's minute goes on when GitHub is not read.
			a := last.next(in.File.waitKey(m), in.Power[m.ID], in.Now)
			out.Alone[m.ID] = a
			back = v.read && a.over(in.Now)
			if v.read && !back {
				report(m.ID, HeldAlone)
			}
			if in.Now.Sub(a.Since) >= aloneFor && in.Power[m.ID].State == "" {
				report(m.ID, CloudNotRead)
			}
		}
		if !v.read {
			report(m.ID, NotRead)
			continue
		}
		if v.differs {
			report(m.ID, RosterDiffers)
		}
		if len(v.other) > 0 && (open || back) {
			report(m.ID, LabelsChanged)
		}
		write := func(i int, held bool) {
			labels := m.Runners[i].Labels
			if held {
				labels = []string{in.File.HoldLabel}
			}
			out.Writes = append(out.Writes, Write{MachineID: m.ID, Runner: m.Runners[i], Hold: held, Labels: slices.Clone(labels)})
		}
		switch {
		case back:
			// Each runner for itself: one that is gone must not keep the others.
			for _, i := range v.held {
				write(i, false)
			}
		case !open || v.differs || len(v.other) > 0 || len(v.held) == len(m.Runners):
		case v.fixed:
			report(m.ID, DefaultLabel)
		case !in.inTime(hold, in.Now):
			report(m.ID, HoldOld)
		case !admitted[m.ID]:
			report(m.ID, HeldEnough)
		default:
			for i := range m.Runners {
				if !slices.Contains(v.held, i) {
					write(i, true)
				}
			}
		}
	}
	return out
}

// overdue: a machine that is held so long without a hold should be back by now.
const overdue = aloneFor + 5*time.Minute

// unsettled looks at every listed machine, whatever its hold is and Decide says
// about it. ok: each was read and is as the file and its hold have it, or on a way
// there that needs nobody. The reports are what Decide leaves out.
func unsettled(in Input, d Decision) (more []Report, ok bool) {
	for _, m := range in.File.Machines {
		v := in.File.view(m, in.Seen[m.ID])
		switch {
		case !v.read:
			more = append(more, Report{m.ID, NotRead})
		case v.differs:
			more = append(more, Report{m.ID, RosterDiffers})
		case v.taken && len(v.other) > 0: // held, but not by its label alone: it is never put back
			more = append(more, Report{m.ID, LabelsChanged})
		}
	}
	ok = len(more) == 0 && !slices.ContainsFunc(d.Reports, func(r Report) bool {
		return r.Code != HeldEnough && r.Code != HoldOld && r.Code != HeldAlone
	})
	for _, a := range d.Alone {
		ok = ok && a.Power != ""
	}
	return more, ok
}
