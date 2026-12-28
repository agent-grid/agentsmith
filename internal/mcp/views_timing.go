package mcp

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
	ID               int64  `json:"id"`
	Action           string `json:"action"`
	Source           string `json:"source"`
	VMSize           string `json:"vm_size,omitempty"`
	At               *Time  `json:"at,omitempty"`
	AttemptAt        *Time  `json:"attempt_at,omitempty"`
	SentAt           *Time  `json:"sent_at,omitempty"`
	TriedAt          *Time  `json:"tried_at,omitempty"`
	Tries            int    `json:"tries"`
	DueAt            *Time  `json:"due_at,omitempty"`
	AzureAt          *Time  `json:"azure_at,omitempty"`
	ReadyAt          *Time  `json:"ready_at,omitempty"`
	MatchingAt       *Time  `json:"matching_at,omitempty"`
	FirstJobAt       *Time  `json:"first_job_at,omitempty"`
	CancelledWaiting bool   `json:"cancelled_waiting,omitempty"`
	WaitS            *int64 `json:"wait_s,omitempty"`
	DurationS        *int64 `json:"duration_s,omitempty"`
	Outcome          string `json:"outcome"`
	Slow             bool   `json:"slow"`
}

var timingStatsSchema = Obj(map[string]Schema{
	"total":    Int("Actions by first send, counted once."),
	"measured": Int("Successful actions with measured endpoints."),
	"failed":   Int("Failed or abandoned."), "unknown": Int("Finished without both endpoints."),
	"pending": Int("Still open without a measurement."), "retried": Int("More than one attempt."),
	"slow":  Int("Starts of at least 120 seconds or stops of at least 60 seconds."),
	"p50_s": Num("Median seconds, including slow and retried successes."), "p95_s": Num("95th percentile in seconds."),
}, "total", "measured", "failed", "unknown", "pending", "retried", "slow")

var timingSummarySchema = Obj(map[string]Schema{
	"starts": timingStatsSchema, "stops": timingStatsSchema,
}, "starts", "stops").With("description", "Fleet-wide. First send to first runner seen online or to deallocation, as observed by polling.")

var machineTimingSchema = Obj(map[string]Schema{
	"id":     Int("Scaler action ID."),
	"action": Enum("", "start", "stop"), "source": Enum("Who sent it.", "scaler"),
	"vm_size": Str("VM size at the first send, if known."),
	"at":      timeS("Decision."), "due_at": timeS("Idle limit reached."),
	"attempt_at": timeS("First saved attempt if the send time is unknown."),
	"sent_at":    timeS("First send."), "tried_at": timeS("Last saved retry check."),
	"tries": Int("Attempts."), "azure_at": timeS("Running or deallocated as seen in Azure."),
	"ready_at": timeS("First runner seen online."), "matching_at": timeS("First matching runner seen online."),
	"first_job_at": timeS("First job on this machine."), "wait_s": secs("Trigger job from creation, or from when an approval or its concurrency group let it go, to pickup anywhere or cancellation while waiting."),
	"cancelled_waiting": Bool("Trigger job cancelled before any runner took it."),
	"duration_s":        secs("First send to first runner seen online or to deallocation."),
	"outcome":           Enum("", "measured", "pending", "failed", "unknown"), "slow": Bool("Start of at least 120 seconds or stop of at least 60 seconds."),
}, "id", "action", "source", "tries", "outcome", "slow")
