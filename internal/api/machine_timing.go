package api

import "time"

// MachineTimingSummary is fleet-wide, selected by first send (SPEC §3.10).
type MachineTimingSummary struct {
	Starts TimingStats `json:"starts"`
	Stops  TimingStats `json:"stops"`
}

// Measured, Failed, Unknown and Pending partition Total. Retried and Slow
// can overlap those counts. Quantiles include every measured success.
type TimingStats struct {
	Total    int      `json:"total"`
	Measured int      `json:"measured"`
	Failed   int      `json:"failed"`
	Unknown  int      `json:"unknown"`
	Pending  int      `json:"pending"`
	Retried  int      `json:"retried"`
	Slow     int      `json:"slow"`
	P50S     *float64 `json:"p50_s,omitempty"`
	P95S     *float64 `json:"p95_s,omitempty"`
}

// MachineTiming holds observed steps, without cloud identifiers or job data.
type MachineTiming struct {
	ID               int64      `json:"id"`
	Action           string     `json:"action"`
	Source           string     `json:"source"`
	VMSize           string     `json:"vm_size,omitempty"`
	At               *time.Time `json:"at,omitempty"`
	AttemptAt        *time.Time `json:"attempt_at,omitempty"`
	SentAt           *time.Time `json:"sent_at,omitempty"`
	TriedAt          *time.Time `json:"tried_at,omitempty"`
	Tries            int        `json:"tries"`
	DueAt            *time.Time `json:"due_at,omitempty"`
	AzureAt          *time.Time `json:"azure_at,omitempty"`
	ReadyAt          *time.Time `json:"ready_at,omitempty"`
	MatchingAt       *time.Time `json:"matching_at,omitempty"`
	FirstJobAt       *time.Time `json:"first_job_at,omitempty"`
	CancelledWaiting bool       `json:"cancelled_waiting,omitempty"`
	WaitS            *int64     `json:"wait_s,omitempty"`
	DurationS        *int64     `json:"duration_s,omitempty"`
	Outcome          string     `json:"outcome"`
	Slow             bool       `json:"slow"`
}
