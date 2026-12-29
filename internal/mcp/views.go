package mcp

import (
	"encoding/base64"
	"github.com/agent-grid/agentsmith/internal/api"
	"strconv"
	"strings"
)

// View types: what a tool result may hold. Each is an allowlist built field
// by field from store and API types, never by serializing those whole, so
// a new column cannot leak into a result (SPEC.md §5.5, "What a result
// never holds"). Unknown values are omitted rather than null.

// Counts is machines or runners by state.
type Counts struct {
	Total    int `json:"total"`
	Online   int `json:"online"`
	Busy     int `json:"busy"`
	Offline  int `json:"offline"`
	Draining int `json:"draining"`
	Stopped  int `json:"stopped,omitempty"`  // stopped on purpose, not in Offline
	Reserved int `json:"reserved,omitempty"` // runners only: online with a reserved label
	// MachineStopped: runners only, on a machine marked as stopped; not in
	// Offline or Stopped.
	MachineStopped int `json:"machine_stopped,omitempty"`
}

// MachineRef names a machine.
type MachineRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// CancelledWaiting counts jobs cancelled while they waited for a runner
// (SPEC.md §6 "Jobs that never started").
type CancelledWaiting struct {
	Count         int `json:"count"`
	Superseded    int `json:"superseded"`
	NotSuperseded int `json:"not_superseded"`
}

var cancelledWaitingSchema = Obj(map[string]Schema{
	"count":          Int("Jobs cancelled before any runner took them. They ran 0 minutes; their wait until the cancel is in the queue times beside this. Some were held by a concurrency group or an approval, not waiting for a runner: GitHub's final record does not tell them apart."),
	"superseded":     Int("Of count: a newer run of the same repo, branch, workflow and event was created after the job's run and at most 60 s after the job completed. Told by those times: GitHub's job record does not give the reason."),
	"not_superseded": Int("Of count: every other one, for example cancelled by a person."),
}, "count", "superseded", "not_superseded")

// JobStats summarises jobs that ran on the fleet.
type JobStats struct {
	Count        int    `json:"count"`
	SuccessPct   *Pct   `json:"success_pct,omitempty"`
	Minutes      int64  `json:"minutes"`
	QueueP5S     *int64 `json:"queue_p5_s,omitempty"`
	QueueP10S    *int64 `json:"queue_p10_s,omitempty"`
	QueueP50S    *int64 `json:"queue_p50_s,omitempty"`
	QueueP95S    *int64 `json:"queue_p95_s,omitempty"`
	QueueP99S    *int64 `json:"queue_p99_s,omitempty"`
	QueueMeanS   *int64 `json:"queue_mean_s,omitempty"`
	DurationP5S  *int64 `json:"duration_p5_s,omitempty"`
	DurationP10S *int64 `json:"duration_p10_s,omitempty"`
	DurationP50S *int64 `json:"duration_p50_s,omitempty"`
	DurationP95S *int64 `json:"duration_p95_s,omitempty"`
	DurationP99S *int64 `json:"duration_p99_s,omitempty"`
	// DurationMeanS: the mean over the same jobs as the percentiles.
	DurationMeanS *int64 `json:"duration_mean_s,omitempty"`
	// CancelledWaiting: of the jobs with a queue time, those cancelled
	// before a runner took them; not in Count or Minutes.
	CancelledWaiting CancelledWaiting `json:"cancelled_waiting"`
	// QueueJobs have a queue time; QueueOver5m of them waited over 5 minutes.
	QueueJobs      int    `json:"queue_jobs"`
	QueueOver5m    int    `json:"queue_over_5m"`
	QueueOver5mPct *Pct   `json:"queue_over_5m_pct,omitempty"`
	DurationMaxS   *int64 `json:"duration_max_s,omitempty"`
}

// AgentDrift counts agents behind, ahead of and refused by the server.
type AgentDrift struct {
	Behind   int `json:"behind"`
	Ahead    int `json:"ahead"`
	Rejected int `json:"rejected"`
}

// DrainLine is one machine with a drain.
type DrainLine struct {
	Machine MachineRef `json:"machine"`
	State   string     `json:"state"`
	Until   string     `json:"until"`
	Stale   bool       `json:"stale,omitempty"`
	Waiting int        `json:"waiting"`
}

// OpenJobs says whether the reply's numbers and rows of open jobs (waiting,
// queued, running) are current or only last known (SPEC.md §3.1).
type OpenJobs struct {
	Stale bool `json:"stale"`
	// AsOf is the last successful GitHub sync; absent when there was none,
	// and then a zero means unknown.
	AsOf        *Time  `json:"as_of,omitempty"`
	NextRetryAt *Time  `json:"next_retry_at,omitempty"`
	PauseReason string `json:"pause_reason,omitempty"`
	Note        string `json:"note,omitempty"`
	// The read of the waiting and running jobs (api.QueueRead): when, how
	// long ago, and whether that is too long to act on.
	ReadAt    *Time  `json:"read_at,omitempty"`
	AgeS      *int64 `json:"age_s,omitempty"`
	ReadStale bool   `json:"read_stale"`
	// What that read left out (api.QueueRead): jobs may wait that are not
	// listed.
	RunsUnread  int  `json:"runs_unread,omitempty"`
	ListCapped  bool `json:"list_capped,omitempty"`
	NeverSynced bool `json:"never_synced,omitempty"`
	// Why and until when the fast read is paused (api.QueueRead). It alone reads
	// the lists of open runs in full.
	QueuePauseReason string `json:"queue_pause_reason,omitempty"`
	QueuePausedUntil *Time  `json:"queue_paused_until,omitempty"`
	// BusyWithoutJob (store.BusyWithoutJob) is as of CompleteAsOf, and there only
	// with it. It does not change it.
	BusyWithoutJob int `json:"busy_without_job,omitempty"`
	// CompleteAsOf (store.QueueCompleteAsOf) is there only while all of the
	// above allow to act: nothing left out, nothing too old, not Stale.
	CompleteAsOf *Time `json:"complete_as_of,omitempty"`
}

var openJobsSchema = Obj(map[string]Schema{
	"stale": Bool("GitHub sync is paused, disconnected or too old: open-job numbers and rows are last known at as_of, not current. A zero then does not mean none now. " +
		"Runner and machine states stay live: agents report them."),
	"as_of":         timeS("The last successful GitHub sync. Absent when there was none: open jobs are then unknown."),
	"next_retry_at": timeS("When a paused sync resumes."),
	"pause_reason":  Enum("Why it is paused.", "github_reserve", "budget", "github_retry"),
	"note":          Str("In words, when sync is slowed to save GitHub requests: when the next one comes."),
	"read_at":       timeS("When the waiting and running jobs were last read from GitHub, by a sync or by the fast read between syncs. Waits are measured to this time, except queue_s of a job row, which says itself until when it counts: do not add age_s to it. Absent when they never were."),
	"age_s":         Int("How long ago read_at was, in seconds."),
	"read_stale": Bool("That read is more than 90 seconds old, or there is none: do not act on the waiting or running jobs (start, stop or drain anything) until a newer read. " +
		"stale can be false meanwhile: it only says that the next sync is not overdue."),
	"runs_unread":  Int("Open runs whose jobs are not read at the run's current state, or that GitHub has not created jobs for yet (for up to 10 minutes): jobs may wait that are not listed here. Do not stop or drain a machine because nothing waits for it. Absent at 0."),
	"list_capped":  Bool("The list of open runs of a watched repository is not known in full: as runs_unread, but how many is not known. Absent when false."),
	"never_synced": Bool("No full GitHub sync has succeeded yet with this credential: the waiting jobs are not known. Absent when false."),
	"queue_pause_reason": Enum("Present only while the fast read between syncs is paused: why. github_reserve: GitHub's remaining count is low; budget: its own hourly cap; github_retry: GitHub asked to wait. Unless they are paused too (pause_reason), syncs go on and move read_at, but only the fast read gets the lists of open runs in full, so list_capped is then often true.",
		"github_reserve", "budget", "github_retry"),
	"queue_paused_until": timeS("When that pause ends at the earliest."),
	"busy_without_job": Int("Runners that an agent has reported busy since a minute before complete_as_of or longer, with no job in the list to explain it. While it is over 0 the list may lack a job: before you stop or drain a machine, ask the machine itself. " +
		"The job of an organization's runner can also be of a repository that is not watched, so it need not go to 0. It does not change complete_as_of, and is given only with it. Absent at 0."),
	"complete_as_of": timeS("Every open run in the watched repositories (queued, in progress, or held for an approval or a concurrency group), with all its jobs, was read from GitHub at this time or later. Not covered: runs held for over 72 hours, unless GitHub changed them since; jobs queued for over 72 hours, unless this server saw them held and let go; and runs queued for over 72 hours, unless that or GitHub changed them since. " +
		"A run that changed state within one read can, rarely, be missing until the next: before you stop a machine, take two reads with different values of this field, and check the machine itself last. " +
		"The one time to go by before you stop or drain a machine because nothing waits: check its age again right before, and look at busy_without_job. queue_times.queued_now counts the queued jobs; list_jobs has them all only with status queued and window 7d, over all pages. " +
		"Absent while anything is missing or over 90 seconds old, or sync is stale or paused: the queue is then not known in full, not empty."),
}, "stale", "read_stale")

