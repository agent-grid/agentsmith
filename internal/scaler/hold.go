package scaler

import (
	"slices"
	"strings"
	"time"
)

// A stop is sent only while new work is held: the machine's owner has put the
// stop's label on every runner in place of its own and taken the listeners
// offline (SPEC.md §3.10). AgentSmith changes no runner; it only checks.

// HoldLabel begins the label of a stop. The id of the stop follows, so that no
// other hold, and none of an earlier stop, is taken for it.
const HoldLabel = "agentsmith-stop-"

// Why a hold is not complete, or not over.
const (
	HoldWaits    = "hold_waits"    // a runner is not held yet, or still online
	HoldRoster   = "hold_roster"   // the machine's runners are not those that were to be held
	HoldForeign  = "hold_foreign"  // a runner carries another hold
	HoldNotIdle  = "hold_not_idle" // a runner has work
	HoldUnproven = "hold_unproven" // the looks and the agent's reports don't prove it yet
	HoldLabels   = "hold_labels"   // a runner's labels are not back
)

// Listener is a runner as GitHub lists it. Its id is unique in its scope only.
type Listener struct {
	Scope    string   `json:"scope"`
	ID       int64    `json:"id"`
	Name     string   `json:"name"`
	Labels   []string `json:"labels"`             // the custom ones
	Defaults []string `json:"defaults,omitempty"` // GitHub's own, which nobody can take away
	Online   bool     `json:"-"`
	Busy     bool     `json:"-"`
}

func (l Listener) is(o Listener) bool {
	return l.ID == o.ID && strings.EqualFold(l.Scope, o.Scope)
}

// Look is one read of all of a machine's runners at GitHub.
type Look struct {
	Began     time.Time // when the oldest of its requests began
	Listeners []Listener
}

// holdReports is how far apart the two reports of the agent have to be. It
// reports every 10 seconds, so the second one saw the machine after the first
// look.
const holdReports = 12 * time.Second

// Report is what the machine's agent said of it.
type Report struct {
	At       time.Time // when the server got it: the machine's clock may differ
	Complete bool      // it could see every process
	Working  bool      // it saw a job
}

// HoldSeen tells whether one look shows the whole roster held by label, else why
// not and which runner is the reason.
func HoldSeen(roster []Listener, label string, look Look) (why, runner string) {
	if len(roster) == 0 || label == "" {
		return HoldRoster, ""
	}
	if why, runner := sameRoster(roster, look.Listeners); why != "" {
		return why, runner
	}
	for _, l := range look.Listeners {
		if l.Busy {
			return HoldNotIdle, l.Name
		}
	}
	for _, l := range look.Listeners {
		was := roster[slices.IndexFunc(roster, l.is)]
		for _, have := range l.Labels {
			if !strings.EqualFold(have, label) && !hasLabel(was.Labels, have) {
				return HoldForeign, l.Name
			}
		}
	}
	for _, l := range look.Listeners {
		if l.Online || len(l.Labels) != 1 || !strings.EqualFold(l.Labels[0], label) {
			return HoldWaits, l.Name
		}
	}
	return "", ""
}

// HoldProven tells whether the machine may be turned off now. In this order:
// a look at GitHub that shows the roster held, two reports of the agent without
// a job, and another look like the first. firstOver is when the first look
// ended.
func HoldProven(roster []Listener, label string, first Look, firstOver time.Time, agent [2]Report, second Look) (why, runner string) {
	for _, look := range []Look{first, second} {
		if why, runner := HoldSeen(roster, label, look); why != "" {
			return why, runner
		}
	}
	if agent[0].Working || agent[1].Working {
		return HoldNotIdle, ""
	}
	if first.Began.IsZero() || firstOver.Before(first.Began) || !agent[0].Complete || !agent[1].Complete ||
		!agent[0].At.After(firstOver) || agent[1].At.Sub(agent[0].At) < holdReports || !second.Began.After(agent[1].At) {
		return HoldUnproven, ""
	}
	return "", ""
}

// HoldReleased tells whether every runner has its own labels back. What someone
// added meanwhile stays, and is no reason against it.
func HoldReleased(roster []Listener, label string, look Look) (why, runner string) {
	if why, runner := sameRoster(roster, look.Listeners); why != "" {
		return why, runner
	}
	for _, l := range look.Listeners {
		was := roster[slices.IndexFunc(roster, l.is)]
		if hasLabel(l.Labels, label) || slices.ContainsFunc(was.Labels, func(w string) bool { return !hasLabel(l.Labels, w) }) {
			return HoldLabels, l.Name
		}
	}
	return "", ""
}

// sameRoster: exactly the runners that were written down, each once, under the
// same names. One that is gone or new makes the whole list unproven.
func sameRoster(roster, now []Listener) (why, runner string) {
	for _, l := range now {
		if n := countOf(now, l); l.ID <= 0 || n != 1 || !slices.ContainsFunc(roster, func(r Listener) bool { return r.is(l) && strings.EqualFold(r.Name, l.Name) }) {
			return HoldRoster, l.Name
		}
	}
	for _, r := range roster {
		if countOf(now, r) != 1 {
			return HoldRoster, r.Name
		}
	}
	return "", ""
}

func countOf(in []Listener, l Listener) (n int) {
	for _, o := range in {
		if o.is(l) {
			n++
		}
	}
	return n
}

func hasLabel(in []string, l string) bool {
	return slices.ContainsFunc(in, func(h string) bool { return strings.EqualFold(h, l) })
}
