package api

import "time"

// VMPrice is what some machines cost (SPEC.md §3.9). An absent figure is not
// known; 0 is a known price of nothing, as for hardware you own.
type VMPrice struct {
	// Names are machine display names, or patterns in which * is any text.
	Names             []string `json:"names"`
	ComputeUSDPerHour *float64 `json:"compute_usd_per_hour,omitempty"` // while the machine is on
	// Disks, of each of these machines, and the address bill whether it is on
	// or off.
	Disks              []VMDisk `json:"disks,omitempty"`
	AddressUSDPerMonth *float64 `json:"address_usd_per_month,omitempty"`
	// PurchaseUSD, for owned hardware, is spread over LifetimeMonths.
	PurchaseUSD    *float64 `json:"purchase_usd,omitempty"`
	LifetimeMonths int      `json:"lifetime_months,omitempty"`
	// Unattached: Names are not machines but storage attached to nothing. Only
	// Disks may be set, and they count in every total.
	Unattached bool `json:"unattached,omitempty"`
}

// VMDisk is one disk as its cloud bills it. The agent sees only mounted
// filesystems, so size and tier are entered with the price.
type VMDisk struct {
	Name        string   `json:"name,omitempty"` // such as "system"
	SizeGB      int      `json:"size_gb"`
	Tier        string   `json:"tier"`          // the cloud's name for it, such as "Premium SSD P10"
	USDPerMonth *float64 `json:"usd_per_month"` // required
}

// VMLimit is a daily limit on the compute cost of the machines in
// Settings.scaler.
type VMLimit struct {
	USDPerDay float64 `json:"usd_per_day"` // 0: none is set, and the scaler starts nothing
}

// VMCosts is GET /api/ui/costs: estimates at the prices in Settings, not a
// bill. Days and months are those of the server's time zone, in which Since,
// DayStart and MonthStart are written.
type VMCosts struct {
	AsOf time.Time `json:"as_of"`
	// Since is where the recorded hours begin; absent before the first.
	Since      *time.Time `json:"since,omitempty"`
	DayStart   time.Time  `json:"day_start"`
	MonthStart time.Time  `json:"month_start"`
	// DayStarts is DayStart on the server's clock, with its zone, to be shown:
	// "00:00 CET (UTC+1)".
	DayStarts string          `json:"day_starts"`
	Now       VMCostNow       `json:"now"`
	Today     VMCostTotals    `json:"today"`
	Month     VMCostTotals    `json:"month"`
	Machines  []VMCostMachine `json:"machines"` // by name
	// Unattached is the storage attached to nothing. It is in every total.
	Unattached []VMCostRow `json:"unattached"`
	// NoAgent are the exact names in the price list that no machine has. Their
	// cost is in no figure here.
	NoAgent []VMCostRow  `json:"no_agent"`
	Limit   *VMLimitUsed `json:"limit,omitempty"` // absent when none is set or it covers no machine
	// RunsToday are the CI runs with a job created today that ran on these
	// machines.
	RunsToday int `json:"runs_today"`
}

// VMCostRow is one name of a price row, without a machine.
type VMCostRow struct {
	Name  string      `json:"name"`
	Price VMCostPrice `json:"price"`
}

// VMCostPrice is the price row that applies to a machine, without its names.
type VMCostPrice struct {
	ComputeUSDPerHour  *float64 `json:"compute_usd_per_hour,omitempty"`
	Disks              []VMDisk `json:"disks"`
	AddressUSDPerMonth *float64 `json:"address_usd_per_month,omitempty"`
	OwnedUSDPerMonth   *float64 `json:"owned_usd_per_month,omitempty"` // purchase price over lifetime
}

// VMCostNow is the hourly cost at this moment.
type VMCostNow struct {
	ComputeUSDPerHour float64 `json:"compute_usd_per_hour"` // of the machines that are on
	FixedUSDPerHour   float64 `json:"fixed_usd_per_hour"`   // disks, addresses and owned hardware
	On                int     `json:"on"`
	Off               int     `json:"off"`
	NoPrice           int     `json:"no_price"` // on, without a compute price: in no figure
}

