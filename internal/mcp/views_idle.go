package mcp

import "time"

// Why it is not known since when a machine or a runner is idle.
const (
	IdleBusy          = "busy"
	IdleNoReport      = "no_report"
	IdleRunnerMissing = "runner_missing"
	IdleNoListener    = "no_listener"
	IdleNotProven     = "not_proven"
	IdleNoRunners     = "no_runners"
)

// Idle is since when a machine or a runner is idle, by its agent's reports:
// Since and ReportedAt together, or Unknown alone.
type Idle struct {
	Since      *Time  `json:"since,omitempty"`
	ReportedAt *Time  `json:"reported_at,omitempty"`
	Unknown    string `json:"unknown,omitempty"`
}

// IdleFrom is one that is known.
func IdleFrom(since, reported time.Time) Idle {
	return Idle{Since: TimePtr(&since), ReportedAt: TimePtr(&reported)}
}

// RunnerListText is for get_machine's description.
const RunnerListText = "runners is as of runners_as_of, which can be older than last_seen_at: a report can come without a list of runners. " +
	"With runners_current false, don't take busy: false as true now. " +
	"Both only date the list: the agent looked up to about 17 s before runners_as_of, and a job may have started since, so follow idle too. "

// IdleText is for the tools' descriptions.
const IdleText = "To stop idle machines use idle: since and reported_at, or unknown with a reason. " +
	"Never stop a machine whose idle is missing, or unknown for any reason, also one you don't know, or whose reported_at is over 30 s before as_of (the server's clock, not yours). " +
	"A job that starts and ends between two reports, about 10 s apart, is not seen, and one may be arriving: check for work again right before you stop it."

const idleWhy = "Not known to be idle: don't stop it, also for a reason not listed here. busy: a job is running. no_report: the last report is over 30 s old, or there is none. " +
	"no_listener: a runner's listener is not running. not_proven: the agent can't see for sure that a runner has no job."

func idleObj(desc string, unknown Schema) Schema {
	return Obj(map[string]Schema{
		"since":       timeS("Idle since then, by the server's clock: the first idle report in a row. A gap of over 30 s between two reports, a boot, a runner that joins and one that goes start it again, so it is never too early for them."),
		"reported_at": timeS("The last report behind it. Compare it with as_of."),
		"unknown":     unknown,
	}).With("description", desc)
}

var machineIdleSchema = idleObj("Since when all runners of the machine are idle, by its agent's reports, not GitHub's: either since and reported_at, or unknown.",
	Enum(idleWhy+" runner_missing: a runner that the agent reported before is gone from its reports, and nothing says that it was removed: GitHub still lists it, or no list can say (24 h at most). no_runners: the agent reports none.",
		IdleBusy, IdleNoReport, IdleRunnerMissing, IdleNoListener, IdleNotProven, IdleNoRunners))

var runnerIdleSchema = idleObj("The same for this runner alone. To stop the machine use machine.idle.",
	Enum(idleWhy, IdleBusy, IdleNoReport, IdleNoListener, IdleNotProven))
