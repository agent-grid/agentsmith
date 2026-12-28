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

// pauseCodes are the codes of agentsmith-pause (SPEC.md §3.10).
var pauseCodes = []string{
	"bad_request", "bad_signature", "other_host", "other_boot", "expired", "old_request", "repeated",
	"pause_open", "over", "not_paused", "sealed", "not_off", "too_late", "undoing",
	"runner_busy", "runner_inactive", "runner_unknown", "runner_not_idle", "runner_changed",
	"account_root", "account_agent", "account_sudo", "account_group", "account_active",
	"start_condition", "other_stop", "systemd_version", "owner_file", "gate_refused",
	"busy", "not_root", "state_failed", "system_failed", "timer_failed",
	"freeze_failed", "thaw_failed", "gate_open_failed", "audit_failed", "kill_failed", "start_failed",
	PauseOtherCode,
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
	State     string    `json:"state"`                // Pause*
	Reason    string    `json:"reason,omitempty"`     // why it is unknown
	Code      string    `json:"code,omitempty"`       // the command's: why it is not as asked
	ID        string    `json:"id,omitempty"`         // of the pause; with idle the last one
	FrozenFor int64     `json:"frozen_for,omitempty"` // seconds since the first listener was stopped; absent once all run again or have ended
	Boot      string    `json:"boot,omitempty"`       // the boot in which the agent looked, as in DrainReport.Boot
	UptimeS   int64     `json:"uptime_s,omitempty"`   // since that boot: orders the looks of one boot, whatever the clock does
	At        time.Time `json:"at"`                   // on the agent's clock in a heartbeat, on the server's in Machine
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
	code := l.Code
	if code != "" && !slices.Contains(pauseCodes, code) {
		code = PauseOtherCode
	}
	bad := out
	bad.State, bad.Reason = PauseUnknown, PauseBadAnswer
	switch {
	case l.State == PauseNoCommand:
		return out
	case l.State == PauseUnknown:
		switch l.Reason {
		case PauseNoState:
			out.Code = code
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
		l.State == PauseIdle && (code != "" || l.FrozenFor != 0):
		return bad
	}
	out.Code, out.ID, out.FrozenFor = code, l.ID, l.FrozenFor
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
}
