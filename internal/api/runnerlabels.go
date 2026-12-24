package api

import "time"

// RunnerLabels is the dashboard's inventory of known runner labels and,
// when filtered, the counts of runners matching the project, group and labels.
type RunnerLabels struct {
	GroupOptions []RunnerGroupOption          `json:"group_options"`
	GroupsStatus string                       `json:"groups_status"`
	Options      []string                     `json:"options"`
	Matching     RunnerLabelCounts            `json:"matching"`
	ByMachine    map[string]RunnerLabelCounts `json:"by_machine"`
	// MembershipAsOf is when GitHub last verified the oldest membership
	// behind Matching.MembershipLastKnown; absent with none, or when that
	// time is not known.
	MembershipAsOf *time.Time `json:"membership_as_of,omitempty"`
}

type RunnerGroupOption struct {
	Key   string `json:"key"`
	Owner string `json:"owner"`
	ID    int64  `json:"id"`
	Name  string `json:"name"`
}

type RunnerLabelCounts struct {
	Total    int `json:"total"`
	Online   int `json:"online"`
	Busy     int `json:"busy"`
	Reserved int `json:"reserved"`
	// The runners held on purpose, each in one of the three, in this order
	// (as Counts): Draining, on a machine with a drain, listening or not
	// (unless the drain was undone on the machine, DrainOverridden: that
	// holds nothing, and its runners are counted by their state, as offline
	// once the machine is);
	// MachineStopped, on a machine with a stop mark (Machine.Stopped);
	// Stopped, its own service stopped on purpose (Counts.Stopped). None of
	// them is online. The rest that is not online or Unknown is offline.
	Stopped        int `json:"stopped,omitempty"`
	Draining       int `json:"draining,omitempty"`
	MachineStopped int `json:"machine_stopped,omitempty"`
	// Unknown: runners of a serving machine whose last runner scan failed.
	// Every state here is the agent's, never GitHub's.
	Unknown int `json:"unknown,omitempty"`
	// MembershipLastKnown: of Total, runners counted through a runner group
	// whose membership GitHub has not verified recently.
	MembershipLastKnown int `json:"membership_last_known,omitempty"`
	// LabelsUnknown: runners the other filters select whose labels are not
	// known and don't all prove to match. Not in Total: they might match.
	LabelsUnknown int `json:"labels_unknown,omitempty"`
}
