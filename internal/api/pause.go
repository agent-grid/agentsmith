package api

import (
	"regexp"
	"slices"
	"time"
)

// PauseLook.State: what one look at the local pause of a machine showed
// (SPEC.md §3.10 "The local pause").
const (
	PauseNoCommand = "no_command" // the command is not installed
	PauseUnknown   = "unknown"    // no answer that says how things are; Reason says why
	PauseIdle      = "idle"       // no pause is open
	PausePaused    = "paused"
	PauseSealed    = "sealed"
	PauseUndoing   = "undoing"

	// PauseNotReported is only in MachinePause.State: the agent said nothing
	// about the command, because it is an older one.
	PauseNotReported = "not_reported"
)

// PauseLook.Reason, with PauseUnknown only.
const (
	PausePending   = "pending"    // the agent has just started and has no answer yet
	PauseTimeout   = "timeout"    // no answer in time
	PauseFailed    = "failed"     // the command could not be run, or said nothing: sudo may not allow it
	PauseBadAnswer = "bad_answer" // unreadable, or not known here
	PauseNoState   = "no_state"   // the command itself can't tell; Code says why

	// PauseOld is only in MachinePause.Reason: the machine is not current.
	PauseOld = "old"
)

// PauseOtherCode stands for a code that is not known here. It is kept, because
// an answer without a code says that all is as it should be.
const PauseOtherCode = "other"

// PauseWorking is the code while another call is at work: ask again. It is no
// failure; one that is older comes before it.
const PauseWorking = "working"

// Whether the runners of a pause were ended. What is missing or not known here
// is PauseKilledUnknown, never "no".
const (
	PauseKilledYes     = "yes" // or may have been
	PauseKilledNo      = "no"
	PauseKilledUnknown = "unknown"
)

// PauseEnded.How. A value that is not known here is PauseHowUnknown.
const (
	PauseHowNone    = "none" // no pause since the installation
	PauseHowUnknown = "unknown"
)

var (
	pauseHows     = []string{"thaw", "timer", "refused", "release", PauseHowNone, PauseHowUnknown}
	pauseOutcomes = []string{"failed", "off", "never_sent"}
)

// maxPauseRunners is how many runners the owner's file can name.
const maxPauseRunners = 64

// pauseCodes are the codes of agentsmith-pause (SPEC.md §3.10).
var pauseCodes = []string{
	"bad_request", "bad_signature", "other_host", "other_boot", "expired", "old_request", "repeated",
	"pause_open", "over", "not_paused", "sealed", "not_off", "too_late", "undoing",
	"runner_busy", "runner_inactive", "runner_unknown", "runner_not_idle", "runner_changed",
	"account_root", "account_agent", "account_sudo", "account_group", "account_active",
	"start_condition", "other_stop", "systemd_version", "owner_file", "gate_refused",
	"busy", "not_root", "state_failed", "system_failed", "timer_failed",
	"freeze_failed", "thaw_failed", "gate_open_failed", "audit_failed", "kill_failed", "start_failed",
	PauseWorking, PauseOtherCode,
}

var (
	pauseIDRE   = regexp.MustCompile(`^[0-9a-f]{32}$`)
	pauseBootRE = regexp.MustCompile(`^[0-9a-f]{12}$`)
)

// maxPauseS bounds the seconds in a look: ten years.
const maxPauseS = 10 * 365 * 24 * 3600

// PauseLook is one look at the local pause of a machine: what the agent was
// told by the command's status, or why it knows nothing.
type PauseLook struct {
	State     string `json:"state"`                // Pause*
	Reason    string `json:"reason,omitempty"`     // why it is unknown
	Code      string `json:"code,omitempty"`       // the command's: why it is not as asked
	ID        string `json:"id,omitempty"`         // of the pause; with idle the last one
	FrozenFor int64  `json:"frozen_for,omitempty"` // seconds since the first listener was stopped; absent once all run again or have ended
	// Since the way back began (undoing) and since the runners were ended.
	// Absent after a restart of the machine, and from a command that doesn't
	// say.
	UndoingFor int64  `json:"undoing_for,omitempty"`
	Killed     string `json:"killed,omitempty"` // PauseKilled*, of the open pause; with PauseNoState too
	KilledAgo  int64  `json:"killed_ago,omitempty"`
	// By the machine's own clock. Only to show, never to decide anything.
	KilledAtUnreliable time.Time   `json:"killed_at_unreliable,omitzero"`
	Last               *PauseEnded `json:"last,omitempty"` // the last pause that ended; nil: not known

	Boot    string    `json:"boot,omitempty"`     // the boot in which the agent looked, as in DrainReport.Boot
	UptimeS int64     `json:"uptime_s,omitempty"` // since that boot: orders the looks of one boot, whatever the clock does
	At      time.Time `json:"at"`                 // on the agent's clock in a heartbeat, on the server's in Machine
}

