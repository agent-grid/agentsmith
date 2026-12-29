package keeper

import (
	"maps"
	"slices"
	"strings"
	"time"
)

// Hold.Phase. A closed hold is not in the answer.
const (
	PhaseHold     = "hold"
	PhaseStopSent = "stop_sent"
	PhaseRelease  = "release"
)

// Holds is the server's answer: every hold that is not closed.
type Holds struct {
	AsOf           time.Time `json:"as_of"`
	Complete       bool      `json:"complete"`         // the list is whole
	LastDecisionAt time.Time `json:"last_decision_at"` // zero until the scaler decided once
	HoldLabel      string    `json:"hold_label"`       // the one its proof looks for
	Holds          []Hold    `json:"holds"`
}

type Hold struct {
	ID        int64     `json:"id"`
	MachineID string    `json:"machine_id"`
	Phase     string    `json:"phase"`
	Since     time.Time `json:"since"`   // start of the phase; for PhaseHold when it was asked for
	Runners   []Runner  `json:"runners"` // with the labels to restore
}

const (
	// maxAnswerAge is how old an answer may be, or ahead of our clock.
	maxAnswerAge = time.Minute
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

// usable reports whether the answer may be acted on.
func (h *Holds) usable(now time.Time) bool {
	if h == nil || !h.Complete || h.AsOf.IsZero() || now.Sub(h.AsOf).Abs() > maxAnswerAge {
		return false
	}
	machines := map[string]bool{}
	for _, x := range h.Holds {
		if x.ID <= 0 || x.MachineID == "" || machines[x.MachineID] ||
			(x.Phase != PhaseHold && x.Phase != PhaseStopSent && x.Phase != PhaseRelease) {
			return false
		}
		machines[x.MachineID] = true
	}
	return true
}

// Codes of a Report.
const (
	NoAnswer      = "no_answer"      // the server gave no whole, recent answer
	HoldLabel     = "hold_label"     // the server looks for another hold label than the file has
	NotListed     = "not_listed"     // a hold for a machine that is not in the file
	NotRead       = "not_read"       // GitHub did not show every runner
	RosterDiffers = "roster_differs" // the runners are not those of the file
	LabelsChanged = "labels_changed" // a label that is neither normal nor ours
	DefaultLabel  = "default_label"  // a runner has a label that GitHub set itself: it can't be held
	HeldEnough    = "held_enough"    // max_held machines are held
	HoldOld       = "hold_old"       // asked for too long ago for a stop
	HeldAlone     = "held_alone"     // held, and no hold explains it
	WriteFailed   = "write_failed"   // GitHub did not take a label, or gave no clear answer
	GitHubFailed  = "github_failed"  // the runner list could not be read
	StillHeld     = "still_held"     // a runner that is not in the file has our hold label
	ListRefused   = "list_refused"   // the file is gone or not valid any more
	RestartNeeded = "restart_needed" // another sign-in, address or switch in the file
	CloudNotRead  = "cloud_not_read" // held alone long enough, but the cloud does not say what the machine does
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
	Seen  map[string][]Runner // by machine: what GitHub shows. No entry, or nil: not read
	Power map[string]string   // by machine: the cloud's word, read this round. "" is not known
	Now   time.Time
	// Alone is that of the round before. It may be lost: then the wait begins
	// again.
	Alone map[string]Alone
}

// Alone is the wait of a held machine that no hold explains.
type Alone struct {
	Since time.Time
	// Power is running or deallocated and what every read since PowerSince
	// said, or "".
	Power      string
	PowerSince time.Time
}

// next is the wait after one more read of the cloud.
func (a Alone) next(power string, now time.Time) Alone {
	if a.Since.IsZero() {
		a.Since = now
	}
	if power != cloudRunning && power != cloudDeallocated {
		return Alone{Since: a.Since}
	}
	if power != a.Power {
		a.Power, a.PowerSince = power, now
	}
	return a
}

func (a Alone) over(now time.Time) bool {
	return now.Sub(a.Since) >= aloneFor && a.Power != "" && now.Sub(a.PowerSince) >= settledFor
}

type Decision struct {
	Writes  []Write
	Reports []Report
	Alone   map[string]Alone // for the next round
}

type state int

const (
	unread state = iota
	differs
	known
)

// view compares what GitHub shows with the file. held and other are runners of
// the file by index; those in neither are normal.
type view struct {
	state       state
	held, other []int
	fixed       bool
}

func (f File) view(m Machine, seen []Runner) view {
	if seen == nil {
		return view{}
	}
	if len(seen) != len(m.Runners) {
		return view{state: differs}
	}
	v := view{state: known}
	for i, want := range m.Runners {
		at := slices.IndexFunc(seen, func(r Runner) bool { return r.GitHubID == want.GitHubID })
		if at < 0 || !sameRunner(seen[at], want) {
			return view{state: differs}
		}
		v.fixed = v.fixed || seen[at].Fixed
		switch labels := seen[at].Labels; {
		case sameLabels(labels, want.Labels):
		case sameLabels(labels, []string{f.HoldLabel}):
			v.held = append(v.held, i)
		default:
			v.other = append(v.other, i)
		}
	}
	return v
}

func sameRunner(a, b Runner) bool {
	return a.GitHubID == b.GitHubID && a.Name == b.Name && strings.EqualFold(a.Scope, b.Scope)
}

// sameLabels: GitHub keeps no order and compares without case.
func sameLabels(a, b []string) bool {
	return maps.Equal(labelSet(a), labelSet(b))
}

func labelSet(labels []string) map[string]bool {
	out := make(map[string]bool, len(labels))
	for _, l := range labels {
		out[strings.ToLower(l)] = true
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

// Decide is the table of SPEC.md "The keeper". It keeps nothing that a restart
// may not lose: the server's holds and GitHub's labels say what is left to do.
func Decide(in Input) Decision {
	out := Decision{Alone: map[string]Alone{}}
	report := func(machine, code string) { out.Reports = append(out.Reports, Report{machine, code}) }

	holds := map[string]Hold{}
	switch {
	case !in.Holds.usable(in.Now):
		report("", NoAnswer)
	case in.Holds.HoldLabel != in.File.HoldLabel:
		// Its proof would never see our hold.
		report("", HoldLabel)
	default:
		for _, h := range in.Holds.Holds {
			holds[h.MachineID] = h
		}
	}

	views := map[string]view{}
	taken := 0 // machines held by us, and those that may be
	for _, m := range in.File.Machines {
		v := in.File.view(m, in.Seen[m.ID])
		views[m.ID] = v
		if v.state != known || len(v.held) > 0 {
			taken++
		}
	}

	// The oldest hold first gets what max_held leaves.
	admitted := map[string]bool{}
	asked := slices.SortedFunc(maps.Values(holds), func(a, b Hold) int { return int(min(1, max(-1, a.ID-b.ID))) })
	for _, h := range asked {
		v, listed := views[h.MachineID]
		if !listed {
			report(h.MachineID, NotListed)
			continue
		}
		if h.Phase != PhaseHold || v.state != known || v.fixed || len(v.other) > 0 || in.Now.Sub(h.Since) > maxHoldAge {
			continue
		}
		if len(v.held) > 0 {
			admitted[h.MachineID] = true
		} else if taken < in.File.MaxHeld {
			admitted[h.MachineID] = true
			taken++
		}
	}

	for _, m := range in.File.Machines {
		v := views[m.ID]
		hold, open := holds[m.ID]
		write := func(i int, held bool) {
			labels := m.Runners[i].Labels
			if held {
				labels = []string{in.File.HoldLabel}
			}
			out.Writes = append(out.Writes, Write{MachineID: m.ID, Runner: m.Runners[i], Hold: held, Labels: slices.Clone(labels)})
		}
		if v.state == unread {
			// The wait goes on: a read that failed says nothing.
			if a, waiting := in.Alone[m.ID]; waiting && !open {
				out.Alone[m.ID] = Alone{Since: a.Since}
			}
			report(m.ID, NotRead)
			continue
		}
		if v.state == differs || open && !sameRoster(m, hold.Runners) {
			report(m.ID, RosterDiffers)
			continue
		}
		if !open {
			if len(v.held) == 0 {
				continue
			}
			a := in.Alone[m.ID].next(in.Power[m.ID], in.Now)
			out.Alone[m.ID] = a
			if !a.over(in.Now) {
				report(m.ID, HeldAlone)
				if in.Now.Sub(a.Since) >= aloneFor && in.Power[m.ID] == "" {
					report(m.ID, CloudNotRead)
				}
				continue
			}
		}
		if open && hold.Phase == PhaseStopSent {
			continue
		}
		if len(v.other) > 0 {
			report(m.ID, LabelsChanged)
		}
		if !open || hold.Phase == PhaseRelease {
			for _, i := range v.held {
				write(i, false)
			}
			continue
		}
		if len(v.other) > 0 || len(v.held) == len(m.Runners) {
			continue
		}
		if !admitted[m.ID] {
			code := HeldEnough
			if v.fixed {
				code = DefaultLabel
			} else if in.Now.Sub(hold.Since) > maxHoldAge {
				code = HoldOld
			}
			report(m.ID, code)
			continue
		}
		for i := range m.Runners {
			if !slices.Contains(v.held, i) {
				write(i, true)
			}
		}
	}
	return out
}
