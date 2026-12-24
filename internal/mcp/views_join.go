package mcp

// JoinCommand is the only tool result allowed to carry a join code. It
// occurs only inside commands assembled by the dashboard.
type JoinCommand struct {
	AsOf              Time   `json:"as_of"`
	ID                int64  `json:"id"`
	Kind              string `json:"kind"`
	ExpiresAt         Time   `json:"expires_at"`
	Uses              int    `json:"uses"`
	Command           string `json:"command"`
	FullCommand       string `json:"full_command"`
	PowerShellCommand string `json:"powershell_command,omitempty"`
}

type JoinStatus struct {
	AsOf      Time        `json:"as_of"`
	ID        int64       `json:"id"`
	State     string      `json:"state"`
	ExpiresAt Time        `json:"expires_at"`
	Machine   *MachineRef `json:"machine,omitempty"`
	UsedAt    *Time       `json:"used_at,omitempty"`
}

// SyncStart is sync_github_now's answer when a sync is on its way.
type SyncStart struct {
	AsOf    Time `json:"as_of"`
	Started bool `json:"started"`
	// Reason says why none started though the request was taken.
	Reason string `json:"reason,omitempty"`
}

var SyncStartSchema = Obj(map[string]Schema{
	"as_of": asOfSchema, "started": Bool("A sync was asked for; it runs in the background. False while sync is paused."), "reason": Str("Why no sync started."),
}, "as_of", "started")

type JoinRevocation struct {
	AsOf  Time   `json:"as_of"`
	ID    int64  `json:"id"`
	State string `json:"state"`
}

var (
	joinID            = Int("Invitation id returned by create_join_command.").With("minimum", 1)
	joinState         = Enum("Current invitation state.", "unused", "used", "expired", "revoked")
	JoinCommandSchema = Obj(map[string]Schema{
		"as_of": asOfSchema, "id": joinID, "kind": Enum("", "short"),
		"expires_at": timeS(""), "uses": Int("").With("minimum", 1, "maximum", 1),
		"command":            Str("Single-use secret. Run on the requested machine only."),
		"full_command":       Str("Same secret without a code in the download URL."),
		"powershell_command": Str("Alternative for elevated Windows PowerShell. Same secret."),
	}, "as_of", "id", "kind", "expires_at", "uses", "command", "full_command")
	JoinStatusSchema = Obj(map[string]Schema{
		"as_of": asOfSchema, "id": joinID, "state": joinState,
		"expires_at": timeS(""), "machine": machineRefSchema, "used_at": timeS(""),
	}, "as_of", "id", "state", "expires_at")
	JoinRevocationSchema = Obj(map[string]Schema{
		"as_of": asOfSchema, "id": joinID, "state": joinState,
	}, "as_of", "id", "state")
)