// JobsFrozenField is the first field of every result built from job data
// (SPEC.md §3.1 "Current or last known"). Absent while the data is current.
const JobsFrozenField = "jobs_frozen_since"

// FrozenHint ends the description of every tool whose result has it.
const FrozenHint = " Check jobs_frozen_since first: while it is present, job data is from then, not from as_of."

var (
	jobsFrozenSchema = Str("Read this first. Present only while job data is frozen because GitHub sync is paused, late or disconnected: jobs are as they were at this time, the last successful sync, and later ones are missing. " +
		"ISO 8601 UTC, or " + api.NeverSynced + " when no sync has succeeded yet. Absent: job data is current.")
	asOfSchema = timeS("When this reply was built, not how fresh its data is.")
	rowStale   = Bool("The waiting jobs in this row are last known, at jobs_frozen_since, not current. Absent when current.")
)

// LiveJobs counts every open job, as the Overview's Live now cards do.
type LiveJobs struct {
	Waiting int `json:"waiting"`
	// Pending wait their turn in a concurrency group, not for a runner: they
	// are not in Waiting.
	Pending           int    `json:"pending,omitempty"`
	OldestWaitS       *int64 `json:"oldest_wait_s,omitempty"` // absent when none waits
	Running           int    `json:"running"`
	RunningFleet      int    `json:"running_fleet"`
	RunningOwnNoAgent int    `json:"running_own_no_agent"`
	Unconfirmed       int    `json:"unconfirmed,omitempty"`
	// ProbablyFinished: see JobRow.ProbablyFinishedAt.
	ProbablyFinished int `json:"probably_finished,omitempty"`
	// Of Waiting and Running, see EarlierRead.
	WaitingEarlierRead *EarlierRead `json:"waiting_earlier_read,omitempty"`
	RunningEarlierRead *EarlierRead `json:"running_earlier_read,omitempty"`
}

// EarlierRead: jobs of a count that a sync before the last one read
// (api.EarlierRead).
type EarlierRead struct {
	Jobs   int  `json:"jobs"`
	ReadAt Time `json:"read_at"`
}

// earlierReadSchema describes an EarlierRead of the count named of.
func earlierReadSchema(of string, more ...string) Schema {
	s := Obj(map[string]Schema{
		"jobs":    Int("How many."),
		"read_at": timeS("The oldest of those reads."),
	}, "jobs", "read_at")
	s["description"] = "Of " + of + ", jobs last read from GitHub before the last sync, because many open runs are re-read in turns. They are counted; some may have finished since read_at. " + strings.Join(append(more, "Absent when none."), " ")
	return s
}

var liveJobsSchema = Obj(map[string]Schema{
	"waiting":              Int("Jobs waiting for a runner now, exact. Leaves out pending."),
	"pending":              Int("Jobs GitHub holds back in a concurrency group (status pending). They wait their turn, not for a runner, and more runners would not start them. Absent when none."),
	"oldest_wait_s":        Int("How long the oldest of them had waited, in seconds, at the last read of the queue (github.queue_read_at), not now; to open_jobs.as_of while open_jobs.stale. A job that read did not see may have started and is left out. Absent when it saw none."),
	"running":              Int("Jobs running now on any runner, exact. Leaves out probably_finished."),
	"running_fleet":        Int("Of running, those on machines with an agent."),
	"running_own_no_agent": Int("Of running, those on your own self-hosted runners without an agent. Not a third party."),
	"unconfirmed":          Int("Open jobs GitHub has not confirmed recently, in neither count."),
	"probably_finished":    Int("Jobs GitHub still shows in progress whose runner has gone idle since, in no other count. Absent when none."),
	"waiting_earlier_read": earlierReadSchema("waiting"),
	"running_earlier_read": earlierReadSchema("running"),
}, "waiting", "running", "running_fleet", "running_own_no_agent")

// RequestsUsed is api.GitHubRequests.
type RequestsUsed struct {
	Sync     int `json:"sync"`
	SyncCap  int `json:"sync_cap"`
	Queue    int `json:"queue"`
	QueueCap int `json:"queue_cap"`
}

// SyncState is the GitHub sync state. Error is a fixed code.
type SyncState struct {
	Configured bool `json:"configured"`
	// Credential polls now: api.SourceAppToken, SourceApp or SourcePollToken.
	Credential    string `json:"credential,omitempty"`
	OK            bool   `json:"ok"`
	LastSuccessAt *Time  `json:"last_success_at,omitempty"`
	NextRetryAt   *Time  `json:"next_retry_at,omitempty"`
	Error         string `json:"error,omitempty"`
	// PauseReason: why polling waits until next_retry_at (api.GitHubPause*).
	PauseReason string `json:"pause_reason,omitempty"`
	// The sync interval and hourly request cap in effect (SPEC.md §3.1).
	PollIntervalS   int `json:"poll_interval_s,omitempty"`
	RequestsPerHour int `json:"requests_per_hour,omitempty"`
	// What the server used of its caps (api.GitHubRequests).
	RequestsUsed *RequestsUsed `json:"requests_used,omitempty"`
	// SlowedBy: why the next sync, at NextSyncAt, is later than the interval;
	// Note says it in words.
	SlowedBy   string `json:"slowed_by,omitempty"`
	NextSyncAt *Time  `json:"next_sync_at,omitempty"`
	Note       string `json:"note,omitempty"`
	// The queue read (api.QueueRead): when waiting and running jobs were last
	// read, whether that is too old to act on, and why the fast read waits.
	QueueReadAt      *Time  `json:"queue_read_at,omitempty"`
	QueueAgeS        *int64 `json:"queue_age_s,omitempty"`
	QueueStale       bool   `json:"queue_stale,omitempty"`
	QueuePauseReason string `json:"queue_pause_reason,omitempty"`
	QueuePausedUntil *Time  `json:"queue_paused_until,omitempty"`
}

// Sync error codes (SyncState.Error).
const (
	SyncErrRateLimited = "rate_limited"
	SyncErrPermission  = "permission"
	SyncErrAuth        = "auth"
	SyncErrNetwork     = "network"
	SyncErrOther       = "error"
)

// RunnerMins splits job minutes between the fleet and outside it, in whole
// minutes; Total is Fleet + Outside after rounding, so the parts add up.
// OutsidePct is the share from the unrounded minutes, not from the rounded
// ones, so it is the real ratio up to its one decimal.
type RunnerMins struct {
	Fleet   int64 `json:"fleet"`
	Outside int64 `json:"outside"`
	// OwnNoAgent is the part of Outside on the operator's own runners
	// without an agent; OwnPct is the share of Fleet + OwnNoAgent.
	OwnNoAgent int64 `json:"own_no_agent"`
	Total      int64 `json:"total"`
	OutsidePct *Pct  `json:"outside_pct,omitempty"`
	OwnPct     *Pct  `json:"own_pct,omitempty"`
	// MostlyOutside: more than half of the runner seconds ran outside the
	// fleet (outside × 2 > total, in whole seconds).
	MostlyOutside bool `json:"mostly_outside,omitempty"`
	// MostlyNotOwn: the same without OwnNoAgent, the card's warning.
	MostlyNotOwn bool `json:"mostly_not_own,omitempty"`
}

