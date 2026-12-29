package mcp

import (
	"math"
	"strconv"
	"time"
)

// View types and schemas for the job, analytics, drift and attention tools.

// Dec is a number written with two decimals (ratios, merges a day).
type Dec float64

// MarshalJSON implements json.Marshaler.
func (n Dec) MarshalJSON() ([]byte, error) {
	f := float64(n)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		f = 0
	}
	return []byte(strconv.FormatFloat(math.Round(f*100)/100, 'f', -1, 64)), nil
}

// DecPtr converts a *float64; nil stays nil.
func DecPtr(f *float64) *Dec {
	if f == nil || math.IsNaN(*f) || math.IsInf(*f, 0) {
		return nil
	}
	v := Dec(*f)
	return &v
}

// JobList is list_jobs's result.
type JobList struct {
	JobsFrozenSince string   `json:"jobs_frozen_since,omitempty"` // first: see jobsFrozenSchema
	AsOf            Time     `json:"as_of"`
	Window          string   `json:"window,omitempty"`
	Since           Time     `json:"since"`
	Until           Time     `json:"until"`
	Items           []JobRow `json:"items"`
	NextCursor      string   `json:"next_cursor,omitempty"`
	OpenJobs        OpenJobs `json:"open_jobs"`
	// Resume[i] is the cursor whose page starts at Items[i] (i ≥ 1).
	Resume []string `json:"-"`
}

// Cut implements Pager.
func (l *JobList) Cut() bool {
	n := len(l.Items)
	if n <= 1 || len(l.Resume) < n {
		return false
	}
	l.Items = l.Items[:n-1]
	l.NextCursor = l.Resume[n-1]
	return true
}

// JobDetail is get_job's result.
type JobDetail struct {
	JobsFrozenSince string   `json:"jobs_frozen_since,omitempty"` // first: see jobsFrozenSchema
	AsOf            Time     `json:"as_of"`
	Job             JobRow   `json:"job"`
	RunID           int64    `json:"run_id"`
	RunAttempt      int      `json:"run_attempt,omitempty"`
	Event           string   `json:"event,omitempty"`
	HeadSHA         string   `json:"head_sha,omitempty"`
	Labels          []string `json:"labels,omitempty"`
	RunnerGroup     string   `json:"runner_group,omitempty"`
	// Placement is why it landed where it did (SPEC.md §3.5).
	Placement *Placement `json:"placement,omitempty"`
	// Usage is absent when the job was not measured.
	Usage *JobUsage `json:"usage,omitempty"`
}

// WorkflowRow is one workflow of a repo.
type WorkflowRow struct {
	Name         string `json:"name"`
	Jobs         int    `json:"jobs"`
	SuccessPct   *Pct   `json:"success_pct,omitempty"`
	DurationP50S *int64 `json:"duration_p50_s,omitempty"`
	DurationP95S *int64 `json:"duration_p95_s,omitempty"`
}

// RepoRow is one watched repo.
type RepoRow struct {
	Repo         string        `json:"repo"`
	Runs         int           `json:"runs"`
	Jobs         int           `json:"jobs"`
	SuccessPct   *Pct          `json:"success_pct,omitempty"`
	DurationP50S *int64        `json:"duration_p50_s,omitempty"`
	DurationP95S *int64        `json:"duration_p95_s,omitempty"`
	Minutes      int64         `json:"minutes"`
	QueueP95S    *int64        `json:"queue_p95_s,omitempty"`
	Workflows    []WorkflowRow `json:"workflows"`
}

// RepoList is list_repos's result.
type RepoList struct {
	JobsFrozenSince string    `json:"jobs_frozen_since,omitempty"` // first: see jobsFrozenSchema
	AsOf            Time      `json:"as_of"`
	Window          string    `json:"window"`
	Items           []RepoRow `json:"items"`
	Truncated       bool      `json:"truncated,omitempty"` // cut to fit 64 KiB: lower limit or narrow the filters
}

// Cut implements Pager.
func (r *RepoList) Cut() bool { return cutTail(&r.Items, &r.Truncated) }

// QueueStats are queue times over a set of jobs.
type QueueStats struct {
	N    int    `json:"n"`
	P50S *int64 `json:"p50_s,omitempty"`
	P95S *int64 `json:"p95_s,omitempty"`
	P99S *int64 `json:"p99_s,omitempty"`
	MaxS *int64 `json:"max_s,omitempty"`
	// CancelledWaiting: of N, those cancelled before a runner took them.
	CancelledWaiting CancelledWaiting `json:"cancelled_waiting"`
	Over5m           int              `json:"over_5m"` // of N, those that waited over 5 minutes
	Over5mPct        *Pct             `json:"over_5m_pct,omitempty"`
}

// QueueGroup is QueueStats for one group.
type QueueGroup struct {
	Key  string `json:"key"`
	N    int    `json:"n"`
	P50S *int64 `json:"p50_s,omitempty"`
	P95S *int64 `json:"p95_s,omitempty"`
	P99S *int64 `json:"p99_s,omitempty"`
	MaxS *int64 `json:"max_s,omitempty"`
	// CancelledWaiting: of N, those cancelled before a runner took them.
	CancelledWaiting CancelledWaiting `json:"cancelled_waiting"`
	Over5m           int              `json:"over_5m"` // of N, those that waited over 5 minutes
	Over5mPct        *Pct             `json:"over_5m_pct,omitempty"`
}

// QueueTimes is queue_times's result.
type QueueTimes struct {
	JobsFrozenSince string       `json:"jobs_frozen_since,omitempty"` // first: see jobsFrozenSchema
	AsOf            Time         `json:"as_of"`
	Window          string       `json:"window"`
	GroupBy         string       `json:"group_by"`
	Overall         QueueStats   `json:"overall"`
	Previous        QueueStats   `json:"previous"`
	Groups          []QueueGroup `json:"groups"`
	QueuedNow       int          `json:"queued_now"`
	// QueuedEarlierRead: of QueuedNow.
	QueuedEarlierRead *EarlierRead `json:"queued_earlier_read,omitempty"`
	OpenJobs          OpenJobs     `json:"open_jobs"`
	LongestWaitS      *int64       `json:"longest_wait_s,omitempty"`
	LongestJob        *int64       `json:"longest_wait_job_id,omitempty"`
	Truncated         bool         `json:"truncated,omitempty"` // cut to fit 64 KiB: lower limit or narrow the filters
}

// Cut implements Pager.
func (r *QueueTimes) Cut() bool { return cutTail(&r.Groups, &r.Truncated) }

