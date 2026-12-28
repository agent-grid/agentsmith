package mcp

// Views for get_routing and get_job.placement (SPEC.md §3.5). Reasons are
// fixed codes with ids and numbers; runner, machine, label and repo names
// go only in their own fields, never in prose.

// RoutingMachine is one machine's line for a job.
type RoutingMachine struct {
	Machine               MachineRef `json:"machine"`
	EligibleRunners       int        `json:"eligible_runners"`
	PossibleRunners       int        `json:"possible_runners,omitempty"`
	PossibleLabelsUnknown int        `json:"possible_labels_unknown,omitempty"`
	Reason                string     `json:"reason,omitempty"`
	MissingLabels         []string   `json:"missing_labels,omitempty"`
	OfflineSince          *Time      `json:"offline_since,omitempty"`
}

// RoutingJob is one workflow job.
type RoutingJob struct {
	Workflow              string           `json:"workflow"`
	Job                   string           `json:"job"`
	Labels                []string         `json:"labels"`
	Hosted                bool             `json:"hosted"`
	EligibleRunners       int              `json:"eligible_runners"`
	PossibleRunners       int              `json:"possible_runners"`
	PossibleLabelsUnknown int              `json:"possible_labels_unknown,omitempty"`
	UnplacedEligible      int              `json:"unplaced_eligible"`
	Machines              []RoutingMachine `json:"machines"`
	Rules                 []string         `json:"rules"`
}

// Routing is get_routing's result.
type Routing struct {
	JobsFrozenSince string             `json:"jobs_frozen_since,omitempty"` // first: see jobsFrozenSchema
	AsOf            Time               `json:"as_of"`
	Repo            string             `json:"repo"`
	Items           []RoutingJob       `json:"items"`
	Truncated       bool               `json:"truncated,omitempty"`
	LabelsUnknown   []LabelsUnknown    `json:"labels_unknown,omitempty"`
	RunnerList      *RunnerListProblem `json:"runner_list,omitempty"`
}

// LabelsUnknown counts runners whose labels could not be read, by where they
// are registered and why (UnknownReasons).
type LabelsUnknown struct {
	Scope   string `json:"scope"`
	Reason  string `json:"reason"`
	Runners int    `json:"runners"`
}

// RunnerListProblem is GitHub's last refusal to list a repo's runners.
type RunnerListProblem struct {
	CheckedAt  Time `json:"checked_at"`
	HTTPStatus int  `json:"http_status,omitempty"`
}

// UnknownReasons are why a runner's labels are not known (SPEC.md §3.5).
var UnknownReasons = []string{"list_refused", "list_not_read", "repo_not_watched", "not_listed", "groups_not_read", "not_in_groups", "registration_unknown"}

const unknownReasonText = "Why its labels could not be read: list_refused (GitHub refuses the repo's runner list: the credential needs admin access to the repo), list_not_read (not read yet), repo_not_watched, not_listed (the repo's list doesn't have it), groups_not_read (the org's runner groups could not be read), not_in_groups (no group read gives its labels), registration_unknown."

var labelsUnknownSchema = Arr(Obj(map[string]Schema{
	"scope":  Untrusted("Where they are registered: owner/repo or an org; empty when unknown."),
	"reason": Enum(unknownReasonText, UnknownReasons...), "runners": Int(""),
}, "scope", "reason", "runners"), "Runners whose labels could not be read, and why. Only labels of jobs they ran are proven; for any other job they are counted as possible. Absent when none.")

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

var routingReasons = []string{"no_runner", "label_mismatch", "offline", "draining", "drained", "stopped", "org_runner", "labels_unknown"}

var routingMachineSchema = Obj(map[string]Schema{
	"machine":                 machineRefSchema,
	"eligible_runners":        Int("Runners on this machine that can take it: every label, and registered to the repo or an org runner whose runner group is verified to allow it."),
	"possible_runners":        Int("Other runners that only might take it, never counted as eligible: org runners that match, group access not verified, and runners whose labels are not known."),
	"possible_labels_unknown": Int("Of possible_runners, those whose labels are not known and not all proven by jobs they ran. Absent when 0."),
	"reason":                  Enum("Why no runner here can take it, first that applies; absent when eligible_runners > 0. stopped: its matching runners are stopped on purpose.", routingReasons...),
	"missing_labels":          Arr(Untrusted(""), "With label_mismatch: the labels the closest runner lacks."),
	"offline_since":           timeS("With offline."),
}, "machine", "eligible_runners")

// RoutingSchema is get_routing's outputSchema.
var RoutingSchema = Obj(map[string]Schema{
	"jobs_frozen_since": jobsFrozenSchema,
	"truncated":         Bool("Cut to fit 64 KiB: narrow with workflow or job."),
	"as_of":             asOfSchema, "repo": Untrusted("owner/repo."),
	"items": Arr(Obj(map[string]Schema{
		"workflow": Untrusted("Workflow name."), "job": Untrusted("Job name."),
		"labels":           Arr(Untrusted(""), "Labels requested by the job in its latest run."),
		"hosted":           Bool("The labels name a GitHub-hosted image: no fleet runner can take it."),
		"eligible_runners": Int("Over all machines."), "possible_runners": Int("Runners that only might: org runners whose group access is not verified, and runners whose labels are not known."),
		"possible_labels_unknown": Int("Of possible_runners, those whose labels are not known. Absent when 0."),
		"unplaced_eligible":       Int("Matching runners GitHub lists that no machine with an agent reports."),
		"machines":                Arr(routingMachineSchema, "Machines with eligible runners first."),
		"rules":                   Arr(Str(""), "Routing rules in effect; none yet."),
	}, "workflow", "job", "labels", "hosted", "eligible_runners", "possible_runners", "unplaced_eligible", "machines", "rules"), "One per workflow job seen in the last 30 days."),
	"labels_unknown": labelsUnknownSchema,
	"runner_list": Obj(map[string]Schema{
		"checked_at": timeS("When it was refused."), "http_status": Int("GitHub's answer: 403 or 404; absent when not recorded."),
	}, "checked_at").With("description", "Set when GitHub refused to list the repo's runners the last time: the credential needs admin access to the repo (for a GitHub App, Administration: read). Its runners' labels are then not known."),
}, "as_of", "repo", "items")

// PlacementSchema is get_job's placement.
var PlacementSchema = Obj(map[string]Schema{
	"reason":           Enum("Why it landed there, from recorded facts.", "matched", "waited_busy", "hosted", "observed", "unknown"),
	"eligible":         Int("Eligible fleet runners for its labels now."),
	"idle":             Int("Of those, idle at the machine samples nearest its creation, or nearest when an approval or its concurrency group let it go."),
	"idle_approximate": Bool("Always true: idle comes from samples, not GitHub."),
	"runner":           Untrusted("The runner that took it."),
	"machine":          machineRefSchema,
	"queue_s":          Int("Seconds it waited."),
}, "reason", "eligible", "idle_approximate")