// FleetSummary is fleet_summary's result.
type FleetSummary struct {
	JobsFrozenSince string      `json:"jobs_frozen_since,omitempty"` // first: see jobsFrozenSchema
	AsOf            Time        `json:"as_of"`
	Window          string      `json:"window"`
	Machines        Counts      `json:"machines"`
	Runners         Counts      `json:"runners"`
	Jobs            JobStats    `json:"jobs"`
	UtilizationPct  *Pct        `json:"utilization_pct,omitempty"`
	CoveragePct     Pct         `json:"coverage_pct"`
	HostedMinutes   int64       `json:"hosted_minutes"`
	OtherMinutes    int64       `json:"other_minutes"`
	RunnerMinutes   RunnerMins  `json:"runner_minutes"`
	Agents          AgentDrift  `json:"agents"`
	Draining        []DrainLine `json:"draining"`
	GitHub          SyncState   `json:"github"`
	ServerVersion   string      `json:"server_version"`
	AttentionCount  *int        `json:"attention_count,omitempty"`
	// Fleet-wide starts and stops in this window.
	MachineTiming *MachineTimingSummary `json:"machine_timing,omitempty"`
	// Repos is the project filter applied (SPEC §7.1); FleetWide lists the
	// fields it doesn't narrow. Both absent without one.
	Repos     []string `json:"repos,omitempty"`
	FleetWide []string `json:"fleet_wide,omitempty"`
	Waiting   Waiting  `json:"waiting"`
	// Live counts the open jobs, exactly (api.OpenTotals).
	Live LiveJobs `json:"live"`
	// OpenJobs: whether live, waiting and capability's waiting jobs are
	// current.
	OpenJobs OpenJobs `json:"open_jobs"`
	// SampleWindow is the span of utilization_pct and coverage_pct: the
	// window up to 7d, else the last 7 days (samples are kept 7 days).
	SampleWindow string `json:"sample_window"`
	// HistoryStart is when the oldest job record was created; absent with
	// none. A window starting before it holds less history than its name.
	HistoryStart *Time `json:"history_start,omitempty"`
	// QueueTrend is the daily queue time, for windows of 14d and more.
	QueueTrend []QueueDay `json:"queue_trend,omitempty"`
	// Capability is the runners by what jobs ask for (SPEC.md §7): one item
	// per label set, at most 20. CapabilityMore counts the label sets left
	// out, CapabilityUnlabelled the jobs that name no label.
	Capability           []Capability `json:"capability"`
	CapabilityMore       int          `json:"capability_more,omitempty"`
	CapabilityUnlabelled int          `json:"capability_unlabelled,omitempty"`
	// Burst is the on-demand VMs the waiting jobs call for (SPEC.md §3.7);
	// absent while it is off.
	Burst *Burst `json:"burst,omitempty"`
}

// Burst is fleet_summary's burst.
type Burst struct {
	Mode            string       `json:"mode"`
	Wanted          int          `json:"wanted"`
	Kept            int          `json:"kept,omitempty"`
	Unserved        int          `json:"unserved"`
	Reason          string       `json:"reason,omitempty"`
	Groups          []BurstGroup `json:"groups"`
	MoreGroups      int          `json:"more_groups,omitempty"`
	PeakVMs24h      int          `json:"peak_vms_24h"`
	PeakUnserved24h int          `json:"peak_unserved_24h"`
	VMHours24h      float64      `json:"vm_hours_24h"`
	HoursCovered24h float64      `json:"hours_covered_24h"`
	USD24h          float64      `json:"usd_24h"`
	MaxUSDPerDay    float64      `json:"max_usd_per_day"`
	EarlierRead     *EarlierRead `json:"earlier_read,omitempty"` // of the jobs in Groups
	ExistingNoAgent int          `json:"existing_no_agent,omitempty"`
	NoAgentRead
}

// BurstGroup is one repo and label set whose jobs wait.
type BurstGroup struct {
	Repo        string   `json:"repo"`
	Labels      []string `json:"labels"`
	MoreLabels  int      `json:"more_labels,omitempty"`
	Waiting     int      `json:"waiting"`
	Overdue     int      `json:"overdue"`
	OldestWaitS *int64   `json:"oldest_wait_s,omitempty"` // absent when the last read saw none of them
	Wanted      int      `json:"wanted"`
	Reason      string   `json:"reason,omitempty"`
}

// Capability is one label set jobs ask for and the online runners that can
// take it. WaitingRunners and IdleCanTake, not Runners and Busy, say whether a
// runner can take a waiting job: the others serve another repo.
type Capability struct {
	Stale      bool     `json:"stale,omitempty"` // its waiting jobs are last known
	Labels     []string `json:"labels"`
	MoreLabels int      `json:"more_labels,omitempty"` // labels left out of Labels
	Runners    int      `json:"runners"`
	Busy       int      `json:"busy"`
	// Possible runners only might: org runners that match, group access not
	// verified, and PossibleLabelsUnknown whose labels are not known.
	// PossibleBusy of them are busy.
	Possible              int    `json:"possible,omitempty"`
	PossibleBusy          int    `json:"possible_busy,omitempty"`
	PossibleLabelsUnknown int    `json:"possible_labels_unknown,omitempty"`
	Waiting               int    `json:"waiting"`
	OldestWaitS           *int64 `json:"oldest_wait_s,omitempty"` // absent when none waits
	// WaitingRunners of Runners serve a repo whose jobs wait;
	// WaitingPossible might (WaitingPossibleBusy of them busy,
	// WaitingLabelsUnknown for their unknown labels);
	// WaitingUnmatched waiting jobs have none of Runners.
	WaitingRunners       int `json:"waiting_runners"`
	WaitingPossible      int `json:"waiting_possible,omitempty"`
	WaitingPossibleBusy  int `json:"waiting_possible_busy,omitempty"`
	WaitingUnmatched     int `json:"waiting_unmatched,omitempty"`
	WaitingLabelsUnknown int `json:"waiting_labels_unknown,omitempty"`
	IdleCanTake          int `json:"idle_can_take"`
	// Runners without an agent, in none of the numbers above
	// (api.LabelCapability).
	RunnersNoAgent        int `json:"runners_no_agent,omitempty"`
	BusyNoAgent           int `json:"busy_no_agent,omitempty"`
	IdleNoAgent           int `json:"idle_no_agent,omitempty"`
	WaitingRunnersNoAgent int `json:"waiting_runners_no_agent,omitempty"`
	IdleCanTakeNoAgent    int `json:"idle_can_take_no_agent,omitempty"`
	WaitingMatchedNoAgent int `json:"waiting_matched_no_agent,omitempty"`
	NoAgentRead
}

// MaxNoAgentUnknown caps NoAgentRead.Unknown.
const MaxNoAgentUnknown = 3

// NoAgentRead says how current a count of runners without an agent is, and
// which runner lists it lacks (api.NoAgentRead).
type NoAgentRead struct {
	NoAgentAsOf        *Time            `json:"no_agent_as_of,omitempty"`
	NoAgentStale       bool             `json:"no_agent_stale,omitempty"`
	NoAgentUnknown     []NoAgentUnknown `json:"no_agent_unknown,omitempty"`
	NoAgentUnknownMore int              `json:"no_agent_unknown_more,omitempty"`
}

// NoAgentUnknown is one runner list that is not known.
type NoAgentUnknown struct {
	Scope  string `json:"scope"`
	Reason string `json:"reason"`
	ReadAt *Time  `json:"read_at,omitempty"`
}

// QueueDay is one UTC day of fleet_summary's queue_trend.
type QueueDay struct {
	Day         string `json:"day"`
	JobsStarted int    `json:"jobs_started"`
	N           int    `json:"n"`
	P50S        *int64 `json:"p50_s,omitempty"` // absent when N is 0
	P95S        *int64 `json:"p95_s,omitempty"`
	P99S        *int64 `json:"p99_s,omitempty"`
	Over5m      int    `json:"over_5m"`
	Over5mPct   *Pct   `json:"over_5m_pct,omitempty"` // absent when N is 0
	Partial     bool   `json:"partial,omitempty"`
}

// Cut implements Pager: the last burst group goes, then the last label set,
// then (with one left) the last waiting group, which says more; the counts
// stay.
func (f *FleetSummary) Cut() bool {
	var cut bool
	if f.Burst != nil && cutTail(&f.Burst.Groups, &cut) {
		f.Burst.MoreGroups++
		return true
	}
	if cutTail(&f.Capability, &cut) {
		f.CapabilityMore++
		return true
	}
	return cutTail(&f.Waiting.Groups, &f.Waiting.Truncated)
}

// MaxWaitingGroups caps fleet_summary.waiting.groups and MaxWaitingLabels
// the labels of one group (MoreLabels counts the rest). Over MaxResult,
// groups are dropped from the end (FleetSummary.Cut). Truncated says
// either happened.
const (
	MaxWaitingGroups = 20
	MaxWaitingLabels = 8
)