// BenchCell is one job on one machine.
type BenchCell struct {
	Machine    MachineRef `json:"machine"`
	N          int        `json:"n"`
	P50S       int64      `json:"p50_s"`
	P90S       int64      `json:"p90_s"`
	SuccessPct *Pct       `json:"success_pct,omitempty"`
	Ratio      *Dec       `json:"ratio,omitempty"`
	Fastest    bool       `json:"fastest,omitempty"`
}

// BenchRow is one job across machines.
type BenchRow struct {
	Job   string      `json:"job"`
	Cells []BenchCell `json:"cells"`
}

// Benchmarks is benchmarks's result.
type Benchmarks struct {
	JobsFrozenSince string     `json:"jobs_frozen_since,omitempty"` // first: see jobsFrozenSchema
	AsOf            Time       `json:"as_of"`
	Window          string     `json:"window"`
	Repo            string     `json:"repo,omitempty"`
	Workflow        string     `json:"workflow,omitempty"`
	Rows            []BenchRow `json:"rows"`
	Truncated       bool       `json:"truncated,omitempty"` // cut to fit 64 KiB: lower limit or narrow the filters
}

// Cut implements Pager.
func (r *Benchmarks) Cut() bool { return cutTail(&r.Rows, &r.Truncated) }

// Pool is one capacity pool.
type Pool struct {
	Name                         string `json:"name"`
	Machines                     int    `json:"machines"`
	MachinesDraining             int    `json:"machines_draining"`
	MergesPerDayObserved         Dec    `json:"merges_per_day_observed"`
	RunnerMinutesPerMerge        *Dec   `json:"runner_minutes_per_merge,omitempty"`
	RunnerMinutesPerDayUsed      Dec    `json:"runner_minutes_per_day_used"`
	RunnerMinutesPerDayAvailable Dec    `json:"runner_minutes_per_day_available"`
	LoadPct                      *Pct   `json:"load_pct,omitempty"`
	HeadroomMergesPerDay         *Dec   `json:"headroom_merges_per_day,omitempty"`
	UtilizationPct               *Pct   `json:"utilization_pct,omitempty"`
	PeakHourUtilizationPct       *Pct   `json:"peak_hour_utilization_pct,omitempty"`
	RunnersNoAgent               int    `json:"runners_no_agent,omitempty"`
	BusyNoAgent                  int    `json:"busy_no_agent,omitempty"`
}

// HintCode is one capacity hint as a fixed code.
type HintCode struct {
	Code string `json:"code"`
	Pool string `json:"pool,omitempty"`
}

// Capacity hint codes.
const (
	HintLoadOver70    = "load_over_70_pct"
	HintPeakOver85    = "peak_hour_over_85_pct"
	HintSingleMachine = "single_machine_pool"
	HintQueueOver120  = "queue_p95_over_120_s"
	HintWallOver600   = "workflow_wall_p95_over_600_s"
	HintOutsideFleet  = "jobs_outside_fleet"
	HintOwnNoAgent    = "jobs_on_own_no_agent"
	HintUnknown       = "other"
)

// Capacity is capacity's result.
type Capacity struct {
	JobsFrozenSince string `json:"jobs_frozen_since,omitempty"` // first: see jobsFrozenSchema
	AsOf            Time   `json:"as_of"`
	Window          string `json:"window"` // as requested
	// EffectiveWindow is the span the numbers cover: at most 7d (samples).
	EffectiveWindow    string     `json:"effective_window"`
	TargetMergesPerDay Dec        `json:"target_merges_per_day"`
	Fleet              Pool       `json:"fleet"`
	Pools              []Pool     `json:"pools"`
	WallWorkflow       string     `json:"wall_workflow,omitempty"`
	WallP95S           *int64     `json:"wall_p95_s,omitempty"`
	Hints              []HintCode `json:"hints"`
	// Repos is the project filter applied (SPEC §7.1). The answer stays the
	// fleet's, from all demand, and FleetWide names those fields; Project is
	// the selected repos' own demand and share.
	Repos     []string         `json:"repos,omitempty"`
	FleetWide []string         `json:"fleet_wide,omitempty"`
	Project   *CapacityProject `json:"project,omitempty"`
	// Demand is a short summary of the UI's Capacity.demand: jobs a
	// runner picked up, sized by runner time. The hour-of-week grid, the
	// histograms, workflows and days stay in the UI.
	Demand *CapacityDemand `json:"demand,omitempty"`
	NoAgentRead
}

// CapacityDemand is capacity's demand summary. Jobs-per-hour fields are
// absent when the window holds no full hour.
type CapacityDemand struct {
	Jobs           int         `json:"jobs"`
	JobsPerHourP50 *Dec        `json:"jobs_per_hour_p50,omitempty"`
	JobsPerHourP90 *Dec        `json:"jobs_per_hour_p90,omitempty"`
	JobsPerHourMax *int        `json:"jobs_per_hour_max,omitempty"`
	BusiestSlot    *DemandSlot `json:"busiest_hour_of_week,omitempty"`
	ConcurrencyP50 *Dec        `json:"concurrency_p50,omitempty"`
	ConcurrencyP99 *Dec        `json:"concurrency_p99,omitempty"`
	ConcurrencyMax int         `json:"concurrency_max"`
	DurationP50S   *int64      `json:"duration_p50_s,omitempty"`
	DurationP90S   *int64      `json:"duration_p90_s,omitempty"`
	DurationP99S   *int64      `json:"duration_p99_s,omitempty"`
}

// DemandSlot is the UTC weekday and hour with the most jobs started:
// one hour's count, since the window is at most 7 days.
type DemandSlot struct {
	Weekday string `json:"weekday"` // Mon … Sun
	Hour    int    `json:"hour"`
	Jobs    Dec    `json:"jobs"`
}

// CapacityProject is capacity's project: the filtered repos' own demand.
type CapacityProject struct {
	MergesPerDayObserved    Dec  `json:"merges_per_day_observed"`
	RunnerMinutesPerMerge   *Dec `json:"runner_minutes_per_merge,omitempty"`
	RunnerMinutesPerDayUsed Dec  `json:"runner_minutes_per_day_used"`
	RunnerMinutesSharePct   *Pct `json:"runner_minutes_share_pct,omitempty"`
	LoadPts                 *Dec `json:"load_pts,omitempty"`
}

