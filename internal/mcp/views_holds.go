package mcp

import "github.com/agent-grid/agentsmith/internal/scaler"

// ScalerHolds is scaler_holds's result. Programs that change runners' labels
// act on it, so its form is fixed (SPEC.md §5.5 "Holds before a stop"). It is
// no Pager on purpose: a list that does not fit is an error, never a shorter one.
type ScalerHolds struct {
	AsOf           Time         `json:"as_of"`
	Complete       bool         `json:"complete"`
	LastDecisionAt *Time        `json:"last_decision_at,omitempty"`
	HoldLabel      string       `json:"hold_label"`
	Holds          []ScalerHold `json:"holds"`
}

// ScalerHold is one machine that is held before a stop.
type ScalerHold struct {
	ID        string       `json:"id"`
	MachineID string       `json:"machine_id"`
	Phase     string       `json:"phase"`
	Since     Time         `json:"since"`
	Runners   []HeldRunner `json:"runners"`
}

// HeldRunner is a runner of a held machine with the labels to put back. Its
// name, scope and labels are exactly GitHub's, never cleaned: a program
// compares them with GitHub's answer and writes the labels back.
type HeldRunner struct {
	GitHubID int64    `json:"github_id"`
	Name     string   `json:"name"`
	Scope    string   `json:"scope"`
	Labels   []string `json:"labels"`
}

// ScalerHoldsSchema is scaler_holds's outputSchema.
var ScalerHoldsSchema = Obj(map[string]Schema{
	"as_of":            timeS("When this reply was built: the holds were read then, all in one transaction."),
	"complete":         Bool("Always true: holds has every hold that is not closed. A list that can't be read whole is a tool error, never a shorter list."),
	"last_decision_at": timeS("When the scaler last finished a decision with everything read that it needs. One that was skipped or failed does not count. Absent: none since the server started."),
	"hold_label":       Str("The one label that a held runner has, and no other."),
	"holds": Arr(Obj(map[string]Schema{
		"id":         Str("This hold's number, as text. A later hold of the same machine has a higher one."),
		"machine_id": Str("Machine id (m_…)."),
		"phase": Enum("hold: the runners are to have only hold_label. stop_sent: a stop may be under way; change nothing. release: put labels back.",
			scaler.HoldWanted, scaler.HoldSent, scaler.HoldRelease),
		"since": timeS("When this phase began; for hold, when it was asked for."),
		"runners": Arr(Obj(map[string]Schema{
			"github_id": Int("GitHub's id of the runner, unique only in its scope."),
			"name":      Untrusted("As GitHub gives it."),
			"scope":     Untrusted("Where it is registered: owner, or owner/repo."),
			"labels":    Arr(Untrusted(""), "Its labels before the hold was asked for, exactly as GitHub gave them."),
		}, "github_id", "name", "scope", "labels"), "Every runner of the machine."),
	}, "id", "machine_id", "phase", "since", "runners"), "Every hold that is not closed, oldest first. One that is gone from the list is closed: GitHub shows its runners' labels again."),
}, "as_of", "complete", "hold_label", "holds")