// Waiting is fleet_summary's waiting: jobs waiting for a runner now and why
// idle runners do not take them (SPEC.md §7 "Waiting jobs"). Reasons are
// counts; repo and label names sit only in the groups' own fields.
type Waiting struct {
	Jobs                      int             `json:"jobs"`
	IdleRunners               int             `json:"idle_runners"`
	IdleCanTake               int             `json:"idle_can_take"`
	IdlePossible              int             `json:"idle_possible"`
	IdlePossibleLabelsUnknown int             `json:"idle_possible_labels_unknown,omitempty"`
	LabelsUnknown             []LabelsUnknown `json:"labels_unknown,omitempty"`
	IdleCantTake              int             `json:"idle_cant_take"`
	IdleCantTakeReserved      int             `json:"idle_cant_take_reserved"`
	IdleCantTakeLabels        int             `json:"idle_cant_take_labels"`
	IdleCantTakeScope         int             `json:"idle_cant_take_scope"`
	Groups                    []WaitingGroup  `json:"groups"`
	Truncated                 bool            `json:"truncated,omitempty"`
}

// WaitingGroup is the waiting jobs of one repo and label set.
type WaitingGroup struct {
	Stale                 bool     `json:"stale,omitempty"` // its jobs are last known
	Repo                  string   `json:"repo"`
	Labels                []string `json:"labels"`
	MoreLabels            int      `json:"more_labels,omitempty"` // labels left out of Labels
	Jobs                  int      `json:"jobs"`
	OldestWaitS           *int64   `json:"oldest_wait_s,omitempty"` // absent when the last read saw none of them
	Hosted                bool     `json:"hosted"`
	Eligible              int      `json:"eligible"`
	EligibleBusy          int      `json:"eligible_busy"`
	Possible              int      `json:"possible"`
	PossibleBusy          int      `json:"possible_busy"`
	PossibleLabelsUnknown int      `json:"possible_labels_unknown,omitempty"`
	EligibleNoAgent       int      `json:"eligible_no_agent,omitempty"`
	EligibleBusyNoAgent   int      `json:"eligible_busy_no_agent,omitempty"`
	NoAgentRead
}

// RunnerTally is a machine's runners.
type RunnerTally struct {
	Online  int `json:"online"`
	Busy    int `json:"busy"`
	Total   int `json:"total"`
	Failing int `json:"failing"`
	Stopped int `json:"stopped,omitempty"` // on purpose
	// MachineStopped: all of them, when the machine is marked as stopped.
	MachineStopped int `json:"machine_stopped,omitempty"`
}

// AgentState is a machine's agent.
type AgentState struct {
	Version  string `json:"version"`
	Drift    string `json:"drift"`
	Rejected string `json:"rejected,omitempty"` // agent_too_old | agent_too_new while refused
}

// DrainState is a machine's drain.
type DrainState struct {
	State string `json:"state"`
	Until string `json:"until"`
}

// MachineRow is one machine, compact.
type MachineRow struct {
	AdmissionClosed   string      `json:"admission_closed,omitempty"`
	Degraded          []string    `json:"degraded,omitempty"`
	ID                string      `json:"id"`
	Name              string      `json:"name"`
	OS                string      `json:"os"`
	Arch              string      `json:"arch"`
	Status            string      `json:"status"`
	LastSeenAt        *Time       `json:"last_seen_at,omitempty"`
	Runners           RunnerTally `json:"runners"`
	CPUPct            *Pct        `json:"cpu_pct,omitempty"`
	MemPct            *Pct        `json:"mem_pct,omitempty"`
	DiskPct           *Pct        `json:"disk_pct,omitempty"`
	Utilization24hPct *Pct        `json:"utilization_24h_pct,omitempty"`
	Agent             AgentState  `json:"agent"`
	Drain             *DrainState `json:"drain,omitempty"`
	Stopped           *StopMark   `json:"stopped,omitempty"`
	Idle              Idle        `json:"idle"`
}

// StopMark: an offline machine marked as stopped on purpose.
type StopMark struct {
	At Time   `json:"at"`
	By string `json:"by"` // user, runners or scaler
}

// MachineList is list_machines's result.
type MachineList struct {
	AsOf       Time         `json:"as_of"`
	Items      []MachineRow `json:"items"`
	NextCursor string       `json:"next_cursor,omitempty"`
	Start      int          `json:"-"` // the offset of Items[0]
}

// Cut implements Pager.
func (l *MachineList) Cut() bool {
	n := len(l.Items)
	if n <= 1 {
		return false
	}
	l.Items = l.Items[:n-1]
	l.NextCursor = OffsetCursor(l.Start + n - 1)
	return true
}

// HostFacts are a machine's hardware and OS facts.
type HostFacts struct {
	Hostname  string  `json:"hostname,omitempty"`
	CPUModel  string  `json:"cpu_model,omitempty"`
	Cores     int     `json:"cores,omitempty"`
	MemTotal  uint64  `json:"mem_total,omitempty"`  // bytes
	SwapTotal *uint64 `json:"swap_total,omitempty"` // bytes; 0 without swap, nil when not reported
	Kernel    string  `json:"kernel,omitempty"`
	UptimeS   uint64  `json:"uptime_s,omitempty"`
}

// Disk is one mounted data filesystem at the latest sample, in bytes.
type Disk struct {
	Mount string `json:"mount"`
	Total uint64 `json:"total"`
	Used  uint64 `json:"used"`
}

// SeriesPt is one bucket of a machine's series.
type SeriesPt struct {
	T               Time `json:"t"`
	CPUPct          Pct  `json:"cpu_pct"`
	CPUMaxPct       Pct  `json:"cpu_max_pct"`                 // busiest second in the bucket, or 10 s average from an older agent
	CPUSaturatedPct *Pct `json:"cpu_saturated_pct,omitempty"` // absent from an older agent
	MemPct          *Pct `json:"mem_pct,omitempty"`
	DiskPct         *Pct `json:"disk_pct,omitempty"`
	Load1           *Pct `json:"load1,omitempty"` // one decimal, like a percentage; absent without a load average (Windows)
	BusyRunners     *Pct `json:"busy_runners,omitempty"`
	// Pressure (api.SamplePt), each absent where the agent or its OS has none.
	PSICPUPct  *Pct   `json:"psi_cpu_pct,omitempty"`
	PSIMemPct  *Pct   `json:"psi_mem_pct,omitempty"`
	PSIIOPct   *Pct   `json:"psi_io_pct,omitempty"`
	SwapInBps  *int64 `json:"swap_in_bps,omitempty"`
	SwapOutBps *int64 `json:"swap_out_bps,omitempty"`
	MemLevel   *int   `json:"mem_level,omitempty"`
	Thermal    *int   `json:"thermal,omitempty"`
}

// RunnerView is one runner on a machine. Its root path never appears: only
// root_hash.
type RunnerView struct {
	Name             string   `json:"name,omitempty"`
	RootHash         string   `json:"root_hash"`
	Managed          bool     `json:"managed"`
	Listener         bool     `json:"listener"`
	Busy             bool     `json:"busy"`
	Failing          bool     `json:"failing,omitempty"`
	StoppedOnPurpose bool     `json:"stopped_on_purpose,omitempty"`
	Labels           []string `json:"labels,omitempty"`
	GitHubStatus     string   `json:"github_status,omitempty"`
	Scope            string   `json:"scope,omitempty"`
	GitHubScope      string   `json:"github_scope,omitempty"`
	LabelsUnknown    string   `json:"labels_unknown,omitempty"`
	ProvenLabels     []string `json:"proven_labels,omitempty"`
	Idle             Idle     `json:"idle"`
}

// JobRow is one job, compact.
type JobRow struct {
	ID          int64       `json:"id"`
	Repo        string      `json:"repo"`
	Workflow    string      `json:"workflow"`
	Name        string      `json:"name"`
	Branch      string      `json:"branch,omitempty"`
	Status      string      `json:"status"`
	Conclusion  string      `json:"conclusion,omitempty"`
	CreatedAt   Time        `json:"created_at"`
	StartedAt   *Time       `json:"started_at,omitempty"`
	CompletedAt *Time       `json:"completed_at,omitempty"`
	QueueS      *int64      `json:"queue_s,omitempty"`
	DurationS   *int64      `json:"duration_s,omitempty"`
	RanOn       string      `json:"ran_on,omitempty"`
	Provider    string      `json:"provider,omitempty"` // api.Provider*
	Machine     *MachineRef `json:"machine,omitempty"`
	RunnerName  string      `json:"runner_name,omitempty"`
	URL         string      `json:"url,omitempty"`
	// ForkPR marks a job from a fork's pull request: its names and branch
	// were chosen by someone outside the repo.
	ForkPR bool `json:"fork_pr,omitempty"`
	// Unconfirmed: an open job whose state GitHub has not confirmed within
	// the last three syncs, or whose run has finished since it was read
	// (SPEC.md §3.1 "Unconfirmed jobs").
	Unconfirmed bool  `json:"unconfirmed,omitempty"`
	ConfirmedAt *Time `json:"confirmed_at,omitempty"`
	// LastKnown: unconfirmed because no sync is current, but open at the last one.
	LastKnown bool `json:"last_known,omitempty"`
	// ProbablyFinishedAt: api.Job.ProbablyFinishedAt.
	ProbablyFinishedAt *Time `json:"probably_finished_at,omitempty"`
	// Copied: a re-run copy GitHub made of a finished job (SPEC.md §6);
	// only get_job can return one.
	Copied bool `json:"copied,omitempty"`
}

