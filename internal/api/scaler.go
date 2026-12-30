package api

import "time"

// Start and stop of machines that exist (SPEC.md §3.10).

// ScalerSettings.Mode.
const (
	ScalerOff    = "off"
	ScalerDryRun = "dry_run"
)

// ScalerAction.Kind.
const ScalerAuto = "auto" // really done; ScalerDryRun: only decided

// ScalerSettings is Settings.scaler.
type ScalerSettings struct {
	Mode string `json:"mode"`
	// StopEnabled and StartEnabled make it act, each on its own; without them it
	// is a dry run. Turning one on needs the admin password and every gate
	// (409 scaler_*). A mode sent without them turns both off.
	StopEnabled  bool            `json:"stop_enabled"`
	StartEnabled bool            `json:"start_enabled"`
	Azure        ScalerAzure     `json:"azure"`
	Machines     []ScalerMachine `json:"machines"`        // at most 200; no other is ever started or stopped
	Tag          string          `json:"tag"`             // what a machine must carry in Azure to be acted on: "name" or "name=value"
	WaitS        int             `json:"wait_s"`          // 30–21600
	IdleS        int             `json:"idle_s"`          // 120–86400
	MaxOn        int             `json:"max_on"`          // 0–200; 0 starts none
	Step         int             `json:"step"`            // 1–20 machines per start decision
	HoldLabels   []string        `json:"hold_labels"`     // a machine with one of these GitHub runner labels is left alone
	MinOn        []ScalerMinOn   `json:"min_on"`          // at most 50
	AssumedStart int             `json:"assumed_start_s"` // 0–3600; 0: not known
	GuardLeadS   int             `json:"guard_lead_s"`    // 0 or 2700–72000: what must be left until Azure's own shutdown before a start; 0: not checked
	MaxHeld      int             `json:"max_held"`        // 1–20 machines held at once before a stop
}

// ScalerMachine is one machine that may be started and stopped.
type ScalerMachine struct {
	MachineID string `json:"machine_id"`
	AzureID   string `json:"azure_id,omitempty"` // the full resource id of its VM
	Region    string `json:"region,omitempty"`
	OS        string `json:"os,omitempty"` // linux, windows or macos
	// LinuxWakeLabels limits starts, never the work a running machine can do.
	// Absent keeps the original policy. An empty list is invalid.
	LinuxWakeLabels []string `json:"linux_wake_labels,omitempty"`
}

// ScalerAzure is how the server signs in to Azure. The two files stay on the
// server, and only their paths are here.
type ScalerAzure struct {
	TenantID string `json:"tenant_id"`
	ClientID string `json:"client_id"`
	CertFile string `json:"cert_file"`
	KeyFile  string `json:"key_file"`
}

// ScalerMinOn: so many machines stay on for jobs that ask for these labels.
type ScalerMinOn struct {
	Labels []string `json:"labels"`
	On     int      `json:"on"` // 1–200
}

// DefaultScalerSettings is what applies until an admin changes it.
func DefaultScalerSettings() ScalerSettings {
	return ScalerSettings{Mode: ScalerOff, Machines: []ScalerMachine{}, WaitS: 120, IdleS: 600, Step: 2, MaxHeld: 1, HoldLabels: []string{}, MinOn: []ScalerMinOn{}}
}

// ScalerStatus is GET /api/ui/scaler: the last decision and the latest rows.
type ScalerStatus struct {
	Mode string     `json:"mode"`
	AsOf *time.Time `json:"as_of,omitempty"` // of the last decision; absent before the first
	// Stale: the waiting jobs were read from GitHub more than 90 seconds
	// before the last decision, so nothing was decided, or more than 90
	// seconds ago now (GitHubStatus.queue.stale). QueueReadAt is that read and
	// QueueAgeS its age now; absent before the first.
	Stale       bool       `json:"stale"`
	QueueReadAt *time.Time `json:"queue_read_at,omitempty"`
	QueueAgeS   *int64     `json:"queue_age_s,omitempty"`
	On          int        `json:"on"` // machines on, or not known to be off, and those being started
	MaxOn       int        `json:"max_on"`
	// USDToday is the compute of the machines since the server's day began, an estimate, and
	// USDLimit the limit for it; 0: not set. NoPrice were on today without a
	// price and are not in it. Of NotRecorded hours are missing: it may be too low.
	USDToday float64 `json:"usd_today"`
	USDLimit float64 `json:"usd_limit"`
	// DryRunUSD is what the starts of the dry run would have cost today, an
	// estimate and in no other figure. It counts against the limit.
	DryRunUSD float64 `json:"dry_run_usd_today"`
	// ClockBackAt is the last decision made after the server's clock was set back.
	ClockBackAt *time.Time `json:"clock_set_back_at,omitempty"`
	NoPrice     []string   `json:"no_price"`
	NotRecorded []string   `json:"not_recorded"`
	// TagChecked: the tag is read before each start and stop. False in a dry run.
	TagChecked bool `json:"tag_checked"`
	// StopEnabled and StartEnabled as set now. Neither: a dry run.
	StopEnabled  bool                  `json:"stop_enabled"`
	StartEnabled bool                  `json:"start_enabled"`
	WrongPool    []ScalerWrongPool     `json:"wrong_pool"` // at the last decision
	Alerts       []ScalerAlert         `json:"alerts"`
	Machines     []ScalerMachineStatus `json:"machines"`
	Refusals     []ScalerRefusal       `json:"refusals"` // in force at the last decision
	Actions      []ScalerAction        `json:"actions"`  // newest first, at most 100
}

