package scaler

import (
	"testing"
	"time"
)

func TestHandsoffIdle(t *testing.T) {
	set := rules()
	set.Idle = 7 * time.Minute
	m := idle("first", 1, 8*time.Minute)
	m.IdleFloor = 15 * time.Minute
	for _, tc := range []struct {
		age time.Duration
		due bool
	}{
		{7 * time.Minute, false}, {8 * time.Minute, false}, {15*time.Minute - time.Nanosecond, false}, {15 * time.Minute, true},
	} {
		m.IdleFrom = t0.Add(-tc.age)
		if got, _ := CantStop(m, set, t0); got != tc.due {
			t.Errorf("idle %s: due=%t", tc.age, got)
		}
	}
	set.Idle = 16 * time.Minute
	if due, _ := CantStop(m, set, t0); due {
		t.Error("shortened pool idle time")
	}
}

func TestHandsoffDecision(t *testing.T) {
	for _, live := range []bool{false, true} {
		in := Input{Settings: rules(), Now: t0, Machines: []Machine{idle("first", 1, time.Hour), off("second", 1), off("third", 2)}}
		in.Settings.Starts, in.Settings.Stops = live, live
		in.Machines[0].HandsOff, in.Machines[1].HandsOff = true, true
		if actions := Decide(in).Actions; len(actions) != 0 {
			t.Fatalf("stopped excluded machine: %+v", actions)
		}
		in.Demand = []Demand{waits("1", time.Hour)}
		if r := Recheck(in, "first", true, ""); r.Reason != HandsOff {
			t.Fatal(r)
		}
		if r := Recheck(in, "second", false, ci); r.Reason != HandsOff {
			t.Fatal(r)
		}
		a := Decide(in).Actions
		if len(a) != 1 || a[0].Machine != "third" || a[0].Stop {
			t.Fatalf("expected only healthy alternative: %+v", a)
		}
	}
}