// JobListRow is one job of list_jobs. The other tools' rows have no labels:
// get_job gives them beside its row.
type JobListRow struct {
	JobRow
	// Labels are those of a job that has not started: empty when it names
	// none (only a runner group), nil when it has started or they are not
	// known. Nil is left out of the JSON, empty is not.
	Labels []string `json:"labels,omitzero"`
	// MoreLabels counts the job's labels that Labels does not have.
	MoreLabels int `json:"more_labels,omitempty"`
}

// MachineDetail is get_machine's result.
type MachineDetail struct {
	JobsFrozenSince string       `json:"jobs_frozen_since,omitempty"` // first: see jobsFrozenSchema
	AsOf            Time         `json:"as_of"`
	Window          string       `json:"window"`
	Machine         MachineRow   `json:"machine"`
	Host            HostFacts    `json:"host"`
	Disks           []Disk       `json:"disks,omitempty"`
	Series          []SeriesPt   `json:"series"`
	Runners         []RunnerView `json:"runners"`
	RecentJobs      []JobRow     `json:"recent_jobs"`
	// Recent observed actions, independent of the sample window.
	MachineTiming []MachineTiming `json:"machine_timing,omitempty"`
	// RunnersTotal counts every runner; Runners is one page of them, from
	// the runner offset in cursor. NextCursor continues the runner list.
	RunnersTotal int    `json:"runners_total"`
	NextCursor   string `json:"next_cursor,omitempty"`
	RunnerStart  int    `json:"-"`
	// RunnersAsOf and RunnersCurrent say how old Runners is (store.RunnerList).
	RunnersAsOf    *Time `json:"runners_as_of,omitempty"`
	RunnersCurrent bool  `json:"runners_current"`
}

// Cut implements Pager: it drops runners from the end of the page (the
// machine row, host facts, series and jobs always stay).
func (d *MachineDetail) Cut() bool {
	n := len(d.Runners)
	if n == 0 {
		return false
	}
	d.Runners = d.Runners[:n-1]
	d.NextCursor = OffsetCursor(d.RunnerStart + n - 1)
	return true
}

// ---------------------------------------------------------------------------
// Schemas, one per view type. TestSchemasMatchTypes checks every property
// against the Go type's JSON fields.

func timeS(desc string) Schema { return Str(strings.TrimSpace(desc + " ISO 8601 UTC.")) }

var (
	countsSchema = Obj(map[string]Schema{
		"total": Int(""), "online": Int(""), "busy": Int(""), "offline": Int(""), "draining": Int(""),
		"stopped":         Int("Stopped on purpose, not in offline: runners whose service is disabled, or machines marked as stopped. Absent when 0."),
		"reserved":        Int("Runners only: online runners with a reserved label (a release-only runner); never free capacity."),
		"machine_stopped": Int("Runners only: runners of a machine marked as stopped on purpose. Held, not a fault: not in offline, nor in stopped. Absent when 0."),
	}, "total", "online", "busy", "offline", "draining")
	machineRefSchema = Obj(map[string]Schema{
		"id":   Str("Machine id (m_…)."),
		"name": Untrusted("Display name."),
	}, "id", "name")
)