// FailureGroup is recent failures of one job.
type FailureGroup struct {
	Repo          string       `json:"repo"`
	Workflow      string       `json:"workflow"`
	Name          string       `json:"name"`
	Count         int          `json:"count"`
	LastAt        Time         `json:"last_at"`
	Machines      []MachineRef `json:"machines"`
	Branches      []string     `json:"branches"`
	PassedOnRerun bool         `json:"passed_on_rerun"`
	ForkPR        bool         `json:"fork_pr,omitempty"`
	URL           string       `json:"url,omitempty"`
	JobID         int64        `json:"job_id"`
}

// RecentFailures is recent_failures's result.
type RecentFailures struct {
	JobsFrozenSince string         `json:"jobs_frozen_since,omitempty"` // first: see jobsFrozenSchema
	AsOf            Time           `json:"as_of"`
	Window          string         `json:"window"`
	Groups          []FailureGroup `json:"groups,omitempty"`
	Items           []JobRow       `json:"items,omitempty"`
	Truncated       bool           `json:"truncated,omitempty"` // cut to fit 64 KiB: lower limit or narrow the filters
}

// Cut implements Pager.
func (r *RecentFailures) Cut() bool {
	if len(r.Items) > 0 {
		return cutTail(&r.Items, &r.Truncated)
	}
	return cutTail(&r.Groups, &r.Truncated)
}

// MachineFailures counts failures on one machine.
type MachineFailures struct {
	Machine  MachineRef `json:"machine"`
	Failures int        `json:"failures"`
}

// FlakyRow is one job that both passed and failed on a commit.
type FlakyRow struct {
	Repo       string            `json:"repo"`
	Workflow   string            `json:"workflow"`
	Name       string            `json:"name"`
	Flips      int               `json:"flips"`
	Commits    int               `json:"commits"`
	FlipPct    Pct               `json:"flip_pct"`
	FailurePct Pct               `json:"failure_pct"`
	LastFlipAt *Time             `json:"last_flip_at,omitempty"`
	ByMachine  []MachineFailures `json:"failures_by_machine"`
}

// FlakyJobs is flaky_jobs's result.
type FlakyJobs struct {
	JobsFrozenSince string     `json:"jobs_frozen_since,omitempty"` // first: see jobsFrozenSchema
	AsOf            Time       `json:"as_of"`
	Window          string     `json:"window"`
	Items           []FlakyRow `json:"items"`
	Truncated       bool       `json:"truncated,omitempty"` // cut to fit 64 KiB: lower limit or narrow the filters
}

// Cut implements Pager.
func (r *FlakyJobs) Cut() bool { return cutTail(&r.Items, &r.Truncated) }

// ServerRelease is the server side of version_drift.
type ServerRelease struct {
	Version         string `json:"version"`
	ProtocolVersion int    `json:"protocol_version"`
	ProtocolMin     int    `json:"protocol_min"`
	Dist            string `json:"dist"`
}

// AgentRow is one machine's agent.
type AgentRow struct {
	Machine  MachineRef `json:"machine"`
	Version  string     `json:"version"`
	Protocol int        `json:"protocol"`
	Drift    string     `json:"drift"`
	Rejected string     `json:"rejected,omitempty"`
}

// VersionDrift is version_drift's result.
type VersionDrift struct {
	AsOf      Time          `json:"as_of"`
	Server    ServerRelease `json:"server"`
	Agents    []AgentRow    `json:"agents"`
	Upgrade   string        `json:"upgrade,omitempty"`
	Truncated bool          `json:"truncated,omitempty"` // cut to fit 64 KiB: the agents needing action come first
}

// Cut implements Pager.
func (r *VersionDrift) Cut() bool { return cutTail(&r.Agents, &r.Truncated) }

// Subject is what an attention item is about. Names are structured data;
// they never appear in Summary.
type Subject struct {
	Org     string      `json:"org,omitempty"` // the burst kinds
	Machine *MachineRef `json:"machine,omitempty"`
	Runner  string      `json:"runner,omitempty"`
	Pool    string      `json:"pool,omitempty"`
	Repo    string      `json:"repo,omitempty"`
	Labels  []string    `json:"labels,omitempty"`
}

// Evidence holds the numbers behind an item.
type Evidence struct {
	SilenceS        *int64   `json:"silence_s,omitempty"`
	RunnersOnline   *int     `json:"runners_online_24h,omitempty"`
	QueueP95S       *int64   `json:"queue_p95_s,omitempty"`
	BaselineP95S    *int64   `json:"baseline_p95_s,omitempty"`
	Jobs            *int     `json:"jobs,omitempty"`
	WaitS           *int64   `json:"wait_s,omitempty"`
	Stale           bool     `json:"stale,omitempty"` // queue_rising: the waiting jobs are last known (as_of)
	AsOf            *Time    `json:"as_of,omitempty"`
	LoadPct         *Pct     `json:"load_pct,omitempty"`
	PeakHourPct     *Pct     `json:"peak_hour_utilization_pct,omitempty"`
	DiskPct         *Pct     `json:"disk_pct,omitempty"`
	DiskMount       string   `json:"disk_mount,omitempty"` // the fullest disk; cleaned agent text
	AgentVersion    string   `json:"agent_version,omitempty"`
	ServerVersion   string   `json:"server_version,omitempty"`
	Rejected        string   `json:"rejected,omitempty"`
	SinceSuccessS   *int64   `json:"since_success_s,omitempty"`
	QueueAgeS       *int64   `json:"queue_age_s,omitempty"` // queue_read_stale
	SyncError       string   `json:"sync_error,omitempty"`
	PauseReason     string   `json:"pause_reason,omitempty"`  // github_sync_stale, queue_read_stale: api.GitHubPause*
	PausedUntil     *Time    `json:"paused_until,omitempty"`  // queue_read_stale: when the pause ends at the earliest
	TokenError      string   `json:"token_error,omitempty"`   // github_token_source: api.TokenErr*
	Fallback        string   `json:"fallback,omitempty"`      // github_token_source: app | poll_token | none
	Exposure        string   `json:"exposure,omitempty"`      // repo_exposed: public | fork_pr | unknown
	ExposedCodes    []string `json:"exposed,omitempty"`       // observed_runner_exposed: write | credentials_read | unknown (alone: couldn't be checked)
	MemPct          *Pct     `json:"mem_pct,omitempty"`       // memory_pressure, agent-reported
	SwapUsed        *int64   `json:"swap_used,omitempty"`     // memory_pressure, bytes, agent-reported
	MemStallPct     *Pct     `json:"mem_stall_pct,omitempty"` // memory_pressure on Linux
	MemLevel        *int     `json:"mem_level,omitempty"`     // memory_pressure on macOS
	P50S            *int64   `json:"p50_s,omitempty"`         // jobs_slow: last 6 h
	BaselineP50S    *int64   `json:"baseline_p50_s,omitempty"`
	Factor          *Pct     `json:"factor,omitempty"` // jobs_slow: p50 ÷ baseline
	RunnersAffected int      `json:"affected"`
	// The waiting queue item (queue_rising with wait_s): why its jobs wait,
	// as fixed codes and ids (SPEC.md §7 "Waiting jobs"). Names sit only in
	// the untrusted structured fields (scope, missing, lacks, reserved_label).
	Cause            string         `json:"cause,omitempty"`
	ReservedPossible []WaitReserved `json:"reserved_possible,omitempty"`
	Matching         []WaitMatching `json:"matching,omitempty"`
	// PossibleMatching: machines whose runners only might (org runners, group
	// access not verified, or labels not known), busy or not.
	PossibleMatching []WaitMatching `json:"possible_matching,omitempty"`
	Idle             []WaitIdle     `json:"idle,omitempty"`
	// The burst kinds: fixed codes.
	BurstUnread  []string `json:"burst_unread,omitempty"`
	BurstPause   string   `json:"burst_pause,omitempty"`
	BurstBlocked []string `json:"burst_blocked,omitempty"`
	BurstTrouble string   `json:"burst_trouble,omitempty"`
	ListAgeS     *int64   `json:"list_age_s,omitempty"`
	ScalerCode   string   `json:"scaler_code,omitempty"` // scaler: api.ScalerAlert.Code
	// cost_limit: estimates.
	CostUSD  *float64 `json:"cost_usd,omitempty"`
	LimitUSD *float64 `json:"limit_usd,omitempty"`
	NoAgentRead
}

