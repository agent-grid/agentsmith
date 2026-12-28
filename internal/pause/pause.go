// Package pause is the root command agentsmith-pause (SPEC.md §3.10, "The
// local pause"). It keeps new jobs off the idle runners of a machine until a
// power-off of that machine is settled, and lets them run again. One signed
// request comes in on stdin, one answer goes out on stdout.
//
// The logic is in engine.go. It knows the machine only through the interface
// system, so that a test can put an event or a crash between any two steps.
package pause

import "time"

const (
	// Name is the name under which this binary is the command.
	Name = "agentsmith-pause"
	// Path is the root-owned copy that sudo and the timer run. An upgrade of
	// agentsmith leaves it alone.
	Path = "/usr/local/libexec/" + Name

	ownerPath = "/etc/agentsmith/allow-pause.json"
	stateDir  = "/var/lib/agentsmith-pause"
	holdName  = "hold"
	// dropInName sorts late, as a later drop-in could reset the condition.
	dropInName = "zz-" + Name + ".conf"
	// dropIn is the start condition: while the hold is there, systemd starts
	// none of the listed runner services, whatever becomes of this command.
	dropIn = "# AgentSmith, SPEC.md §3.10: no start of this runner while a power-off of this\n" +
		"# machine is not settled.\n" +
		"[Unit]\nConditionPathExists=!" + stateDir + "/" + holdName + "\n"

	maxInput = 4 << 10
)

// States in an answer. A pause that is open is in one of the last three.
// There is none for "being set up": what is not confirmed is to be undone.
const (
	stateIdle    = "idle"
	statePaused  = "paused"  // the timer ends it
	stateSealed  = "sealed"  // only a settled outcome ends it
	stateUndoing = "undoing" // not all is undone yet; the timer tries again
)

// What a listed runner does, in an answer.
const (
	runnerFrozen  = "frozen"  // the same processes as at the pause, idle, stopped and frozen
	runnerHeld    = "held"    // not running, and systemd will not start it
	runnerRunning = "running" // neither stopped nor frozen
	runnerOther   = "other"
)

// Whether the log of a listener shows a job that it has taken and not
// finished. The runner's account can write to that log, so a yes and an
// unknown refuse, and a no allows nothing.
const (
	acceptedYes     = "yes"
	acceptedNo      = "no"
	acceptedUnknown = "unknown"
)

// answer is what goes out. The exit code is 0 only without a Code.
type answer struct {
	V         int            `json:"v"`
	State     string         `json:"state,omitempty"`      // empty when it can't be read
	Code      string         `json:"code,omitempty"`       // why it is not as asked
	Runner    int64          `json:"runner,omitempty"`     // GitHub's id of the runner Code is about
	ID        string         `json:"id,omitempty"`         // the pause State is about; with idle the last one
	Boot      string         `json:"boot,omitempty"`       // this boot
	PauseBoot string         `json:"pause_boot,omitempty"` // the boot in which the pause began
	FrozenFor int64          `json:"frozen_for,omitempty"` // seconds since the first listener was stopped, rounded up
	ThawIn    int64          `json:"thaw_in,omitempty"`    // seconds until the timer ends the pause
	Runners   []runnerAnswer `json:"runners,omitempty"`
	At        time.Time      `json:"at"`
}

type runnerAnswer struct {
	ID       int64  `json:"id"`
	State    string `json:"state"`
	Accepted string `json:"accepted,omitempty"` // empty when the listener from the pause is gone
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
	codeTooLate   = "too_late" // the runners have been frozen for too long to seal that
	codeUndoing   = "undoing"

	// The machine.
	codeRunnerBusy     = "runner_busy"      // a job runs, or the log says that one was taken
	codeAccepted       = "accepted_unknown" // the log does not say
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
	codeOwner          = "owner_file"
	codeGate           = "gate_refused"

	// The work itself.
	codeBusy     = "busy" // another call holds the lock
	codeState    = "state_failed"
	codeSystem   = "system_failed"
	codeTimer    = "timer_failed"
	codeFreeze   = "freeze_failed"
	codeThaw     = "thaw_failed"
	codeStart    = "start_failed"
	codeGateOpen = "gate_open_failed"
	codeAudit    = "audit_failed"
)

// refusal says why something is not as asked.
type refusal struct {
	code   string
	runner int64
	cause  error // for the log: our own words and exit codes, no output of a program
}

func (r *refusal) Error() string {
	if r.cause != nil {
		return r.code + ": " + r.cause.Error()
	}
	return r.code
}

func refuse(code string) *refusal { return &refusal{code: code} }

func (r *refusal) of(runner int64) *refusal   { r.runner = runner; return r }
func (r *refusal) because(err error) *refusal { r.cause = err; return r }
