package scaler

// StopHoldLabel is the only label that a runner has while its machine is held
// before a stop (SPEC.md §3.10 "The hold before a stop"). GitHub compares
// labels without case. No workflow may ask for it.
const StopHoldLabel = "stop-hold"

// The phases of a hold as programs outside see them (MCP scaler_holds). A
// closed hold is not shown.
const (
	HoldWanted  = "hold"
	HoldSent    = "stop_sent"
	HoldRelease = "release"
)

// Listener is a runner that is to take no job before its machine is stopped
// (SPEC.md §3.10 "The hold before a stop"). Its id is unique in its scope only.
type Listener struct {
	Scope string `json:"scope"`
	ID    int64  `json:"id"`
	Name  string `json:"name"`
}
