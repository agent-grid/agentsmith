package mcp

// DrainResult projects the dashboard's drain view without exposing machine
// facts, job records or audit identities. Serving machines omit drain.
type DrainResult struct {
	JobsFrozenSince string       `json:"jobs_frozen_since,omitempty"` // first: see jobsFrozenSchema
	AsOf            Time         `json:"as_of"`
	Machine         DrainMachine `json:"machine"`
	Changed         bool         `json:"changed"`
}

type DrainMachine struct {
	ID     string     `json:"id"`
	Name   string     `json:"name"`
	Status string     `json:"status"`
	Drain  *DrainView `json:"drain,omitempty"`
}

type DrainView struct {
	State            string        `json:"state"`
	Reason           string        `json:"reason,omitempty"`
	Until            string        `json:"until"`
	Rev              int64         `json:"rev"`
	RequestedAt      Time          `json:"requested_at"`
	ReportedAt       *Time         `json:"reported_at,omitempty"`
	DrainedAt        *Time         `json:"drained_at,omitempty"`
	Stale            bool          `json:"stale,omitempty"`
	JobsStartedSince int           `json:"jobs_started_since"`
	ObservedJobs     int           `json:"observed_jobs"`
	Runners          []DrainRunner `json:"runners"`
	Truncated        bool          `json:"truncated,omitempty"`
}

type DrainRunner struct {
	Name          string `json:"name,omitempty"`
	Managed       bool   `json:"managed"`
	State         string `json:"state"`
	SignalledAt   *Time  `json:"signalled_at,omitempty"`
	Interrupted   bool   `json:"interrupted,omitempty"`
	TimeUncertain bool   `json:"time_uncertain,omitempty"`
}

// Cut retains the action outcome and safety counts even for a large fleet.
func (r *DrainResult) Cut() bool {
	d := r.Machine.Drain
	if d == nil || len(d.Runners) == 0 {
		return false
	}
	d.Runners = d.Runners[:len(d.Runners)-1]
	d.Truncated = true
	return true
}

var DrainResultSchema = Obj(map[string]Schema{
	"jobs_frozen_since": jobsFrozenSchema,
	"as_of":             asOfSchema,
	"changed":           Bool("Whether this call changed the drain intent."),
	"machine": Obj(map[string]Schema{
		"id": Str("Machine id."), "name": Untrusted("Display name."), "status": Enum("", "online", "busy", "offline"),
		"drain": Obj(map[string]Schema{
			"state": Str(""), "reason": Str(""), "until": Enum("", "undrain", "reboot"), "rev": Int(""),
			"requested_at": timeS(""), "reported_at": timeS(""), "drained_at": timeS(""), "stale": Bool(""),
			"jobs_started_since": Int(""), "observed_jobs": Int("Jobs on runners AgentSmith only watches. A reboot can interrupt them."),
			"runners": Arr(Obj(map[string]Schema{
				"name": Untrusted("Runner name."), "managed": Bool(""), "state": Str(""),
				"signalled_at": timeS(""), "interrupted": Bool(""), "time_uncertain": Bool(""),
			}, "managed", "state"), ""), "truncated": Bool("Some runners omitted."),
		}, "state", "until", "rev", "requested_at", "jobs_started_since", "observed_jobs", "runners"),
	}, "id", "name", "status"),
}, "as_of", "changed", "machine")
