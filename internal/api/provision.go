package api

import "time"

// UI API for "Run this repo on my fleet" (SPEC.md §3.5, §5.2).

// Server-side order states (ProvisionMachineState.State). The agent reports
// Provision* states (types.go); the server adds these.
const (
	ProvisionWaiting   = "waiting"   // minted, not yet reported by the agent
	ProvisionOnline    = "online"    // registered and seen online (GitHub or the runner snapshot)
	ProvisionExpired   = "expired"   // never picked up before it expired, or the server restarted first
	ProvisionCancelled = "cancelled" // cancelled before the agent picked it up
)

// RepoRunners is GET /api/ui/repos/{owner}/{repo}/runners.
type RepoRunners struct {
	Repo           string                  `json:"repo"`
	Watched        bool                    `json:"watched"`
	Runners        []RepoRunner            `json:"runners"`
	Machines       []ProvisionMachine      `json:"machines"`
	LastFleetJobAt *time.Time              `json:"last_fleet_job_at,omitempty"`
	Credential     string                  `json:"credential"` // "provision" (a remembered provision token) | "none"
	Requests       []ProvisionRequestState `json:"requests"`
}

// RepoRunner is one runner scoped to the repo (or its owner), from runner
// snapshots and GitHub's runner list. Names are agent- or GitHub-reported.
type RepoRunner struct {
	MachineID string   `json:"machine_id,omitempty"`
	Machine   string   `json:"machine,omitempty"`
	Name      string   `json:"name"`
	Managed   bool     `json:"managed"`
	Status    string   `json:"status"` // online | offline | stopped (on purpose)
	Busy      bool     `json:"busy"`
	Labels    []string `json:"labels"`
}

// ProvisionMachine is one machine in the "Choose machines" step.
type ProvisionMachine struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Eligible bool   `json:"eligible"`
	// Default is whether the flow ticks it at first: eligible and no trust
	// merge with another owner (SPEC.md §3.5 step 2).
	Default bool `json:"default"`
	// Reason is the first failing eligibility check, as a fixed code:
	// offline | windows_unsupported | agent_too_old | provision_off |
	// repo_not_allowed | root | draining | os | runner_limit | in_progress.
	// "" when eligible.
	Reason string `json:"reason,omitempty"`
	// Fix is a command for Reason, when available. An allow command uses
	// <size> to mark the role the owner must choose before running it.
	// Never set with windows_unsupported.
	Fix string `json:"fix,omitempty"`
	// OfflineSince is set with reason offline.
	OfflineSince *time.Time `json:"offline_since,omitempty"`
	// OtherRepos are the repos (or owners) this machine's runners serve
	// besides this one: agent-reported scopes.
	OtherRepos []string `json:"other_repos"`
	// TrustWarning: "" | same_owner (shown, ticked) | other_owner (needs
	// ack_trust to be chosen).
	TrustWarning   string `json:"trust_warning,omitempty"`
	ManagedRunners int    `json:"managed_runners"`
}

// ProvisionRequest is POST /api/ui/repos/{owner}/{repo}/provision. Token is
// write-only: never echoed, logged or stored unless Remember is set, which
// needs the admin Password.
type ProvisionRequest struct {
	Machines []ProvisionChoice `json:"machines"`
	Token    string            `json:"token,omitempty"`
	Remember bool              `json:"remember,omitempty"`
	Password string            `json:"password,omitempty"`
	// Label is the one optional extra role label (e.g. size-m), added
	// to GitHub's defaults. ^[a-z][a-z0-9-]{1,31}$, none of release, sign,
	// deploy or publish, not a default label, a machine's name or hostname,
	// a watched repo's name or a reserved runner's label (SPEC.md §3.5).
	Label string `json:"label,omitempty"`
	// AckReleaseJobs acknowledges that release-lane jobs of the repo could
	// run on the new runners (JobMatches.ReleaseLane); required then.
	AckReleaseJobs bool `json:"ack_release_jobs,omitempty"`
}

// JobMatches is GET /api/ui/repos/{owner}/{repo}/job-matches: the repo's
// jobs that could run on new runners with these labels (SPEC.md §3.5). A
// role label doesn't keep jobs away: GitHub gives a runner every job whose
// labels it all carries, so any job asking for a subset of the new
// runners' labels can land there.
type JobMatches struct {
	Repo       string     `json:"repo"`
	WindowDays int        `json:"window_days"` // jobs seen in the last N days only
	Items      []JobMatch `json:"items"`
	// ReleaseLane: some listed job's workflow, job or labels has a
	// release-lane word; submitting then needs ack_release_jobs.
	ReleaseLane bool `json:"release_lane"`
}