// PauseEnded is the last pause that ended, as the command tells it. The seconds
// count back from the look and are absent after a restart of the machine.
type PauseEnded struct {
	How                string    `json:"how"`
	Code               string    `json:"code,omitempty"`    // why it was refused
	Outcome            string    `json:"outcome,omitempty"` // of the power-off, if a request named one
	ID                 string    `json:"id,omitempty"`
	Boot               string    `json:"boot,omitempty"`    // in which it began
	Runners            []int64   `json:"runners,omitempty"` // GitHub's ids; absent: not known
	EndedAgo           int64     `json:"ended_ago,omitempty"`
	EndedAtUnreliable  time.Time `json:"ended_at_unreliable,omitzero"`
	Killed             string    `json:"killed"` // PauseKilled*
	KilledAgo          int64     `json:"killed_ago,omitempty"`
	KilledAtUnreliable time.Time `json:"killed_at_unreliable,omitzero"`
}

func checkedCode(code string) string {
	if code != "" && !slices.Contains(pauseCodes, code) {
		return PauseOtherCode
	}
	return code
}

func checkedSeconds(s int64) int64 {
	if s < 0 || s > maxPauseS {
		return 0
	}
	return s
}

// checkedKilled is what is known about the end of the runners. A time without
// a "yes" is a contradiction.
func checkedKilled(killed string, ago int64, at time.Time) (string, int64, time.Time) {
	switch {
	case killed == PauseKilledYes:
		return killed, checkedSeconds(ago), at
	case killed == PauseKilledNo && ago == 0 && at.IsZero():
		return killed, 0, time.Time{}
	}
	return PauseKilledUnknown, 0, time.Time{}
}

func (e *PauseEnded) checked() *PauseEnded {
	if e == nil {
		return nil
	}
	out := PauseEnded{How: e.How, Code: checkedCode(e.Code), Outcome: e.Outcome, EndedAgo: checkedSeconds(e.EndedAgo), EndedAtUnreliable: e.EndedAtUnreliable}
	if !slices.Contains(pauseHows, e.How) || e.How == PauseHowNone && e.ID != "" {
		out.How = PauseHowUnknown
	}
	if out.How == PauseHowNone {
		return &PauseEnded{How: PauseHowNone, Killed: PauseKilledNo}
	}
	if e.Outcome != "" && !slices.Contains(pauseOutcomes, e.Outcome) {
		out.Outcome = PauseHowUnknown
	}
	if pauseIDRE.MatchString(e.ID) {
		out.ID = e.ID
	}
	if pauseBootRE.MatchString(e.Boot) {
		out.Boot = e.Boot
	}
	if len(e.Runners) <= maxPauseRunners && !slices.ContainsFunc(e.Runners, func(id int64) bool { return id < 1 }) {
		out.Runners = slices.Clone(e.Runners)
	}
	out.Killed, out.KilledAgo, out.KilledAtUnreliable = checkedKilled(e.Killed, e.KilledAgo, e.KilledAtUnreliable)
	return &out
}

// Open says whether the look showed an open pause.
func (l PauseLook) Open() bool {
	return l.State == PausePaused || l.State == PauseSealed || l.State == PauseUndoing
}

