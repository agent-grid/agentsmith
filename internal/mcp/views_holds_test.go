package mcp

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/scaler"
)

// scalerHoldsForm is the example of SPEC.md §5.5 "Holds before a stop".
// Programs outside are built against it: a change here is a change for them.
const scalerHoldsForm = `{
  "as_of": "2026-12-28T09:15:00Z",
  "complete": true,
  "last_decision_at": "2026-12-28T09:14:31Z",
  "hold_label": "stop-hold",
  "holds": [
    {
      "id": "12",
      "machine_id": "m_0a1b2c3d",
      "phase": "hold",
      "since": "2026-12-28T09:12:04Z",
      "runners": [
        {"github_id": 101, "name": "build-1-a", "scope": "acme", "labels": ["linux-checks", "Docs"]},
        {"github_id": 101, "name": "build-1-b", "scope": "acme/web", "labels": ["linux-checks"]}
      ]
    }
  ]
}`

// The type writes exactly the fixed form, and the schema admits nothing else.
func TestScalerHoldsForm(t *testing.T) {
	at := func(h, m, s int) Time { return Time(time.Date(2026, 12, 28, h, m, s, 0, time.UTC)) }
	decided := at(9, 14, 31)
	got, err := json.Marshal(&ScalerHolds{
		AsOf: at(9, 15, 0), Complete: true, LastDecisionAt: &decided, HoldLabel: scaler.StopHoldLabel,
		Holds: []ScalerHold{{ID: "12", MachineID: "m_0a1b2c3d", Phase: scaler.HoldWanted, Since: at(9, 12, 4), Runners: []HeldRunner{
			{GitHubID: 101, Name: "build-1-a", Scope: "acme", Labels: []string{"linux-checks", "Docs"}},
			{GitHubID: 101, Name: "build-1-b", Scope: "acme/web", Labels: []string{"linux-checks"}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var want bytes.Buffer
	if err := json.Compact(&want, []byte(scalerHoldsForm)); err != nil {
		t.Fatal(err)
	}
	if string(got) != want.String() {
		t.Fatalf("the form changed:\n got %s\nwant %s", got, want.String())
	}
	if err := ScalerHoldsSchema.ValidateJSON(got); err != nil {
		t.Fatal(err)
	}

	form := func() (top, hold, runner map[string]any) {
		if err := json.Unmarshal([]byte(scalerHoldsForm), &top); err != nil {
			t.Fatal(err)
		}
		hold = top["holds"].([]any)[0].(map[string]any)
		return top, hold, hold["runners"].([]any)[0].(map[string]any)
	}
	for i, level := range []string{"answer", "hold", "runner"} {
		at := func() (map[string]any, map[string]any) {
			top, hold, runner := form()
			return top, []map[string]any{top, hold, runner}[i]
		}
		_, fields := at()
		for field := range fields {
			top, m := at()
			delete(m, field)
			if err := ScalerHoldsSchema.Validate(top); (err == nil) != (field == "last_decision_at") {
				t.Errorf("%s without %s: %v", level, field, err)
			}
		}
		top, m := at()
		m["more"] = "x"
		if ScalerHoldsSchema.Validate(top) == nil {
			t.Errorf("%s: a field that is not in the form passes", level)
		}
	}
	for phase, ok := range map[string]bool{scaler.HoldWanted: true, scaler.HoldSent: true, scaler.HoldRelease: true, "closed": false, "": false} {
		top, hold, _ := form()
		hold["phase"] = phase
		if err := ScalerHoldsSchema.Validate(top); (err == nil) != ok {
			t.Errorf("phase %q: %v", phase, err)
		}
	}
}

// Without a decision since the start the field is absent; without a hold the
// list is empty, never missing or null.
func TestScalerHoldsFormEmpty(t *testing.T) {
	got, err := json.Marshal(&ScalerHolds{AsOf: Time(time.Date(2026, 12, 28, 9, 15, 0, 0, time.UTC)), Complete: true, HoldLabel: scaler.StopHoldLabel, Holds: []ScalerHold{}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"as_of":"2026-12-28T09:15:00Z","complete":true,"hold_label":"stop-hold","holds":[]}`; string(got) != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	if err := ScalerHoldsSchema.ValidateJSON(got); err != nil {
		t.Fatal(err)
	}
	if ScalerHoldsSchema.ValidateJSON([]byte(strings.Replace(string(got), "[]", "null", 1))) == nil {
		t.Fatal("holds: null passes")
	}
}

// The list is never cut to fit: it is no Pager.
func TestScalerHoldsIsNeverCut(t *testing.T) {
	if _, ok := any(&ScalerHolds{}).(Pager); ok {
		t.Fatal("scaler_holds can be cut")
	}
}
