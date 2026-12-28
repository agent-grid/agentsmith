// Package pause is the root command agentsmith-pause (SPEC.md §3.10, "The
// local pause"). It keeps new jobs off the idle runners of a machine until a
// power-off of that machine is settled, and lets them run again. One signed
// request comes in on stdin, one answer goes out on stdout.
//
// The logic is in engine.go. It knows the machine only through the interface
// system, so that a test can put an event or a crash between any two steps.
package pause

import (
	"errors"
	"time"
)

const (
	// Name is the name under which this binary is the command.
	Name = "agentsmith-pause"
	// Path is the root-owned copy that sudo and the timer run. An upgrade of
	// agentsmith leaves it alone.
	Path = "/usr/local/libexec/" + Name

	ownerPath = "/etc/agentsmith/allow-pause.json"
	stateDir  = "/var/lib/agentsmith-pause"
	// The hold is under /run, which is empty after every restart of the machine:
	// the runners then start as always, and no seal from before counts any more.
	holdDir  = "/run/agentsmith-pause"
	holdName = "hold"
	// startCondition is the ExecCondition= of every listed runner service: while
	// the hold is there, systemd starts none of them, whatever becomes of this
	// command. A Condition...= would not do: systemd skips those when it starts a
	// service again by itself.
	startCondition = testProgram + " ! -e " + holdDir + "/" + holdName
	testProgram    = "/usr/bin/test"

	// The versions of systemd that the pause can work with. An older one does not
	// show every link by which another unit stops a runner. A later one starts no
	// service that was ended while it was frozen, until the machine restarts.
	minSystemd, maxSystemd = 249, 255

	maxInput = 4 << 10
)

// States in an answer. A pause that is open is in one of the last three.
// There is none for "being set up": what is not confirmed is to be undone.
const (
	stateIdle    = "idle"
	statePaused  = "paused"  // the runners are frozen; the timer ends it
	stateSealed  = "sealed"  // the runners have ended; only a settled outcome or a restart ends it
	stateUndoing = "undoing" // not all is undone yet; the timer tries again
)

// What a listed runner does, in an answer.
const (
	runnerFrozen  = "frozen"  // the same processes as at the pause, idle, stopped and frozen
	runnerHeld    = "held"    // ended, and systemd will not start it
	runnerRunning = "running" // neither stopped nor frozen
	runnerOther   = "other"
)

// answer is what goes out. The exit code is 0 only without a Code.
type answer struct {
	V         int            `json:"v"`
	State     string         `json:"state,omitempty"`      // empty when it can't be read
	Code      string         `json:"code,omitempty"`       // why it is not as asked
	Runner    int64          `json:"runner,omitempty"`     // GitHub's id of the runner Code is about
	Unit      string         `json:"unit,omitempty"`       // the unit that needed_unit is about
	ID        string         `json:"id,omitempty"`         // the pause State is about; with idle the last one
	Boot      string         `json:"boot,omitempty"`       // this boot
	PauseBoot string         `json:"pause_boot,omitempty"` // the boot in which the pause began
	FrozenFor int64          `json:"frozen_for,omitempty"` // seconds since the first listener was stopped, rounded up, unless all have ended
	ThawIn    int64          `json:"thaw_in,omitempty"`    // seconds until the timer ends the pause
	Runners   []runnerAnswer `json:"runners,omitempty"`
	Needs     []need         `json:"needs,omitempty"` // what the listed services need, for the owner to see
	At        time.Time      `json:"at"`
}

type runnerAnswer struct {
	ID    int64  `json:"id"`
	State string `json:"state"`
}

// Codes, by what they are about.
const (
	// The request.
	codeRequest   = "bad_request"   // not in the form, or not for this key to ask
	codeSignature = "bad_signature" // unknown key or wrong signature
	codeHost      = "other_host"
	codeBoot      = "other_boot"
	codeExpired   = "expired" // or valid for more than two minutes
	codeOld       = "old_request"
	codeRepeated  = "repeated"   // taken before, and the state is not what it asked for
	codeOpen      = "pause_open" // another pause is on
	codeOver      = "over"       // the pause with this id has ended
	codeNotPaused = "not_paused"
	codeSealed    = "sealed"   // a sealed pause ends only with an outcome
	codeNotOff    = "not_off"  // "off" is said of a machine that has not restarted
	codeTooLate   = "too_late" // the runners have been frozen for too long to end them
	codeUndoing   = "undoing"

	// The machine.
	codeRunnerBusy     = "runner_busy"
	codeRunnerInactive = "runner_inactive"
	codeRunnerUnknown  = "runner_unknown"  // one that is not in the owner's file
	codeRunnerNotIdle  = "runner_not_idle" // something else is in its service: an update, or what a job left
	codeRunnerChanged  = "runner_changed"  // not what it was when the pause began
	codeAccountRoot    = "account_root"
	codeAccountAgent   = "account_agent"
	codeAccountSudo    = "account_sudo"
	codeAccountGroup   = "account_group"
	codeAccountActive  = "account_active" // something else runs as a runner's account
	codeCondition      = "start_condition"
	codeOtherStop      = "other_stop"  // another unit would stop a listed service, and so wake it
	codeNeeded         = "needed_unit" // one that a listed service needs is not active, or about to change
	codeSystemd        = "systemd_version"
	codeOwner          = "owner_file"
	codeGate           = "gate_refused"

	// The work itself.
	codeBusy     = "busy" // another call holds the lock
	codeState    = "state_failed"
	codeSystem   = "system_failed"
	codeTimer    = "timer_failed"
	codeFreeze   = "freeze_failed"
	codeKill     = "kill_failed" // a runner has not ended, or its service is not off
	codeThaw     = "thaw_failed"
	codeStart    = "start_failed" // the hold can't be removed, or a service does not run again
	codeGateOpen = "gate_open_failed"
	codeAudit    = "audit_failed"
)

// refusal says why something is not as asked.
type refusal struct {
	code   string
	runner int64
	unit   string
	cause  error // for the log: our own words and exit codes, no output of a program
}

func (r *refusal) Error() string {
	if r.cause != nil {
		return r.code + ": " + r.cause.Error()
	}
	return r.code
}

func (r *refusal) Unwrap() error { return r.cause }

func refuse(code string) *refusal { return &refusal{code: code} }

func codeOf(err error) string {
	var r *refusal
	if errors.As(err, &r) {
		return r.code
	}
	return ""
}

func (r *refusal) of(runner int64) *refusal   { r.runner = runner; return r }
func (r *refusal) about(unit string) *refusal { r.unit = unit; return r }
func (r *refusal) because(err error) *refusal { r.cause = err; return r }