// Checked is the look with known values only. Agent and server both use it.
// What is not in order becomes unknown, never idle.
func (l PauseLook) Checked() PauseLook {
	out := PauseLook{State: l.State, UptimeS: l.UptimeS, At: l.At}
	if pauseBootRE.MatchString(l.Boot) {
		out.Boot = l.Boot
	}
	if out.UptimeS < 0 || out.UptimeS > maxPauseS {
		out.UptimeS = 0
	}
	code := checkedCode(l.Code)
	if l.State == PauseIdle && code == PauseWorking {
		// A pause may be about to begin.
		l.State, l.Reason, out.State = PauseUnknown, PauseNoState, PauseUnknown
	}
	bad := out
	bad.State, bad.Reason = PauseUnknown, PauseBadAnswer
	switch {
	case l.State == PauseNoCommand:
		return out
	case l.State == PauseUnknown:
		switch l.Reason {
		case PauseNoState:
			out.Code, out.Last = code, l.Last.checked()
			out.Killed, out.KilledAgo, out.KilledAtUnreliable = checkedKilled(l.Killed, l.KilledAgo, l.KilledAtUnreliable)
		case PausePending, PauseTimeout, PauseFailed, PauseBadAnswer:
		default:
			return bad
		}
		out.Reason = l.Reason
		return out
	case l.State != PauseIdle && !l.Open(),
		out.Boot == "" || out.UptimeS == 0, // it could not be told from an older one
		l.ID != "" && !pauseIDRE.MatchString(l.ID),
		l.ID == "" && (l.State == PausePaused || l.State == PauseUndoing),
		l.FrozenFor < 0 || l.FrozenFor > maxPauseS,
		l.State == PauseIdle && (code != "" || l.FrozenFor != 0 || l.Killed != ""):
		return bad
	}
	out.Code, out.ID, out.FrozenFor, out.Last = code, l.ID, l.FrozenFor, l.Last.checked()
	if l.State == PauseUndoing {
		out.UndoingFor = checkedSeconds(l.UndoingFor)
	}
	if l.Open() {
		out.Killed, out.KilledAgo, out.KilledAtUnreliable = checkedKilled(l.Killed, l.KilledAgo, l.KilledAtUnreliable)
	}
	return out
}

// MachinePause is what the server knows about a machine's local pause. It only
// shows: nothing here asks a machine for anything.
type MachinePause struct {
	// State is that of Last while the machine is current, else PauseUnknown
	// with Reason PauseOld; PauseNotReported when its agent says nothing.
	State  string     `json:"state"`
	Reason string     `json:"reason,omitempty"`
	Last   *PauseLook `json:"last,omitempty"`
	// LastOpen is the last look that showed an open pause. Only a later look
	// that shows idle settles it: LastOpenEndedAt is the time of that look.
	LastOpen        *PauseLook `json:"last_open,omitempty"`
	LastOpenEndedAt *time.Time `json:"last_open_ended_at,omitempty"`
	// Recent are the pauses the server knows by their id, the newest first,
	// also one that began and ended between two looks.
	Recent []PauseRecord `json:"recent,omitempty"`
}

// PauseRecord is one pause as the server has put it together from all looks.
// When the runners were paused, when they were ended and when the pause ended
// are three separate times.
type PauseRecord struct {
	ID       string    `json:"id"`
	Boot     string    `json:"boot,omitempty"` // in which it began
	Open     bool      `json:"open"`
	How      string    `json:"how,omitempty"` // once it is over, as in PauseEnded
	Code     string    `json:"code,omitempty"`
	Outcome  string    `json:"outcome,omitempty"`
	Runners  []int64   `json:"runners,omitempty"` // absent: not known
	Killed   string    `json:"killed"`            // PauseKilled*
	PausedAt PauseTime `json:"paused_at"`
	KilledAt PauseTime `json:"killed_at"` // empty when Killed is "no"
	EndedAt  PauseTime `json:"ended_at"`
	// By the machine's own clock. Only to show, never to decide anything.
	KilledAtUnreliable time.Time `json:"killed_at_unreliable,omitzero"`
	EndedAtUnreliable  time.Time `json:"ended_at_unreliable,omitzero"`
}

// PauseTime is when something happened, on the server's clock. At is absent
// when the machine could not say how long ago it was. Then only the bounds are
// known: the last look before it and the first one after it. Each is absent
// when there was no such look.
type PauseTime struct {
	At        *time.Time `json:"at,omitempty"`
	NotBefore *time.Time `json:"not_before,omitempty"`
	NotAfter  *time.Time `json:"not_after,omitempty"`
}