// WaitMatching is one machine whose online runners can take the jobs.
type WaitMatching struct {
	// NoAgent: the runners without an agent, as one entry; MachineID is empty.
	NoAgent   bool     `json:"no_agent,omitempty"`
	MachineID string   `json:"machine_id"`
	Runners   int      `json:"runners"`
	Busy      int      `json:"busy"`
	Pressure  []string `json:"pressure"`
	Reserved  int      `json:"reserved,omitempty"`
	// LabelsUnknown of Runners, in possible_matching only.
	LabelsUnknown int `json:"labels_unknown,omitempty"`
	// ReservedLabels: cleaned; agent or GitHub text.
	ReservedLabels []string `json:"reserved_labels,omitempty"`
	DiskPct        *Pct     `json:"disk_pct,omitempty"`
	DiskMount      string   `json:"disk_mount,omitempty"` // cleaned agent text
	MemPct         *Pct     `json:"mem_pct,omitempty"`
}

// WaitReserved is a machine's runners with a reserved label that only might
// take the jobs.
type WaitReserved struct {
	MachineID     string   `json:"machine_id"`
	Runners       int      `json:"runners"`
	LabelsUnknown int      `json:"labels_unknown,omitempty"`
	Labels        []string `json:"labels"`
}

// WaitIdle is idle runners that can't take the jobs, by reason; org_runner
// (group access not verified) and labels_unknown ones might.
type WaitIdle struct {
	Reason        string   `json:"reason"`
	Runners       int      `json:"runners"`
	OS            string   `json:"os"`
	Arch          string   `json:"arch"`
	Scope         string   `json:"scope,omitempty"`
	Missing       []string `json:"missing,omitempty"`
	Lacks         []string `json:"lacks,omitempty"`
	ReservedLabel string   `json:"reserved_label,omitempty"`
}

// Waiting causes, idle reasons and pressure codes (SPEC.md §7).
var (
	WaitCauses    = []string{"hosted", "labels_unknown", "no_match", "org_only", "runner_labels_unknown", "idle_match", "busy", "saturated"}
	WaitReasons   = []string{"org_runner", "release_only", "wrong_platform", "missing_labels", "other_repo", "labels_unknown"}
	WaitPressures = []string{"disk_full", "memory_swap", "load_high"}
)

// Next names the tool call that shows more.
type Next struct {
	Tool string            `json:"tool"`
	Args map[string]string `json:"args"`
	Hint string            `json:"hint,omitempty"` // fixed text: what to do
}

// AttentionItem is one condition that is true now.
type AttentionItem struct {
	ID       string   `json:"id"`
	Kind     string   `json:"kind"`
	Severity string   `json:"severity"`
	Subject  Subject  `json:"subject"`
	Since    *Time    `json:"since,omitempty"`
	Summary  string   `json:"summary"`
	Evidence Evidence `json:"evidence"`
	Next     Next     `json:"next"`
	// For the alarms (SPEC.md §3.11), not part of the answer: the ids of all
	// affected machines, when the alert says that something will happen, and which
	// start, stop or release it is about.
	Machines   []string  `json:"-"`
	DueAt      time.Time `json:"-"`
	Occurrence string    `json:"-"`
	// Ended: it is listed from old data that nobody is meant to renew, as GitHub
	// was disconnected or no repository is watched any more.
	Ended bool `json:"-"`
	// Silent: it is only listed, as it is over for long or was dealt with.
	Silent bool `json:"-"`
}

// Checked is one kind evaluated, with its data's freshness.
type Checked struct {
	Kind    string   `json:"kind"`
	DataAt  *Time    `json:"data_at,omitempty"`
	Unknown []string `json:"unknown,omitempty"` // machine ids whose data for this kind is unknown
}

// Attention is what_needs_attention's result.
type Attention struct {
	JobsFrozenSince string          `json:"jobs_frozen_since,omitempty"` // first: see jobsFrozenSchema
	AsOf            Time            `json:"as_of"`
	OK              bool            `json:"ok"`
	Items           []AttentionItem `json:"items"`
	Checked         []Checked       `json:"checked"`
	OpenJobs        OpenJobs        `json:"open_jobs"`
	Truncated       bool            `json:"truncated,omitempty"` // cut to fit 64 KiB: lower limit or narrow the filters

	// For the alarms (SPEC.md §3.11), not part of the answer: what this look could
	// not judge, the machines that there are, true for one that was shut down on
	// purpose, and those that nothing was heard of for a day.
	Unjudged []Unjudged      `json:"-"`
	Machines map[string]bool `json:"-"`
	Silent   map[string]bool `json:"-"`
}

