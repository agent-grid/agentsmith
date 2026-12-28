package scaler

import (
	"slices"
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

func TestHandsoffPreview(t *testing.T) {
	for _, c := range []string{"start", "stop", "longer wait"} {
		t.Run(c, func(t *testing.T) {
			in := Input{Now: t0, Settings: rules(), Machines: []Machine{idle("first", 1, 8*time.Minute), off("second", 2)}}
			in.Settings.Starts, in.Settings.Stops = false, false
			in.Settings.Idle = 7 * time.Minute
			o := Open{ID: 1, Machine: "first", DryRun: true, Stop: c != "start", At: t0.Add(-time.Minute)}
			if !o.Stop {
				in.Machines[0] = off("first", 1)
				in.Demand = []Demand{waits("1", time.Hour)}
				o.Takes = []string{"1"}
			}
			in.Open = []Open{o}
			if c == "longer wait" {
				in.Machines[0].IdleFloor = 15 * time.Minute
			} else {
				in.Machines[0].HandsOff = true
			}
			d := Decide(in)
			if len(d.Ended) != 1 || d.Ended[0].How != EndDone {
				t.Fatalf("stale preview: %+v", d)
			}
			if o.Stop && len(d.Actions) != 0 || !o.Stop && (len(d.Actions) != 1 || d.Actions[0].Machine != "second") {
				t.Fatal(d.Actions)
			}
		})
	}
}

func TestHandsoffEstimate(t *testing.T) {
	in := Input{Settings: rules(), Now: t0, Machines: []Machine{off("a", 6), off("b", 6)}, Demand: []Demand{waits("1", 5*time.Minute), waits("2", 4*time.Minute)}}
	in.Settings.StartTime = 2 * time.Minute
	in.Machines[1].IdleFloor = 15 * time.Minute
	e := Decide(in).Actions[0].Steps[0]
	if len(e.MachineIdleS) != 2 || e.MachineIdleS[0]+e.MachineIdleS[1] != 1500 || *e.USD < 2.89 || *e.USD > 2.91 {
		t.Fatal(e)
	}
}
func TestHandsoffRefusal(t *testing.T) {
	for _, why := range []string{HandsOff, Draining, BusyUnknown} {
		m := idle("first", 1, time.Hour)
		m.HandsOff, m.Draining, m.Busy, m.BusyWhy = why == HandsOff, why == Draining, BusyNotKnown, "list_old"
		in := Input{Settings: rules(), Now: t0, Machines: []Machine{m}}
		for _, r := range []Refusal{Decide(in).Refusals[0], Recheck(in, m.ID, true, "")} {
			if r.Reason != why || (r.Detail == "list_old") != (why == BusyUnknown) {
				t.Fatal(r)
			}
		}
	}
}

func TestHandsoffRoute(t *testing.T) {
	m := idle("unrelated", 1, time.Hour)
	m.Slots[0].Serves = map[string]bool{"other": true}
	m.Covers = []string{"other"}
	in := Input{Now: t0, Settings: rules(), HandsOffVersion: 1, Machines: []Machine{off("reserved", 1), m}, Demand: []Demand{waits("1", time.Hour)}}
	in.Machines[0].HandsOff = true
	// With starts disabled the last runner for "other" still has to
	// stay on. Only remove the pool-wide wait, never that safety check.
	if r := Recheck(in, m.ID, true, ""); r.Reason != LastOn || r.Requires != "other" {
		t.Fatalf("last runner lost its protection: %+v", r)
	}
	in.Settings.Starts, in.Settings.Stops = true, true
	if r := Recheck(in, m.ID, true, ""); r.Reason != "" {
		t.Fatalf("unrelated runner still held: %+v", r)
	}
	if a := Decide(in).Actions; len(a) != 1 || !a[0].Stop || a[0].Machine != "unrelated" {
		t.Fatal(a)
	}
	if len(in.ExcludedRoutes()["reserved"]) != 1 {
		t.Fatal(in.ExcludedRoutes())
	}
	in.Machines = append(in.Machines, off("alternative", 3))
	if !in.LongWait(in.Demand[0]) || len(in.ExcludedRoutes()) != 0 {
		t.Fatal(in.ExcludedRoutes())
	}
	if r := Recheck(in, m.ID, true, ""); r.Reason != WorkWaits {
		t.Fatalf("ordinary route should hold stops again: %+v", r)
	}
}

func TestHandsoffReleased(t *testing.T) {
	o := Open{ID: 5, Machine: "first", At: t0.Add(-20 * time.Minute), Sent: t0.Add(-20 * time.Minute), Confirmed: t0, Released: true, Takes: []string{"1"}}
	in := Input{Now: t0, Settings: rules(), Open: []Open{o}, Machines: []Machine{off("first", 1)}, Demand: []Demand{waits("1", time.Hour)}}
	if o.Expired(t0) || !o.Expired(t0.Add(StartTimeout)) {
		t.Error("releasing work shortened the listener deadline")
	}
	if !slices.Contains(in.ReleasedStarts(), o.ID) {
		t.Error("missing runner blocks replacement")
	}
	in.Machines[0] = idle("first", 1, time.Minute)
	if len(in.ReleasedStarts()) != 0 {
		t.Error("returned runner permits replacement")
	}
	in.Open[0].Confirmed = time.Time{}
	in.Open[0].PendingRequest = true
	if len(in.ReleasedStarts()) != 0 {
		t.Error("pending runner permits replacement")
	}
	in.Machines[0].HandsOff = true
	in.HandsOffVersion = 1
	if len(in.ExcludedRoutes()) != 0 {
		t.Error("online runner should not blame the exclusion")
	}
	in.Machines[0] = off("first", 1)
	in.Machines[0].HandsOff = true
	in.Demand[0].Since = t0
	if len(in.ExcludedRoutes()) != 0 {
		t.Error("job has not waited long enough")
	}
}
