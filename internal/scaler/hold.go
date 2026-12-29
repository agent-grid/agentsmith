package scaler

import (
	"slices"
	"strings"
	"time"
)

// StopHoldLabel is the only label that a runner has while its machine is held
// before a stop (SPEC.md §3.10 "The hold before a stop"). GitHub compares
// labels without case. No workflow may ask for it.
const StopHoldLabel = "stop-hold"

// StopHoldWait is how long every whole read has to show the runners without job
// labels before their machine may be stopped. GitHub may have offered one a job
// just before the labels went. Measured, on repository runners on Linux, and not
// documented by GitHub: a job was offered about 3, 78 and 154 s after it was
// created, and in every case seen GitHub gave it up after 225 to 226 s. That
// leaves 74 s to see its end, enough for reads a minute apart. 240 s would have
// left 14 s.
const StopHoldWait = 300 * time.Second

// StopHoldSettle is how long after its end a hold stays open at least, so that it
// still explains a stop-hold that comes late. The keeper writes a label at most
// 75 s after it asked which machines are held: an answer is good for 60 s, and a
// write takes up to 15 s. The rest is for GitHub to show it.
const StopHoldSettle = 2 * time.Minute

// The phases of a hold as programs outside see them (MCP scaler_holds). A
// closed hold is not shown.
const (
	HoldWanted  = "hold"
	HoldSent    = "stop_sent"
	HoldRelease = "release"
)

// Listener is a runner that is to take no job before its machine is stopped
// (SPEC.md §3.10 "The hold before a stop"). Its id is unique in its scope only.
type Listener struct {
	Scope string `json:"scope"`
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	// Labels are all it had in the last read before the hold was asked for,
	// exactly as GitHub gave them. nil: not known.
	Labels []string `json:"labels"`
}

// Why a runner with the labels it had before can't be held.
const (
	LabelsUnknown = "labels_unknown" // GitHub did not say which it has
	NoJobLabels   = "no_job_labels"  // it has none: nobody can say what it is there for
	HeldAlready   = "held_already"   // stop-hold is among them, so somebody else holds it
)

// CantHold is why the runner can't be held, "" when it can: what it is there for
// must be known, or the hold would hide the very job that needs its machine.
func (l Listener) CantHold() string {
	switch {
	case l.Labels == nil:
		return LabelsUnknown
	case len(l.Labels) == 0:
		return NoJobLabels
	case slices.ContainsFunc(l.Labels, func(x string) bool { return strings.EqualFold(x, StopHoldLabel) }):
		return HeldAlready
	}
	return ""
}