// Unjudged says that the absence of an alert proves nothing this time: nobody
// could tell whether it holds. Code is the alert's kind, or the scaler's code.
// Subject is the machine or the alert's id, "" for every one of that code.
// Still: what was read shows the problem, but not yet for long enough for an alert.
type Unjudged struct {
	Code, Subject string
	Still         bool
}

// Cut implements Pager.
func (r *Attention) Cut() bool { return cutTail(&r.Items, &r.Truncated) }

// Attention kinds and severities.
const (
	KindMachineOffline = "machine_offline"
	KindRunnerFailing  = "runner_failing"
	KindQueueRising    = "queue_rising"
	// Release jobs (SPEC.md §3.11): one that waits with no busy runner for it, and
	// one that failed before its first step, as when its machine refuses it.
	KindReleaseJobWaiting = "release_job_waiting"
	KindReleaseJobRefused = "release_job_refused"
	KindLoadHigh          = "load_high"
	KindAgentBehind       = "agent_behind"
	KindDiskFull          = "disk_full"
	KindGitHubSyncStale   = "github_sync_stale"
	// KindQueueReadStale: the waiting and running jobs were read more than
	// 90 seconds ago while GitHub is connected (SPEC.md §3.1 "Queue read"):
	// nothing acts on them; or the fast read fails and stops are held for it,
	// however new a full sync is. Not listed beside github_sync_stale, which says it.
	KindQueueReadStale = "queue_read_stale"
	// KindRunUnread: GitHub has not given the jobs of an open run for 15
	// minutes, and no machine is stopped meanwhile (SPEC.md §3.1 "Queue read").
	KindRunUnread = "run_unread"
	// KindQueueIncomplete: every read of the queue left something out for 15
	// minutes, and no other item says why (SPEC.md §3.1 "Queue read").
	KindQueueIncomplete = "queue_incomplete"
	// KindRepoExposed: a repo with runners AgentSmith's orders created is
	// public, runs fork pull request workflows, or could not be checked
	// (SPEC.md §3.5).
	KindRepoExposed = "repo_exposed"
	// Machine pressure (SPEC.md §6, #188): short of memory for a while
	// (agent-reported), and job p50 on one machine over twice its
	// own baseline (GitHub job durations; a forged heartbeat can only move
	// jobs onto its own machine or leave them unattributed).
	KindMemoryPressure = "memory_pressure"
	KindJobsSlow       = "jobs_slow"
	// KindObservedRunnerExposed: an observed Windows runner's files let a
	// job change what it runs or read its credentials, or (code unknown
	// alone, worded as such) couldn't be checked (SPEC.md §3.6).
	// Subject: the machine and the root_hash only.
	KindObservedRunnerExposed = "observed_runner_exposed"

	// KindGitHubTokenSource: the GitHub App token cannot be renewed (SPEC.md
	// §4.1.1); the login polls instead, or nothing does.
	KindGitHubTokenSource = "github_token_source"

	// On-demand VMs (SPEC.md §3.8).
	KindBurstUnknown     = "burst_unknown" // their stored state can't be read
	KindBurstPaused      = "burst_paused"
	KindBurstUnreachable = "burst_unreachable" // VMs, and no client to delete them with
	KindBurstCleanup     = "burst_cleanup"     // the reaper could not finish something
	KindBurstClock       = "burst_clock"
	KindBurstBlind       = "burst_blind" // on, and nothing looks at the waiting jobs

	// KindScaler: the start and stop of machines needs a person (SPEC.md §3.10).
	KindScaler = "scaler"
	// KindCostLimit: today's compute passed the daily limit (SPEC.md §3.9).
	KindCostLimit = "cost_limit"

	SeverityCritical = "critical"
	SeverityWarning  = "warning"
	SeverityInfo     = "info"
)

// AttentionKinds lists every kind, in the order Checked reports them.
var AttentionKinds = []string{KindMachineOffline, KindRunnerFailing, KindQueueRising, KindReleaseJobWaiting, KindReleaseJobRefused, KindLoadHigh, KindAgentBehind, KindDiskFull, KindGitHubSyncStale, KindQueueReadStale, KindRunUnread, KindQueueIncomplete, KindRepoExposed, KindMemoryPressure, KindJobsSlow, KindObservedRunnerExposed, KindGitHubTokenSource,
	KindBurstUnknown, KindBurstPaused, KindBurstUnreachable, KindBurstCleanup, KindBurstClock, KindBurstBlind, KindScaler, KindCostLimit}

// ---------------------------------------------------------------------------
// Schemas.

func secs(desc string) Schema { return Int(desc + " Seconds.") }

// JobListSchema is list_jobs's outputSchema.
var JobListSchema = Obj(map[string]Schema{
	"jobs_frozen_since": jobsFrozenSchema,
	"as_of":             asOfSchema, "window": Str(""), "since": timeS(""), "until": timeS(""),
	"items": Arr(JobRowSchema, "Newest first by created_at."), "next_cursor": Str("Pass as cursor for the next page."),
	"open_jobs": openJobsSchema,
}, "as_of", "since", "until", "items", "open_jobs")

// JobDetailSchema is get_job's outputSchema.
var JobDetailSchema = Obj(map[string]Schema{
	"jobs_frozen_since": jobsFrozenSchema,
	"as_of":             asOfSchema, "job": JobRowSchema, "run_id": Int(""), "run_attempt": Int(""),
	"event": Str(""), "head_sha": Str(""), "labels": Arr(Untrusted(""), ""), "runner_group": Untrusted(""),
	"placement": PlacementSchema, "usage": JobUsageSchema,
}, "as_of", "job", "run_id")

var workflowRowSchema = Obj(map[string]Schema{
	"name": Untrusted("Workflow name; pass as workflow."), "jobs": Int(""), "success_pct": Num(""),
	"duration_p50_s": Int(""), "duration_p95_s": Int(""),
}, "name", "jobs")

// RepoListSchema is list_repos's outputSchema.
var RepoListSchema = Obj(map[string]Schema{
	"jobs_frozen_since": jobsFrozenSchema,
	"truncated":         Bool("Cut to fit 64 KiB: lower limit or narrow the filters."),
	"as_of":             asOfSchema, "window": Str(""),
	"items": Arr(Obj(map[string]Schema{
		"repo": Untrusted("owner/repo; pass as repo."), "runs": Int(""), "jobs": Int(""), "success_pct": Num(""),
		"duration_p50_s": Int(""), "duration_p95_s": Int(""), "minutes": Int(""), "queue_p95_s": Int(""),
		"workflows": Arr(workflowRowSchema, ""),
	}, "repo", "runs", "jobs", "minutes", "workflows"), ""),
}, "as_of", "window", "items")