// FleetSummarySchema is fleet_summary's outputSchema.
var FleetSummarySchema = Obj(map[string]Schema{
	"machine_timing":    timingSummarySchema,
	"jobs_frozen_since": jobsFrozenSchema,
	"as_of":             asOfSchema,
	"window":            Str("The window used."),
	"machines":          countsSchema,
	"runners":           countsSchema,
	"jobs": Obj(map[string]Schema{
		"count": Int("Jobs that ran on the fleet."), "success_pct": Num(""), "minutes": Int(""),
		"queue_p5_s": Int("Best case: 5% of the jobs with a queue time waited this long or less."), "queue_p10_s": Int(""),
		"queue_p50_s": Int(""), "queue_p95_s": Int(""), "queue_p99_s": Int(""),
		"queue_mean_s": Int("Mean queue time of the jobs with a queue time; absent with none."), "cancelled_waiting": cancelledWaitingSchema,
		"queue_jobs": Int("Jobs whose wait for one of your own runners ended in the window: the set behind every queue number here. Unlike count it has jobs on runners without an agent and jobs cancelled while they waited. Jobs still waiting: live.waiting."), "queue_over_5m": Int("Of queue_jobs, those that waited over 5 minutes."),
		"queue_over_5m_pct": Num("queue_over_5m as a share of queue_jobs; absent with none."), "duration_max_s": Int("The longest of the jobs with a duration; absent with none."),
		"duration_p5_s": Int("Best case: 5% of the jobs with a duration took this long or less."), "duration_p10_s": Int(""),
		"duration_p50_s": Int(""), "duration_p95_s": Int(""),
		"duration_p99_s": Int(""), "duration_mean_s": Int("Mean duration of the jobs with a duration (completed, started); absent with none."),
	}, "count", "minutes", "cancelled_waiting", "queue_jobs", "queue_over_5m"),
	"utilization_pct": Num("Busy runner time over online runner time."),
	"coverage_pct":    Num("Share of the window with samples."),
	"hosted_minutes":  Int("GitHub-hosted job minutes."),
	"runner_minutes": Obj(map[string]Schema{
		"fleet":          Int("Job minutes on this fleet."),
		"outside":        Int("Job minutes on every runner without an agent: your own (own_no_agent), GitHub-hosted, third-party services and unidentified ones."),
		"own_no_agent":   Int("The part of outside that ran on your own self-hosted runners without an agent. Not a third party."),
		"total":          Int("fleet + outside."),
		"mostly_outside": Bool("More than half the runner seconds ran outside the fleet (integer comparison; exactly half is not). Includes own_no_agent: for \"is a third party running our jobs\" use mostly_not_own."),
		"mostly_not_own": Bool("More than half the runner seconds ran on runners not known to be yours (outside less own_no_agent). The Overview card's warning."),
		"own_pct":        Num("Share of runner minutes on your own runners, with an agent (fleet) or without (own_no_agent), from the unrounded minutes. Absent with no minutes."),
		"outside_pct":    Num("Share of runner minutes outside the fleet, from the unrounded minutes (not outside ÷ total of the rounded ones). Absent with no minutes."),
	}, "fleet", "outside", "own_no_agent", "total"),
	"other_minutes": Int("Job minutes on every runner without an agent that is not GitHub-hosted: your own (runner_minutes.own_no_agent) and the rest."),
	"agents": Obj(map[string]Schema{
		"behind": Int(""), "ahead": Int(""), "rejected": Int(""),
	}, "behind", "ahead", "rejected"),
	"draining": Arr(Obj(map[string]Schema{
		"machine": machineRefSchema, "state": Str(""), "until": Enum("", "reboot", "undrain"),
		"stale": Bool(""), "waiting": Int("Runners still finishing a job."),
	}, "machine", "state", "until", "waiting"), "Machines with a drain."),
	"github": Obj(map[string]Schema{
		"configured": Bool(""), "ok": Bool(""),
		"credential":      Enum("What polling signs in with now: app_token (the operator's own GitHub App, from a token source), app (a connected GitHub login) or poll_token (a stored token).", "app_token", "app", "poll_token"),
		"last_success_at": timeS(""), "next_retry_at": timeS(""),
		"error": Enum("Fixed error code.", SyncErrRateLimited, SyncErrPermission, SyncErrAuth, SyncErrNetwork, SyncErrOther),
		"pause_reason": Enum("Why polling waits until next_retry_at: github_reserve (GitHub's count for this identity, shared with every tool using it, is down to AgentSmith's reserve), budget (AgentSmith's own hourly budget), github_retry (GitHub asked to wait).",
			"github_reserve", "budget", "github_retry"),
		"poll_interval_s":   Int("Seconds between syncs in effect; a cycle that cost many requests waits longer."),
		"slowed_by":         Enum("Sync goes on but later than poll_interval_s: github_reserve (GitHub's remaining count is falling) or budget (AgentSmith's own hourly cap).", "github_reserve", "budget"),
		"next_sync_at":      timeS("When a slowed sync runs next."),
		"note":              Str("The slowed state in words."),
		"requests_per_hour": Int("Cap on AgentSmith's own GitHub requests in effect, at the last sync. Not a count: that is requests_used."),
		"requests_used": Obj(map[string]Schema{
			"sync":      Int("By the full sync and discovery. Can be above sync_cap, which does not stop discovery."),
			"sync_cap":  Int("The cap for sync."),
			"queue":     Int("By the queue read between syncs and the scaler's checks."),
			"queue_cap": Int("The cap for queue, on top of sync_cap."),
		}, "sync", "sync_cap", "queue", "queue_cap").With("description", "AgentSmith's own requests of the last 61 minutes with the credential in use, next to its caps. Without 304 answers, and without requests sent with another token, by AgentSmith or by other tools."),
		"queue_read_at": timeS("When waiting and running jobs were last read from GitHub, by the fast read between syncs or by a sync. Waits are measured to this time."),
		"queue_age_s":   Int("How long ago queue_read_at was, in seconds."),
		"queue_stale":   Bool("That read is more than 90 seconds old, or there is none: do not act on the waiting or running jobs. Absent otherwise."),
		"queue_pause_reason": Enum("Why the fast read between syncs is not running: github_reserve (GitHub's remaining count is low), budget (its own hourly cap), github_retry (GitHub asked to wait). Unless they are paused too (pause_reason), syncs go on.",
			"github_reserve", "budget", "github_retry"),
		"queue_paused_until": timeS("When that pause ends at the earliest."),
	}, "configured", "ok"),
	"server_version":  Str(""),
	"attention_count": Int("Items what_needs_attention would list."),
	"repos":           Arr(Untrusted(""), "The project filter applied."),
	"fleet_wide":      Arr(Str(""), "Fields the filter doesn't narrow."),
	"live":            liveJobsSchema,
	"open_jobs":       openJobsSchema,
	"waiting": Obj(map[string]Schema{
		"jobs":                         Int("Jobs no runner has started, current or last known: see open_jobs."),
		"idle_runners":                 Int("Online runners with no job."),
		"idle_can_take":                Int("Idle runners that can take a waiting job: labels match, and registered to its repo or an org runner whose runner group is verified to allow it."),
		"idle_possible":                Int("Other idle runners that only might, never counted as free: org runners that match, group access not verified, and runners whose labels are not known."),
		"idle_possible_labels_unknown": Int("Of idle_possible, those whose labels are not known. Absent when 0."),
		"labels_unknown":               labelsUnknownSchema,
		"idle_cant_take":               Int("Idle runners that match no waiting self-hosted job that names labels: reserved + labels + scope. Says nothing about waiting jobs without labels."),
		"idle_cant_take_reserved":      Int("Of those: a reserved label."),
		"idle_cant_take_labels":        Int("Of those: in scope for the job's repo or org, labels missing."),
		"idle_cant_take_scope":         Int("Of those: registered to another repo or org."),
		"groups": Arr(Obj(noAgentSchema(map[string]Schema{
			"eligible_no_agent":      Int("Runners without an agent that can take it, not in eligible: online runners GitHub lists that no agent reports. Absent when 0."),
			"eligible_busy_no_agent": Int("Of those, busy when GitHub's list was read. Absent when 0."),
			"stale":                  rowStale,
			"repo":                   Untrusted("owner/repo."), "labels": Arr(Untrusted(""), "Labels requested by the waiting jobs, at most 8."),
			"more_labels": Int("Labels left out of labels (and N more)."),
			"jobs":        Int(""), "oldest_wait_s": Int("How long the oldest that the last read saw had waited at that read; to open_jobs.as_of while open_jobs.stale. Absent when it saw none of them."),
			"hosted":                  Bool("GitHub-hosted labels: no fleet runner takes it."),
			"eligible":                Int("Online runners that can take it: registered to the repo, or org runners whose runner group is verified to allow it."),
			"eligible_busy":           Int("Of those, busy."),
			"possible":                Int("Other runners that only might: org runners that match, group access not verified, and runners whose labels are not known."),
			"possible_labels_unknown": Int("Of possible, those whose labels are not known. Absent when 0."),
			"possible_busy":           Int("Of possible, busy; the rest are idle."),
		}), "repo", "labels", "jobs", "hosted", "eligible", "eligible_busy", "possible", "possible_busy"), "By repo and label set, oldest first."),
		"truncated": Bool("Groups or labels left out: more than 20 groups, a group over 8 labels, or groups dropped to fit the 64 KiB result. The counts above always cover every waiting job."),
	}, "jobs", "idle_runners", "idle_can_take", "idle_possible", "idle_cant_take", "idle_cant_take_reserved", "idle_cant_take_labels", "idle_cant_take_scope", "groups"),
	"sample_window": Str("The span of utilization_pct and coverage_pct: the window up to 7d, else 7d (the last 7 days; machine samples are kept 7 days)."),
	"history_start": timeS("When the oldest job record was created (of the filtered repos with repos); absent with none. A window starting earlier holds less job history than its name."),
	"queue_trend": Arr(Obj(map[string]Schema{
		"day":          Str("UTC date, YYYY-MM-DD."),
		"jobs_started": Int("Fleet jobs that started that day (UTC), whenever they were created."),
		"n":            Int("Jobs whose wait for one of your own runners ended that day (UTC), started or cancelled: the count behind p50_s, p95_s and p99_s."),
		"p50_s":        Int("Absent when n is 0: no data, not 0."), "p95_s": Int(""), "p99_s": Int(""),
		"over_5m": Int("Of n, those that waited over 5 minutes."), "over_5m_pct": Num("Absent when n is 0."),
		"partial": Bool("The day is cut by the window's start, or is today."),
	}, "day", "jobs_started", "n", "over_5m"), "Daily queue time, oldest first; for windows of 14d and more."),
	"capability": Arr(Obj(noAgentSchema(map[string]Schema{
		"runners_no_agent":         Int("Runners without an agent that can take it, not in runners: online runners GitHub lists that no agent reports. The row's total is runners + runners_no_agent. Absent when 0."),
		"busy_no_agent":            Int("Of runners_no_agent, busy when GitHub's list was read. Absent when 0."),
		"idle_no_agent":            Int("Of runners_no_agent, idle then. Absent when 0."),
		"waiting_runners_no_agent": Int("Of runners_no_agent, those that serve a repo whose jobs wait. Absent when 0."),
		"idle_can_take_no_agent":   Int("Of waiting_runners_no_agent, the idle ones. Absent when 0."),
		"waiting_matched_no_agent": Int("Of waiting_unmatched, the jobs a runner without an agent can take. Absent when 0."),
		"stale":                    rowStale,
		"labels":                   Arr(Untrusted(""), "The label set jobs ask for, at most 8 labels."),
		"more_labels":              Int("Labels left out of labels (and N more)."),
		"runners":                  Int("Online runners that can take it: every label, and registered to a repo that asks for it or an org runner whose runner group is verified to allow such a repo."),
		"busy":                     Int("Of those, busy."),
		"possible":                 Int("Other runners that only might, not in runners: org runners that match, group access not verified, and runners whose labels are not known. Absent when 0."),
		"possible_labels_unknown":  Int("Of possible, those whose labels are not known. Absent when 0."),
		"possible_busy":            Int("Of possible, busy; the rest are idle. Absent when 0."),
		"waiting":                  Int("Jobs waiting now that ask for it."),
		"oldest_wait_s":            Int("How long the oldest of them that the last read saw had waited at that read; to open_jobs.as_of while open_jobs.stale. Absent when it saw none of them."),
		"waiting_runners":          Int("Of runners, those that serve a repo whose jobs wait: only they can take a waiting job. 0 with runners above 0: the matching runners serve other repos, so more of them freeing up won't help."),
		"waiting_possible":         Int("Runners that might take a waiting job: org runners that match, group access to its repo not verified, and runners whose labels are not known. An org runner verified for another repo that asks is in runners too. Absent when 0."),
		"waiting_labels_unknown":   Int("Of waiting_possible, those whose labels are not known. Absent when 0."),
		"waiting_possible_busy":    Int("Of waiting_possible, busy; the rest are idle. Absent when 0."),
		"waiting_unmatched":        Int("Waiting jobs whose repo has none of runners; another might still take them (waiting_possible). Absent when 0."),
		"idle_can_take":            Int("Of waiting_runners, the idle ones. Above 0 with a long wait is the problem case."),
	}), "labels", "runners", "busy", "waiting", "waiting_runners", "idle_can_take"), "Runners by what jobs ask for: one item per label set of the jobs waiting now and the fleet's jobs in the window. Waiting first, oldest first, then by jobs in the window; at most 20."),
	"capability_more":       Int("Label sets left out of capability: more than 20, or dropped to fit the 64 KiB result. Absent when 0."),
	"capability_unlabelled": Int("Jobs of that demand that name no label (they may ask for a runner group; GitHub's job record does not say which): in no item, and whether a runner can take them is unknown. Absent when 0."),
	"burst": Obj(burstNoAgentSchema(map[string]Schema{
		"mode":     Enum("dry_run: it only shows what it would start; no VM is created.", api.BurstDryRun),
		"wanted":   Int("Cloud VMs the waiting jobs call for now, and kept, within the limits."),
		"kept":     Int("Of wanted, VMs in no group: the last read of the queue may have missed waiting jobs, so wanted does not fall below the last count recorded since on-demand VMs were last switched on, within the limits and while under half of each daily limit is used. Absent when 0."),
		"unserved": Int("Overdue jobs a VM could take that a limit (reason) leaves waiting."),
		"reason":   Enum("What holds wanted down for the whole fleet; absent when nothing does.", api.BurstReasonStale, api.BurstReasonHoursCap, api.BurstReasonSpendCap, api.BurstReasonMaxVMs),
		"groups": Arr(Obj(map[string]Schema{
			"repo": Untrusted("owner/repo."), "labels": Arr(Untrusted(""), "Labels the jobs ask for, at most 8."),
			"more_labels":   Int("Labels left out of labels (and N more)."),
			"waiting":       Int("Jobs queued for a runner. A job held for an approval is not counted."),
			"overdue":       Int("Of those, waiting longer than the wait setting."),
			"oldest_wait_s": Int("How long the oldest that the last read saw had waited at that read; to open_jobs.as_of while open_jobs.stale. Absent when it saw none of them."),
			"wanted":        Int("VMs for this label set."),
			"reason": Enum("Why it gets fewer VMs than overdue jobs. public_repo: public repositories get no on-demand VMs. no_pool: no burst pool covers this repo and these labels. idle_runner: idle runners of the fleet can take the others, one job each.",
				api.BurstReasonNotOverdue, api.BurstReasonPublicRepo, api.BurstReasonNoPool, api.BurstReasonIdleRunner, api.BurstReasonMaxVMs, api.BurstReasonHoursCap, api.BurstReasonSpendCap, api.BurstReasonStale),
		}, "repo", "labels", "waiting", "overdue", "wanted"), "By repo and label set, oldest first; at most 20. Jobs on GitHub-hosted labels and jobs without labels are left out."),
		"more_groups":       Int("Groups left out. Absent when 0."),
		"peak_vms_24h":      Int("Most VMs called for at once in the last 24 hours."),
		"peak_unserved_24h": Int("Most jobs a limit left waiting at one time in the last 24 hours. The limit can be VMs at once, VM-hours or spend."),
		"vm_hours_24h":      Num("VM-hours in the last 24 hours; in a dry run an estimate, the wanted count over time."),
		"hours_covered_24h": Num("Hours of the last 24 with a recorded decision; the rest is unknown, not zero."),
		"usd_24h":           Num("What vm_hours_24h costs in US dollars at the hourly price set in Settings: an estimate, not a bill."),
		"max_usd_per_day":   Num("The daily spend cap set in Settings."),
		"earlier_read":      earlierReadSchema("the jobs in groups", "They call for no VM, but kept VMs in wanted may be there for them, so don't add them to wanted."),
		"existing_no_agent": Int("Online runners without an agent that carry a burst pool's labels and serve one of its repos: counted as VMs that exist, so wanted is at most the VM limit less these. Absent when 0."),
	}), "mode", "wanted", "unserved", "groups", "peak_vms_24h", "peak_unserved_24h", "vm_hours_24h", "hours_covered_24h", "usd_24h", "max_usd_per_day"),
}, "as_of", "window", "machines", "runners", "jobs", "coverage_pct", "hosted_minutes", "other_minutes", "runner_minutes", "agents", "draining", "github", "server_version", "live", "waiting", "open_jobs", "sample_window", "capability")

