package scaler

// Listener is a runner that is to take no job before its machine is stopped
// (SPEC.md §3.10 "The hold before a stop"). Its id is unique in its scope only.
type Listener struct {
	Scope string `json:"scope"`
	ID    int64  `json:"id"`
	Name  string `json:"name"`
}
