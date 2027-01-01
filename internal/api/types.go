// Package api is the JSON contract shared by the agent, the server and the
// web UI (SPEC.md §5). It holds types only.
//
// Rules: times are RFC 3339 UTC; durations are seconds with suffix _s; bytes
// are integers; percentages are 0–100 with suffix _pct; unknown values are
// null or omitted (pointer or omitempty), never a zero standing in for
// "unknown". A change here is a contract change: update SPEC.md and every
// consumer in the same PR.
package api

import "time"

// Version is the binary version, set at build time with
// -ldflags "-X github.com/agent-grid/agentsmith/internal/api.Version=…".
var Version = "0.0.0-dev"

// ProtocolVersion is the agent API wire format this binary speaks (SPEC.md
// §9.1). It goes up by one only when one side would misread the other. A
// request without protocol_version (an agent built before the handshake) is
// legacy and counts as protocol 1. A server at S accepts S and S − 1.
const ProtocolVersion = 2

// ProtocolMin is the oldest agent protocol this server accepts.
const ProtocolMin = ProtocolVersion - 1

// ---------------------------------------------------------------------------
// Shared envelopes

// List is the envelope for every list response.
type List[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// ErrorResponse is the body of every non-2xx JSON response.
type ErrorResponse struct {
	Error ErrorBody `json:"error"`
}

// ErrorBody codes: bad_request, unauthorized, forbidden, not_found,
// rate_limited, internal, bad_gateway (502: GitHub refused or failed),
// conflict (409: a GitHub device flow is pending or nothing to confirm, or a
// revoke of a machine that is not drained without force).
type ErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ---------------------------------------------------------------------------
// Agent API (/api/agent/v1)

// Host describes a machine. Sent on enroll and in every heartbeat.
type Host struct {
	Hostname     string `json:"hostname"`
	OS           string `json:"os"`   // runtime.GOOS: "darwin" or "linux"
	Arch         string `json:"arch"` // runtime.GOARCH: "amd64" or "arm64"
	CPUModel     string `json:"cpu_model,omitempty"`
	Cores        int    `json:"cores"`
	MemTotal     uint64 `json:"mem_total"` // bytes
	Kernel       string `json:"kernel,omitempty"`
	UptimeS      uint64 `json:"uptime_s,omitempty"`
	AgentVersion string `json:"agent_version"`
	// RunsAsRoot: the agent runs with effective UID 0, so it only observes
	// runners and never starts managed ones (§4). Absent from older agents.
	RunsAsRoot bool `json:"runs_as_root,omitempty"`
	// SwapTotal: configured swap in bytes; 0 is a machine without swap. Nil
	// (absent) from an older agent, or when it could not be read.
	SwapTotal *uint64 `json:"swap_total,omitempty"`
}

// EnrollRequest is sent by `agentsmith join`.
type EnrollRequest struct {
	ProtocolVersion int    `json:"protocol_version"`       // frozen: top-level integer in every request body
	JoinToken       string `json:"join_token"`             // frozen: top-level string
	DisplayName     string `json:"display_name,omitempty"` // defaults to host.hostname
	Host            Host   `json:"host"`
}

// EnrollResponse carries the per-agent credential, shown once. Served with
// Cache-Control: no-store.
type EnrollResponse struct {
	MachineID  string           `json:"machine_id"`
	AgentToken string           `json:"agent_token"` // "asa_…"
	ServerTime time.Time        `json:"server_time"`
	Provision  *RunnerProvision `json:"provision,omitempty"` // set when the join token had a runner spec
	Server     *ServerInfo      `json:"server,omitempty"`    // information only; absent from a legacy server
}

// RunnerSpec asks for managed runners on the joining machine.
type RunnerSpec struct {
	Repo            string   `json:"repo"`                        // "owner/repo"; must be on the watch list
	Labels          []string `json:"labels,omitempty"`            // as-<slug> rule labels and at most one role label ("agentsmith" still accepted); added to GitHub's defaults
	NoDefaultLabels bool     `json:"no_default_labels,omitempty"` // only for `runner add` on the machine itself; a join token with it is refused (SPEC.md §3.2)
	Count           int      `json:"count,omitempty"`             // default 1, max 8
}

// RunnerProvision is a RunnerSpec plus a GitHub registration token minted at
// enroll time. Never log or store RegistrationToken.
type RunnerProvision struct {
	RunnerSpec
	URL               string    `json:"url"` // https://github.com/owner/repo
	RegistrationToken string    `json:"registration_token"`
	ExpiresAt         time.Time `json:"expires_at"`
}

// Sample is one stats sample (every 10 s).
//
// Load1, Load5 and Load15 are the 1, 5 and 15-minute load averages, null
// where the OS has none (Windows). The JSON stays compatible both ways: an
// older agent always sends numbers, and an older server decodes null as 0.
type Sample struct {
	T         time.Time `json:"t"`
	CPUPct    float64   `json:"cpu_pct"`
	Load1     *float64  `json:"load1"`
	Load5     *float64  `json:"load5"`
	Load15    *float64  `json:"load15"`
	MemUsed   uint64    `json:"mem_used"`
	SwapUsed  uint64    `json:"swap_used"`
	DiskTotal uint64    `json:"disk_total"`
	DiskUsed  uint64    `json:"disk_used"`
	// Runner counts from the same tick. Both are null when runner discovery
	// failed at that tick; such samples are left out of utilization.
	RunnersOnline *int `json:"runners_online"` // runners alive at this tick
	RunnersBusy   *int `json:"runners_busy"`   // of those, with a worker
	// Disks: every mounted data filesystem, one per device, by mount, at most
	// MaxDisks (SPEC.md §3.3). DiskTotal and DiskUsed stay the agent home's
	// volume. Absent from an older agent, or when it could not be read.
	Disks []DiskMount `json:"disks,omitempty"`
	// CPU: what CPUPct, the mean of the interval, hides (SPEC.md §3.3 "CPU
	// each second"). Absent from an older agent, or without a reading.
	CPU *CPUStats `json:"cpu,omitempty"`
	// Pressure: work held up for lack of CPU, memory or IO (SPEC.md §3.3).
	// Absent from an older agent, and where the OS says nothing (Windows).
	Pressure *Pressure `json:"pressure,omitempty"`
}

// Pressure is what the OS says about shortage since the previous sample. Each
// field is null where the OS does not have it or it could not be read.
type Pressure struct {
	// Linux pressure stall information: the share of the time in which at
	// least one task (some) or every task (full) waited for the resource.
	CPUSomePct *float64 `json:"cpu_some_pct,omitempty"`
	MemSomePct *float64 `json:"mem_some_pct,omitempty"`
	MemFullPct *float64 `json:"mem_full_pct,omitempty"`
	IOSomePct  *float64 `json:"io_some_pct,omitempty"`
	IOFullPct  *float64 `json:"io_full_pct,omitempty"`
	// Bytes a second read from and written to swap: Linux and macOS.
	SwapInBps  *uint64 `json:"swap_in_bps,omitempty"`
	SwapOutBps *uint64 `json:"swap_out_bps,omitempty"`
	// macOS: a MemLevel*, and a thermal level from 0 (none) to MaxThermal.
	MemLevel *int `json:"mem_level,omitempty"`
	Thermal  *int `json:"thermal,omitempty"`
}

// macOS memory pressure levels (Pressure.MemLevel), and the highest thermal
// level: 0 nominal, 1 moderate, 2 heavy, 3 trapping, 4 sleeping.
const (
	MemLevelNormal   = 1
	MemLevelWarn     = 2
	MemLevelCritical = 4
	MaxThermal       = 4
)

// CPUSaturatedPct is how busy the CPU is, over one reading, to count as
// saturated. MaxCores bounds CPUStats' core lists.
const (
	CPUSaturatedPct = 95
	MaxCores        = 512
)

// CPUStats sums up the CPU readings taken each second since the previous
// sample. User (with nice), System (with interrupts) and Steal add up to the
// busy share; IOWait is idle time. IOWait and Steal are null where the OS does
// not count them (macOS, Windows).
type CPUStats struct {
	Seconds      float64  `json:"seconds"`       // time the readings cover
	MaxPct       float64  `json:"max_pct"`       // the busiest reading
	SaturatedPct float64  `json:"saturated_pct"` // share of Seconds at CPUSaturatedPct or more
	UserPct      float64  `json:"user_pct"`
	SystemPct    float64  `json:"system_pct"`
	IOWaitPct    *float64 `json:"iowait_pct,omitempty"`
	StealPct     *float64 `json:"steal_pct,omitempty"`
	// Whole percentages by core, of equal length; both absent when unknown.
	// Sent and kept for the newest sample only.
	CoresAvg []int `json:"cores_avg,omitempty"`
	CoresMax []int `json:"cores_max,omitempty"`
	// RunQueueMax: the most tasks running or ready to run at one reading,
	// without the agent's own. Linux only.
	RunQueueMax *int `json:"run_queue_max,omitempty"`
}

// MaxDisks and MaxMountLen bound Sample.Disks, so a full queue of samples
// still fits one heartbeat.
const (
	MaxDisks    = 16
	MaxMountLen = 128 // bytes; a longer mount is left out
)

// DiskMount is one mounted filesystem's size and use, in bytes.
type DiskMount struct {
	Mount string `json:"mount"`
	Total uint64 `json:"total"`
	Used  uint64 `json:"used"`
}

// RunnerState is one GitHub Actions runner as seen by the agent.
type RunnerState struct {
	IdentitySource   string   `json:"identity_source,omitempty"`    // "service", "config", or "observe"
	ServiceScopeHint string   `json:"service_scope_hint,omitempty"` // flattened repository slug from Windows SCM
	RootHash         string   `json:"root_hash"`                    // first 12 hex of sha256(abs runner root); stable key
	Name             string   `json:"name,omitempty"`               // runner name; empty when it could not be determined
	Scope            string   `json:"scope,omitempty"`              // "owner/repo" or "org"
	GitHubRunnerID   int64    `json:"github_runner_id,omitempty"`   // .runner agentId when readable
	Listener         bool     `json:"listener"`                     // Runner.Listener process alive
	Busy             bool     `json:"busy"`                         // Runner.Worker child alive
	Managed          bool     `json:"managed"`                      // created by agentsmith
	Exposed          []string `json:"exposed,omitempty"`            // observed Windows runner: Exposed* codes (SPEC.md §3.6)
	Failing          bool     `json:"failing,omitempty"`            // keeper gave up restarting
	ServiceState     string   `json:"service_state,omitempty"`      // Service*: observed runner without a listener; empty when not known (SPEC.md §3.2)
	Version          string   `json:"version,omitempty"`            // managed runners only
	Labels           []string `json:"labels,omitempty"`             // managed runners only (agent knows what it set)
	// NoDefaultLabels: a managed runner registered without GitHub's default
	// labels, so Labels are all it has. Absent from an older agent.
	NoDefaultLabels bool `json:"no_default_labels,omitempty"`
	// Set only while the agent holds a drain instruction (SPEC.md §3.4).
	Drain       string     `json:"drain,omitempty"`        // RunnerJob … RunnerWrapper
	SignalledAt *time.Time `json:"signalled_at,omitempty"` // time of the stop reservation
	Interrupted bool       `json:"interrupted,omitempty"`  // evidence of a job around that stop
}

// RunnerState.ServiceState values: whether the runner's own service is
// disabled in launchd, systemd or the Windows service manager.
const (
	ServiceEnabled  = "enabled"
	ServiceDisabled = "disabled"
)

// KnownServiceState is s when it is one of the two values, else "" (not known),
// so that no other text an agent sends is stored or shown.
func KnownServiceState(s string) string {
	if s == ServiceEnabled || s == ServiceDisabled {
		return s
	}
	return ""
}

// StoppedOnPurpose: an observed runner without a listener whose service is
// disabled. It counts apart from offline ones and is no outage. A managed
// runner never is: the agent starts it, so one that is down is a fault.
func (r RunnerState) StoppedOnPurpose() bool {
	return !r.Managed && !r.Listener && r.ServiceState == ServiceDisabled
}

// RunnerState.Exposed codes for an observed Windows runner (SPEC.md §3.6),
// sent in this order. ExposedUnknown alone is reported as "couldn't be
// checked", never as an exposure.
const (
	ExposedWrite           = "write"            // a job could change what the runner runs
	ExposedCredentialsRead = "credentials_read" // a job could read .credentials*
	ExposedUnknown         = "unknown"          // a descriptor could not be read, or a reparse point
)

// Runner identity sources used by discovery.
const (
	RunnerIdentityConfig  = "config"
	RunnerIdentityObserve = "observe"
	RunnerIdentityService = "service"
)

// Runner drain states (RunnerState.Drain, DrainRunner.State).
const (
	RunnerJob       = "job"       // shows a job
	RunnerStopping  = "stopping"  // managed, idle, signalled or about to be
	RunnerStuck     = "stuck"     // signalled 60 s ago or more and still there
	RunnerUncertain = "uncertain" // a stop was reserved; whether the signal went out is unknown
	RunnerStopped   = "stopped"   // nothing of it runs
	RunnerListening = "listening" // not ours to stop, idle, can still take a job
	RunnerWrapper   = "wrapper"   // no listener now, but a wrapper or launcher lives
)

// Heartbeat is POSTed every 10 s with Authorization: Bearer asa_….
type Heartbeat struct {
	Degraded        []string      `json:"degraded,omitempty"`
	ProtocolVersion int           `json:"protocol_version"` // frozen: top-level integer in every request body
	SentAt          time.Time     `json:"sent_at"`          // a runner snapshot older than the stored one is ignored
	Host            Host          `json:"host"`
	Samples         []Sample      `json:"samples"`    // since the last successful send, oldest first, max 60
	RunnersOK       bool          `json:"runners_ok"` // false: discovery failed, ignore Runners
	Runners         []RunnerState `json:"runners"`    // full snapshot when RunnersOK
	// Drain is sent in every heartbeat by an agent that knows drain; its
	// absence marks a legacy agent (SPEC.md §3.4).
	Drain *DrainReport `json:"drain,omitempty"`
	// Provision is sent in every heartbeat by an agent whose machine enabled
	// provisioning with the root-owned allowlist (SPEC.md §3.5); absent, the
	// server sends it no orders.
	Provision *ProvisionCapability `json:"provision,omitempty"`
	// JobUsage is what jobs used on this machine's runners, oldest first, at
	// most MaxJobUsage: each record until the server acknowledged it (SPEC.md
	// §3.3 "Usage per job"). Only Linux agents send any.
	JobUsage []JobUsage `json:"job_usage,omitempty"`
}

// MaxJobUsage caps Heartbeat.job_usage.
const MaxJobUsage = 50

// JobUsage is one busy interval of a runner, from its Runner.Worker starting
// to it exiting, measured from the cgroup of the runner's systemd unit. Times
// are on the agent's clock. The agent does not know the GitHub job; the
// server attributes the record.
type JobUsage struct {
	Seq            int64     `json:"seq"` // counts up from 1 within one agent process
	RootHash       string    `json:"root_hash"`
	Name           string    `json:"name,omitempty"`
	GitHubRunnerID int64     `json:"github_runner_id,omitempty"`
	StartedAt      time.Time `json:"started_at"` // the Worker's process start, whole milliseconds; the server's key with root_hash
	EndedAt        time.Time `json:"ended_at"`   // the first tick without it
	UsageNumbers
}

// UsageNumbers is what a job used. Memory includes the page cache charged to
// the runner's cgroup, also what earlier jobs on the runner left there, so it
// can be far above what the job needed. A peak is the kernel's own unless marked
// sampled: then it is the highest 10 s sample and the true one may be higher.
// Swap and disk are absent when the kernel does not count them for the
// runner's unit (disk needs the io controller): unknown,
// never 0.
type UsageNumbers struct {
	CPUS             float64 `json:"cpu_s"`      // CPU seconds
	PeakCores        float64 `json:"peak_cores"` // busiest tick (about 10 s)
	MemPeak          uint64  `json:"mem_peak"`
	MemAvg           uint64  `json:"mem_avg"` // mean of the 10 s samples
	MemPeakSampled   bool    `json:"mem_peak_sampled,omitempty"`
	SwapPeak         *uint64 `json:"swap_peak,omitempty"`
	SwapPeakSampled  bool    `json:"swap_peak_sampled,omitempty"`
	DiskReadBytes    *uint64 `json:"disk_read,omitempty"`
	DiskWrittenBytes *uint64 `json:"disk_written,omitempty"`
	// Partial: a counter could not be read during the interval, so the
	// numbers may be too low. Left out of every aggregate.
	Partial bool `json:"partial,omitempty"`
}

// HeartbeatResponse is the server's reply.
// Server is information, never an instruction. Drain is an instruction
// (SPEC.md §3.4). Provision orders are the second (§3.5): an agent acts on
// one only when its machine's root-owned allowlist names the repo or its
// owner. Nothing else in a reply makes an agent download, replace or run
// anything. A reply without Server means a legacy server.
type HeartbeatResponse struct {
	ServerTime time.Time   `json:"server_time"`
	Server     *ServerInfo `json:"server,omitempty"`
	Drain      *DrainOrder `json:"drain,omitempty"`
	// StopsRecorded acknowledges the stops of DrainReport.Stops the server
	// stored with their drain. Information, not an instruction: the agent
	// only stops reporting them, and forgets a stop only once its rev is no
	// longer the one it holds.
	StopsRecorded []StopAck `json:"stops_recorded,omitempty"`
	// Provision holds orders for this machine only (SPEC.md §3.5). A token
	// is sent until the agent's first report for the order, then only the
	// id. Never logged or stored by either side.
	Provision []ProvisionOrder `json:"provision,omitempty"`
	// JobUsageRecorded is the highest Heartbeat.job_usage seq of the request
	// the server is done with; the agent forgets the records up to it. Absent
	// from a server that predates job usage: the agent then drops what it
	// sent, so the queue never grows for it.
	JobUsageRecorded int64 `json:"job_usage_recorded,omitempty"`
}

// ProvisionCapability is Heartbeat.provision (SPEC.md §3.5).
type ProvisionCapability struct {
	AdmissionClosed string `json:"admission_closed,omitempty"`
	// Allow is the machine's allowlist, "owner" or "owner/repo", as read
	// from the root-owned file. The server sends an order only for a repo
	// it names; the agent checks again.
	Allow   []string          `json:"allow"`
	Reports []ProvisionReport `json:"reports"` // [] when there is nothing to report
	// Roles: the role labels this machine accepts from orders, per Allow
	// entry, from the same root-owned file ("ci" for an entry that names
	// none; SPEC.md §3.5). Absent from agents before role labels: the
	// server sends them no orders that carry a role.
	Roles map[string][]string `json:"roles,omitempty"`
}

// ProvisionReport states, report-side, for ProvisionReport.State.
const (
	ProvisionAccepted    = "accepted"
	ProvisionCreating    = "creating"
	ProvisionRegistered  = "registered"
	ProvisionWaitingIdle = "waiting_idle"
	ProvisionRemoved     = "removed"
	ProvisionFailed      = "failed"
	ProvisionRefused     = "refused"
)

// ProvisionReport is the agent's state for one order. The agent resends it
// until the order's id leaves the server's response.
type ProvisionReport struct {
	ID          string   `json:"id"`
	State       string   `json:"state"`                  // Provision* above
	RunnerNames []string `json:"runner_names,omitempty"` // as registered (add) or removed (remove)
	RunnerIDs   []int64  `json:"runner_ids,omitempty"`   // GitHub runner ids from .runner, for label changes
	Error       string   `json:"error,omitempty"`        // fixed template + cleaned excerpt; never a token
}

// ProvisionOrder kinds.
const (
	ProvisionAdd    = "add"
	ProvisionRemove = "remove"
)

// ProvisionOrder is one order for this machine (SPEC.md §3.5). The agent
// builds the runner URL from Repo, names runners and directories itself
// (<os>-<arch>-<n> from its own platform, n from RunnerIndexes) and takes
// only the closed label list, so an order carries no URL or name to create.
type ProvisionOrder struct {
	ID                string    `json:"id"`                           // random, 128 bits, hex
	Kind              string    `json:"kind"`                         // ProvisionAdd | ProvisionRemove
	Repo              string    `json:"repo"`                         // owner/repo
	Count             int       `json:"count,omitempty"`              // add: 1–8
	Labels            []string  `json:"labels,omitempty"`             // add: "as-<slug>" rule labels and at most one role label (e.g. "size-m"); "agentsmith" from older servers is still accepted
	RunnerIndexes     []int     `json:"runner_indexes,omitempty"`     // add: n for each runner <os>-<arch>-<n>, Count distinct values in 1–9999; absent from older servers
	RunnerName        string    `json:"runner_name,omitempty"`        // remove: one runner this agent created by an order
	RegistrationToken string    `json:"registration_token,omitempty"` // add: until the first report
	RemovalToken      string    `json:"removal_token,omitempty"`      // remove: until the first report
	ExpiresAt         time.Time `json:"expires_at"`
}

// StopAck names one recorded stop.
type StopAck struct {
	Rev      int64  `json:"rev"`
	RootHash string `json:"root_hash"`
}

// Drain instructions (DrainOrder.Desired).
const (
	DesiredServe = "serve"
	DesiredDrain = "drain"
)

// DrainOrder is HeartbeatResponse.Drain: the only instruction a server gives
// an agent. Sent in every response; a machine never drained gets "serve",
// rev 0. An agent ignores any other Desired.
type DrainOrder struct {
	Desired string `json:"desired"` // DesiredServe | DesiredDrain
	Rev     int64  `json:"rev"`     // Unix ms of the write; changes when Desired changes
}

// Agent drain report states (DrainReport.State).
const (
	ReportServing  = "serving"
	ReportDraining = "draining"
	ReportIdle     = "idle"
	ReportDrained  = "drained"
)

// DrainReport is Heartbeat.Drain. Boot is the first 12 hex of
// sha256(kernel boot id); the boot id itself never leaves the machine.
type DrainReport struct {
	Rev         *int64 `json:"rev"`                    // the instruction held; null before the first one
	State       string `json:"state"`                  // Report*
	Override    bool   `json:"override,omitempty"`     // serving by a local undrain, against this rev
	Boot        string `json:"boot,omitempty"`         // absent without a boot id
	LimitedView bool   `json:"limited_view,omitempty"` // cannot see other users' processes
	// Launchers counts launchers (run.sh, run-helper.sh, runsvc.sh,
	// RunnerService.js, _update.sh) that belong to no runner the agent
	// knows: they hold "safe to reboot" back with nothing to name.
	Launchers int `json:"launchers,omitempty"`
	// Stops are the agent's stop reservations the server has not
	// acknowledged yet, of any rev, whatever the runner snapshot. At most
	// 128.
	Stops []StopReport `json:"stops,omitempty"`
}

// StopReport is one stop reservation as the agent holds it. SignalledAt is
// on the agent's clock.
type StopReport struct {
	Rev         int64     `json:"rev"`
	RootHash    string    `json:"root_hash"`
	Name        string    `json:"name,omitempty"`
	SignalledAt time.Time `json:"signalled_at"`
	Interrupted bool      `json:"interrupted,omitempty"`
	Unsent      bool      `json:"unsent,omitempty"` // reserved, signal not confirmed
}

// ServerInfo is the server's build version and protocol window: heartbeat and
// enroll replies, the 426 body, GET /api/agent/v1/info (no auth) and the
// credential check. On the agent every version string from a server is
// untrusted (internal/version.Untrusted).
type ServerInfo struct {
	Version         string `json:"version"`
	ProtocolVersion int    `json:"protocol_version"` // S
	ProtocolMin     int    `json:"protocol_min"`     // S − 1
}

// Upgrade-required reasons (UpgradeRequired.Reason, AgentRejection.Reason).
const (
	ReasonAgentTooOld = "agent_too_old" // below protocol_min
	ReasonAgentTooNew = "agent_too_new" // above protocol_version
)

// UpgradeRequired is the fixed 426 body for a request outside the window, a
// superset of ErrorResponse (code "upgrade_required"). It never carries drain
// and never echoes anything the agent sent. Agents read at most 4 KiB of it.
type UpgradeRequired struct {
	Error  ErrorBody  `json:"error"`
	Reason string     `json:"reason"`
	Server ServerInfo `json:"server"`
}

// CredentialCheck answers GET /api/agent/v1/credential (bearer asa_…): a
// read-only check of the credential itself. It writes nothing on the server.
type CredentialCheck struct {
	MachineID string     `json:"machine_id"`
	Server    ServerInfo `json:"server"`
}

// Manifest is GET /dl/manifest.json (no auth), generated by the server and
// never read from dist/. Files is filled only when Dist is "current".
type Manifest struct {
	Version         string         `json:"version"`
	ProtocolVersion int            `json:"protocol_version"`
	ProtocolMin     int            `json:"protocol_min"`
	Dist            string         `json:"dist"`      // DistMissing | DistInconsistent | DistStale | DistCurrent
	Installer       string         `json:"installer"` // InstallerOK | InstallerMissing | InstallerStale
	Files           []ManifestFile `json:"files"`
	// Signature is reserved for signed releases (checksums.txt.sig); unused.
	Signature string `json:"signature,omitempty"`
}

// ManifestFile is one agentsmith-<os>-<arch> binary that hashes to its
// checksums.txt entry.
type ManifestFile struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// dist/ states (Manifest.Dist, Release.Dist).
const (
	DistMissing      = "missing"      // no dist/ or no checksums.txt
	DistInconsistent = "inconsistent" // a darwin/linux binary does not hash to its entry, or the server's own target has none (a bad Windows binary is only left out)
	DistStale        = "stale"        // consistent, but the server's own entry is not the running executable
	DistCurrent      = "current"      // consistent, and the server's own entry is the running executable
)

// Installer states (Manifest.Installer, Release.Installer).
const (
	InstallerOK      = "ok"      // dist/install.sh at marker level 2 or higher, matching checksums.txt when listed
	InstallerMissing = "missing" // no dist/install.sh
	InstallerStale   = "stale"   // older level, or a checksum mismatch
)

// ---------------------------------------------------------------------------
// UI API (/api/ui)

type LoginRequest struct {
	Password string `json:"password"`
}

// Me is returned by login and GET /api/ui/me.
type Me struct {
	Authenticated bool   `json:"authenticated"`
	Version       string `json:"version"`
	PublicURL     string `json:"public_url"`
	Demo          bool   `json:"demo,omitempty"`
}

// OverviewRunnerScope: what the Overview's runner numbers cover under a
// runner filter (SPEC.md §7.4).
type OverviewRunnerScope struct {
	Labels []string `json:"labels"`
	// Groups are the selected runner groups, named when the inventory
	// knows them (else Name is empty).
	Groups []RunnerGroupOption `json:"groups"`
	// GroupsStatus is the group inventory's: available, partial, stale or
	// unavailable; empty without a group filter.
	GroupsStatus string `json:"groups_status,omitempty"`
	// Scoped: machines, runners, utilization, coverage, the runner and CPU
	// series, and the runners in waiting and capability cover only the
	// runners in scope and their machines, by the last verified membership. False when a selected group's owner has no
	// verified inventory (GroupsStatus partial or unavailable): those
	// numbers stay fleet-wide.
	Scoped bool `json:"scoped"`
	// SharedMachines host runners in scope and others. Samples are per
	// machine, so their past runner counts are clipped to the runners in
	// scope there now (current membership).
	SharedMachines int `json:"shared_machines"`
}

// Two values of GET /api/ui/jobs?status= beside GitHub's own statuses: the jobs
// that OpenTotals counts as Running and as ProbablyFinished, so that each of
// those numbers has a list of exactly its jobs.
const (
	JobsRunning    = "running"     // in progress and confirmed, not probably finished
	JobsLikelyDone = "likely_done" // Job.ProbablyFinishedAt is set
)

// Counts: Online includes Busy (busy is a subset of online). In the
// Overview, machines with a drain and their runners count as Draining and
// nowhere else (a drain undone on the machine, DrainOverridden, holds nothing:
// they count as what they are), so Total = Online + Offline + Draining + Stopped +
// MachineStopped (under a runner scope too, SPEC.md §7.4). Elsewhere Draining
// is 0. A runner is in one of them only: Draining before MachineStopped before
// Stopped.
type Counts struct {
	Total    int `json:"total"`
	Online   int `json:"online"`
	Busy     int `json:"busy"`
	Offline  int `json:"offline"`
	Draining int `json:"draining"`
	// Stopped: stopped on purpose, not in Offline. A runner whose service is
	// disabled (RunnerState.StoppedOnPurpose), or a machine with a stop mark
	// (Machine.Stopped).
	Stopped int `json:"stopped,omitempty"`
	// MachineStopped (runners only): runners of a machine with a stop mark
	// (Machine.Stopped), whatever their service's state. Held on purpose:
	// not in Offline, nor in Stopped. A machine that is offline without a
	// mark has its runners in Offline.
	MachineStopped int `json:"machine_stopped,omitempty"`
	// Reserved (runners only): online runners with a reserved label, such
	// as a release-only runner (SPEC.md §7 "Waiting jobs"). They are part
	// of Online and Busy, but never free capacity for other jobs.
	Reserved int `json:"reserved,omitempty"`
}

// OverviewRange describes a fixed selection [From, To). SampleFrom is the
// first retained second, or null when the whole selection has expired.
type OverviewRange struct {
	From       time.Time  `json:"from"`
	To         time.Time  `json:"to"`
	StepS      int        `json:"step_s"`
	SampleFrom *time.Time `json:"sample_from"`
}

type Overview struct {
	// JobsFrozenSince: GitHubStatus.JobsFrozenSince; first, absent while current.
	JobsFrozenSince string `json:"jobs_frozen_since,omitempty"`
	Window          string `json:"window"`
	// Fleet-wide, even when a project or runner filter is active.
	MachineTiming *MachineTimingSummary `json:"machine_timing,omitempty"`
	// Windows are the windows the Overview offers now (SPEC.md §7): 1h,
	// 24h, 7d, 14d and 30d, and 90d once job history reaches back 60 days.
	Windows []string `json:"windows"`
	// SampleWindow is the span used for utilization and coverage.
	// For presets longer than raw retention it is "7d" (the last 7 days).
	SampleWindow string `json:"sample_window"`
	// Range is present only when Window and SampleWindow are both "custom".
	Range *OverviewRange `json:"range,omitempty"`
	// Both series cover the selection. Each bucket ends at the next T
	// or ChartEnd. ChartStepS is the nominal step of Timeseries only.
	ChartEnd   time.Time     `json:"chart_end"`
	ChartStepS int           `json:"chart_step_s"`
	QueueTimes []QueueTimePt `json:"queue_times"`
	// HistoryStart is when the oldest job record was created (under a
	// project filter, the oldest of those repos); null with no jobs. A
	// window that starts before it holds less job history than its name.
	HistoryStart *time.Time `json:"history_start"`
	// QueueTrend is the daily queue time over the whole window, for
	// windows of 14 days and more; empty for shorter ones (SPEC.md §5.2).
	QueueTrend     []QueueDay `json:"queue_trend"`
	Machines       Counts     `json:"machines"`
	Runners        Counts     `json:"runners"`
	Jobs           JobSummary `json:"jobs"`            // jobs that ran on the fleet
	UtilizationPct *float64   `json:"utilization_pct"` // null without samples
	CoveragePct    float64    `json:"coverage_pct"`    // share of the window with samples
	HostedMinutes  float64    `json:"hosted_minutes"`  // ran_on = hosted
	OtherMinutes   float64    `json:"other_minutes"`   // ran_on = other or own-no-agent
	// Providers is minutes and jobs per provider outside the fleet, in
	// provider display order, providers with no jobs left out.
	Providers []ProviderUsage `json:"providers"`
	// RunnerMinutes splits the window's job minutes between the fleet and
	// every runner outside it, from the same job durations as Providers;
	// Total is Fleet + Outside.
	RunnerMinutes RunnerMinutes `json:"runner_minutes"`
	// Running lists the open jobs, newest first, at most 200; Live counts
	// them all, so every number comes from Live, never from the list.
	Running []Job      `json:"running"`
	Live    OpenTotals `json:"live"`
	// LiveRunners is what the agents report beside Live; absent from an
	// older server.
	LiveRunners *LiveRunners `json:"live_runners,omitempty"`
	Recent      []Job        `json:"recent"`
	Timeseries  []OverviewPt `json:"timeseries"`
	GitHub      GitHubStatus `json:"github"`
	Agents      AgentCounts  `json:"agents"` // drift and refusals; revoked machines left out
	// Draining lists every machine with a drain, by name (SPEC.md §3.4), one
	// undone on the machine (DrainOverridden) too: the counts leave that out.
	Draining []DrainSummary `json:"draining"`
	// Exposed lists repos with runners AgentSmith's orders created that
	// turned public, run fork pull request workflows, or could not be
	// checked (SPEC.md §3.5); the dashboard offers to drain their machines.
	Exposed []RepoExposure `json:"exposed"`
	// Setup is the Get started checklist (SPEC.md §3.5).
	Setup SetupState `json:"setup"`
	// MachineAlerts: machines under pressure or whose jobs got slow
	// (SPEC.md §6 "Machine pressure"), worst first; fleet-wide.
	MachineAlerts []MachineAlert `json:"machine_alerts"`
	// ScalerAlerts: what needs a person in the start and stop of machines
	// (SPEC.md §3.10); absent for none.
	ScalerAlerts []ScalerAlert `json:"scaler_alerts,omitempty"`
	// RunnerScope is set while a runner filter (runner_labels,
	// runner_groups) is on (SPEC.md §7.4).
	RunnerScope *OverviewRunnerScope `json:"runner_scope,omitempty"`
	// Repos is the project filter applied (SPEC §7.1), absent for all.
	// FleetWide lists the fields the filter doesn't narrow.
	Repos     []string `json:"repos,omitempty"`
	FleetWide []string `json:"fleet_wide,omitempty"`
	// Waiting is the jobs waiting for a runner now and why idle runners do
	// not take them (SPEC.md §7 "Waiting jobs").
	Waiting WaitingNow `json:"waiting"`
	// Capability is one row per distinct label set that jobs ask for (the
	// jobs waiting now and the fleet's jobs in the window) with the runners
	// that can take it (SPEC.md §7 "Runners by what jobs ask for"): rows
	// with waiting jobs first, oldest first, then by jobs in the window. At
	// most 20; CapabilityMore counts the label sets left out. Demand
	// follows a project filter; every fleet runner is matched against it.
	Capability     []LabelCapability `json:"capability"`
	CapabilityMore int               `json:"capability_more"`
	// CapabilityUnlabelled counts the jobs of that demand that name no
	// label (they may ask for a runner group, which GitHub's job record does not name,
	// #495): in no row, and no runner is called able or unable to take them.
	CapabilityUnlabelled int `json:"capability_unlabelled"`
	// CapabilityUnmatched (Waiting.scoped only) counts the label sets left
	// out because no runner in scope matches them and no job waits for them.
	CapabilityUnmatched int `json:"capability_unmatched,omitempty"`
	// Burst is the on-demand VMs the waiting jobs call for (SPEC.md §3.7),
	// always for the whole fleet; absent while its mode is off.
	Burst *BurstState `json:"burst,omitempty"`
}

// OpenTotals counts every open job the live list draws from, exactly, in the
// database (SPEC.md §5.2). Waiting and Running take confirmed jobs, or while
// the sync is not current (GitHubStatus.stale) the last known ones; Waiting is
// the same set as WaitingNow.Jobs.
type OpenTotals struct {
	Total   int `json:"total"` // Waiting + Pending + Running + ProbablyFinished + Unconfirmed
	Waiting int `json:"waiting"`
	Queued  int `json:"queued"` // of Waiting, those with status "queued"
	// Pending: the jobs with status "pending". They wait their turn in a
	// concurrency group, not for a runner, and are not in Waiting.
	Pending int `json:"pending"`
	// OldestCreatedAt is since when the oldest waiting job waits
	// (Job.WaitsSince), null with none.
	OldestCreatedAt *time.Time `json:"oldest_created_at"`
	// LongestWaitS is the longest wait the last read of the queue saw, up to
	// that read. A job it did not see may have started: it is left out here
	// and in every other longest_wait_s, which is null when it saw none.
	LongestWaitS *int64 `json:"longest_wait_s"`
	Running      int    `json:"running"`
	RunningFleet int    `json:"running_fleet"` // of Running, on the fleet's runners
	// RunningServing: of RunningFleet, on machines that are online and not
	// draining, whose busy runners LiveRunners.Busy counts, and not on a
	// runner whose listener is down (#764).
	RunningServing int `json:"running_serving"`
	// RunningOwnNoAgent: of Running, on the operator's own runners without
	// an agent (ProviderOwnNoAgent).
	RunningOwnNoAgent int `json:"running_own_no_agent"`
	Unconfirmed       int `json:"unconfirmed"` // open rows in none of the others (SPEC.md §3.1)
	// ProbablyFinished counts the open jobs with Job.ProbablyFinishedAt.
	ProbablyFinished int `json:"probably_finished"`
	// Of Waiting and Running, the jobs a sync before the last one read.
	WaitingEarlierRead *EarlierRead `json:"waiting_earlier_read,omitempty"`
	RunningEarlierRead *EarlierRead `json:"running_earlier_read,omitempty"`
}

// EarlierRead says how many jobs of a count were last read by a sync before
// the last one (SPEC.md §3.1 "Unconfirmed jobs"): open runs are re-read in
// turns, and these wait for theirs. They are in the count. Absent with none,
// and while the sync is not current (GitHubStatus.stale).
type EarlierRead struct {
	Jobs   int       `json:"jobs"`
	ReadAt time.Time `json:"read_at"` // the oldest of those reads
}

// LabelCapability is one label set jobs ask for and the online runners that
// can take it: they carry every label and serve a repo that asks for it (they
// are registered to it, or are org runners whose runner group is verified to
// allow it, SPEC.md §3.5). Idle runners are Runners − Busy.
type LabelCapability struct {
	// Stale: as WaitingNow.Stale, for this row's waiting jobs.
	Stale   bool       `json:"stale,omitempty"`
	Labels  []string   `json:"labels"`
	Ask     WaitingAsk `json:"ask"`
	Runners int        `json:"runners"`
	Busy    int        `json:"busy"`
	// Possible: the runners that only might take it, never counted in
	// Runners: matching org runners whose group access is not verified, and
	// runners whose labels are not known (PossibleLabelsUnknown of them,
	// SPEC.md §3.5). PossibleBusy of them are busy, the rest idle.
	Possible                  int `json:"possible"`
	PossibleBusy              int `json:"possible_busy"`
	PossibleLabelsUnknown     int `json:"possible_labels_unknown,omitempty"`
	PossibleLabelsUnknownBusy int `json:"possible_labels_unknown_busy,omitempty"`
	// Waiting jobs ask for the set now; OldestCreatedAt is since when
	// the oldest waits (Job.WaitsSince), null with none.
	Waiting         int        `json:"waiting"`
	OldestCreatedAt *time.Time `json:"oldest_created_at"`
	LongestWaitS    *int64     `json:"longest_wait_s"` // as OpenTotals.LongestWaitS
	// WaitingRunners: of Runners, those that serve a repo whose jobs wait,
	// the only ones that can take a waiting job; Runners also counts those of
	// repos that only asked for the set in the window. WaitingPossible:
	// possible runners that might take a waiting job, WaitingPossibleBusy
	// of them busy; an org runner verified for another repo that asks is in
	// Runners too. WaitingLabelsUnknown of them, WaitingLabelsUnknownBusy
	// busy, are there for their unknown labels. WaitingUnmatched: waiting jobs whose repo has none of Runners.
	WaitingRunners           int `json:"waiting_runners"`
	WaitingPossible          int `json:"waiting_possible"`
	WaitingPossibleBusy      int `json:"waiting_possible_busy"`
	WaitingUnmatched         int `json:"waiting_unmatched"`
	WaitingLabelsUnknown     int `json:"waiting_labels_unknown,omitempty"`
	WaitingLabelsUnknownBusy int `json:"waiting_labels_unknown_busy,omitempty"`
	// IdleCanTake: the idle ones of WaitingRunners. TakeableSince is since
	// when the oldest waiting job one of them can take waits, of those the
	// last read of the queue saw; null when there is none.
	IdleCanTake   int        `json:"idle_can_take"`
	TakeableSince *time.Time `json:"takeable_since"`
	Jobs          int        `json:"jobs"` // fleet jobs in the window that asked for it
	// Runners without an agent that can take it, counted apart: Runners, Busy
	// and every count above are the agents' alone. WaitingRunnersNoAgent of
	// them serve a repo whose jobs wait, IdleCanTakeNoAgent of those idle;
	// WaitingMatchedNoAgent of WaitingUnmatched have one of them.
	RunnersNoAgent        int `json:"runners_no_agent,omitempty"`
	BusyNoAgent           int `json:"busy_no_agent,omitempty"`
	IdleNoAgent           int `json:"idle_no_agent,omitempty"`
	WaitingRunnersNoAgent int `json:"waiting_runners_no_agent,omitempty"`
	IdleCanTakeNoAgent    int `json:"idle_can_take_no_agent,omitempty"`
	WaitingMatchedNoAgent int `json:"waiting_matched_no_agent,omitempty"`
	NoAgentRead
	// Usage is what those jobs used, absent when none was measured.
	Usage *UsageDemand `json:"usage,omitempty"`
}

// NoAgentRead is said beside every count of runners without an agent (SPEC.md
// §3.5): online runners GitHub lists that no agent reports. AsOf is when the
// oldest runner list behind it was read, whatever is on it; Stale, that one is
// not current, so runners that started since are missing. Unknown lists what
// is not known: the count is then a minimum, never a zero.
type NoAgentRead struct {
	NoAgentAsOf    *time.Time       `json:"no_agent_as_of,omitempty"`
	NoAgentStale   bool             `json:"no_agent_stale,omitempty"`
	NoAgentUnknown []NoAgentUnknown `json:"no_agent_unknown,omitempty"`
}

// MachineList is the answer of GET /api/ui/machines: the machines, and beside
// them the runners without an agent, with no_agent=1 only (absent on a demo
// server).
type MachineList struct {
	List[Machine]
	NoAgent *NoAgentRunners `json:"no_agent,omitempty"`
}

// NoAgentRunners names the runners without an agent the page's filters
// select (SPEC.md §3.5), by scope and name. More counts those left out over
// MaxNoAgentRunners. With NoAgentStale they are last known, not now. No item
// with NoAgentStale or NoAgentUnknown is not "none".
type NoAgentRunners struct {
	Items []NoAgentRunner `json:"items"`
	More  int             `json:"more,omitempty"`
	NoAgentRead
}

// NoAgentRunner is one of them as GitHub's list gave it. Name and Labels are
// free text from GitHub.
type NoAgentRunner struct {
	Name   string   `json:"name"`
	Scope  string   `json:"scope"` // "owner/repo" or "owner"
	Labels []string `json:"labels"`
	Busy   bool     `json:"busy"`
}

// MaxNoAgentRunners caps NoAgentRunners.Items.
const MaxNoAgentRunners = 200

// NoAgentUnknown is one runner list that is not known: a repo's or an org's.
type NoAgentUnknown struct {
	Scope  string `json:"scope"`  // "owner/repo" or "owner"
	Reason string `json:"reason"` // list_refused, list_not_read, list_too_old, repo_not_watched or groups_not_read
	// ReadAt is when a list_too_old one was last read.
	ReadAt *time.Time `json:"read_at,omitempty"`
}

// NoAgentListTooOld: the list was last read too long ago to be used (7 days).
const NoAgentListTooOld = "list_too_old"

// UsageDemand sums up the measured jobs of a group (SPEC.md §6 "Job usage").
type UsageDemand struct {
	N            int     `json:"n"` // measured jobs; partial ones are left out
	AvgCoresP50  float64 `json:"avg_cores_p50"`
	AvgCoresP95  float64 `json:"avg_cores_p95"`
	PeakCoresP95 float64 `json:"peak_cores_p95"`
	MemPeakP95   uint64  `json:"mem_peak_p95"`
	// Over the jobs whose disk writes were counted; absent with none.
	DiskWrittenP50 *uint64 `json:"disk_written_p50,omitempty"`
	DiskWrittenP95 *uint64 `json:"disk_written_p95,omitempty"`
}

// JobUsageReport is GET /api/ui/job-usage: demand per label set and per job
// name, most jobs first, at most 100 of each (the More counts say how many
// were left out). Jobs counts finished fleet jobs, measured or not.
type JobUsageReport struct {
	Window        string          `json:"window"`
	LabelSets     []LabelSetUsage `json:"label_sets"`
	LabelSetsMore int             `json:"label_sets_more"`
	Jobs          []JobNameUsage  `json:"jobs"`
	JobsMore      int             `json:"jobs_more"`
}

// LabelSetUsage is one label set of a JobUsageReport.
type LabelSetUsage struct {
	Labels []string     `json:"labels"`
	Jobs   int          `json:"jobs"`
	Usage  *UsageDemand `json:"usage,omitempty"` // absent when none was measured
}

// JobNameUsage is one job (repo, workflow, name) of a JobUsageReport.
type JobNameUsage struct {
	Repo     string       `json:"repo"`
	Workflow string       `json:"workflow"`
	Name     string       `json:"name"`
	Jobs     int          `json:"jobs"`
	Usage    *UsageDemand `json:"usage,omitempty"` // absent when none was measured
}

// WaitingNow is Overview.waiting: confirmed jobs created in the last 72 h
// that no runner has started, grouped by repo and label set, and every idle
// runner (online, serving, no job) by whether it can take one. Matching is
// the Routing matcher's (SPEC.md §3.5): all of the job's labels, and the
// runner registered to the repo or an org runner whose runner group is
// verified to allow it (other org runners: possible only).
//
// Stale (GitHubStatus.stale): the jobs are those open at the last successful
// sync, AsOf (absent when there was none: then nothing is known, and 0 is
// not a count). The runners matched against them are live, from the agents.
type WaitingNow struct {
	Stale bool       `json:"stale,omitempty"`
	AsOf  *time.Time `json:"as_of,omitempty"`
	// Scoped: under a runner filter (Overview.runner_scope.scoped), every
	// runner here and in Overview.capability is one the filter selects,
	// never the whole fleet's. The jobs are still all that wait.
	Scoped bool `json:"scoped,omitempty"`
	Jobs   int  `json:"jobs"`
	// PendingJobs wait their turn in a concurrency group (GitHub's status
	// "pending"). No runner could start them: they are not in Jobs.
	PendingJobs int `json:"pending_jobs"`
	IdleRunners int `json:"idle_runners"`
	// IdleCanTake: idle runners that can take a waiting job.
	IdleCanTake int `json:"idle_can_take"`
	// IdlePossible: the other idle runners that only might, never counted as
	// free: org runners that match, their group access not verified, and
	// IdlePossibleLabelsUnknown whose labels are not known.
	IdlePossible              int `json:"idle_possible"`
	IdlePossibleLabelsUnknown int `json:"idle_possible_labels_unknown,omitempty"`
	// LabelsUnknown: every online runner whose labels could not be read, and
	// why. Absent when there are none.
	LabelsUnknown []LabelsUnknown `json:"labels_unknown,omitempty"`
	// IdleCantTake: idle runners that match no waiting self-hosted job, by
	// first reason: reserved label, labels missing (registered for the
	// job's repo or org), or registered elsewhere. 0 when no self-hosted
	// job waits.
	IdleCantTake         int            `json:"idle_cant_take"`
	IdleCantTakeReserved int            `json:"idle_cant_take_reserved"`
	IdleCantTakeLabels   int            `json:"idle_cant_take_labels"`
	IdleCantTakeScope    int            `json:"idle_cant_take_scope"`
	Groups               []WaitingGroup `json:"groups"` // oldest first
	// ReservedLabels: the labels that make online runners reserved
	// (Runners.reserved), distinct and sorted, so the dashboard can name
	// them ("1 reserved (acme-release)").
	ReservedLabels []string `json:"reserved_labels"`
}

// WaitingOutside is what a runner filter leaves out of a WaitingGroup, beside
// EligibleOutside. No online runner fits the group's jobs only when all of
// these are 0 or false too. The group's own counts, cause and matching stay
// the selected runners'.
type WaitingOutside struct {
	// EligibleNoAgent: runners without an agent that can take it.
	EligibleNoAgent int `json:"eligible_no_agent"`
	// Possible: runners that only might (WaitingGroup.Possible).
	Possible int `json:"possible"`
	// ListUnknown: a runner list of GitHub's that could show another one is not
	// read, or not current (NoAgentRead).
	ListUnknown bool `json:"list_unknown"`
}

// WaitingGroup is the waiting jobs of one repo and label set.
type WaitingGroup struct {
	// Stale: as WaitingNow.Stale, for this row read alone.
	Stale           bool      `json:"stale,omitempty"`
	Repo            string    `json:"repo"`
	Labels          []string  `json:"labels"`
	Jobs            int       `json:"jobs"`
	OldestCreatedAt time.Time `json:"oldest_created_at"`
	LongestWaitS    *int64    `json:"longest_wait_s"` // as OpenTotals.LongestWaitS
	Hosted          bool      `json:"hosted"`         // GitHub-hosted labels: no fleet runner takes it
	// Online runners that can take it and how many are busy; those that only
	// might (matching org runners whose group access is not verified, and
	// PossibleLabelsUnknown whose labels are not known) and how many of those
	// are busy.
	Eligible                  int `json:"eligible"`
	EligibleBusy              int `json:"eligible_busy"`
	Possible                  int `json:"possible"`
	PossibleBusy              int `json:"possible_busy"`
	PossibleLabelsUnknown     int `json:"possible_labels_unknown,omitempty"`
	PossibleLabelsUnknownBusy int `json:"possible_labels_unknown_busy,omitempty"`
	// EligibleOutside (WaitingNow.scoped only): online runners the runner
	// filter leaves out that can take it.
	EligibleOutside int `json:"eligible_outside,omitempty"`
	// Outside (WaitingNow.scoped only, then on every group): what else the runner
	// filter leaves out. Absent from an older server: not known, never none.
	Outside *WaitingOutside `json:"outside,omitempty"`
	// EligibleNoAgent: runners without an agent that can take it, not in
	// Eligible; EligibleBusyNoAgent of them are busy. Cause counts both.
	EligibleNoAgent     int `json:"eligible_no_agent,omitempty"`
	EligibleBusyNoAgent int `json:"eligible_busy_no_agent,omitempty"`
	NoAgentRead
	// Why they wait (SPEC.md §7 "Waiting jobs"). Ask: what the labels ask
	// for. Cause: one Waiting* code. Matching: per machine, the online
	// runners that can take them and whether that machine is under
	// pressure. Idle: every idle runner that can't take them, grouped by
	// reason and by what it is. Absent for a hosted or unlabelled group.
	Ask *WaitingAsk `json:"ask,omitempty"`
	// ReservedPossible: the runners that only might (Possible) with a reserved
	// label, busy or not, per machine; a flag like WaitingMachine.reserved.
	ReservedPossible []WaitingReserved `json:"reserved_possible,omitempty"`
	Cause            string            `json:"cause,omitempty"`
	Matching         []WaitingMachine  `json:"matching,omitempty"`
	// PossibleMatching: per machine, the online runners that only might
	// (Possible) and how many are busy.
	PossibleMatching []WaitingMachine `json:"possible_matching,omitempty"`
	Idle             []WaitingIdle    `json:"idle,omitempty"`
	// Consent: idle online machines that could host runners for this group
	// (platform fits, no reserved runner, not under pressure, under the
	// managed-runner limit) but don't take runner orders for its repo and
	// role yet, with the on-machine command that would allow them.
	Consent []WaitingConsent `json:"consent,omitempty"`
}

// Consent reasons (WaitingConsent.reason).
const (
	ConsentProvisionOff = "provision_off"    // the machine takes no runner orders
	ConsentRepo         = "repo_not_allowed" // it takes orders, not for this repo
	ConsentRole         = "role_not_allowed" // for this repo, not with this role
	// ConsentRolesFull: it would need this role, but already lists the
	// maximum of 8 roles for the repo; no command.
	ConsentRolesFull = "roles_full"
)

// WaitingConsent is one machine that could host the group's runners once
// a person at the machine allows it.
type WaitingConsent struct {
	MachineID string `json:"machine_id"`
	Machine   string `json:"machine"`
	Reason    string `json:"reason"`  // Consent*
	Role      string `json:"role"`    // an explicit size-s or size-m requested by the waiting jobs
	Command   string `json:"command"` // sudo agentsmith agent provision allow OWNER/REPO --labels …
}

// Waiting causes (WaitingGroup.cause), one per group.
const (
	WaitingHosted   = "hosted"         // GitHub-hosted labels: no fleet runner takes it
	WaitingNoLabels = "labels_unknown" // it names no labels, so what it asks for is unknown (it may name a runner group, #495)
	WaitingNoMatch  = "no_match"       // no online runner matches
	WaitingOrgOnly  = "org_only"       // only org runners match, their group access not verified (some runners' labels may be unknown too)
	// WaitingRunnerLabels: no online runner is known to match, and the labels
	// of some that serve the repo are not known. Not WaitingNoLabels, which is
	// about the job's own labels.
	WaitingRunnerLabels = "runner_labels_unknown"
	WaitingIdleMatch    = "idle_match" // a matching runner is idle: GitHub should start one soon
	WaitingBusy         = "busy"       // every matching runner is busy
	WaitingSaturated    = "saturated"  // every matching runner is busy and a machine of theirs is under pressure
)

// Machine pressure codes (WaitingMachine.pressure, MachineWaiting.pressure).
const (
	PressureDisk   = "disk_full"   // disk at or above 90%
	PressureMemory = "memory_swap" // short of memory by the evidence of AlertMemoryPressure, now; the name is from before #657
	PressureLoad   = "load_high"   // 5-minute load above 100% of its cores
)

// WaitingAsk is what a waiting group's labels ask for, in GitHub's label
// words: os ("macOS", "Linux", "Windows") and arch ("X64", "ARM64", "ARM"),
// "" when the labels name none, and the labels beyond self-hosted, OS and
// arch.
type WaitingAsk struct {
	OS     string   `json:"os,omitempty"`
	Arch   string   `json:"arch,omitempty"`
	Labels []string `json:"labels"`
}

// WaitingMachine is one machine with online runners that match a waiting
// group, and its latest pressure.
type WaitingMachine struct {
	// NoAgent: not a machine but the runners without an agent, as one entry;
	// MachineID and Machine are empty and nothing is known of their load.
	NoAgent   bool     `json:"no_agent,omitempty"`
	MachineID string   `json:"machine_id"`
	Machine   string   `json:"machine"`
	Runners   int      `json:"runners"`
	Busy      int      `json:"busy"`
	Pressure  []string `json:"pressure"` // Pressure* codes; empty when none
	// Reserved: of Runners, those with a reserved label (release-only).
	// GitHub gives them these jobs too; a flag, never a change to counts or
	// cause. ReservedLabels names the labels.
	Reserved       int      `json:"reserved,omitempty"`
	ReservedLabels []string `json:"reserved_labels,omitempty"`
	// LabelsUnknown: of Runners in possible_matching, those there for their
	// unknown labels.
	LabelsUnknown int      `json:"labels_unknown,omitempty"`
	DiskPct       *float64 `json:"disk_pct,omitempty"`   // the fullest disk
	DiskMount     string   `json:"disk_mount,omitempty"` // its mount; absent from an older agent
	MemPct        *float64 `json:"mem_pct,omitempty"`
	SwapUsed      *uint64  `json:"swap_used,omitempty"` // bytes
	LoadPct       *float64 `json:"load_pct,omitempty"`  // 5-minute load ÷ cores × 100
}

// WaitingReserved is a machine's runners with a reserved label that only
// might take the jobs: matching org runners, and LabelsUnknown whose labels
// are not known but whose jobs prove the reserved one.
type WaitingReserved struct {
	MachineID     string   `json:"machine_id"`
	Machine       string   `json:"machine"`
	Runners       int      `json:"runners"`
	LabelsUnknown int      `json:"labels_unknown,omitempty"` // of Runners
	Labels        []string `json:"labels"`
}

// WaitingIdle is idle runners that can't take a waiting group, or for
// org_runner (group access not verified) and labels_unknown (their labels are
// not known) only might, by reason
// (routing Why* codes other than can_take: other_repo, wrong_platform,
// missing_labels, release_only, org_runner, labels_unknown) and what they are: OS and arch
// (a known label word, else ""),
// with the repo or org they are registered to (other_repo), the labels
// they lack (missing_labels) or their reserved label (release_only, or a
// proven one with labels_unknown). Lacks, for every reason but missing_labels:
// the group's labels that each of these runners is known to lack; absent when
// there is none, as when the labels of one of them are not known.
type WaitingIdle struct {
	Reason        string   `json:"reason"`
	Runners       int      `json:"runners"`
	OS            string   `json:"os"`
	Arch          string   `json:"arch"`
	Scope         string   `json:"scope,omitempty"`
	Missing       []string `json:"missing,omitempty"`
	Lacks         []string `json:"lacks,omitempty"`
	ReservedLabel string   `json:"reserved_label,omitempty"`
}

// MachineWaiting is Machine.waiting: the machine's part in the jobs waiting
// now. Match counts its online runners that can take a waiting group (and
// of those, busy), with its pressure; Idle its idle runners that can take
// none, grouped as in WaitingGroup.idle against the oldest waiting group
// each is registered for (else the oldest).
type MachineWaiting struct {
	// Stale and AsOf: as WaitingNow's, whose jobs these are.
	Stale        bool       `json:"stale,omitempty"`
	AsOf         *time.Time `json:"as_of,omitempty"`
	MatchRunners int        `json:"match_runners"`
	MatchBusy    int        `json:"match_busy"`
	// PossibleRunners: runners that only might take some group's jobs,
	// PossibleBusy of them busy, PossibleLabelsUnknown for their unknown
	// labels. Omitted when 0.
	PossibleRunners       int           `json:"possible_runners,omitempty"`
	PossibleLabelsUnknown int           `json:"possible_labels_unknown,omitempty"`
	PossibleBusy          int           `json:"possible_busy,omitempty"`
	Pressure              []string      `json:"pressure"`
	Idle                  []WaitingIdle `json:"idle"`
}

// Machine alert kinds (MachineAlert.kind), the same codes as MCP
// what_needs_attention.
const (
	AlertDiskFull       = "disk_full"       // agent-reported disk ≥ 90% (critical ≥ 95%)
	AlertMemoryPressure = "memory_pressure" // agent-reported memory stalls or pressure level (without either: ≥ 90% with ≥ 1 GiB swap), sustained
	AlertJobsSlow       = "jobs_slow"       // job p50 on this machine over 2× its 7-day baseline (GitHub job data)
)

// Machine alert hints (MachineAlert.hint): what to do, one per kind.
const (
	HintDiskFull       = "Free space or clear runner work dirs."
	HintMemoryPressure = "Run fewer runners or add memory."
	HintJobsSlow       = "Check disk, swap and load on this machine."
)

// MachineAlert is one machine problem (SPEC.md §6 "Machine pressure").
// Disk and memory alerts come only from a sample newer than the offline
// threshold: an offline machine has only its offline row.
// Severity is "warning" or "critical". Disk and memory numbers are
// agent-reported; the jobs_slow numbers come from GitHub's job records.
type MachineAlert struct {
	Kind      string     `json:"kind"`
	Severity  string     `json:"severity"`
	MachineID string     `json:"machine_id"`
	Machine   string     `json:"machine"`
	Since     *time.Time `json:"since,omitempty"`
	// LastAt: the sample the disk or memory alert rests on; a duration is
	// Since to LastAt, never to now.
	LastAt *time.Time `json:"last_at,omitempty"`
	// The fullest disk; DiskMount is absent when an older agent named none.
	DiskPct   *float64 `json:"disk_pct,omitempty"`
	DiskMount string   `json:"disk_mount,omitempty"`
	DiskFree  *uint64  `json:"disk_free,omitempty"` // bytes
	MemPct    *float64 `json:"mem_pct,omitempty"`
	SwapUsed  *uint64  `json:"swap_used,omitempty"` // bytes
	// What memory_pressure rests on: the share of the last minute in which
	// tasks waited for memory (Linux), or a MemLevel* (macOS). Neither: memory
	// full with swap in use.
	MemStallPct *float64 `json:"mem_stall_pct,omitempty"`
	MemLevel    *int     `json:"mem_level,omitempty"`
	// jobs_slow: p50 job duration in the last 6 h and in the 7 days
	// before, the job counts, and p50 ÷ baseline.
	P50S         *float64 `json:"p50_s,omitempty"`
	BaselineP50S *float64 `json:"baseline_p50_s,omitempty"`
	Jobs         int      `json:"jobs,omitempty"`
	BaselineJobs int      `json:"baseline_jobs,omitempty"`
	Factor       *float64 `json:"factor,omitempty"`
	Hint         string   `json:"hint"` // Hint* text
}

// SetupState is Overview.setup: the four Get started steps. Done is stored
// once all four were done or the admin dismissed the list; it never shows
// again after that.
type SetupState struct {
	GitHub  bool `json:"github"`  // GitHub connected
	Machine bool `json:"machine"` // a machine has ever heartbeated
	Runners bool `json:"runners"` // a runner for a watched repo is online, or Job
	Job     bool `json:"job"`     // a job ran on the fleet
	// ProvisionAllowed: some machine allows provisioning for a repo, so
	// "Add runners to a repo" can skip step 0.
	ProvisionAllowed bool `json:"provision_allowed"`
	Done             bool `json:"done"`
}

// Drift values (AgentInfo.Drift): the server's comparison of the agent's
// build version with its own (internal/version.Compare).
const (
	DriftCurrent   = "current"   // identical version strings
	DriftBehind    = "behind"    // agent older than the server
	DriftAhead     = "ahead"     // agent newer than the server
	DriftDifferent = "different" // same (major, minor, patch, n), different strings
	DriftUnknown   = "unknown"   // either string cannot be ordered
)

// AgentInfo is Machine.agent. Drift and Rejected are independent: a machine
// can be behind and refused at once.
type AgentInfo struct {
	Version         string          `json:"version"`          // same as host.agent_version
	ProtocolVersion int             `json:"protocol_version"` // 1 for legacy agents
	Drift           string          `json:"drift"`
	Rejected        *AgentRejection `json:"rejected,omitempty"` // only while the latest heartbeat attempt was refused
}

// AgentRejection describes a machine whose latest heartbeat got a 426.
type AgentRejection struct {
	Reason string    `json:"reason"`  // agent_too_old | agent_too_new
	Since  time.Time `json:"since"`   // first refusal of this run
	LastAt time.Time `json:"last_at"` // latest refusal
}

// AgentCounts is Overview.agents. One machine can be in two counts.
type AgentCounts struct {
	Behind   int `json:"behind"`
	Ahead    int `json:"ahead"`
	Rejected int `json:"rejected"`
}

// Release is GET /api/ui/release: what this server can hand to agents.
// UpgradeCommand is the installer line (built by the same function as the
// join command, no token) and is empty when no command applies.
// UpgradeCommandWindows is the elevated PowerShell line for a Windows
// machine (SPEC.md §3.6), empty when none applies.
type Release struct {
	Version               string   `json:"version"`
	ProtocolVersion       int      `json:"protocol_version"`
	ProtocolMin           int      `json:"protocol_min"`
	Dist                  string   `json:"dist"`
	Installer             string   `json:"installer"`
	Targets               []string `json:"targets"` // "linux/amd64", … with a verified file
	UpgradeCommand        string   `json:"upgrade_command,omitempty"`
	UpgradeCommandWindows string   `json:"upgrade_command_windows,omitempty"`
}

// RunnerMinutes is job minutes (completed − started) of the jobs created in
// a window that a runner picked up: on this fleet, and outside it (every
// other provider). Total = Fleet + Outside. OwnNoAgent is the part of
// Outside on the operator's own runners without an agent, so the
// operator's own share is (Fleet + OwnNoAgent) ÷ Total.
type RunnerMinutes struct {
	Fleet      float64 `json:"fleet"`
	Outside    float64 `json:"outside"`
	OwnNoAgent float64 `json:"own_no_agent"`
	Total      float64 `json:"total"`
}

// ProviderUsage is one Overview.providers entry.
type ProviderUsage struct {
	Provider string  `json:"provider"` // Provider*
	Name     string  `json:"name"`     // display name
	Jobs     int     `json:"jobs"`
	Minutes  float64 `json:"minutes"`
	// Runners names the runners with the most jobs, at most 5, and
	// RunnersMore counts the others: ProviderOwnNoAgent only.
	Runners     []string `json:"runners,omitempty"`
	RunnersMore int      `json:"runners_more,omitempty"`
}

// JobSummary's queue numbers are over the waits that ended in the window
// (store.Waits, SPEC.md §6 "Which waits count"): not a part of Count, which is
// the fleet jobs created in it. Its duration numbers are over the jobs of
// Count with a duration. Each group of numbers
// is null together when no job has one, never 0. P5 and P10 are the best
// cases (5% and 10% of the jobs were at or below them), P95 and P99 the
// worst; with a single job every percentile is that job's value.
type JobSummary struct {
	Count        int      `json:"count"`
	SuccessPct   *float64 `json:"success_pct"`
	Minutes      float64  `json:"minutes"`
	QueueP5S     *float64 `json:"queue_p5_s"`
	QueueP10S    *float64 `json:"queue_p10_s"`
	QueueP50S    *float64 `json:"queue_p50_s"`
	QueueP95S    *float64 `json:"queue_p95_s"`
	QueueP99S    *float64 `json:"queue_p99_s"`
	QueueMeanS   *float64 `json:"queue_mean_s"`
	DurationP5S  *float64 `json:"duration_p5_s"`
	DurationP10S *float64 `json:"duration_p10_s"`
	DurationP50S *float64 `json:"duration_p50_s"`
	DurationP95S *float64 `json:"duration_p95_s"`
	DurationP99S *float64 `json:"duration_p99_s"`
	// DurationMeanS is the mean over the same jobs as the duration
	// percentiles; null when none has a duration, never 0.
	DurationMeanS *float64 `json:"duration_mean_s"`
	// CancelledWaiting counts the jobs among the queue times that were
	// cancelled before a runner took them. They are not in Count or Minutes.
	CancelledWaiting CancelledWaiting `json:"cancelled_waiting"`
	// QueueJobs is how many waits there are: the set behind every queue
	// number here. Jobs still waiting are not in it: Overview.Live.Waiting. QueueOver5m of them waited over 5 minutes, and
	// QueueOver5mPct is their share; null when QueueJobs is 0.
	QueueJobs      int      `json:"queue_jobs"`
	QueueOver5m    int      `json:"queue_over_5m"`
	QueueOver5mPct *float64 `json:"queue_over_5m_pct"`
	// DurationMaxS is the longest of the jobs with a duration; null with none.
	DurationMaxS *float64 `json:"duration_max_s"`
	// DurationJobs is how many jobs of Count have a duration: the set behind
	// every duration number here.
	DurationJobs int `json:"duration_jobs"`
	// Of Count: Failed ended as a failure or timed out (what SuccessPct counts
	// against success), Cancelled was cancelled on its runner. Jobs cancelled
	// before one took them are in neither: CancelledWaiting.
	Failed    int `json:"failed"`
	Cancelled int `json:"cancelled"`
}

// QueueTimePt counts the queue tile's waits by end time and fleet starts
// by start time. Percentiles need at least 3, 20 and 100 waits respectively.
type QueueTimePt struct {
	T           time.Time `json:"t"`
	N           int       `json:"n"`
	P50S        *float64  `json:"p50_s"`
	P95S        *float64  `json:"p95_s"`
	P99S        *float64  `json:"p99_s"`
	JobsStarted int       `json:"jobs_started"`
}

// QueueDay is one UTC day of Overview.queue_trend. N, P50S, P95S and P99S:
// the waits that ended that day (the Overview queue tile's set);
// the percentiles are null when N is 0, a gap, never 0. JobsStarted: the
// fleet jobs that started that day, whenever created. Partial: the day is
// cut by either end of the window or is today.
type QueueDay struct {
	Day         string   `json:"day"` // YYYY-MM-DD, UTC
	JobsStarted int      `json:"jobs_started"`
	N           int      `json:"n"`
	P50S        *float64 `json:"p50_s"`
	P95S        *float64 `json:"p95_s"`
	P99S        *float64 `json:"p99_s"`
	Over5m      int      `json:"over_5m"`     // of N, those that waited over 5 minutes
	Over5mPct   *float64 `json:"over_5m_pct"` // null when N is 0
	Partial     bool     `json:"partial,omitempty"`
}

// OverviewPt is one time bucket. BusyRunners and OnlineRunners are null
// without eligible runner readings. Zero means sampled and none.
type OverviewPt struct {
	T             time.Time `json:"t"`
	JobsStarted   int       `json:"jobs_started"`
	BusyRunners   *float64  `json:"busy_runners"`   // average; null without runner samples
	OnlineRunners *float64  `json:"online_runners"` // average; null without runner samples
	CPUPct        *float64  `json:"cpu_pct"`        // fleet average
	// OutsideBusyRunners is the average number of jobs running outside the
	// fleet (any provider but fleet), null without GitHub or before job history.
	OutsideBusyRunners *float64 `json:"outside_busy_runners"`
	// From queue samples (SPEC.md §6 "Waiting jobs"); all three are null
	// for a bucket no queue sample covers (before recording began, or while
	// GitHub was not syncing), never 0. WaitingJobs: most jobs waiting for
	// a runner at once. WaitingOldestS: the longest any had waited by then.
	// IdleCantTake: most idle runners at once that could take none of them.
	WaitingJobs    *int     `json:"waiting_jobs"`
	WaitingOldestS *float64 `json:"waiting_oldest_s"`
	IdleCantTake   *int     `json:"idle_cant_take"`
	// FromJobs is only on buckets that end before the kept measurements
	// begin, where every measured field above is null for good.
	FromJobs *OverviewFromJobs `json:"from_jobs,omitempty"`
}

// OverviewFromJobs is what the job records say about a bucket nothing
// measured (SPEC.md §6 "Rebuilt from job records"): an estimate, shown as
// one. How many runners were online can't be known. Each is null where that
// lane has measurements or there is no job history.
type OverviewFromJobs struct {
	BusyRunners    *float64 `json:"busy_runners"`     // average fleet jobs running at once
	WaitingJobs    *int     `json:"waiting_jobs"`     // most waiting at once, looked at once a minute
	WaitingOldestS *float64 `json:"waiting_oldest_s"` // the longest any had waited by then; null with none
}

type GitHubStatus struct {
	Configured    bool       `json:"configured"`
	WatchedRepos  int        `json:"watched_repos"`
	LastSuccessAt *time.Time `json:"last_success_at,omitempty"`
	// RecentSyncs is when the last successful syncs started, newest first
	// (LastSuccessAt), at most three: store.ConfirmedFrom counts them.
	RecentSyncs   []time.Time `json:"recent_syncs,omitempty"`
	NextRetryAt   *time.Time  `json:"next_retry_at,omitempty"`
	LastError     string      `json:"last_error,omitempty"`
	RateRemaining *int        `json:"rate_remaining,omitempty"`
	Source        string      `json:"source,omitempty"`     // app_token | app | poll_token: the credential in use
	Connection    string      `json:"connection,omitempty"` // GitHubConnection.State when an app connection exists
	// ConfirmPending: see GitHubConnection.ConfirmPending (Overview only).
	ConfirmPending bool `json:"confirm_pending,omitempty"`
	// PauseReason says why polling is paused until NextRetryAt (SPEC.md
	// §3.1 "Rate limits"); empty when it is not paused.
	PauseReason string `json:"pause_reason,omitempty"`
	// Stale: what is known of open jobs is not current (SPEC.md §3.1
	// "Current or last known"): polling is paused, GitHub is not connected,
	// or the last successful sync is older than its freshness mark. Open-job
	// numbers are then those of LastSuccessAt, or unknown without one; a
	// zero from them never means "none now". Computed on every read.
	Stale bool `json:"stale,omitempty"`
	// PollIntervalS and RequestsPerHour are the sync interval and the hourly
	// request cap in effect (Settings.GitHubSync says how they come about).
	PollIntervalS   int `json:"poll_interval_s,omitempty"`
	RequestsPerHour int `json:"requests_per_hour,omitempty"`
	// RequestsUsed is how much of its caps this server has used with Source.
	// Computed on every read, while RateRemaining and RequestsPerHour can be the
	// last sync's, so its caps are in it. Absent without a usable credential.
	RequestsUsed *GitHubRequests `json:"requests_used,omitempty"`
	// SlowedBy says why the next sync comes later than PollIntervalS, at
	// NextSyncAt: GitHubPauseReserve (GitHub's remaining count is falling) or
	// GitHubPauseBudget (the hourly cap). Not a pause: polling goes on.
	SlowedBy   string     `json:"slowed_by,omitempty"`
	NextSyncAt *time.Time `json:"next_sync_at,omitempty"`
	// CurrentUntil: the last successful cycle was slowed, and what it read
	// stays current until then: when the next one was due, plus a margin for
	// it to run, but never more than 15 minutes after LastSuccessAt
	// (store.SyncCurrentMax). A failed cycle or a pause clears it.
	CurrentUntil *time.Time `json:"current_until,omitempty"`
	// TokenSource is set when a GitHub App token source is configured.
	// Computed on every read.
	TokenSource *GitHubTokenSource `json:"token_source,omitempty"`
	// Queue is the state of the queue read (SPEC.md §3.1 "Queue read").
	// Computed on every read; absent until GitHub is configured.
	Queue *QueueRead `json:"queue,omitempty"`
	// ChecksRefused: GitHub doesn't let this credential read why a job was
	// cancelled, so whether it gave up on one isn't known (SPEC.md §3.10 "A job
	// that no runner took"). Never for a passing error; false again after the
	// first read that works. Computed on every read, for the dashboard.
	ChecksRefused bool `json:"checks_refused,omitempty"`
	// ChecksUnread, with ChecksRefused: the jobs of the last 24 hours that were
	// cancelled while they waited and couldn't be checked for that.
	ChecksUnread int `json:"checks_unread,omitempty"`
}

// GitHubRequests counts the server's own GitHub requests of the last 61 minutes
// (SPEC.md §3.1 "Own request budget"), sent with the credential that it syncs
// with. One that GitHub answered 304 is free and not in it. Nor is anything sent
// with another token, by this server or by other tools, even of the same login.
type GitHubRequests struct {
	// Sync is the full sync's, with discovery and all else that is not in Queue.
	// Discovery doesn't stop at SyncCap, so Sync can be above it.
	Sync    int `json:"sync"`
	SyncCap int `json:"sync_cap"`
	// Queue is the fast queue read's, with the scaler's checks. QueueCap is its
	// own cap, on top of the other.
	Queue    int `json:"queue"`
	QueueCap int `json:"queue_cap"`
}

// QueueRead says how old the waiting and running jobs are. They are read by
// the fast queue read at its own interval, and by every full sync.
type QueueRead struct {
	// IntervalS is the fast read's interval in effect.
	IntervalS int `json:"interval_s,omitempty"`
	// ReadAt is when the last read that succeeded began. No wait is measured
	// past it. Absent before the first one.
	ReadAt *time.Time `json:"read_at,omitempty"`
	// Failed: the last fast read that was tried failed, for LastError. A full
	// sync moves ReadAt but reads less, so only a fast read that succeeds
	// clears it. It is a word for people and decides nothing.
	Failed    bool   `json:"failed,omitempty"`
	LastError string `json:"last_error,omitempty"`
	// FailedSince is when the first of the fast reads that failed in a row began.
	FailedSince *time.Time `json:"failed_since,omitempty"`
	// IncompleteSince is when the first of the fast reads in a row began after
	// which jobs may have waited that nobody knew of (store.QueueHoldsStops),
	// never before the first full sync (NeverSynced). A failed read or a
	// pause does not end the row. A complete read, fast or full, does, and so do
	// 15 minutes beyond the interval without any read.
	IncompleteSince *time.Time `json:"incomplete_since,omitempty"`
	// PauseReason says why the fast read is not running, until PausedUntil:
	// GitHubPauseReserve (GitHub's remaining count is down to the fast read's
	// floor: 1,000 on a GitHub user's login, else 1,600), GitHubPauseRetry
	// (GitHub asked to wait) or GitHubPauseBudget (the fast read's own hourly
	// cap). The full sync has its own pause (GitHubStatus.PauseReason) and,
	// while it is not paused, still refreshes ReadAt.
	PauseReason string     `json:"pause_reason,omitempty"`
	PausedUntil *time.Time `json:"paused_until,omitempty"`
	// PausedSince is when the first of the fast reads in a row began that did
	// not run, or not to its end, because of a pause.
	PausedSince *time.Time `json:"paused_since,omitempty"`
	// Stale: there is no read, or ReadAt is older than 90 seconds
	// (store.QueueStaleAfter). Nothing acts on the waiting and running jobs
	// then: no machine is started or stopped. Computed on every read.
	Stale bool `json:"stale,omitempty"`
	// DisplayStale: the last fast read failed, or ReadAt is older than 3 minutes
	// (store.QueueDisplayStaleAfter). The page marks the waiting figures by
	// this one. Computed on every read.
	DisplayStale bool `json:"display_stale,omitempty"`
	// RunsUnread: open runs whose jobs were not read at the run's current
	// state, or over 90 seconds before ReadAt, or not created by GitHub yet
	// (store.RunWithoutJobs), so jobs may wait that nobody knows of. As of now, not of ReadAt:
	// any read of those runs, fast or full, lowers it.
	RunsUnread int `json:"runs_unread,omitempty"`
	// ListCapped: a watched repository's list of open runs is not known in
	// full: it was cut at the page limit, last read over 90 seconds before
	// ReadAt, or never read since the repository was added. Only the fast read
	// reads these lists.
	ListCapped bool `json:"list_capped,omitempty"`
	// NeverSynced: no full sync has succeeded yet with this credential. The
	// queue is then Stale however new ReadAt is, and RunsUnread says nothing.
	NeverSynced bool `json:"never_synced,omitempty"`
	// Oldest is the oldest read the queue rests on now: of a watched repository's
	// list, or of an open run's jobs. The server's own decisions use it
	// (store.QueueHoldsStops), and MCP gives it while they allow a stop
	// (store.QueueCompleteAsOf); nil: not known.
	Oldest *time.Time `json:"-"`
}

// NeverSynced is jobs_frozen_since when no GitHub sync has succeeded yet.
const NeverSynced = "never_synced"

// JobsFrozenSince is jobs_frozen_since, the first field of every reply built
// from job data: "" while the data is current, else the last successful sync
// (ISO 8601 UTC), or NeverSynced.
func (g GitHubStatus) JobsFrozenSince() string {
	switch {
	case !g.Stale:
		return ""
	case g.LastSuccessAt == nil:
		return NeverSynced
	}
	return g.LastSuccessAt.UTC().Format("2006-01-02T15:04:05Z")
}

// JobList is GET /api/ui/jobs: List[Job] with the sync state its open jobs
// are as current as.
type JobList struct {
	// JobsFrozenSince: GitHubStatus.JobsFrozenSince; first, absent while current.
	JobsFrozenSince string `json:"jobs_frozen_since,omitempty"`
	List[Job]
	GitHub GitHubStatus `json:"github"`
}

// JobDetail is GET /api/ui/jobs/{id}: one stored job, with what its run says
// about who started it, and the sync state an open job is as current as.
type JobDetail struct {
	// JobsFrozenSince: GitHubStatus.JobsFrozenSince; first, absent while current.
	JobsFrozenSince string `json:"jobs_frozen_since,omitempty"`
	Job
	// StartedBy is the login GitHub names for the run ("dependabot[bot]").
	// Of a re-run it is who started the run first. Absent when not known.
	StartedBy string `json:"started_by,omitempty"`
	// Fork: the run is a pull request from a fork. False when not known.
	Fork   bool         `json:"fork,omitempty"`
	GitHub GitHubStatus `json:"github"`
}

// GitHubSync is the Settings view of GitHubStatus. RetryPending includes
// both a queued manual retry and the cycle servicing it.
type GitHubSync struct {
	GitHubStatus
	RetryPending bool `json:"retry_pending,omitempty"`
}

// GitHubStatus.PauseReason values.
const (
	// GitHubPauseReserve: GitHub's own count of requests left for the
	// credential's identity is down to the reserve. Its limit is shared with
	// every other tool using that identity.
	GitHubPauseReserve = "github_reserve"
	// GitHubPauseBudget: AgentSmith's own hourly request budget is used up.
	GitHubPauseBudget = "budget"
	// GitHubPauseRetry: GitHub asked to wait (Retry-After or a secondary
	// rate limit).
	GitHubPauseRetry = "github_retry"
)

// LiveRunners is the agents' side of the Overview's live counts, so the page
// can tell when GitHub's running count (OpenTotals.Running) is behind it.
type LiveRunners struct {
	// Busy: busy runners registered to one of the selected repos; every busy
	// runner without a project filter, also one on a job of a repo that is not
	// watched, which Live never counts. A runner filter does not narrow it.
	Busy int `json:"busy"`
	// BusyMaybe: busy org runners that might be on a job of the selected
	// repos, those whose registration is not known, and those last seen busy
	// before their machine's scan of its runners failed.
	BusyMaybe int `json:"busy_maybe,omitempty"`
	// BusyDraining: busy runners of draining machines that are on a job of the
	// selected repos or might be, in neither count above. A runner filter does
	// not narrow it.
	BusyDraining int `json:"busy_draining"`
	// IdleMachines: of Machines.Online, those with a runner online and, over
	// all their runners, none busy and none of unknown state.
	IdleMachines int `json:"idle_machines"`
}

// Machine status values.
const (
	MachineOnline  = "online"
	MachineBusy    = "busy"
	MachineOffline = "offline"
)

type Machine struct {
	ID          string     `json:"id"`
	DisplayName string     `json:"display_name"`
	Host        Host       `json:"host"`
	Status      string     `json:"status"`
	CreatedAt   time.Time  `json:"created_at"`
	LastSeenAt  *time.Time `json:"last_seen_at"`
	Latest      *Sample    `json:"latest"`
	// Stopped is set on an offline machine marked as stopped on purpose.
	Stopped *MachineStop `json:"stopped,omitempty"`
	Runners Counts       `json:"runners"`
	// IdleCantTake: this machine's idle runners that can take none of the
	// jobs waiting now (WaitingNow.IdleCantTake, reserved ones left out:
	// they are in Runners.Reserved).
	IdleCantTake int `json:"idle_cant_take,omitempty"`
	// ReservedLabels: the labels that make this machine's online runners
	// reserved (Runners.reserved), distinct and sorted.
	ReservedLabels []string `json:"reserved_labels,omitempty"`
	// Waiting: its part in the jobs waiting now (SPEC.md §7 "Waiting
	// jobs"); absent when nothing self-hosted waits or it is offline.
	Waiting *MachineWaiting `json:"waiting,omitempty"`
	// Alerts: this machine's MachineAlerts (SPEC.md §6 "Machine pressure").
	Alerts         []MachineAlert `json:"alerts,omitempty"`
	UtilizationPct *float64       `json:"utilization_pct"` // last 24 h
	Agent          AgentInfo      `json:"agent"`           // version, protocol, drift and refusal (§9.1)
	// Drain is absent while the machine serves (SPEC.md §3.4). Returning is
	// an undrain the agent has not reported yet.
	Drain     *MachineDrain `json:"drain,omitempty"`
	Returning bool          `json:"returning,omitempty"`
	// RunnerOrders: whether the machine takes runner orders from the
	// dashboard (SPEC.md §3.5), from its last heartbeat, with the on-machine
	// command that allows them and the ones that undo it (SPEC.md §7).
	RunnerOrders *RunnerOrders `json:"runner_orders,omitempty"`
	// ServesFilter is set only with a project filter (SPEC §7.1): whether
	// the machine serves one of the selected repos.
	ServesFilter *bool `json:"serves_filter,omitempty"`
	// Sparklines: hourly averages over the last 24 h, oldest first. SparkT[i]
	// is the start of the hour that CPUSpark[i], MemSpark[i] and DiskSpark[i]
	// average. Hours without samples are left out of every series, so there
	// are no nulls. MemSpark is empty when host.mem_total is unknown;
	// DiskSpark is empty when any sample in the window lacks a disk total.
	SparkT    []time.Time `json:"spark_t"`
	CPUSpark  []float64   `json:"cpu_spark"`
	MemSpark  []float64   `json:"mem_spark"`
	DiskSpark []float64   `json:"disk_spark"`
}

// MachineStop.By: who marked the machine.
const (
	StoppedByUser    = "user"
	StoppedByRunners = "runners" // every runner it reported is stopped or held
	StoppedByScaler  = "scaler"
)

// MachineStop is a machine's mark as stopped on purpose (SPEC.md §3.2). Any
// accepted heartbeat ends it.
type MachineStop struct {
	At time.Time `json:"at"`
	By string    `json:"by"`
}

// RunnerOrders states (RunnerOrders.State).
const (
	RunnerOrdersOn     = "on"      // the root-owned allowlist names repos
	RunnerOrdersOff    = "off"     // no allowlist: the machine takes no orders
	RunnerOrdersRoot   = "root"    // the agent runs as root: it only watches runners
	RunnerOrdersTooOld = "too_old" // the agent predates runner orders or role labels
	// RunnerOrdersUnsupported: AgentSmith can't create runners on this
	// machine's OS yet (Windows, SPEC.md §3.6). Allow is empty and there is
	// no allow or deny command, whatever the agent advertised.
	RunnerOrdersUnsupported = "unsupported"
)

// RunnerOrders is a machine's consent to runner orders (Machine.runner_orders).
// The consent stays an on-machine root command; the dashboard only shows it.
type RunnerOrders struct {
	AdmissionClosed string   `json:"admission_closed,omitempty"`
	Degraded        []string `json:"degraded,omitempty"`
	State           string   `json:"state"` // RunnerOrders*
	// Allow: the allowlist entries and the role labels each accepts.
	Allow []RunnerOrderEntry `json:"allow"`
	// AllowCommand: sudo agentsmith agent provision allow OWNER/REPO
	// --labels <size>, always the repo form. Repo is the repo it names, ""
	// when there is no natural repo. Only watch-only machines can get the
	// OWNER/REPO template in the UI; enabled machines with no natural repo
	// have no suggested command. <size> stands in
	// for a size the owner chooses. A concrete suggestion uses only size-s
	// or size-m. Existing allowlists with other roles are shown under Allow
	// and edited on the machine without a suggested command.
	AllowCommand string `json:"allow_command"`
	Repo         string `json:"repo,omitempty"`
	// DenyCommands undo it: one provision deny per allowlist entry.
	DenyCommands []string `json:"deny_commands,omitempty"`
	// Invalid: the machine reported an allowlist entry or role that fails
	// the checks; the UI shows "machine reported an invalid entry" and no
	// command built from it.
	Invalid bool `json:"invalid,omitempty"`
	// Role: the role the allow command adds, "" with <size>. When jobs
	// wait that this idle machine could host with the requested size, the
	// command, repo and role are the waiting
	// group's consent suggestion (WaitingConsent), so the Machines tip and
	// the Overview row say the same.
	Role string `json:"role,omitempty"`
	// RolesFull: that suggestion would need a 9th role for the repo: no
	// command, "already has the maximum of 8 roles for this repo".
	RolesFull bool `json:"roles_full,omitempty"`
}

// RunnerOrderEntry is one allowlist entry ("owner/repo" or "owner").
type RunnerOrderEntry struct {
	Entry string   `json:"entry"`
	Roles []string `json:"roles"`
}

type MachinePatch struct {
	DisplayName string `json:"display_name"`
	// Password: when machines are really started or stopped and the new name
	// gives this one a price or a lower one (SPEC.md §3.9).
	Password string `json:"password,omitempty"`
}

// Drain ends (DrainRequest.Until, MachineDrain.Until).
const (
	UntilReboot  = "reboot"
	UntilUndrain = "undrain"
)

// DrainRequest is the body of PUT /api/ui/machines/{id}/drain. It starts a
// drain, changes Until of the current one, or issues a new rev after a local
// undrain.
type DrainRequest struct {
	Until string `json:"until"` // UntilReboot | UntilUndrain; required
}

// MachineRevoke is the body of POST /api/ui/machines/{id}/revoke.
type MachineRevoke struct {
	Force bool `json:"force,omitempty"` // revoke a machine that is not drained
}

// Machine drain states (MachineDrain.State, DrainSummary.State).
const (
	DrainPending    = "pending"
	DrainDraining   = "draining"
	DrainIdle       = "idle"
	DrainDrained    = "drained" // the only state shown as safe to reboot
	DrainOverridden = "overridden"
)

// Drain reasons (MachineDrain.Reason).
const (
	ReasonOffline     = "offline"      // pending: the machine is offline
	ReasonUnsupported = "unsupported"  // pending: a legacy agent is online
	ReasonWaiting     = "waiting"      // pending: a capable agent has not applied it yet
	ReasonGitHubJob   = "github_job"   // draining: only GitHub's view holds it back
	ReasonListening   = "listening"    // idle: a runner still listens
	ReasonWrapper     = "wrapper"      // idle: a wrapper or launcher still runs
	ReasonLauncher    = "launcher"     // idle: a launcher of no known runner still runs
	ReasonQuiet       = "quiet"        // idle: the quiet minute is not over
	ReasonLimitedView = "limited_view" // idle: other users' processes are not visible
	ReasonRebooted    = "rebooted"     // drained: a new boot without 30 s of silence
)

// MachineDrain is Machine.Drain.
type MachineDrain struct {
	State            string        `json:"state"`
	Reason           string        `json:"reason,omitempty"`
	Until            string        `json:"until"`
	Rev              int64         `json:"rev"`
	RequestedAt      time.Time     `json:"requested_at"`
	RequestedBy      string        `json:"requested_by"`          // "dashboard" | "cli" | "mcp:<token id>"
	ReportedAt       *time.Time    `json:"reported_at,omitempty"` // the report this state rests on
	DrainedAt        *time.Time    `json:"drained_at,omitempty"`  // when it last became drained
	Stale            bool          `json:"stale,omitempty"`       // last known; never safe
	Runners          []DrainRunner `json:"runners"`               // every runner of the machine, and every stop of this drain
	JobsStartedSince int           `json:"jobs_started_since"`    // jobs GitHub shows starting here after the request
	// ObservedJobs counts runners the agent only watches that are running a
	// job. They never hold a drain back (#122), but while any is busy a
	// reboot would interrupt it, so drained is not "safe to reboot".
	ObservedJobs int `json:"observed_jobs,omitempty"`
}

// DrainRunner is one runner of a machine with a drain, or one stop of the
// drain whose runner is gone.
type DrainRunner struct {
	RootHash    string     `json:"root_hash"`
	Name        string     `json:"name,omitempty"`
	Managed     bool       `json:"managed"`
	State       string     `json:"state"`                  // Runner* drain states
	SignalledAt *time.Time `json:"signalled_at,omitempty"` // time of the stop reservation
	Interrupted bool       `json:"interrupted,omitempty"`  // possible interruption: check Jobs
	// TimeUncertain: the agent's clock was corrected around the stop, so
	// SignalledAt is not reliable. The stop and Interrupted still are.
	TimeUncertain bool  `json:"time_uncertain,omitempty"`
	Jobs          []Job `json:"jobs,omitempty"` // in progress now, or within 30 s of SignalledAt
}

// DrainSummary is one entry of Overview.Draining.
type DrainSummary struct {
	MachineID   string     `json:"machine_id"`
	MachineName string     `json:"machine_name"`
	State       string     `json:"state"`
	Reason      string     `json:"reason,omitempty"`
	Until       string     `json:"until"`
	Stale       bool       `json:"stale,omitempty"`
	ReportedAt  *time.Time `json:"reported_at,omitempty"`
	Waiting     int        `json:"waiting"`   // runners in state job, stopping, stuck or uncertain
	Listening   int        `json:"listening"` // runners in state listening or wrapper
	// ObservedJobs: see MachineDrain.ObservedJobs.
	ObservedJobs int `json:"observed_jobs,omitempty"`
}

type MachineDetail struct {
	Machine
	Window     string          `json:"window"`
	Series     []SamplePt      `json:"series"`
	RunnerList []Runner        `json:"runner_list"`
	RecentJobs []Job           `json:"recent_jobs"`
	JobStats   MachineJobStats `json:"job_stats"`
	// Recent actions are independent of the sample window.
	MachineTiming []MachineTiming `json:"machine_timing,omitempty"`
}

// MachineJobStats covers attributed jobs that started in the selected window.
// Only jobs with a valid completed duration contribute to the duration statistics.
type MachineJobStats struct {
	Started       int      `json:"started"`
	Timed         int      `json:"timed"`
	DurationMeanS *float64 `json:"duration_mean_s"`
	DurationP50S  *float64 `json:"duration_p50_s"`
	DurationP95S  *float64 `json:"duration_p95_s"`
	DurationP99S  *float64 `json:"duration_p99_s"`
}

// SamplePt is one bucket of machine stats (averages unless noted).
type SamplePt struct {
	T         time.Time `json:"t"`
	CPUPct    float64   `json:"cpu_pct"`
	CPUMaxPct float64   `json:"cpu_max_pct"` // the busiest second; from an older agent, the busiest 10 s average
	// CPUSaturatedPct is the share of time at api.CPUSaturatedPct or more,
	// null when no sample in the bucket has CPUStats.
	CPUSaturatedPct *float64 `json:"cpu_saturated_pct"`
	Samples         int      `json:"samples"` // in the bucket: its weight in an average over buckets
	MemPct          float64  `json:"mem_pct"`
	Load1           *float64 `json:"load1"` // null when no sample in the bucket has a load (Windows)
	BusyRunners     float64  `json:"busy_runners"`
	// Pressure, null when no sample in the bucket has the value: averages of
	// the stall shares and swap rates, the highest of the two levels.
	PSICPUPct  *float64 `json:"psi_cpu_pct"`
	PSIMemPct  *float64 `json:"psi_mem_pct"`
	PSIIOPct   *float64 `json:"psi_io_pct"`
	SwapInBps  *float64 `json:"swap_in_bps"`
	SwapOutBps *float64 `json:"swap_out_bps"`
	MemLevel   *int     `json:"mem_level"`
	Thermal    *int     `json:"thermal"`
}

// Runner is a RunnerState plus what the server knows.
type Runner struct {
	RunnerState
	MachineID    string   `json:"machine_id"`
	GitHubLabels []string `json:"github_labels,omitempty"` // from GitHub's runner list or its runner group's membership, when permitted
	// GitHubScope is where GitHub has the runner registered (an org), set
	// only when the agent's Scope says otherwise: everything else goes by
	// GitHubScope (SPEC.md §3.5 "Where a runner is registered").
	GitHubScope string `json:"github_scope,omitempty"`
	// LabelsUnknown says why its labels could not be read (Labels*), and
	// ProvenLabels are those its past jobs prove. Both empty when known.
	LabelsUnknown string    `json:"labels_unknown,omitempty"`
	ProvenLabels  []string  `json:"proven_labels,omitempty"`
	GitHubStatus  string    `json:"github_status,omitempty"` // "online" / "offline" per GitHub
	LastSeenAt    time.Time `json:"last_seen_at,omitzero"`   // left out when from before the server's clock was set back
}

// RanOn values.
const (
	RanOnFleet  = "fleet"  // attributed to a machine with an agent
	RanOnHosted = "hosted" // GitHub-hosted runner
	// RanOnOwnNoAgent: a self-hosted runner of the operator's that no agent
	// reports. Set when jobs are read, with ProviderOwnNoAgent; the database
	// keeps such a job as RanOnOther.
	RanOnOwnNoAgent = "own-no-agent"
	RanOnOther      = "other" // a third-party service, or a runner nobody can name
)

// Provider values (Job.provider): who supplied the runner, classified per
// job from its labels, runner name and runner group (SPEC.md §3.1.1).
const (
	ProviderFleet        = "fleet"         // ran_on = fleet
	ProviderOwnNoAgent   = "own-no-agent"  // the operator's self-hosted runners without an agent
	ProviderGitHub       = "github"        // GitHub's standard hosted runners
	ProviderGitHubLarger = "github-larger" // GitHub larger hosted runners
	ProviderBlacksmith   = "blacksmith"
	ProviderDepot        = "depot"
	ProviderNamespace    = "namespace"
	ProviderWarpBuild    = "warpbuild"
	ProviderBuildJet     = "buildjet"
	ProviderUbicloud     = "ubicloud"
	ProviderOther        = "other" // can't be identified
	// ProviderCustomPrefix starts the provider of a user-defined rule whose
	// name is not a built-in one: "custom:<name>".
	ProviderCustomPrefix = "custom:"
)

// Job mirrors a GitHub workflow job plus attribution. Status and Conclusion
// use GitHub's values.
type Job struct {
	ID          int64      `json:"id"`
	RunID       int64      `json:"run_id"`
	RunAttempt  int        `json:"run_attempt,omitempty"`
	Repo        string     `json:"repo"`
	Workflow    string     `json:"workflow"`
	Name        string     `json:"name"`
	Branch      string     `json:"branch,omitempty"`
	Event       string     `json:"event,omitempty"`
	HeadSHA     string     `json:"head_sha,omitempty"`
	Status      string     `json:"status"`               // queued | in_progress | completed | waiting | pending | requested
	Conclusion  string     `json:"conclusion,omitempty"` // success | failure | cancelled | skipped | timed_out | …
	CreatedAt   time.Time  `json:"created_at"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
	QueueS      *float64   `json:"queue_s"`    // started_at − WaitsSince; cancelled and NeverStarted: completed_at − WaitsSince; null on any other NeverStarted
	DurationS   *float64   `json:"duration_s"` // completed_at − started_at; null when NeverStarted
	RunnerID    *int64     `json:"runner_id"`
	RunnerName  string     `json:"runner_name,omitempty"`
	RunnerGroup string     `json:"runner_group,omitempty"`
	RanOn       string     `json:"ran_on,omitempty"`   // RanOn*; empty until a runner picked it up
	Provider    string     `json:"provider,omitempty"` // Provider*; empty until a runner picked it up
	MachineID   string     `json:"machine_id,omitempty"`
	MachineName string     `json:"machine_name,omitempty"`
	Labels      []string   `json:"labels,omitempty"`
	HTMLURL     string     `json:"html_url,omitempty"`
	// Unconfirmed marks an open job (not completed) whose state GitHub has
	// not confirmed within the last three syncs (store.ConfirmedFrom), or
	// while GitHub is not syncing: it may have finished. Also one whose run has
	// finished and whose own end is not read yet (SPEC.md §3.1 "Unconfirmed
	// jobs").
	// ConfirmedAt is when the poller last read it, absent if never.
	Unconfirmed bool       `json:"unconfirmed,omitempty"`
	ConfirmedAt *time.Time `json:"confirmed_at,omitempty"`
	// ReleasedAt is when a read saw it let go by an approval or
	// its concurrency group. Its wait for a runner began then, not at CreatedAt
	// (SPEC.md §3.1 "Released"). Absent when it was not held, or not seen held.
	ReleasedAt *time.Time `json:"released_at,omitempty"`
	// LastKnown marks an unconfirmed job that counted as open at the last
	// successful sync, while no sync is current (GitHubStatus.stale): it
	// counts in the outdated numbers, which are said with their time.
	LastKnown bool `json:"last_known,omitempty"`
	// ProbablyFinishedAt is when the job's runner went idle after the job
	// started, by its agent, while GitHub still shows the job in progress
	// (SPEC.md §3.1 "Probably finished"). Status stays GitHub's; the job
	// counts as neither running nor last known. Absent without that evidence.
	ProbablyFinishedAt *time.Time `json:"probably_finished_at,omitempty"`
	// Copied marks a re-run copy: a finished job GitHub copied into a later
	// attempt of its run when the run was re-run. It keeps the original's
	// runner and times, so it is a later attempt that started before it was
	// created (run_attempt > 1 AND started_at < created_at), and it never ran
	// again. Copies are listed but left out of every statistic, like skipped
	// jobs (SPEC.md §6 "Re-run copies").
	Copied bool `json:"copied,omitempty"`
	// Usage is what the job used on its runner; absent when not measured
	// (SPEC.md §3.3 "Usage per job").
	Usage *JobUsageStats `json:"usage,omitempty"`
}

// JobUsageStats is Job.usage. The interval is the runner's, on the server's
// clock: a few seconds around the job's own times.
type JobUsageStats struct {
	StartedAt time.Time `json:"started_at"`
	EndedAt   time.Time `json:"ended_at"`
	AvgCores  float64   `json:"avg_cores"` // cpu_s ÷ the interval
	UsageNumbers
}

// Counted reports whether a job is in the statistics population: not
// skipped and not a re-run copy (SPEC.md §6). The store's countedJob is the
// same rule in SQL.
func (j Job) Counted() bool { return j.Conclusion != "skipped" && !j.Copied }

// WaitsSince is when the job began to wait for a runner: when it was let
// go, or created if it was not held (SPEC.md §3.1 "Released").
func (j Job) WaitsSince() time.Time {
	if j.ReleasedAt != nil {
		return *j.ReleasedAt
	}
	return j.CreatedAt
}

// NeverStarted reports whether a finished job never got a runner: completed,
// whatever its conclusion, with no runner id and no runner name. It did not
// run, though GitHub sends started_at = created_at for it: it has no start,
// no duration and no minutes. Only a cancelled one has a queue time, the whole
// time until the cancel (SPEC.md §6 "Jobs that never started"). The store's startedJob is
// the opposite in SQL.
func (j Job) NeverStarted() bool {
	return j.Status == "completed" && (j.RunnerID == nil || *j.RunnerID == 0) && j.RunnerName == ""
}

// CancelledWaiting counts jobs cancelled while they waited for a runner. They
// are in the queue times beside it, with their wait until the cancel. One is
// superseded when a newer run of the same branch, workflow and event replaced
// its run (SPEC.md §6 "Jobs that never started").
type CancelledWaiting struct {
	Count         int `json:"count"` // the sum of the two below
	Superseded    int `json:"superseded"`
	NotSuperseded int `json:"not_superseded"`
}

type RollupStats struct {
	Runs       int      `json:"runs"`
	Jobs       int      `json:"jobs"`
	SuccessPct *float64 `json:"success_pct"`
	P50S       *float64 `json:"p50_s"`
	P95S       *float64 `json:"p95_s"`
	Minutes    float64  `json:"minutes"`
	QueueP95S  *float64 `json:"queue_p95_s"`
}

// RepoRollup powers the Repos drill-down: repo → workflows → jobs.
type RepoRollup struct {
	Repo      string           `json:"repo"`
	Stats     RollupStats      `json:"stats"`
	Workflows []WorkflowRollup `json:"workflows"`
}

type WorkflowRollup struct {
	Workflow string      `json:"workflow"`
	Stats    RollupStats `json:"stats"`
	Jobs     []JobRollup `json:"jobs"`
}

type JobRollup struct {
	Name     string         `json:"name"`
	Stats    RollupStats    `json:"stats"`
	Machines []MachineShare `json:"machines"`
}

// MachineShare is how much of a job ran where. MachineID is set for fleet
// machines; MachineName is the display name, "GitHub-hosted", a provider's
// name or "other". Outside the fleet there is one share per provider.
type MachineShare struct {
	MachineID   string   `json:"machine_id,omitempty"`
	MachineName string   `json:"machine_name"`
	Provider    string   `json:"provider"` // Provider*
	Count       int      `json:"count"`
	P50S        *float64 `json:"p50_s"`
}

type Benchmarks struct {
	Window   string         `json:"window"`
	Repo     string         `json:"repo"`
	Workflow string         `json:"workflow"`
	Options  []BenchOption  `json:"options"`  // pairs with enough data, for the pickers
	Machines []MachineRef   `json:"machines"` // column order
	Rows     []BenchmarkRow `json:"rows"`
}

// MachineRef is a Benchmarks column: a fleet machine, or a runner group
// outside the fleet (SPEC.md §6 "Benchmark"): ID "provider:<provider>:<key>"
// with the key (runs-on labels, or a runner name) as DisplayName, or
// "provider:<provider>" with the provider's name when there is no key.
type MachineRef struct {
	ID           string `json:"id"`
	DisplayName  string `json:"display_name"`
	OS           string `json:"os,omitempty"`
	Provider     string `json:"provider,omitempty"`      // Provider*; set on Benchmarks columns
	ProviderName string `json:"provider_name,omitempty"` // the provider's display name; outside the fleet only
}

type BenchOption struct {
	Repo     string `json:"repo"`
	Workflow string `json:"workflow"`
	Jobs     int    `json:"jobs"`
}

type BenchmarkRow struct {
	Job            string                   `json:"job"`
	Cells          map[string]BenchmarkCell `json:"cells"`                     // keyed by machine id; machines with n < 3 are absent
	UnderThreshold map[string]int           `json:"under_threshold,omitempty"` // 1 or 2 timed successes; absent from both maps means 0
	Fastest        string                   `json:"fastest,omitempty"`         // machine id with the lowest p50
}

type BenchmarkCell struct {
	N          int      `json:"n"` // successful jobs with a valid duration
	P50S       float64  `json:"p50_s"`
	P90S       float64  `json:"p90_s"`
	QueueP50S  *float64 `json:"queue_p50_s"` // over every job in the cell with a queue time
	SuccessPct *float64 `json:"success_pct"` // over success + failure + timed_out on this machine
	Ratio      *float64 `json:"ratio"`       // p50 ÷ fastest p50; 1 for the fastest; null if that p50 is 0
}

// Capacity is an estimate (SPEC.md §6). Sample-based numbers use at most the
// last 7 days; Window echoes the effective window.
type Capacity struct {
	Window string `json:"window"` // as requested
	// EffectiveWindow is the span every number covers: Capacity is built
	// from machine samples, kept 7 days, so a longer window is answered for
	// its last 7 days and says so here ("7d"); else the window itself.
	EffectiveWindow    string         `json:"effective_window"`
	MergesPerDayTarget float64        `json:"merges_per_day_target"`
	Fleet              CapacityPool   `json:"fleet"`
	Pools              []CapacityPool `json:"pools"`                   // by OS
	WallWorkflow       string         `json:"wall_workflow,omitempty"` // busiest PR-triggered workflow
	WallP95S           *float64       `json:"wall_p95_s"`              // p95 wall time of one attempt of it
	QueueByLabels      []LabelQueue   `json:"queue_by_labels"`
	// JobsStarted: fleet jobs started in the window, fleet-wide even under a
	// project filter (queue_by_labels narrows; this doesn't), so the page
	// shows the same fleet sections whatever the filter selects.
	JobsStarted int    `json:"jobs_started"`
	Hints       []Hint `json:"hints"`
	// Repos is the project filter applied (SPEC §7.1), absent for all.
	// FleetWide lists the fields the filter doesn't narrow: everything but
	// queue_by_labels and project. Load, headroom and the hints always come
	// from all demand, so a filter never lowers the load or hides a warning.
	Repos     []string `json:"repos,omitempty"`
	FleetWide []string `json:"fleet_wide,omitempty"`
	// Project is the selected repos' own demand, set only with a filter.
	Project *CapacityProject `json:"project,omitempty"`
	// Demand is how many fleet jobs arrive and how long they hold a runner,
	// fleet-wide, over the effective window; absent when no fleet job
	// started in or ran during it, so jobs can be 0 (SPEC.md §6 "Job
	// demand").
	Demand *JobDemand `json:"demand,omitempty"`
	// For the pools' runners_no_agent.
	NoAgentRead
}

// JobDemand is Capacity.demand. Its population is fleet jobs (ran_on =
// fleet: a runner picked them up), counted (not skipped, not a re-run
// copy), that started. A job's size is its runner time, completed_at −
// started_at: no per-job CPU or memory is recorded. Jobs, per_hour,
// hour_of_week, duration, workflows and days count the jobs that started
// in the window; concurrency counts every job running in it (SPEC.md §6).
type JobDemand struct {
	Jobs    int           `json:"jobs"` // started in the window
	PerHour DemandPerHour `json:"per_hour"`
	// HourOfWeek[d][h]: jobs started in the full UTC hour of weekday d
	// (0 = Monday) and hour h; null where the window holds no full hour on
	// that slot (not 0, an hour with no job). The window is at most 7 days,
	// so a slot occurs at most once and a cell is one hour's count; were it
	// to span a slot more than once, the count would be averaged.
	HourOfWeek  [7][24]*float64   `json:"hour_of_week"`
	Concurrency DemandConcurrency `json:"concurrency"`
	Duration    DemandDuration    `json:"duration"`
	Workflows   []DemandWorkflow  `json:"workflows"` // top 8 (repo, workflow) by runner time
	Days        []DemandDay       `json:"days"`      // UTC dates, oldest first
}

// DemandPerHour: jobs started per full UTC hour of the window, empty hours
// included. All null when the window holds no full hour.
type DemandPerHour struct {
	P50   *float64   `json:"p50"`
	P90   *float64   `json:"p90"`
	Max   *int       `json:"max"`
	MaxAt *time.Time `json:"max_at"` // start of the first busiest hour; null when max is 0
}

// DemandConcurrency: fleet jobs running at the start of each minute of the
// window. A job runs over [started_at, stop): stop is completed_at; for an
// unconfirmed open job, confirmed_at (none: it never runs); a job GitHub no
// longer has (completed without completed_at, "gone") never runs; for a job
// still running, stop is just after the window's end, so it runs at its
// last minute.
// Jobs that started before the window count from its start.
type DemandConcurrency struct {
	P50 *float64 `json:"p50"`
	P90 *float64 `json:"p90"`
	P99 *float64 `json:"p99"`
	Max int      `json:"max"`
	// MinutesAt[n]: minutes with n jobs running, up to max; the last entry
	// holds DemandConcurrencyCap or more.
	MinutesAt []int `json:"minutes_at"`
}

// DemandConcurrencyCap is the last level of DemandConcurrency.MinutesAt.
const DemandConcurrencyCap = 64

// DemandDuration: runner time of completed jobs; running jobs are left out.
type DemandDuration struct {
	P50S    *float64         `json:"p50_s"`
	P90S    *float64         `json:"p90_s"`
	P99S    *float64         `json:"p99_s"`
	Buckets []DurationBucket `json:"buckets"`
}

// DurationBucket holds the jobs above the previous edge and at most LeS
// seconds (null: no upper edge), and their summed runner time.
type DurationBucket struct {
	LeS     *float64 `json:"le_s"`
	Jobs    int      `json:"jobs"`
	RunnerS float64  `json:"runner_s"`
}

// DemandDurationEdges are the DurationBucket upper edges, in seconds; a last
// bucket without an edge follows.
var DemandDurationEdges = []float64{60, 300, 600, 900, 1200, 1800, 3600}

type DemandWorkflow struct {
	Repo              string   `json:"repo"`
	Workflow          string   `json:"workflow"`
	Jobs              int      `json:"jobs"` // completed jobs
	RunnerHoursPerDay float64  `json:"runner_hours_per_day"`
	P50S              *float64 `json:"p50_s"`
	P90S              *float64 `json:"p90_s"`
	P99S              *float64 `json:"p99_s"`
}

// DemandDay: for each UTC date the window overlaps, jobs started on it and
// the runner time fleet jobs ran on it inside the window (by the
// DemandConcurrency rule: running jobs and jobs from before the window
// count), against the online runner-hours machine samples saw that date
// (null: no sample with runner counts covers it, drained-throughout samples
// cover nothing; 0: samples saw no runner online). Partial: the window
// covers only part of the date.
type DemandDay struct {
	Date        string   `json:"date"` // YYYY-MM-DD
	Jobs        int      `json:"jobs"`
	RunnerHours float64  `json:"runner_hours"`
	SlotHours   *float64 `json:"slot_hours"`
	Partial     bool     `json:"partial,omitempty"`
}

// CapacityProject is Capacity.project: the filtered repos' demand, shown
// apart from the fleet-wide forecast (SPEC §7.1).
type CapacityProject struct {
	MergesPerDayObserved  float64  `json:"merges_per_day_observed"`
	RunnerMinutesPerMerge *float64 `json:"runner_minutes_per_merge"`
	RunnerMinutesPerDay   float64  `json:"runner_minutes_per_day_used"`
	// SharePct: their part of the fleet's runner minutes used in the window.
	SharePct *float64 `json:"runner_minutes_share_pct"`
	// LoadPts: their part of the fleet's load_pct (load_pct × share).
	LoadPts *float64 `json:"load_pts"`
}

type CapacityPool struct {
	Name                   string   `json:"name"`              // "fleet", "darwin", "linux"
	Machines               int      `json:"machines"`          // machines without a drain, or with one undone on the machine
	MachinesDraining       int      `json:"machines_draining"` // the others: machines with a drain, left out of Machines
	RunnersOnlineAvg       float64  `json:"runners_online_avg"`
	MergesPerDayObserved   float64  `json:"merges_per_day_observed"` // fleet-wide proxy: default-branch push SHAs per day
	RunnerMinutesPerMerge  *float64 `json:"runner_minutes_per_merge"`
	RunnerMinutesPerDay    float64  `json:"runner_minutes_per_day_used"`
	RunnerMinutesAvailable float64  `json:"runner_minutes_per_day_available"`
	LoadPct                *float64 `json:"load_pct"`                // 0–100+, at the target
	HeadroomMergesPerDay   *float64 `json:"headroom_merges_per_day"` // merges/day beyond the target before load reaches 70%; negative when already past it
	UtilizationPct         *float64 `json:"utilization_pct"`
	PeakHourUtilizationPct *float64 `json:"peak_hour_utilization_pct"`
	// Runners without an agent now, by GitHub's OS; in no other number here.
	RunnersNoAgent int `json:"runners_no_agent,omitempty"`
	BusyNoAgent    int `json:"busy_no_agent,omitempty"`
}

type LabelQueue struct {
	Labels    []string `json:"labels"`
	Jobs      int      `json:"jobs"` // waits that ended in the window, on the operator's own runners
	QueueP50S *float64 `json:"queue_p50_s"`
	QueueP95S *float64 `json:"queue_p95_s"`
}

// Hint levels: "ok", "warn", "bad".
type Hint struct {
	Level string `json:"level"`
	Text  string `json:"text"`
}

type Settings struct {
	WatchedRepos  []string `json:"watched_repos"`   // "owner/repo"
	PollIntervalS int      `json:"poll_interval_s"` // 30–3600
	// QueueIntervalS is the interval of the fast queue read, 30–3600; 0 = the
	// default for the polling credential (GitHubSync). Changed only with PATCH.
	QueueIntervalS int `json:"queue_interval_s"`
	// GitHubRequestsPerHour caps the poller's own GitHub requests, 60–5000;
	// 0 = the default for the polling credential (GitHubSync). A PUT without
	// the field keeps the stored value.
	GitHubRequestsPerHour int `json:"github_requests_per_hour"`
	// GitHubAppRequestsPerHour is the same for the GitHub App token of a token
	// source (§4.1.1), 60–15000; 0 = the default. It never applies to a login.
	GitHubAppRequestsPerHour int `json:"github_app_requests_per_hour"`
	// GitHubTokenSource is set when one is configured; read-only.
	GitHubTokenSource  *GitHubTokenSource `json:"github_token_source,omitempty"`
	GitHubSync         *GitHubSyncLimits  `json:"github_sync,omitempty"` // read-only; what is in effect
	BackfillHours      int                `json:"backfill_hours"`        // 1–168
	MergesPerDayTarget float64            `json:"merges_per_day_target"` // 0 = use observed
	GitHubTokenSet     bool               `json:"github_token_set"`      // read-only
	ProvisionTokenSet  bool               `json:"provision_token_set"`   // read-only; optional second token used only to register runners
	MCPOperate         bool               `json:"mcp_operate"`           // read-only in the general Settings API
	PublicURL          string             `json:"public_url"`            // read-only
	GitHubApp          *GitHubConnection  `json:"github_app,omitempty"`  // read-only; the app connection and effective sources
	ProviderRules      []ProviderRule     `json:"provider_rules"`        // user-defined, checked before the maintained mapping
	VMPrices           []VMPrice          `json:"vm_prices"`             // what machines cost (SPEC.md §3.9); changed only with PATCH
	VMLimit            VMLimit            `json:"vm_limit"`              // daily limit on compute; changed only with PATCH
	Burst              BurstSettings      `json:"burst"`                 // on-demand cloud VMs (SPEC.md §3.7); changed only with PATCH
	Scaler             ScalerSettings     `json:"scaler"`                // start and stop of existing machines (SPEC.md §3.10); changed only with PATCH
	// Whether the two credentials of on-demand VMs are stored (SPEC.md §3.8);
	// read-only. Only `agentsmith server burst` changes them.
	BurstAzureSecretSet bool `json:"burst_azure_secret_set"`
	BurstGitHubTokenSet bool `json:"burst_github_token_set"`
}

// GitHubSyncLimits is what the poller works with now (SPEC.md §3.1 "Own
// request budget"): the settings after the polling credential's rules.
type GitHubSyncLimits struct {
	// UserLogin: the credential acts as a GitHub user, whose hourly limit
	// AgentSmith shares with every other tool that user is signed in to.
	UserLogin        bool `json:"user_login"`
	PollIntervalS    int  `json:"poll_interval_s"`
	MinPollIntervalS int  `json:"min_poll_interval_s"`
	// QueueIntervalS is the fast queue read's interval in effect, and
	// DefaultQueueIntervalS what an unset queue_interval_s is.
	QueueIntervalS        int `json:"queue_interval_s"`
	DefaultQueueIntervalS int `json:"default_queue_interval_s"`
	RequestsPerHour       int `json:"requests_per_hour"`
	// DefaultRequestsPerHour is what an unset github_requests_per_hour is: that
	// of the login, also while an App token is in use.
	DefaultRequestsPerHour int `json:"default_requests_per_hour"`
	// AppRequestsPerHour is the cap of the GitHub App token and
	// DefaultAppRequestsPerHour what an unset one is. Only with a token source.
	AppRequestsPerHour        int `json:"app_requests_per_hour,omitempty"`
	DefaultAppRequestsPerHour int `json:"default_app_requests_per_hour,omitempty"`
}

// ProviderRule is a user-defined runner provider rule (SPEC.md §3.1.1): a
// job outside the fleet whose label or runner name starts with Prefix
// (case-insensitive) ran on Name. A Name equal to a built-in provider's name
// maps to that provider; any other gives provider "custom:<Name>".
type ProviderRule struct {
	Prefix string `json:"prefix"`
	Name   string `json:"name"`
}

// SettingsPatch is PATCH /api/ui/settings: only the fields present change.
// So saving the capacity target never rewrites the watch list another tab or
// panel changed meanwhile.
type SettingsPatch struct {
	PollIntervalS *int `json:"poll_interval_s,omitempty"` // 30–3600
	// QueueIntervalS: 30–3600, or 0 for the default.
	QueueIntervalS *int `json:"queue_interval_s,omitempty"`
	// GitHubRequestsPerHour: 60–5000, or 0 for the default.
	GitHubRequestsPerHour *int `json:"github_requests_per_hour,omitempty"`
	// GitHubAppRequestsPerHour: 60–15000, or 0 for the default.
	GitHubAppRequestsPerHour *int     `json:"github_app_requests_per_hour,omitempty"`
	MergesPerDayTarget       *float64 `json:"merges_per_day_target,omitempty"`
	// Watch adds or removes one repo, merged into the stored watch list on
	// the server, so a repo tick never rewrites anything else.
	Watch *WatchChange `json:"watch,omitempty"`
	// ProviderRules replaces the whole rule list; [] clears it.
	ProviderRules *[]ProviderRule `json:"provider_rules,omitempty"`
	// VMPrices replaces the whole price list; [] clears it. While machines are
	// really started or stopped, a lower compute price of a listed one and a
	// higher VMLimit need the password.
	VMPrices *[]VMPrice `json:"vm_prices,omitempty"`
	VMLimit  *VMLimit   `json:"vm_limit,omitempty"`
	// Burst replaces the whole object, but for a missing azure, which keeps
	// the stored one. With only a mode it changes the mode alone.
	Burst *BurstSettings `json:"burst,omitempty"`
	// Scaler changes the fields that were sent. It is sent on its own.
	Scaler *ScalerSettings `json:"scaler,omitempty"`
	// Password is the admin password, for a burst, scaler or cost change that
	// needs it (SPEC.md §3.8, §3.10). Never stored or returned.
	Password string `json:"password,omitempty"`
	// ConfirmLimits confirms the three limits sent with burst, for turning it on.
	ConfirmLimits bool `json:"confirm_limits,omitempty"`
}

// WatchChange is one repo tick: watch (true) or stop watching (false).
type WatchChange struct {
	Repo  string `json:"repo"`
	Watch bool   `json:"watch"`
}

// SetTokenRequest sets a GitHub token. Kind "poll" (default) is the read
// token the poller uses; "provision" is an optional token used only to mint
// runner registration tokens (falls back to the poll token when unset).
// PUT and DELETE /api/ui/settings/github-token take ?kind=poll|provision.
type SetTokenRequest struct {
	Token string `json:"token"`
	Kind  string `json:"kind,omitempty"`
}

// ClearTokenRequest is the body of DELETE /api/ui/settings/github-token:
// the admin password, asked for again.
type ClearTokenRequest struct {
	Password string `json:"password"`
}

type JoinTokenRequest struct {
	TTLMinutes int         `json:"ttl_minutes,omitempty"` // default 60, max 10080 (max 60 with Runner); short: default 15, max 60
	Uses       int         `json:"uses,omitempty"`        // default 1, max 50 (exactly 1 with Runner or short)
	Runner     *RunnerSpec `json:"runner,omitempty"`
	// Kind "short" makes an asc_ join code for the short command
	// `curl -fsS … /join/<code> | sh`; "" or "long" an asj_ token.
	Kind string `json:"kind,omitempty"`
	// RunnerToken (with Runner only, write-only): a short-lived
	// fine-grained token with Administration: write on Runner.Repo. The
	// server uses it once, now, to mint the runner registration token, and
	// drops it; it is never stored, logged or returned, unless
	// RememberRunnerToken, which saves it as the provision token.
	RunnerToken         string `json:"runner_token,omitempty"`
	RememberRunnerToken bool   `json:"remember_runner_token,omitempty"`
}

// Join token kinds (JoinTokenRequest.Kind).
const (
	JoinKindLong  = "long"
	JoinKindShort = "short"
)

// JoinCode is GET /api/ui/join-tokens/{id}: what happened to one join
// token. It never carries the token.
type JoinCode struct {
	ID        int64      `json:"id"`
	Kind      string     `json:"kind"`  // long | short
	State     string     `json:"state"` // unused | used | expired | revoked
	ExpiresAt time.Time  `json:"expires_at"`
	MachineID string     `json:"machine_id,omitempty"`   // used: the machine it enrolled
	Machine   string     `json:"machine_name,omitempty"` // its display name, when it still exists
	FromIP    string     `json:"from_ip,omitempty"`      // used: the enroll's client IP
	UsedAt    *time.Time `json:"used_at,omitempty"`
}

// APIToken is one MCP API token (SPEC.md §5.5), as the Settings
// card lists it. The token itself is never in it.
type APIToken struct {
	ID         string     `json:"id"` // "tk_…"
	Name       string     `json:"name"`
	Scope      string     `json:"scope"`           // "read" or "operate"
	Tools      []string   `json:"tools,omitempty"` // explicitly granted operate tools
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	LastUsedIP string     `json:"last_used_ip,omitempty"`
	State      string     `json:"state"`         // APIToken* states
	New        bool       `json:"new,omitempty"` // created in the last 24 h: one the admin did not make stands out
}

// APIToken states.
const (
	APITokenActive  = "active"
	APITokenExpired = "expired"
	APITokenRevoked = "revoked"
)

// MCPOperateUpdate is PUT /api/ui/settings/mcp-operate.
type MCPOperateUpdate struct {
	Enabled  *bool  `json:"mcp_operate"`
	Password string `json:"password"`
}

// APITokenCreate is POST /api/ui/api-tokens. Read tokens expire in 30, 90
// (default) or 365 days. Operate tokens expire in 7 (default) or 30 days.
// Password is checked again under the login limit.
type APITokenCreate struct {
	Name        string   `json:"name"`
	Scope       string   `json:"scope,omitempty"` // defaults to "read"
	Tools       []string `json:"tools,omitempty"`
	ExpiresDays int      `json:"expires_days,omitempty"`
	Password    string   `json:"password"`
}

// APITokenCreated is shown once, with Cache-Control: no-store.
type APITokenCreated struct {
	APIToken
	Token  string `json:"token"`   // "ask_…"
	MCPURL string `json:"mcp_url"` // <public_url>/mcp
}

// JoinTokenResponse is shown once. Served with Cache-Control: no-store.
type JoinTokenResponse struct {
	ID        int64     `json:"id"`    // for GET/DELETE /api/ui/join-tokens/{id}
	Token     string    `json:"token"` // "asj_…" or "asc_…"
	ExpiresAt time.Time `json:"expires_at"`
	Command   string    `json:"command"` // the long one-line install-and-join command
	// ShortCommand (kind short only): curl -fsS [--noproxy '*'] <public_url>/join/<code> | sh
	ShortCommand string `json:"short_command,omitempty"`
	// Windows says whether this dashboard can install a Windows machine
	// (SPEC.md §3.6): one of the WindowsInstall values. The two commands
	// below are present only with WindowsInstallOK.
	Windows string `json:"windows"`
	// PowerShellCommand is the long line for an elevated Windows PowerShell:
	// it fetches <public_url>/install.ps1 without redirects and, after a
	// complete HTTP 200, runs it with the token in AGENTSMITH_JOIN_TOKEN.
	PowerShellCommand string `json:"powershell_command,omitempty"`
	// PowerShellShortCommand (kind short only) fetches
	// <public_url>/join/<code>.ps1 without redirects and runs it as one
	// script block only after a complete HTTP 200 response.
	PowerShellShortCommand string `json:"powershell_short_command,omitempty"`
}

// JoinTokenResponse.Windows: why a dashboard can or cannot offer the Windows
// commands.
const (
	WindowsInstallOK         = "ok"
	WindowsBinariesMissing   = "binaries_missing"   // dist/ has no agentsmith-windows-<arch>.exe listed in checksums.txt
	WindowsInstallerMissing  = "installer_missing"  // dist/ has no install.ps1
	WindowsInstallerOutdated = "installer_outdated" // dist/install.ps1 predates the join presets, or differs from checksums.txt
	WindowsRunnerUnsupported = "runner_unsupported" // the token carries a runner spec, which the Windows installer cannot create
)

// ---------------------------------------------------------------------------
// CLI --json output (SPEC.md §8). Each command prints one of these objects on
// stdout; human logs go to stderr. A failed --json command prints
// {"error":{"code","message"}} instead, unless its result already says what
// failed (join with runner_error, status, doctor).

// ServerInitResult is `agentsmith server init --json`. Password is present
// only when it was generated and not written to --password-file.
type ServerInitResult struct {
	DataDir      string `json:"data_dir"`
	PublicURL    string `json:"public_url"`
	Listen       string `json:"listen"`
	PasswordFile string `json:"password_file,omitempty"`
	Password     string `json:"password,omitempty"`
}

// AddedRunner is one managed runner created by `runner add` or `join`.
type AddedRunner struct {
	Name    string   `json:"name"`
	Repo    string   `json:"repo"`
	Labels  []string `json:"labels,omitempty"`
	Version string   `json:"version"`
	// NoDefaultLabels: Labels are all it has, without GitHub's default labels.
	NoDefaultLabels bool `json:"no_default_labels,omitempty"`
}

// RunnerAddResult is `agentsmith runner add --json`.
type RunnerAddResult struct {
	Runners []AddedRunner `json:"runners"`
}

// JoinResult is `agentsmith join --json`. RunnerError is set when the
// machine enrolled but the join token's runner could not be created (exit 1).
type JoinResult struct {
	ServerURL   string        `json:"server_url"`
	MachineID   string        `json:"machine_id"`
	DisplayName string        `json:"display_name,omitempty"`
	Runners     []AddedRunner `json:"runners,omitempty"`
	RunnerError string        `json:"runner_error,omitempty"`
}

// Local runner states, as `runner list` shows them.
const (
	LocalOnline   = "online"
	LocalBusy     = "busy"
	LocalOffline  = "offline"
	LocalFailing  = "failing"
	LocalRemoving = "removing"
)

// LocalRunner is one runner root on this machine (`runner list --json`
// items, `status --json` runners). Root is the local path; it never leaves
// the machine in a heartbeat.
type LocalRunner struct {
	RunnerState
	State string `json:"state"` // online, busy, offline, failing, removing
	Root  string `json:"root"`
}

// StatusResult is `agentsmith status --json`. RunnersOK is false when
// runner discovery failed; Runners is then empty.
type StatusResult struct {
	ServerURL       string        `json:"server_url"`
	MachineID       string        `json:"machine_id"`
	DisplayName     string        `json:"display_name,omitempty"`
	ServerReachable bool          `json:"server_reachable"`
	RunnersOK       bool          `json:"runners_ok"`
	Runners         []LocalRunner `json:"runners"`
}

// Doctor check statuses.
const (
	CheckOK   = "ok"
	CheckWarn = "warn"
	CheckFail = "fail"
)

// DoctorCheck is one doctor finding. Fix is a one-line next step, set for
// warn and fail.
type DoctorCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"` // ok, warn, fail
	Message string `json:"message"`
	Fix     string `json:"fix,omitempty"`
}

// DoctorReport is `agentsmith doctor --json` and `agentsmith server doctor
// --json`. OK is false when any check failed (exit 6).
type DoctorReport struct {
	OK     bool          `json:"ok"`
	Checks []DoctorCheck `json:"checks"`
}

// ---------------------------------------------------------------------------
// Connect GitHub (SPEC.md §4.1). None of these carries a token, the device
// code or upstream JSON.

// GitHub App connection states (GitHubConnection.State).
const (
	GitHubAppNotConfigured   = "not_configured"   // no client ID: neither built in nor in server.json
	GitHubAppDemoDisabled    = "demo_disabled"    // server run --demo
	GitHubAppDisconnected    = "disconnected"     // no stored connection
	GitHubAppConnected       = "connected"        // usable
	GitHubAppReconnectNeeded = "reconnect_needed" // stored but unusable; see Reason
)

// Credential sources (GitHubSources).
const (
	SourceApp       = "app"
	SourcePollToken = "poll_token"
	// SourceAppToken: an installation token of the operator's own GitHub App,
	// from the token command or URL in server.json (GitHubTokenSource).
	SourceAppToken  = "app_token"
	SourceProvision = "provision_token"
	SourceNone      = "none"
)

// Where the effective app client ID comes from (GitHubConnection.ClientIDSource).
// server.json (or the server init flag) wins over a Client ID pasted in
// Settings, which wins over the built-in shared app.
const (
	AppSourceServerJSON = "server_json"
	AppSourceDashboard  = "dashboard"
	AppSourceBuiltIn    = "built_in"
)

// GitHubAppSetup is PUT /api/ui/github/app: exactly one of the two. ClientID
// (^Iv[0-9A-Za-z.]{1,64}$) is saved as the candidate app, which becomes the
// active app only when a device flow made with it is confirmed. AppURL is the
// app's https://github.com/apps/<slug> (or settings) address, for its slug.
type GitHubAppSetup struct {
	ClientID string `json:"client_id,omitempty"`
	AppURL   string `json:"app_url,omitempty"`
}

// GitHubAppCandidate is a Client ID pasted in Settings and not yet connected.
type GitHubAppCandidate struct {
	ClientID string `json:"client_id"`
	AppSlug  string `json:"app_slug,omitempty"`
}

// GitHubSources is the effective credential per operation.
type GitHubSources struct {
	Polling      string `json:"polling"`      // app_token | app | poll_token | none
	Runners      string `json:"runners"`      // app_token | app | poll_token | none
	Registration string `json:"registration"` // provision_token | poll_token | none
}

// Kinds of GitHubTokenSource.
const (
	TokenSourceCommand = "command"
	TokenSourceURL     = "url"
)

// Why a GitHub App token could not be renewed (GitHubTokenSource.Error).
const (
	TokenErrFailed      = "failed"        // the command could not run, exited with an error, the URL did not answer 200, or its credential could not be read
	TokenErrTimeout     = "timeout"       // no answer in time
	TokenErrUnreachable = "unreachable"   // no connection to the URL
	TokenErrAnswer      = "bad_answer"    // not {"token": "ghs_...", "expires_at": "..."}, or too long
	TokenErrExpired     = "expired"       // the token it gave has expired, or is about to
	TokenErrRefused     = "refused"       // GitHub did not accept the token
	TokenErrCredential  = "no_credential" // no credential is stored for this URL
	// The App works, but none of the watched repositories is in its installation.
	TokenErrNotInstalled = "not_installed"
	// server.json names another source than the one this server started with.
	TokenErrRestart = "restart_needed"
)

// GitHubTokenSource is the state of the operator's own GitHub App token
// source (SPEC.md §4.1.1): Settings.github_token_source and
// GitHubStatus.token_source. It never carries the token, the command, the
// URL or anything they answered.
type GitHubTokenSource struct {
	Kind string `json:"kind"` // command | url
	// InUse: polling signs in with the App token. False before the first one,
	// and once the last one has expired while renewing fails.
	InUse bool `json:"in_use"`
	// ExpiresAt and RenewsAt are those of the token in use.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	RenewsAt  *time.Time `json:"renews_at,omitempty"`
	// Error is a TokenErr code while renewing fails, since FailingSince; the
	// next attempt is at NextAttemptAt.
	Error         string     `json:"error,omitempty"`
	FailingSince  *time.Time `json:"failing_since,omitempty"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	// Fallback is the login that polls while the App token is not in use: app
	// | poll_token | none (nothing polls).
	Fallback string `json:"fallback"`
}

// GitHubConnection is the sanitized app connection: GET
// /api/ui/github/connection, confirm, and Settings.github_app.
type GitHubConnection struct {
	State       string        `json:"state"`
	Reason      string        `json:"reason,omitempty"` // reconnect_needed: refresh_rejected | refresh_expired | client_id_changed
	Login       string        `json:"login,omitempty"`
	UserID      int64         `json:"user_id,omitempty"`
	ClientID    string        `json:"client_id,omitempty"` // the app's public client ID
	AppSlug     string        `json:"app_slug,omitempty"`
	AppOwner    string        `json:"app_owner,omitempty"` // known for the built-in app only
	ConnectedAt *time.Time    `json:"connected_at,omitempty"`
	Sources     GitHubSources `json:"sources"`
	// ClientIDSource is server_json, dashboard or built_in; empty when no
	// app is configured.
	ClientIDSource string              `json:"client_id_source,omitempty"`
	Candidate      *GitHubAppCandidate `json:"candidate,omitempty"`
	// ExtraPermissions lists installation permissions beyond Actions,
	// Administration and Metadata read ("administration:write"), from the
	// last repo discovery. AgentSmith still calls only read endpoints.
	ExtraPermissions []string `json:"extra_permissions,omitempty"`
	// ConfirmPending: GitHub approved a connection with your own app, and it
	// waits for a person to confirm the account in Settings. Not connected
	// until then.
	ConfirmPending bool `json:"confirm_pending,omitempty"`
}

// GitHubDeviceStart answers POST /api/ui/github/device (no-store, to the
// initiating session only). VerificationURI is always
// https://github.com/login/device.
type GitHubDeviceStart struct {
	UserCode        string    `json:"user_code"`
	VerificationURI string    `json:"verification_uri"`
	ExpiresAt       time.Time `json:"expires_at"`
	IntervalS       int       `json:"interval_s"`
	AppSlug         string    `json:"app_slug"`
	AppOwner        string    `json:"app_owner,omitempty"`
}

// Device flow states (GitHubDeviceStatus.State).
const (
	DeviceNone         = "none"                  // no flow
	DeviceOtherSession = "other_session"         // a flow belongs to another session
	DevicePending      = "pending"               // waiting for the code on GitHub
	DeviceAwaiting     = "awaiting_confirmation" // identity verified; Login and UserID set
	DeviceConnected    = "connected"             // confirmed
	DeviceDenied       = "denied"
	DeviceExpired      = "expired"
	DeviceCancelled    = "cancelled"
	DeviceError        = "error" // Error holds a fixed code
)

// GitHubDeviceStatus answers GET /api/ui/github/device. Reads never start or
// advance a flow.
type GitHubDeviceStatus struct {
	State     string     `json:"state"`
	Error     string     `json:"error,omitempty"` // fixed local code
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Login     string     `json:"login,omitempty"`
	UserID    int64      `json:"user_id,omitempty"`
	// FlowID identifies the staged flow whose identity is shown
	// (awaiting_confirmation only). Confirm must send it back.
	FlowID string `json:"flow_id,omitempty"`
	// ConfirmRequired (awaiting_confirmation only): the flow uses a Client
	// ID pasted in Settings, so a person must confirm the account before it
	// becomes the active app (B2). Otherwise the UI confirms without a click.
	ConfirmRequired bool `json:"confirm_required,omitempty"`
	// UserCode and IntervalS (pending only, initiating session only): the
	// code to enter on GitHub, so a reload mid-flow can show it again. The
	// device code is never returned.
	UserCode  string `json:"user_code,omitempty"`
	IntervalS int    `json:"interval_s,omitempty"`
}

// GitHubDeviceConfirm is the body of POST /api/ui/github/device/confirm: the
// flow_id the admin saw with the identity. A missing or different id is 409.
type GitHubDeviceConfirm struct {
	FlowID string `json:"flow_id"`
}

// GitHubRepo is one repo the app connection can see. Only these fields ever
// leave the server.
type GitHubRepo struct {
	ID             int64  `json:"id"`
	FullName       string `json:"full_name"`
	Private        bool   `json:"private"`
	InstallationID int64  `json:"installation_id"`
}

// GitHubRepoList answers GET /api/ui/github/repos (no-store). Error codes:
// no_installations, incomplete, sso_required, forbidden, suspended,
// rate_limited, reconnect_needed, not_connected, unavailable. rate_limited
// (GitHub's own limit) comes with the last complete listing as Items and
// Incomplete set.
type GitHubRepoList struct {
	Items      []GitHubRepo `json:"items"`
	Incomplete bool         `json:"incomplete,omitempty"`
	Error      string       `json:"error,omitempty"`
	InstallURL string       `json:"install_url,omitempty"` // https://github.com/apps/<slug>/installations/new
	// ExtraPermissions: see GitHubConnection.ExtraPermissions.
	ExtraPermissions []string `json:"extra_permissions,omitempty"`
}
