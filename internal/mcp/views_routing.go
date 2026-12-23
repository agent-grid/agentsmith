package mcp

// Views for get_routing and get_job.placement (SPEC.md §3.5). Reasons are
// fixed codes with ids and numbers; runner, machine, label and repo names
// go only in their own fields, never in prose.

// RoutingMachine is one machine's line for a job.
type RoutingMachine struct {
	Machine         MachineRef `json:"machine"`
	EligibleRunners int        `json:"eligible_runners"`
	PossibleRunners int        `json:"possible_runners,omitempty"`
	Reason          string     `json:"reason,omitempty"`
	MissingLabels   []string   `json:"missing_labels,omitempty"`
	OfflineSince    *Time      `json:"offline_since,omitempty"`
}

// RoutingJob is one workflow job.
type RoutingJob struct {
	Workflow         string           `json:"workflow"`
	Job              string           `json:"job"`
	Labels           []string         `json:"labels"`
	Hosted           bool             `json:"hosted"`
	EligibleRunners  int              `json:"eligible_runners"`
	PossibleRunners  int              `json:"possible_runners"`
	UnplacedEligible int              `json:"unplaced_eligible"`
	Machines         []RoutingMachine `json:"machines"`
	Rules            []string         `json:"rules"`
}

// Routing is get_routing's result.
type Routing struct {
	AsOf      Time         `json:"as_of"`
	Repo      string       `json:"repo"`
	Items     []RoutingJob `json:"items"`
	Truncated bool         `json:"truncated,omitempty"`
}

// Cut implements Pager.
func (r *Routing) Cut() bool { return cutTail(&r.Items, &r.Truncated) }

// Placement is get_job's placement.
type Placement struct {
	Reason          string      `json:"reason"`
	Eligible        int         `json:"eligible"`
	Idle            *int        `json:"idle,omitempty"`
	IdleApproximate bool        `json:"idle_approximate"`
	Runner          string      `json:"runner,omitempty"`
	Machine         *MachineRef `json:"machine,omitempty"`
	QueueS          *int64      `json:"queue_s,omitempty"`
}

var routingReasons = []string{"no_runner", "label_mismatch", "offline", "draining", "drained", "org_runner"}

var routingMachineSchema = Obj(map[string]Schema{
	"machine":          machineRefSchema,
	"eligible_runners": Int("Runners on this machine that can take it: every label, and registered to the repo or an org runner whose runner group is verified to allow it."),
	"possible_runners": Int("Other org runners that match: group access not verified, so possibly eligible, never counted as eligible."),
	"reason":           Enum("Why no runner here can take it, first that applies; absent when eligible_runners > 0.", routingReasons...),
	"missing_labels":   Arr(Untrusted(""), "With label_mismatch: the labels the closest runner lacks."),
	"offline_since":    timeS("With offline."),
}, "machine", "eligible_runners")

// RoutingSchema is get_routing's outputSchema.
var RoutingSchema = Obj(map[string]Schema{
	"truncated": Bool("Cut to fit 64 KiB: narrow with workflow or job."),
	"as_of":     timeS("Server time."), "repo": Untrusted("owner/repo."),
	"items": Arr(Obj(map[string]Schema{
		"workflow": Untrusted("Workflow name."), "job": Untrusted("Job name."),
		"labels":           Arr(Untrusted(""), "Labels requested by the job in its latest run."),
		"hosted":           Bool("The labels name a GitHub-hosted image: no fleet runner can take it."),
		"eligible_runners": Int("Over all machines."), "possible_runners": Int("Org runners whose group access is not verified: possibly eligible."),
		"unplaced_eligible": Int("Matching runners GitHub lists that no machine with an agent reports."),
		"machines":          Arr(routingMachineSchema, "Machines with eligible runners first."),
		"rules":             Arr(Str(""), "Routing rules in effect; none yet."),
	}, "workflow", "job", "labels", "hosted", "eligible_runners", "possible_runners", "unplaced_eligible", "machines", "rules"), "One per workflow job seen in the last 30 days."),
}, "as_of", "repo", "items")

// PlacementSchema is get_job's placement.
var PlacementSchema = Obj(map[string]Schema{
	"reason":           Enum("Why it landed there, from recorded facts.", "matched", "waited_busy", "hosted", "observed", "unknown"),
	"eligible":         Int("Eligible fleet runners for its labels now."),
	"idle":             Int("Of those, idle at the machine samples nearest its creation."),
	"idle_approximate": Bool("Always true: idle comes from samples, not GitHub."),
	"runner":           Untrusted("The runner that took it."),
	"machine":          machineRefSchema,
	"queue_s":          Int("Seconds it waited."),
}, "reason", "eligible", "idle_approximate")