// noAgentSchema adds NoAgentRead's fields to an object's properties.
func noAgentSchema(props map[string]Schema) map[string]Schema {
	props["no_agent_as_of"] = timeS("When the oldest of the runner lists behind this count was read, whether or not a runner without an agent is on it. Absent when none is known.")
	props["no_agent_stale"] = Bool("One of those lists is not current: read the count as last known. Runners that started since are missing, also when the count is 0.")
	props["no_agent_unknown"] = Arr(Obj(map[string]Schema{
		"scope": Untrusted("The repo or org."),
		"reason": Enum("list_refused: GitHub refuses the repo's runner list. list_not_read: not read yet. list_too_old: last read at read_at, over 7 days ago. repo_not_watched: never read. groups_not_read: the org's runner groups could not be read.",
			api.LabelsListRefused, api.LabelsListNotRead, api.NoAgentListTooOld, api.LabelsNotWatched, api.LabelsGroupsUnread),
		"read_at": timeS("Only with list_too_old."),
	}, "scope", "reason"), "Runner lists that are not known, at most 3: runners without an agent there are not known, so a missing count is not zero.")
	props["no_agent_unknown_more"] = Int("Lists left out of no_agent_unknown. Absent when 0.")
	return props
}

// burstNoAgentSchema is noAgentSchema in burst's words.
func burstNoAgentSchema(props map[string]Schema) map[string]Schema {
	props = noAgentSchema(props)
	props["no_agent_stale"] = Bool("A runner list of the burst pools' repos is old: runners without an agent on it are left out and newer ones are missing, so wanted may be too high.")
	unknown := props["no_agent_unknown"]
	unknown["description"] = "Runner lists of the burst pools' repos that are not known, at most 3: runners without an agent there count neither as idle nor as VMs that exist, so wanted may be too high."
	return props
}

// MachineRowSchema is one list_machines item.
var MachineRowSchema = Obj(map[string]Schema{
	"admission_closed": Enum("Fixed admission refusal code; absent when open.", api.AdmissionAdminPipeTaken, api.AdmissionRunnersPipeTaken, api.AdmissionInstallStateUnknown, api.AdmissionTeardownInProgress, api.AdmissionEnablePending, api.AdmissionManagedDisabled, api.AdmissionHostUnavailable, api.AdmissionObservedRunnerPresent, api.AdmissionObservedRunnerExposed, api.AdmissionDiscoveryIncomplete),
	"degraded":         Arr(Enum("Control pipe condition.", api.AdmissionAdminPipeTaken, api.AdmissionRunnersPipeTaken), "Agent-reported control pipe conditions."),
	"id":               Str("Machine id (m_…)."),
	"name":             Untrusted("Display name."),
	"os":               Str(""),
	"arch":             Str(""),
	"status":           Enum("", "online", "busy", "offline"),
	"last_seen_at":     timeS(""),
	"runners": Obj(map[string]Schema{
		"online": Int(""), "busy": Int(""), "total": Int(""), "failing": Int(""),
		"stopped":         Int("Stopped on purpose: not running, and their service is disabled on the machine. Absent when 0."),
		"machine_stopped": Int("The machine is marked as stopped on purpose: all its runners, held with it. Absent when 0."),
	}, "online", "busy", "total", "failing"),
	"cpu_pct": Num(""), "mem_pct": Num(""), "disk_pct": Num(""),
	"utilization_24h_pct": Num(""),
	"agent": Obj(map[string]Schema{
		"version": Str(""), "drift": Str(""), "rejected": Enum("", "agent_too_old", "agent_too_new"),
	}, "version", "drift"),
	"drain": Obj(map[string]Schema{"state": Str(""), "until": Str("")}, "state", "until"),
	"stopped": Obj(map[string]Schema{"at": timeS("When it was marked."), "by": Enum("", "user", "runners", "scaler")},
		"at", "by").With("description", "Offline and marked as stopped on purpose: no outage, so it has no machine_offline item and is counted in stopped, not offline."),
	"idle": machineIdleSchema,
}, "id", "name", "os", "arch", "status", "runners", "agent", "idle")

// MachineListSchema is list_machines's outputSchema.
var MachineListSchema = Obj(map[string]Schema{
	"as_of":       asOfSchema,
	"items":       Arr(MachineRowSchema, ""),
	"next_cursor": Str("Pass as cursor for the next page."),
}, "as_of", "items")