// VMCostTotals are the costs of a period up to now.
type VMCostTotals struct {
	ComputeUSD float64 `json:"compute_usd"`
	IdleUSD    float64 `json:"idle_usd"` // the part of ComputeUSD with no runner busy
	DiskUSD    float64 `json:"disk_usd"`
	AddressUSD float64 `json:"address_usd"`
	OwnedUSD   float64 `json:"owned_usd"`
	TotalUSD   float64 `json:"total_usd"`
	OnHours    float64 `json:"on_hours"`
	IdleHours  float64 `json:"idle_hours"`
	// Unpriced machines were on in the period without a compute price.
	Unpriced int `json:"unpriced"`
}

// VMCostMachine is one machine's cost.
type VMCostMachine struct {
	ID    string       `json:"id"`
	Name  string       `json:"name"`
	On    bool         `json:"on"`
	Price *VMCostPrice `json:"price,omitempty"` // absent when no row matches
	// Removed this month: only its costs until then count.
	Removed bool `json:"removed,omitempty"`
	// Behind: it is on, but its hours are not up to date.
	Behind bool         `json:"behind,omitempty"`
	Today  VMCostTotals `json:"today"`
	Month  VMCostTotals `json:"month"`
}

// VMLimitUsed is the daily limit and what counts against it.
type VMLimitUsed struct {
	USDPerDay float64 `json:"usd_per_day"`
	USD       float64 `json:"usd"`
	Machines  int     `json:"machines"`
	Reached   bool    `json:"reached"`
	// Names of covered machines that USD leaves out or may count too low.
	NoPrice     []string `json:"no_price,omitempty"`
	NotRecorded []string `json:"not_recorded,omitempty"`
}

// CloudCostRow is what a cloud billed for one UTC day, service and region.
// Nothing finer is accepted: no subscription, resource group or resource.
type CloudCostRow struct {
	Day     string  `json:"day"` // 2026-05-10
	Service string  `json:"service"`
	Region  string  `json:"region"`
	USD     float64 `json:"usd"` // negative for a credit
}

// CloudCostsPut is the body of PUT /api/ui/cloud-costs: Rows replace all that
// was stored for the days they name.
type CloudCostsPut struct {
	Rows []CloudCostRow `json:"rows"`
}

// CloudCosts is GET /api/ui/cloud-costs: what was billed in the last month
// with imported costs, beside the estimate.
type CloudCosts struct {
	ImportedAt *time.Time      `json:"imported_at,omitempty"` // absent before the first import
	Month      string          `json:"month"`                 // 2026-05, "" before the first import
	MonthUSD   float64         `json:"month_usd"`
	YearUSD    float64         `json:"year_usd"` // the same year, all imported days
	Days       []CloudCostDay  `json:"days"`     // newest first
	Services   []CloudCostPart `json:"services"` // of the month, highest first
	Regions    []CloudCostPart `json:"regions"`
}

// CloudCostDay is one billed day.
type CloudCostDay struct {
	Day string  `json:"day"`
	USD float64 `json:"usd"`
	// Provisional: imported on that day or the next, when the cloud had not
	// reported all of it yet.
	Provisional bool `json:"provisional,omitempty"`
	// EstimateUSD is the estimate for the whole day, without owned hardware.
	// Absent for today, for a day before the first recorded hour, and when none
	// of the machines that were on has a compute price.
	EstimateUSD *float64 `json:"estimate_usd,omitempty"`
	// Unpriced machines were on that day without a compute price: their compute
	// is not in EstimateUSD.
	Unpriced int `json:"unpriced,omitempty"`
}

// CloudCostPart is one service's or region's part.
type CloudCostPart struct {
	Name string  `json:"name"`
	USD  float64 `json:"usd"`
}
