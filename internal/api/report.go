package api

// ReportStart is the complete device identity sent during pairing. Alias is
// chosen by the operator. ProofHash is SHA-256 (lowercase hex) of the random
// base64url bearer proof retained locally until confirmation.
type ReportStart struct {
	Alias     string `json:"alias"`
	Mode      string `json:"mode"`
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	ProofHash string `json:"proof_hash"`
}

type ReportStartResponse struct {
	Code      string `json:"code"`
	Match     string `json:"match"`
	ExpiresAt int64  `json:"expires_at"`
}

type ReportPoll struct {
	Code string `json:"code"`
}

type ReportPollResponse struct {
	State       string `json:"state"`               // pending, approved or denied
	Workspace   string `json:"workspace,omitempty"` // display name
	WorkspaceID string `json:"workspace_id,omitempty"`
	Ticket      string `json:"ticket,omitempty"`
}

type ReportConfirm struct {
	Ticket string `json:"ticket"`
}

type ReportConfirmResponse struct {
	DeviceID string `json:"device_id"`
	Token    string `json:"token"`
}

// ReportHeartbeat is an observation only. Times are Unix seconds, strictly
// increasing per device. Absent percentages and unavailable runner discovery
// mean unknown. Personal devices never report runners.
type ReportHeartbeat struct {
	SentAt    int64          `json:"sent_at"`
	CPUPct    *float64       `json:"cpu_pct,omitempty"`
	MemPct    *float64       `json:"mem_pct,omitempty"`
	DiskPct   *float64       `json:"disk_pct,omitempty"`
	Discovery string         `json:"discovery"` // unknown or known
	Runners   []ReportRunner `json:"runners,omitempty"`
}

// ReportRunner identifies an explicitly selected registration by repository
// and numeric GitHub runner ID. No local name, path or job data is sent.
type ReportRunner struct {
	Repo string `json:"repo"`
	ID   int64  `json:"id"`
	Busy bool   `json:"busy"`
}