// RanOnValues are the values of ran_on, explained by RanOnText.
var RanOnValues = []string{api.RanOnFleet, api.RanOnOwnNoAgent, api.RanOnHosted, api.RanOnOther}

const RanOnText = "Where it ran. fleet: a machine with an agent. own-no-agent: your own self-hosted runner without an agent, not a third party. " +
	"hosted: GitHub-hosted. other: a third-party service (see provider) or a runner that can't be identified."

// JobRowSchema is one job.
var JobRowSchema = Obj(map[string]Schema{
	"id": Int("GitHub job id."), "repo": Untrusted("owner/repo."), "workflow": Untrusted(""),
	"name": Untrusted("Job name."), "branch": Untrusted(""), "status": Str(""), "conclusion": Str(""),
	"created_at": timeS(""), "started_at": timeS("Absent when no runner has started the job, also on a finished job that never got one."), "completed_at": timeS(""),
	"queue_s":    Int("Wait for a runner: from its creation, or from when an approval or its concurrency group let it go, until it started. On a job still waiting: until now, so it grows between two reads of GitHub; confirmed_at says when GitHub was last read for it, and it may have started since. With unconfirmed: until confirmed_at, and absent without confirmed_at. A job cancelled while it waited: until the cancel. Absent on any other finished job that never got a runner."),
	"duration_s": Int("Absent on a job that never started."), "ran_on": Enum(RanOnText, RanOnValues...),
	"provider": Untrusted("Who supplied the runner: fleet, own-no-agent, github, github-larger, blacksmith, depot, namespace, warpbuild, buildjet, ubicloud, custom:<name> (a rule in Settings) or other (can't be identified)."),
	"machine":  machineRefSchema, "runner_name": Untrusted(""),
	"url":     Str("GitHub job page, built from ids."),
	"fork_pr": Bool("From a fork's pull request: its text was written outside the repo."),
	"unconfirmed": Bool("An open job GitHub has not confirmed within the last three syncs (or GitHub is not syncing), or whose run has finished since it was read: " +
		"its status may be out of date and it may have finished. Never counted as running or queued now."),
	"last_known": Bool("An unconfirmed job that was open at the last successful sync, while no sync is current: counted in the numbers marked stale."),
	"probably_finished_at": timeS("Probably finished, waiting for GitHub to confirm: when the job's runner went idle after the job started, as its agent reported, while status still says in_progress. " +
		"Do not treat the job as running; no running count includes it. The next GitHub sync brings the real result."),
	"confirmed_at": timeS("When GitHub last confirmed this open job's status."),
	"copied": Bool("A re-run copy: GitHub copied this finished job into a later attempt of its run; it did not run again " +
		"and no statistic counts it."),
}, "id", "repo", "workflow", "name", "status", "created_at")

// jobListRowSchema is one job of list_jobs.
var jobListRowSchema = func() Schema {
	props := map[string]Schema{
		"labels": Arr(Untrusted(""), "On a job that has not started: the labels a runner needs to take it, at most 32, as get_job gives them. "+
			"[]: it names none, only a runner group, so any machine may be asked for. Absent on a job that has not started: not known. Absent on every other job: see get_job."),
		"more_labels": Int("The job's labels left out of labels: that list is not complete. Absent when none is."),
	}
	for k, v := range JobRowSchema["properties"].(map[string]any) {
		props[k] = v.(Schema)
	}
	return Obj(props, "id", "repo", "workflow", "name", "status", "created_at")
}()

// MachineDetailSchema is get_machine's outputSchema.
var MachineDetailSchema = Obj(map[string]Schema{
	"machine_timing":    Arr(machineTimingSchema, "Latest 12 starts and stops in 90 days. Missing steps are unknown."),
	"jobs_frozen_since": jobsFrozenSchema,
	"as_of":             asOfSchema,
	"window":            Str("The window used."),
	"machine":           MachineRowSchema,
	"host": Obj(map[string]Schema{
		"hostname": Untrusted(""), "cpu_model": Untrusted(""), "cores": Int(""),
		"mem_total": Int("Bytes."), "swap_total": Int("Bytes; 0 means no swap. Absent when the agent does not report it."), "kernel": Untrusted(""), "uptime_s": Int(""),
	}),
	"disks": Arr(Obj(map[string]Schema{
		"mount": Untrusted("Mount point."), "total": Int("Bytes."), "used": Int("Bytes."),
	}, "mount", "total", "used"), "Every data filesystem at the latest sample, agent-reported. Absent when the agent does not report them."),
	"series": Arr(Obj(map[string]Schema{
		"t": timeS("Bucket start."), "cpu_pct": Num(""), "cpu_max_pct": Num("CPU in the busiest second of the bucket; from an older agent, the highest 10 s average."), "cpu_saturated_pct": Num("Share of seconds the CPU was at least 95% busy. Absent from an older agent."), "mem_pct": Num(""), "disk_pct": Num(""),
		"psi_cpu_pct": Num("Linux: share of the time some task waited for a CPU."), "psi_mem_pct": Num("Linux: the same for memory."), "psi_io_pct": Num("Linux: the same for disk IO."),
		"swap_in_bps": Int("Bytes a second read from swap. Not on Windows."), "swap_out_bps": Int("Bytes a second written to swap. Not on Windows."),
		"mem_level": Int("macOS: highest memory pressure level: 1 normal, 2 high, 4 critical."), "thermal": Int("macOS: highest thermal pressure level, 0 none to 4."),
		"load1": Num("1-minute load average; absent on Windows, which has none."), "busy_runners": Num(""),
	}, "t", "cpu_pct", "cpu_max_pct"), "1h: 1-minute buckets; 24h: 15-minute; 7d: 1-hour."),
	"runners": Arr(Obj(map[string]Schema{
		"name": Untrusted(""), "root_hash": Str(""), "managed": Bool(""), "listener": Bool(""),
		"busy": Bool(""), "failing": Bool(""), "labels": Arr(Untrusted(""), "From the agent and GitHub; not all of them when labels_unknown is set."), "github_status": Str(""),
		"stopped_on_purpose": Bool("Not running, and its service is disabled on the machine. Absent when false."),
		"scope":              Untrusted("Where the agent says it is registered: owner/repo or an org."),
		"github_scope":       Untrusted("The org GitHub has it registered to, set only when that is not scope: it is matched as an org runner."),
		"labels_unknown":     Enum(unknownReasonText+" Absent when they are known.", UnknownReasons...),
		"proven_labels":      Arr(Untrusted(""), "With labels_unknown: labels of the jobs it ran in the last 30 days."),
		"idle":               runnerIdleSchema,
	}, "root_hash", "managed", "listener", "busy", "idle"), ""),
	"recent_jobs":     Arr(JobRowSchema, "The machine's last 5 jobs."),
	"runners_total":   Int("Every runner on the machine; runners is one page of them."),
	"runners_as_of":   timeS("When the server received the list that runners is from, on the server's clock, like as_of. The agent looked some seconds earlier. Absent when that is not known, as for a machine that never sent a list."),
	"runners_current": Bool("The machine is online and its last report brought this list. False: runners is only what was last known."),
	"next_cursor":     Str("More runners: call get_machine again with this cursor."),
}, "as_of", "window", "machine", "host", "series", "runners", "recent_jobs", "runners_total", "runners_current")

// ---------------------------------------------------------------------------
// Shared arguments.

// WindowArg is the window argument limited to the given values.
func WindowArg(def string, values ...string) Schema {
	return Enum("Time window; default "+def+".", values...)
}

// LimitArg is the page size argument.
var LimitArg = Int("Page size; default 25, at most 100.").With("minimum", 1, "maximum", 100)

// CursorArg is the opaque page cursor.
var CursorArg = Str("next_cursor from the previous page.").With("maxLength", 64)

// OffsetCursor encodes a page position. It holds a position only, never a
// filter, so a tampered cursor at worst returns another page.
func OffsetCursor(off int) string {
	return base64.RawURLEncoding.EncodeToString([]byte("o" + strconv.Itoa(off)))
}

// ParseOffsetCursor decodes OffsetCursor; "" is the first page.
func ParseOffsetCursor(c string) (int, error) {
	if c == "" {
		return 0, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err == nil && len(b) > 1 && b[0] == 'o' {
		if n, err := strconv.Atoi(string(b[1:])); err == nil && n >= 0 && n < 1<<20 {
			return n, nil
		}
	}
	return 0, &ArgError{Msg: "argument 'cursor' is not a cursor this server issued"}
}
