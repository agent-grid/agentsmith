package api

import "time"

// Routing (SPEC.md §3.5 "Routing: see where jobs can run"): which fleet
// runners can take each job of a repo, and why a machine can't. Reasons are
// fixed codes and names sit in their own fields; the dashboard builds the
// sentences.

// Routing reasons (RoutingMachine.Reason), first that applies.
const (
	RoutingNoRunner      = "no_runner"      // no runner for this repo on the machine
	RoutingLabelMismatch = "label_mismatch" // its runners lack MissingLabels
	RoutingOffline       = "offline"        // matching runners, machine offline
	RoutingDraining      = "draining"       // matching runners, machine draining
	RoutingDrained       = "drained"        // matching runners, machine drained
	RoutingOrgRunner     = "org_runner"     // only org runners match whose group access is not verified: possibly eligible
)

// Routing is GET /api/ui/repos/{owner}/{repo}/routing.
type Routing struct {
	Repo  string       `json:"repo"`
	AsOf  time.Time    `json:"as_of"`
	Items []RoutingJob `json:"items"`
}

// RoutingJob is one workflow job, by its latest label set in the last 30
// days.
type RoutingJob struct {
	Workflow string   `json:"workflow"`
	Job      string   `json:"job"`
	Labels   []string `json:"labels"`
	// Hosted: the label set names a GitHub-hosted image and not
	// self-hosted, so no fleet runner can take it.
	Hosted           bool             `json:"hosted"`
	EligibleRunners  int              `json:"eligible_runners"`  // over all machines
	PossibleRunners  int              `json:"possible_runners"`  // org runners whose group access is not verified: never counted as eligible
	UnplacedEligible int              `json:"unplaced_eligible"` // matching runners GitHub lists that no machine reports
	Machines         []RoutingMachine `json:"machines"`
	Rules            []string         `json:"rules"` // rules in effect; none in phase 1
}

// RoutingMachine is one machine's line for a job. EligibleRunners counts
// runners registered to the repo and org runners whose runner group is
// verified to allow it; PossibleRunners the other matching org runners,
// beside eligible ones too.
type RoutingMachine struct {
	MachineID       string     `json:"machine_id"`
	Machine         string     `json:"machine"`
	EligibleRunners int        `json:"eligible_runners"`
	PossibleRunners int        `json:"possible_runners,omitempty"`
	Reason          string     `json:"reason,omitempty"` // Routing*; "" when eligible_runners > 0
	MissingLabels   []string   `json:"missing_labels,omitempty"`
	OfflineSince    *time.Time `json:"offline_since,omitempty"`
}

// Placement reasons.
const (
	PlacementMatched    = "matched"     // ran on an eligible fleet runner
	PlacementWaitedBusy = "waited_busy" // waited while every eligible runner was busy
	PlacementHosted     = "hosted"      // ran on GitHub-hosted: its labels match no fleet runner
	PlacementObserved   = "observed"    // ran on an observed (not managed) fleet runner
	PlacementUnknown    = "unknown"     // not picked up, or a runner we cannot see
)

// Placement is GET /api/ui/jobs/{id}/placement: why a job landed where it
// did, from recorded facts only, never a guess at GitHub's choice.
type Placement struct {
	JobID  int64    `json:"job_id"`
	Reason string   `json:"reason"` // Placement*
	Labels []string `json:"labels"`
	// Eligible is the eligible runners for its labels now (runner history is
	// not kept); Idle how many of them were idle at the sample nearest the
	// job's creation, approximate.
	Eligible        int      `json:"eligible"`
	Idle            *int     `json:"idle,omitempty"`
	IdleApproximate bool     `json:"idle_approximate"`
	Runner          string   `json:"runner,omitempty"`
	RunnerID        *int64   `json:"runner_id,omitempty"`
	Machine         string   `json:"machine,omitempty"`
	MachineID       string   `json:"machine_id,omitempty"`
	QueueS          *float64 `json:"queue_s,omitempty"`
	RanOn           string   `json:"ran_on,omitempty"`
}