// JobMatch is one workflow job, its latest label set and the new runner
// label set (one per chosen platform) that set is a subset of.
type JobMatch struct {
	Workflow     string   `json:"workflow"`
	Job          string   `json:"job"`
	Labels       []string `json:"labels"`
	RunnerLabels []string `json:"runner_labels"`
	ReleaseWord  string   `json:"release_word,omitempty"`
}

// ProvisionChoice is one chosen machine.
type ProvisionChoice struct {
	MachineID string `json:"machine_id"`
	Count     int    `json:"count"`               // 1–8
	AckTrust  bool   `json:"ack_trust,omitempty"` // required for trust_warning other_owner
}

// ProvisionRequestState is one request and its per-machine lines.
type ProvisionRequestState struct {
	ID          string                  `json:"id"`
	Repo        string                  `json:"repo"`
	CreatedAt   time.Time               `json:"created_at"`
	CreatedBy   string                  `json:"created_by"`
	Labels      []string                `json:"labels"`
	RunsOn      []string                `json:"runs_on"` // capability line per OS/arch pool, e.g. "[self-hosted, Linux, ARM64, size-s]", with the request's role last
	Open        bool                    `json:"open"`    // some order is still waiting or running
	Machines    []ProvisionMachineState `json:"machines"`
	FirstJob    *ProvisionFirstJob      `json:"first_job,omitempty"`
	DismissedAt *time.Time              `json:"dismissed_at,omitempty"`
}

// ProvisionMachineState is one machine's line in a request.
type ProvisionMachineState struct {
	MachineID   string    `json:"machine_id"`
	Name        string    `json:"name"`
	OS          string    `json:"os"`
	Arch        string    `json:"arch"`
	Count       int       `json:"count"`
	State       string    `json:"state"`                  // waiting | accepted | creating | registered | online | failed | refused | expired | cancelled
	RunnerNames []string  `json:"runner_names,omitempty"` // agent-reported, cleaned
	Error       string    `json:"error,omitempty"`        // agent-reported, cleaned
	UpdatedAt   time.Time `json:"updated_at"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// ProvisionFirstJob is the first fleet job of the repo after the request.
type ProvisionFirstJob struct {
	JobID     int64     `json:"job_id"`
	Name      string    `json:"name"`
	Machine   string    `json:"machine"`
	MachineID string    `json:"machine_id"`
	StartedAt time.Time `json:"started_at"`
	DurationS *int64    `json:"duration_s,omitempty"`
	URL       string    `json:"url,omitempty"`
}

// Repo exposure states (RepoExposure.State): a repo where AgentSmith's
// orders registered runners turned public, enabled fork pull request
// workflows, or could not be read in full (SPEC.md §3.5 "Limits → Repos").
const (
	ExposurePublic  = "public"
	ExposureForkPR  = "fork_pr"
	ExposureUnknown = "unknown"
	ExposureSafe    = "safe"
)

// RepoExposure is one repo with order-created runners that is not known to
// be safe: Overview.exposed and the what_needs_attention repo_exposed item.
type RepoExposure struct {
	Repo      string            `json:"repo"`
	State     string            `json:"state"` // public | fork_pr | unknown
	CheckedAt *time.Time        `json:"checked_at,omitempty"`
	Machines  []ExposureMachine `json:"machines"` // where its order-created runners are; drain these
}

// ExposureMachine is a machine to offer to drain, unless it is Draining: with a
// drain that holds, so not one undone on the machine (DrainOverridden).
type ExposureMachine struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Draining bool   `json:"draining"`
}

// TestWorkflow is GET /api/ui/repos/{owner}/{repo}/test-workflow: the
// copyable hello workflow, whether the server has seen it run, where to
// press Run workflow, and the repo's busiest workflow for the runs-on
// before/after.
type TestWorkflow struct {
	Path    string       `json:"path"`    // .github/workflows/agentsmith-hello.yml
	Exists  bool         `json:"exists"`  // a run of it was seen
	RunURL  string       `json:"run_url"` // GitHub's page for the workflow, with its Run workflow button
	YAML    string       `json:"yaml"`    // "" when RunsOn is empty
	Busiest *BusiestJob  `json:"busiest,omitempty"`
	RunsOn  []string     `json:"runs_on"` // each reaches at least one of the repo's runners, an online one first; empty when none can be named
	Pools   []RunnerPool `json:"pools"`
}

// BusiestJob is the repo's job with the most runs in the last 30 days and
// the labels it last asked for.
type BusiestJob struct {
	Workflow string   `json:"workflow"`
	Job      string   `json:"job"`
	Labels   []string `json:"labels"`
	URL      string   `json:"url,omitempty"` // its latest run on GitHub
}

// RunnerPool is one OS/arch group of the repo's fleet runners.
type RunnerPool struct {
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	Runners int    `json:"runners"`
}