var queueStatsProps = map[string]Schema{"n": Int("Jobs whose wait for one of your own runners ended in the window: started, or cancelled before that. Not GitHub-hosted or third-party jobs, nor those still waiting (queued_now)."),
	"p50_s": secs(""), "p95_s": secs(""), "p99_s": secs(""), "max_s": secs(""), "cancelled_waiting": cancelledWaitingSchema,
	"over_5m": Int("Of n, those that waited over 5 minutes."), "over_5m_pct": Num("over_5m as a share of n; absent when n is 0.")}

// QueueTimesSchema is queue_times's outputSchema.
var QueueTimesSchema = Obj(map[string]Schema{
	"jobs_frozen_since": jobsFrozenSchema,
	"truncated":         Bool("Cut to fit 64 KiB: lower limit or narrow the filters."),
	"as_of":             asOfSchema, "window": Str(""), "group_by": Str(""),
	"overall":  Obj(queueStatsProps, "n", "cancelled_waiting", "over_5m"),
	"previous": Obj(queueStatsProps, "n", "cancelled_waiting", "over_5m"),
	"groups": Arr(Obj(map[string]Schema{
		"key": Untrusted("Group: labels, repo, machine id (not_started for jobs cancelled before they got a runner) or hour the wait ended (00-23 UTC)."), "n": Int(""),
		"p50_s": secs(""), "p95_s": secs(""), "p99_s": secs(""), "max_s": secs(""), "cancelled_waiting": cancelledWaitingSchema,
		"over_5m": Int("Of n, those that waited over 5 minutes."), "over_5m_pct": Num("over_5m as a share of n; absent when n is 0."),
	}, "key", "n", "cancelled_waiting", "over_5m"), ""),
	"queued_now": Int("Jobs waiting for a runner, now or when last synced: see open_jobs."), "queued_earlier_read": earlierReadSchema("queued_now"), "open_jobs": openJobsSchema, "longest_wait_s": secs("How long the job waiting longest had waited at the last read of the queue (open_jobs.read_at), not now; to open_jobs.as_of while open_jobs.stale. A job that read did not see is left out: it may have started."), "longest_wait_job_id": Int(""),
}, "as_of", "window", "group_by", "overall", "previous", "groups", "queued_now", "open_jobs")

// BenchmarksSchema is benchmarks's outputSchema.
var BenchmarksSchema = Obj(map[string]Schema{
	"jobs_frozen_since": jobsFrozenSchema,
	"truncated":         Bool("Cut to fit 64 KiB: lower limit or narrow the filters."),
	"as_of":             asOfSchema, "window": Str(""), "repo": Untrusted(""), "workflow": Untrusted(""),
	"rows": Arr(Obj(map[string]Schema{
		"job": Untrusted("Job name."),
		"cells": Arr(Obj(map[string]Schema{
			"machine": machineRefSchema, "n": Int(""), "p50_s": Int(""), "p90_s": Int(""), "success_pct": Num(""),
			"ratio": Num("p50 over the fastest p50."), "fastest": Bool(""),
		}, "machine", "n", "p50_s", "p90_s"), ""),
	}, "job", "cells"), ""),
}, "as_of", "window", "rows")

var poolSchema = Obj(map[string]Schema{
	"name": Str("fleet, darwin or linux."), "machines": Int(""), "machines_draining": Int(""),
	"merges_per_day_observed": Num(""), "runner_minutes_per_merge": Num(""),
	"runner_minutes_per_day_used": Num(""), "runner_minutes_per_day_available": Num(""),
	"load_pct": Num(""), "headroom_merges_per_day": Num(""), "utilization_pct": Num(""), "peak_hour_utilization_pct": Num(""),
	"runners_no_agent": Int("Now: online runners GitHub lists that no agent reports, in no other number here. In fleet also those of an OS without a pool. Absent when 0."),
	"busy_no_agent":    Int("Of those, busy when GitHub's list was read. Absent when 0."),
}, "name", "machines", "machines_draining", "merges_per_day_observed", "runner_minutes_per_day_used", "runner_minutes_per_day_available")

