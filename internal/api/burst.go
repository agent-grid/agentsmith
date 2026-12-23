package api

import "time"

// Burst runners (SPEC.md §3.7): on-demand cloud VMs for jobs that waited too
// long. Built so far: the settings and the dry run. No VM is ever created.

// BurstSettings.Mode.
const (
	BurstOff    = "off"
	BurstDryRun = "dry_run" // decide and show; create nothing
	BurstOn     = "on"      // reserved: always refused, there is no cloud provider
)

// Why a label set gets fewer VMs than it has overdue jobs.
const (
	BurstReasonNotOverdue = "not_overdue" // none waited longer than wait_s
	BurstReasonNoPool     = "no_pool"     // no pool covers the repo and labels
	BurstReasonIdleRunner = "idle_runner" // idle runners of ours can take them
	BurstReasonMaxVMs     = "max_vms"
	BurstReasonHoursCap   = "hours_cap"
	BurstReasonSpendCap   = "spend_cap"
	BurstReasonStale      = "stale" // GitHub was not read recently
)

// BurstSettings is Settings.burst.
type BurstSettings struct {
	Mode             string  `json:"mode"`
	MaxVMs           int     `json:"max_vms"`              // 1–50
	WaitS            int     `json:"wait_s"`               // 60–21600
	MaxLifetimeS     int     `json:"max_lifetime_s"`       // 1800–86400
	IdleTimeoutS     int     `json:"idle_timeout_s"`       // 120–3600
	MaxVMHoursPerDay float64 `json:"max_vm_hours_per_day"` // 1–480
	MaxUSDPerDay     float64 `json:"max_usd_per_day"`      // 1–1000, on the estimate below
	// VMUSDPerHour is what one VM costs an hour, entered by the admin: every
	// amount of money shown is VM-hours times this, never a bill.
	VMUSDPerHour float64     `json:"vm_usd_per_hour"` // 0.01–50
	Pools        []BurstPool `json:"pools"`           // at most 10; none: nothing bursts
}

// BurstPool is which repos and label sets may burst, and the organization
// runner group their runners register in.
type BurstPool struct {
	Repos  []string `json:"repos"`  // owner/repo, all of one owner
	Group  string   `json:"group"`  // the runner group's name
	Labels []string `json:"labels"` // what its runners carry
}

// DefaultBurstSettings is what applies until an admin changes it.
func DefaultBurstSettings() BurstSettings {
	return BurstSettings{Mode: BurstOff, MaxVMs: 6, WaitS: 600, MaxLifetimeS: 10800, IdleTimeoutS: 600, MaxVMHoursPerDay: 48,
		MaxUSDPerDay: 10, VMUSDPerHour: 0.456, Pools: []BurstPool{}}
}

// BurstState is Overview.burst.
type BurstState struct {
	Mode   string    `json:"mode"`
	AsOf   time.Time `json:"as_of"`
	Wanted int       `json:"wanted"` // VMs the waiting jobs call for now, within the limits
	// Unserved: overdue jobs a VM could take that a limit (Reason) leaves waiting.
	Unserved int    `json:"unserved"`
	Reason   string `json:"reason,omitempty"` // what holds Wanted down fleet-wide: stale, hours_cap, spend_cap or max_vms
	// The settings the money is worked out from.
	MaxUSDPerDay float64      `json:"max_usd_per_day"`
	VMUSDPerHour float64      `json:"vm_usd_per_hour"`
	Groups       []BurstGroup `json:"groups"` // waiting label sets, oldest first
	Day          BurstUsage   `json:"day"`
}

// BurstGroup is the waiting jobs of one repo and label set.
type BurstGroup struct {
	Repo            string    `json:"repo"`
	Labels          []string  `json:"labels"`
	Waiting         int       `json:"waiting"` // status queued; a job held for an approval is not counted
	Overdue         int       `json:"overdue"` // waited longer than wait_s
	OldestCreatedAt time.Time `json:"oldest_created_at"`
	Wanted          int       `json:"wanted"`
	Reason          string    `json:"reason,omitempty"` // a BurstReason* code
}

// BurstUsage is the last 24 hours. In a dry run it is an estimate: the
// wanted count over time.
type BurstUsage struct {
	PeakVMs int `json:"peak_vms"`
	// PeakUnserved: the most jobs left waiting by a limit at one time.
	PeakUnserved int     `json:"peak_unserved"`
	VMHours      float64 `json:"vm_hours"`
	USD          float64 `json:"usd"` // vm_hours at vm_usd_per_hour
	// HoursCovered: how much of the 24 hours has a recorded decision. A
	// time without one adds nothing above; it is unknown, not zero.
	HoursCovered float64 `json:"hours_covered"`
}