// ScalerAlert describes something that needs a person, or a progress note
// (making_room, in ScalerStatus only). Alert codes are job_lost, job_not_taken, no_effect,
// listeners_short, vm_gone, start_slow, stop_slow, stop_late, stop_check_slow, stop_unproven, limit_reached, last_on_budget, azure_sign_in,
// certificate, cant_read, power_unknown, jobs_stale, queue_not_read, runners_stale,
// starts_held, hands_off, hands_off_new, hands_off_wait, start_unresolved, labels_not_back, hold_not_set,
// guard_ends, guard_silent, guard_unread, guard_missing or guard_watch
// (ScalerStatus only).
type ScalerAlert struct {
	Code       string     `json:"code"`
	EventID    string     `json:"event_id,omitempty"` // public exclusion id for acquisition or emergency release, active-<id> for the current warning; job_not_taken: the job's id
	Severity   string     `json:"severity"`           // critical, warning or info
	MachineID  string     `json:"machine_id,omitempty"`
	Machine    string     `json:"machine,omitempty"`
	Since      *time.Time `json:"since,omitempty"`
	Text       string     `json:"text"`
	JobID      int64      `json:"job_id,omitempty"`       // job_not_taken
	Repo       string     `json:"repo,omitempty"`         // job_not_taken
	Requires   string     `json:"requires,omitempty"`     // last_on_budget or hands_off_wait: repo and labels
	USDPerHour *float64   `json:"usd_per_hour,omitempty"` // last_on_budget: the machine kept on
	DayStart   *time.Time `json:"day_start,omitempty"`    // last_on_budget: where the budget day began
	// The guard_ alerts: every machine that one names, also a single one. In
	// guard_ends those that are on come first.
	Machines []ScalerAlertMachine `json:"machines,omitempty"`
	ActionID int64                `json:"-"`                // the start or stop that it is about, for the alarms (SPEC.md §3.11)
	DueAt    *time.Time           `json:"due_at,omitempty"` // guard_ends: when Azure turns off the first, or was due to
}

type ScalerAlertMachine struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ScalerWrongPool: jobs wait although machines that are on have an idle runner
// for their repo, only without one of the labels.
type ScalerWrongPool struct {
	Requires string   `json:"requires"`
	Jobs     []string `json:"jobs"`
	Machines []string `json:"machines"` // ids
}

// ScalerMachineStatus is a listed machine at the last decision.
type ScalerMachineStatus struct {
	MachineID  string   `json:"machine_id"`
	Name       string   `json:"name"`
	Region     string   `json:"region,omitempty"`
	OS         string   `json:"os,omitempty"`
	State      string   `json:"state"` // off, starting, stopping, would_start, would_stop, idle, busy, draining, busy_unknown or power_unknown
	IdleS      int64    `json:"idle_s,omitempty"`
	USDPerHour *float64 `json:"usd_per_hour,omitempty"`
	// Hold is how far the hold before its stop is, now and not at the decision.
	Hold *ScalerHold `json:"hold,omitempty"`
}

// ScalerHold is what a machine waits for before its stop, or why it was not
// stopped (SPEC.md §3.10 "The hold before a stop"). Why and Again are codes.
type ScalerHold struct {
	// Phase: hold, stop_sent or release while it is open; closed for 15 minutes
	// after it was let go; refused while the machine is due and can't be held.
	Phase string    `json:"phase"`
	Since time.Time `json:"since"` // of the phase; closed: since it was let go
	// OffAt is since when GitHub shows the job labels off, OffS how long that is
	// and WaitS how long it has to be. Without OffAt they are not known to be off.
	OffAt *time.Time `json:"off_at,omitempty"`
	OffS  int64      `json:"off_s,omitempty"`
	WaitS int64      `json:"wait_s,omitempty"`
	// Why: in hold what it waits for, besides the time; else why it ended, or
	// can't be. Detail: the runner, the repository or the other code it is about. Of
	// check_too_big and read_too_slow the four numbers "318/300/45/1": the requests
	// that the last check needs at least, how many it can ever have, the repositories
	// that may use the machine's runners, and the runs that are open there.
	Why    string `json:"why,omitempty"`
	Detail string `json:"detail,omitempty"`
	// Again: why the wait began again, the last time.
	Again       string     `json:"again,omitempty"`
	AgainDetail string     `json:"again_detail,omitempty"`
	Gone        []string   `json:"gone,omitempty"`  // its runners that GitHub no longer has
	Until       *time.Time `json:"until,omitempty"` // no other hold is asked for before
}

