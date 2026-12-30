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
		Spend: Spend{Since: t0.Truncate(24 * time.Hour), NotRecorded: []string{"a"}, StartSeconds: map[string]int64{"a": 2700}}}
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

// The bound of a machine without hours counts from where the day began,
// wherever that is. Without that there is no bound.
func TestStartChargeDayBegan(t *testing.T) {
	in := Input{Now: t0, Settings: rules(), Machines: []Machine{off("a", 1), off("b", 1)},
		Spend: Spend{Since: t0.Add(-25 * time.Hour), NotRecorded: []string{"a"}}}
	in.Settings.MaxUSDPerDay = 26
	if got := Recheck(in, "b", false, ci); got.Reason != "" {
		t.Fatal(got)
	}
	in.Settings.MaxUSDPerDay = 25.99
	if got := Recheck(in, "b", false, ci); got.Reason != MaxUSD {
		t.Fatal(got)
	}
	in.Settings.MaxUSDPerDay, in.Spend.Since = 1e6, time.Time{}
	if got := Recheck(in, "b", false, ci); got.Reason != SpendUnknown || got.Detail != "a" {
		t.Fatal(got)
	}
}

// A charge that belongs to no listed machine can't be priced: nothing is
// started, and the reason names the machine. No time charged is no reason.
func TestStartChargeUnmatched(t *testing.T) {
	unlisted := with(off("x", 1), func(m *Machine) { m.Listed = false })
	for _, c := range []struct {
		name     string
		machines []Machine
		spend    Spend
		want     string
	}{
		{"not in the inventory", nil, Spend{StartSeconds: map[string]int64{"x": 1}}, "x"},
		{"there, but not listed", []Machine{unlisted}, Spend{StartSeconds: map[string]int64{"x": 1}}, "x"},
		{"hours missing too", nil, Spend{NotRecorded: []string{"x"}, StartSeconds: map[string]int64{"x": 1}}, "x"},
		{"two", nil, Spend{StartSeconds: map[string]int64{"y": 1, "x": 1, "a": 1}}, "x, y"},
		{"no time charged", nil, Spend{StartSeconds: map[string]int64{"x": 0}}, ""},
		{"a listed machine", nil, Spend{StartSeconds: map[string]int64{"a": 1}}, ""},
	} {
		in := Input{Now: t0, Settings: rules(), Machines: append([]Machine{off("a", 1), off("b", 1)}, c.machines...),
			Demand: []Demand{waits("1", time.Hour)}, Spend: c.spend}
		check, d := Recheck(in, "b", false, ci), Decide(in)
		if c.want == "" {
			if check.Reason != "" || len(d.Actions) != 1 {
				t.Errorf("%s: recheck %+v, actions %v, refusals %v", c.name, check, d.Actions, d.Refusals)
			}
			continue
		}
		if check.Reason != SpendUnknown || check.Detail != c.want || len(d.Actions) != 0 || !slices.Contains(d.Refusals, check) {
			t.Errorf("%s: recheck %+v, actions %v, refusals %v", c.name, check, d.Actions, d.Refusals)
		}
	}
}

func TestStartChargeNoForcedStop(t *testing.T) {
	charged := map[string]int64{"a": 2700}
	noPrice := func(m *Machine) { m.USDPerHour = nil }
	for _, c := range []struct {
		name, want string
		spend      Spend
		change     func(*Machine) // of a, which was charged
	}{
		{"limit", MaxUSD, Spend{StartSeconds: charged}, nil},
		{"not read", SpendUnknown, Spend{StartSeconds: charged, Failed: true}, nil},
		{"no price", SpendUnknown, Spend{StartSeconds: charged}, noPrice},
		{"no match", SpendUnknown, Spend{StartSeconds: map[string]int64{"x": 2700}}, nil},
	} {
		a := off("a", 1)
		if c.change != nil {
			c.change(&a)
		}
		in := Input{Now: t0, Settings: rules(), Machines: []Machine{a, off("b", 1), idle("c", 1, time.Minute)}, Spend: c.spend}
		in.Settings.MaxUSDPerDay = 0.50
		if got := Recheck(in, "b", false, ci); got.Reason != c.want {
			t.Fatalf("%s, start: got %+v, want %s", c.name, got, c.want)
		}
		// No waiting job or cap exception. The only running machine
		// has not reached its ordinary idle threshold.
		if got := Decide(in); got.On != 1 || len(got.Actions) != 0 || Recheck(in, "c", true, "").Reason == "" {
			t.Fatalf("%s: forced an early stop: %+v", c.name, got)
		}
	}
}
