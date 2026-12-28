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

func TestStartChargeNoForcedStop(t *testing.T) {
	for _, want := range []string{MaxUSD, SpendUnknown} {
		in := Input{Now: t0, Settings: rules(), Machines: []Machine{
			off("a", 1), off("b", 1), idle("c", 1, time.Minute),
		}, Spend: Spend{StartSeconds: map[string]int64{"a": 2700}, Failed: want == SpendUnknown}}
		in.Settings.MaxUSDPerDay = 0.50
		if got := Recheck(in, "b", false, ci); got.Reason != want {
			t.Fatalf("start: got %+v, want %s", got, want)
		}
		// No waiting job or cap exception. The only running machine
		// has not reached its ordinary idle threshold.
		if got := Decide(in); got.On != 1 || len(got.Actions) != 0 || Recheck(in, "c", true, "").Reason == "" {
			t.Fatalf("forced an early stop for %s: %+v", want, got)
		}
	}
}