// CapacitySchema is capacity's outputSchema.
var CapacitySchema = Obj(noAgentSchema(map[string]Schema{
	"jobs_frozen_since": jobsFrozenSchema,
	"as_of":             asOfSchema, "window": Str("The window asked for."),
	"effective_window":      Str("The span every number covers: the window up to 7d, else 7d (the last 7 days; machine samples are kept 7 days)."),
	"target_merges_per_day": Num(""),
	"fleet":                 poolSchema, "pools": Arr(poolSchema, ""),
	"wall_workflow": Untrusted("Busiest pull request workflow."), "wall_p95_s": Int(""),
	"hints": Arr(Obj(map[string]Schema{
		"code": Enum("", HintLoadOver70, HintPeakOver85, HintSingleMachine, HintQueueOver120, HintWallOver600, HintOutsideFleet, HintOwnNoAgent, HintUnknown),
		"pool": Str(""),
	}, "code"), ""),
	"repos":      Arr(Untrusted(""), "The project filter applied."),
	"fleet_wide": Arr(Str(""), "Fields the filter doesn't narrow: load, headroom and hints always come from all demand."),
	"project": Obj(map[string]Schema{
		"merges_per_day_observed": Num(""), "runner_minutes_per_merge": Num(""), "runner_minutes_per_day_used": Num(""),
		"runner_minutes_share_pct": Num("Their share of the fleet's runner minutes used."),
		"load_pts":                 Num("Their part of fleet.load_pct."),
	}, "merges_per_day_observed", "runner_minutes_per_day_used"),
	"demand": Obj(map[string]Schema{
		"jobs":              Int("Fleet jobs a runner picked up, started in the window (not skipped)."),
		"jobs_per_hour_p50": Num("Median jobs started per full UTC hour, empty hours included; absent without a full hour."),
		"jobs_per_hour_p90": Num("90th percentile of jobs started per full UTC hour."),
		"jobs_per_hour_max": Int("Most jobs started in one full UTC hour."),
		"busiest_hour_of_week": Obj(map[string]Schema{
			"weekday": Enum("UTC weekday.", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"), "hour": Int("UTC hour, 0-23."),
			"jobs": Num("Jobs started in that one hour (the window is at most 7 days, so each weekday-hour occurs once)."),
		}, "weekday", "hour", "jobs"),
		"concurrency_p50": Num("Median fleet jobs running at the start of a minute."),
		"concurrency_p99": Num("99th percentile of fleet jobs running at the start of a minute."),
		"concurrency_max": Int("Most fleet jobs running at the start of one minute."),
		"duration_p50_s":  Int("Median runner time of completed jobs: no per-job CPU or memory is recorded."),
		"duration_p90_s":  Int("90th percentile runner time of completed jobs."),
		"duration_p99_s":  Int("99th percentile runner time of completed jobs."),
	}, "jobs", "concurrency_max"),
}), "as_of", "window", "effective_window", "target_merges_per_day", "fleet", "pools", "hints")

// RecentFailuresSchema is recent_failures's outputSchema.
var RecentFailuresSchema = Obj(map[string]Schema{
	"jobs_frozen_since": jobsFrozenSchema,
	"truncated":         Bool("Cut to fit 64 KiB: lower limit or narrow the filters."),
	"as_of":             asOfSchema, "window": Str(""),
	"groups": Arr(Obj(map[string]Schema{
		"repo": Untrusted(""), "workflow": Untrusted(""), "name": Untrusted("Job name."), "count": Int(""),
		"last_at": timeS(""), "machines": Arr(machineRefSchema, ""), "branches": Arr(Untrusted(""), ""),
		"passed_on_rerun": Bool("The same commit later passed."), "fork_pr": Bool("From a fork's pull request."),
		"url": Str("Newest failure's GitHub page, built from ids."), "job_id": Int("Newest failure; pass to get_job."),
	}, "repo", "workflow", "name", "count", "last_at", "machines", "branches", "passed_on_rerun", "job_id"), ""),
	"items": Arr(JobRowSchema, "With group false."),
}, "as_of", "window")

// FlakyJobsSchema is flaky_jobs's outputSchema.
var FlakyJobsSchema = Obj(map[string]Schema{
	"jobs_frozen_since": jobsFrozenSchema,
	"truncated":         Bool("Cut to fit 64 KiB: lower limit or narrow the filters."),
	"as_of":             asOfSchema, "window": Str(""),
	"items": Arr(Obj(map[string]Schema{
		"repo": Untrusted(""), "workflow": Untrusted(""), "name": Untrusted("Job name."),
		"flips": Int("Commits on which the job both passed and failed."), "commits": Int(""),
		"flip_pct": Num(""), "failure_pct": Num(""), "last_flip_at": timeS(""),
		"failures_by_machine": Arr(Obj(map[string]Schema{"machine": machineRefSchema, "failures": Int("")}, "machine", "failures"), ""),
	}, "repo", "workflow", "name", "flips", "commits", "flip_pct", "failure_pct", "failures_by_machine"), ""),
}, "as_of", "window", "items")

// VersionDriftSchema is version_drift's outputSchema.
var VersionDriftSchema = Obj(map[string]Schema{
	"truncated": Bool("Cut to fit 64 KiB: the agents needing action come first."),
	"as_of":     asOfSchema,
	"server": Obj(map[string]Schema{
		"version": Str(""), "protocol_version": Int(""), "protocol_min": Int(""),
		"dist": Enum("", "missing", "inconsistent", "stale", "current"),
	}, "version", "protocol_version", "protocol_min", "dist"),
	"agents": Arr(Obj(map[string]Schema{
		"machine": machineRefSchema, "version": Str(""), "protocol": Int(""), "drift": Str(""),
		"rejected": Enum("", "agent_too_old", "agent_too_new"),
	}, "machine", "version", "protocol", "drift"), ""),
	"upgrade": Str("How to upgrade an agent: a command to run on the machine. Not run by this server."),
}, "as_of", "server", "agents")

// AttentionSchema is what_needs_attention's outputSchema.
var AttentionSchema = Obj(map[string]Schema{
	"jobs_frozen_since": jobsFrozenSchema,
	"truncated":         Bool("Cut to fit 64 KiB: lower limit or narrow the filters."),
	"as_of":             asOfSchema, "ok": Bool("True when nothing needs attention."),
	"open_jobs": openJobsSchema,
	"items": Arr(Obj(map[string]Schema{
		"id":       Str("Kind plus subject; stable while the condition lasts."),
		"kind":     Enum("", AttentionKinds...),
		"severity": Enum("", SeverityCritical, SeverityWarning, SeverityInfo),
		"subject": Obj(map[string]Schema{
			"machine": machineRefSchema, "runner": Untrusted("Runner name."), "pool": Str(""),
			"repo": Untrusted(""), "labels": Arr(Untrusted(""), ""), "org": Untrusted("Burst items: the GitHub organization."),
		}),
		"since":   timeS("When the condition began, from the data."),
		"summary": Str("Fixed text with ids and numbers only; names are in subject."),
		"evidence": Obj(noAgentSchema(map[string]Schema{
			"silence_s": Int(""), "runners_online_24h": Int(""), "queue_p95_s": Int(""), "baseline_p95_s": Int(""),
			"jobs": Int(""), "wait_s": Int("How long the oldest waiting job had waited at the last read of the queue, not now; with stale, by as_of."), "stale": Bool("queue_rising: the waiting jobs are last known, at as_of; they may have started since."), "as_of": timeS("queue_rising with stale: the last successful GitHub sync."), "load_pct": Num(""), "peak_hour_utilization_pct": Num(""),
			"disk_pct": Num("disk_full: the fullest disk, agent-reported."), "disk_mount": Untrusted("disk_full: its mount, or [path] under a home directory; absent from an older agent."), "agent_version": Str(""),
			"mem_pct": Num("memory_pressure: agent-reported."), "swap_used": Int("memory_pressure: bytes, agent-reported."),
			"mem_stall_pct": Num("memory_pressure on Linux: share of the last minute in which tasks waited for memory."), "mem_level": Int("memory_pressure on macOS: 2 high, 4 critical."),
			"p50_s":          Int("jobs_slow: p50 job duration on the machine over the last 6 h, from GitHub's job records."),
			"baseline_p50_s": Int("jobs_slow: p50 over the 7 days before."), "factor": Num("jobs_slow: p50 ÷ baseline."), "server_version": Str(""), "rejected": Str(""),
			"since_success_s": Int(""), "queue_age_s": Int("queue_read_stale: seconds since the waiting and running jobs were last read."), "sync_error": Str(""), "pause_reason": Enum("github_sync_stale: why polling is paused. queue_read_stale: why the fast read between syncs is.", "github_reserve", "budget", "github_retry"), "paused_until": timeS("queue_read_stale: when that pause ends at the earliest."), "token_error": Enum("github_token_source: why the GitHub App token is not renewed or not used. no_credential: none is stored for the token URL. not_installed: the App reads no watched repository. restart_needed: the source was changed and the server still runs with the old one.",
				"failed", "timeout", "unreachable", "bad_answer", "expired", "refused", "no_credential", "not_installed", "restart_needed"),
			"fallback":      Enum("github_token_source: what polls once the current token has expired; none: nothing does.", "app", "poll_token", "none"),
			"exposure":      Enum("repo_exposed: why.", "public", "fork_pr", "unknown"),
			"exposed":       Arr(Enum("", "write", "credentials_read", "unknown"), "observed_runner_exposed: the runner's fixed codes. write or credentials_read is an exposure; unknown alone means it couldn't be checked (usually no read access)."),
			"affected":      Int("Runners, jobs, machines or on-demand VMs affected."),
			"burst_unread":  Arr(Enum("", "vms", "last_list", "pause"), "burst_unknown: what can't be read."),
			"burst_pause":   Enum("burst_paused: why.", "failures", "quota", "credential", "delete_all"),
			"burst_blocked": Arr(Str(""), "burst_unreachable and burst_blind: codes as in burst_status's blocked."),
			"burst_trouble": Enum("burst_cleanup: what fails. sweep: the look for leftover disks and network parts; part_delete: one of those.", "vm_delete", "vm_list", "runner_delete", "runner_list", "sweep", "part_delete"),
			"scaler_code":   Enum("scaler: what is wrong.", "job_lost", "job_not_taken", "no_effect", "listeners_short", "vm_gone", "start_slow", "stop_slow", "stop_late", "stop_check_slow", "labels_not_back", "limit_reached", "last_on_budget", "azure_sign_in", "certificate", "cant_read", "jobs_stale", "queue_not_read", "runners_stale", "starts_held", "hands_off", "hands_off_new", "hands_off_wait", "start_unresolved", "guard_ends", "guard_silent", "guard_unread", "guard_missing"),
			"cost_usd":      Num("cost_limit: estimated compute cost today (UTC) of the machines under the limit, in US$."),
			"limit_usd":     Num("cost_limit: the daily limit in US$."),
			"list_age_s":    Int("burst_unreachable: how old the list of the cloud is that counted the VMs."),
			"cause":         Enum("Waiting item: why its jobs wait. labels_unknown: the jobs name no labels; runner_labels_unknown: no runner is known to match and the labels of some are not known.", WaitCauses...),
			"matching": Arr(Obj(map[string]Schema{
				"no_agent":   Bool("Not a machine: the online runners GitHub lists that no agent reports, as one entry. Nothing is known of their load."),
				"machine_id": Str("Machine id (m_…); empty with no_agent."), "runners": Int("Online runners there that can take the jobs."), "busy": Int(""),
				"pressure": Arr(Enum("", WaitPressures...), "Agent-reported: the fullest disk at or above 90%; short of memory now, whatever swap is in use (memory_swap: judged like memory_pressure, but not for how long); 5-minute load above 100% of cores."),
				"disk_pct": Num("The fullest disk, agent-reported."), "disk_mount": Untrusted("Its mount."), "mem_pct": Num("Agent-reported."),
				"reserved":        Int("Of runners, those with a reserved (release-only) label: these jobs can run on them."),
				"reserved_labels": Arr(Untrusted(""), "The reserved labels."),
			}, "machine_id", "runners", "busy", "pressure"), "Waiting item: machines whose runners match, and last the runners without an agent."),
			"possible_matching": Arr(Obj(map[string]Schema{
				"machine_id": Str("Machine id (m_…)."), "runners": Int("Online runners there that only might take them: org runners whose labels match, group access not verified, and runners whose labels are not known."), "busy": Int(""),
				"labels_unknown": Int("Of runners, those whose labels are not known."),
				"pressure":       Arr(Enum("", WaitPressures...), "Agent-reported, as in matching."),
				"disk_pct":       Num("The fullest disk, agent-reported."), "disk_mount": Untrusted("Its mount."), "mem_pct": Num("Agent-reported."),
			}, "machine_id", "runners", "busy", "pressure"), "Waiting item: machines whose runners only might take them."),
			"reserved_possible": Arr(Obj(map[string]Schema{
				"machine_id": Str("Machine id (m_…)."), "runners": Int(""), "labels": Arr(Untrusted(""), "The reserved labels."),
				"labels_unknown": Int("Of runners, those whose labels are not known: a job they ran proves the reserved one."),
			}, "machine_id", "runners", "labels"), "Waiting item: runners with a reserved label that only might take them, busy or not: org runners whose labels match, group access not verified, and runners whose labels are not known."),
			"idle": Arr(Obj(map[string]Schema{
				"reason": Enum("", WaitReasons...), "runners": Int(""),
				"os":    Enum("GitHub's OS label word; empty when the agent reported another.", "", "macOS", "Linux", "Windows"),
				"arch":  Enum("GitHub's arch label word; empty when the agent reported another.", "", "X64", "ARM64", "ARM"),
				"scope": Untrusted("other_repo: the repo or org they are registered to."), "missing": Arr(Untrusted(""), "missing_labels: the labels they lack."),
				"lacks":          Arr(Untrusted(""), "Any other reason: the jobs' labels that each of them is known to lack. Absent: none, or not known."),
				"reserved_label": Untrusted("The label that reserves them: release_only, or labels_unknown when a job they ran proves it."),
			}, "reason", "runners", "os", "arch"), "Waiting item: idle runners that can't take the jobs, by reason; those with org_runner (group access not verified) or labels_unknown might."),
		}), "affected"),
		"next": Obj(map[string]Schema{"tool": Str(""), "args": Schema{"type": "object"}, "hint": Str("Fixed text: what to do.")}, "tool", "args"),
	}, "id", "kind", "severity", "subject", "summary", "evidence", "next"), "Most severe first."),
	"checked": Arr(Obj(map[string]Schema{
		"kind": Enum("", AttentionKinds...), "data_at": timeS("Newest data the kind used."),
		"unknown": Arr(Str("Machine id."), "Machines whose data for this kind is unknown."),
	}, "kind"), ""),
}, "as_of", "ok", "items", "checked", "open_jobs")

// cutTail drops the last item of *items, keeping at least one, and marks the
// result truncated.
func cutTail[T any](items *[]T, truncated *bool) bool {
	if len(*items) <= 1 {
		return false
	}
	*items = (*items)[:len(*items)-1]
	*truncated = true
	return true
}
