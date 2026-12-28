package scaler

import (
	"slices"
	"testing"
	"time"
)

func TestStartChargeUnknown(t *testing.T) {
	for _, readFailed := range []bool{false, true} {
		m := off("a", 1)
		if !readFailed {
			m.USDPerHour = nil
		}
		in := Input{Now: t0, Settings: rules(), Machines: []Machine{m, off("b", 1)},
			Demand: []Demand{waits("1", time.Hour)}, Spend: Spend{Failed: readFailed, StartSeconds: map[string]int64{"a": 2700}}}
		check := Recheck(in, "b", false, ci)
		d := Decide(in)
		if check.Reason != SpendUnknown || !readFailed && check.Detail != "a" || len(d.Actions) > 0 || !slices.Contains(d.Refusals, check) {
			t.Fatalf("failed=%t, recheck=%+v actions=%v refusals=%v", readFailed, check, d.Actions, d.Refusals)
		}
	}
}

func TestStartChargeOpen(t *testing.T) {
	in := Input{Now: t0, Settings: rules(), Machines: []Machine{off("a", 1), off("b", 1)},
		Spend: Spend{NotRecorded: []string{"a"}, StartSeconds: map[string]int64{"a": 2700}}}
	// The full-day bound at noon includes a prior closed request.
	in.Settings.MaxUSDPerDay = 13
	if got := Recheck(in, "b", false, ci); got.Reason != "" {
		t.Fatal(got)
	}
	in.Settings.MaxUSDPerDay = 12.99
	if got := Recheck(in, "b", false, ci); got.Reason != MaxUSD {
		t.Fatal(got)
	}
}