// ScalerRefusal is what was not done and why.
type ScalerRefusal struct {
	MachineID string `json:"machine_id,omitempty"` // absent: about no one machine
	Action    string `json:"action"`               // start or stop
	Reason    string `json:"reason"`
	Requires  string `json:"requires,omitempty"` // "owner/repo: labels", or labels
	Detail    string `json:"detail,omitempty"`
}

// ScalerAction is one recorded decision.
type ScalerAction struct {
	ID        int64     `json:"id"`
	At        time.Time `json:"at"`
	MachineID string    `json:"machine_id,omitempty"`
	Action    string    `json:"action"` // start or stop
	Kind      string    `json:"kind"`   // dry_run, or auto: really done
	// Refused: not done, and why. held: would have been done without the hold.
	Refused    string           `json:"refused,omitempty"`
	Detail     string           `json:"detail,omitempty"`
	Requires   string           `json:"requires,omitempty"`
	Demand     []string         `json:"demand"`             // start: waiting jobs. Stop making room: one job, with the limit in Detail
	Takes      []string         `json:"takes"`              // start: those this machine would have taken
	WaitedS    *int64           `json:"waited_s,omitempty"` // start: the longest wait
	IdleS      *int64           `json:"idle_s,omitempty"`   // stop: idle before it
	USDPerHour *float64         `json:"usd_per_hour,omitempty"`
	Steps      []ScalerEstimate `json:"steps"` // start: one and two machines at a time
	EndedAt    *time.Time       `json:"ended_at,omitempty"`
	Ended      string           `json:"ended,omitempty"` // on, done, failed, off, work, gone (Azure has no such VM) or dropped (not sent again)
	// Of a stop: since when the machine is idle, and when the idle limit was
	// over. At is when it was decided.
	IdleSince *time.Time `json:"idle_since,omitempty"`
	DueAt     *time.Time `json:"due_at,omitempty"`
	// Of kind auto. Stage: sent, starting or stopping while Azure says so, or
	// confirmed once Azure says running or deallocated.
	Stage       string     `json:"stage,omitempty"`
	SentAt      *time.Time `json:"sent_at,omitempty"`  // the first time
	TriedAt     *time.Time `json:"tried_at,omitempty"` // the last time
	ConfirmedAt *time.Time `json:"confirmed_at,omitempty"`
	Tries       int        `json:"tries,omitempty"` // a start: at most 3; a stop is sent once
	Error       string     `json:"error,omitempty"` // the last one: Azure's code, no_effect, operation_failed, fell_back, turned_off, listener_missing or listeners_short (on, and takes has only the jobs it covers)
	// LostJob: "owner/repo#job id" that GitHub gave the machine as it stopped.
	LostJob string `json:"lost_job,omitempty"`
	AzureID string `json:"-"` // what Azure was asked about
	// A single request, internal only. Never expose private operation references.
	StartState      string  `json:"-"`
	StartReleased   bool    `json:"-"`
	StartPower      string  `json:"-"` // latest VM observation, distinct from the operation result
	StartPowerSince int64   `json:"-"`
	StartReadError  *string `json:"-"` // nil if the latest check had no VM read, empty on success
	RequestID       string  `json:"-"`
}

// ScalerEstimate is what starting so many machines at a time would come to for
// the same jobs. A what-if, from the inputs in it.
type ScalerEstimate struct {
	Step          int       `json:"step"`
	Demand        int       `json:"demand"`
	Machines      int       `json:"machines"`
	Unserved      int       `json:"unserved"`
	AssumedStartS float64   `json:"assumed_start_s,omitempty"` // absent: not known
	IdleS         float64   `json:"idle_s"`                    // pool default
	MachineIdleS  []float64 `json:"machine_idle_s,omitempty"`  // effective waits in price order if an override applies
	USDPerHour    []float64 `json:"usd_per_hour"`
	WaitS         *float64  `json:"wait_s,omitempty"` // absent: not known
	USD           *float64  `json:"usd,omitempty"`    // absent: not known
}
