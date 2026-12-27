package scaler

import (
	"slices"
	"testing"
	"time"
)

func shared(m Machine, allowed bool) Machine {
	m.WakeLabels = []string{"check"}
	m.Wake = map[string]bool{ci: allowed}
	return m
}

func TestSharedWakeAndCoverage(t *testing.T) {
	set := rules()
	set.Starts, set.Stops = true, true
	in := Input{Settings: set, Now: t0, Demand: []Demand{waits("1", time.Hour)}}
	a, b := shared(off("a", 1), true), shared(off("b", 2), true)
	in.Machines = []Machine{a, b}
	if got := did(Decide(in)); !slices.Equal(got, []string{"start a"}) {
		t.Fatal(got)
	}
	in.Machines[0] = shared(idle("a", 1, time.Minute), false)
	if got := Decide(in); len(got.Actions) != 0 {
		t.Fatalf("already free: %v", did(got))
	}
	if got := Recheck(in, "b", false, ci); got.Reason != RouteCovered {
		t.Fatal(got)
	}
	in.Machines[0].Power = PowerNotKnown
	if got := Recheck(in, "b", false, ci); got.Reason != BusyUnknown {
		t.Fatal(got)
	}
	in.Machines[0] = shared(busy("a", 1), false)
	if got := did(Decide(in)); !slices.Equal(got, []string{"start b"}) {
		t.Fatal(got)
	}
	in.Machines[1] = shared(b, false)
	if got := Recheck(in, "b", false, ci); got.Reason != WakeLabels {
		t.Fatal(got)
	}
	if got := did(Decide(in)); !slices.Contains(got, "no start b wake_labels") {
		t.Fatal(got)
	}
	in.Demand = nil
	in.Machines = []Machine{shared(idle("a", 1, time.Hour), false)}
	if got := Recheck(in, "a", true, ""); got.Reason != LastOn {
		t.Fatal(got)
	}
	in.Machines = append(in.Machines, b)
	if got := Recheck(in, "a", true, ""); got.Reason != "" {
		t.Fatal(got)
	}
	in.Machines[1].Hold = "paused"
	if got := Recheck(in, "a", true, ""); got.Reason != LastOn {
		t.Fatal(got)
	}
}

func TestSharedStartListener(t *testing.T) {
	real := Open{ID: 7, Machine: "a", Requires: ci, At: t0.Add(-time.Minute), Confirmed: t0.Add(-time.Second), Takes: []string{"1"}}
	m := shared(listedAt(booting("a"), t0), true)
	m.AgentBusy = true
	m.Slots = append(m.Slots, Slot{ListAt: t0, Online: true, Working: true, Serves: map[string]bool{"other": true}})
	// Restored action without the original job. Only an eligible listener counts.
	in := Input{Settings: rules(), Now: t0, Machines: []Machine{m}, Open: []Open{real}}
	if got := Decide(in).Ended; len(got) != 0 {
		t.Fatal(got)
	}
	m.Slots[0].Online = true
	if got := Decide(in).Ended; len(got) != 0 {
		t.Fatal("no heartbeat after the start")
	}
	in.Machines[0].Heartbeat = t0
	m.Slots[0].ListAt = real.At
	if got := Decide(in).Ended; len(got) != 0 {
		t.Fatal(got)
	}
	m.Slots[0].ListAt = t0
	if got := Decide(in).Ended; !slices.Equal(got, []End{{7, EndOn}}) {
		t.Fatal(got)
	}
	m.Slots[0].Online = false
	in.Now = t0.Add(StartTimeout)
	if got := Decide(in).Ended; len(got) != 0 {
		t.Fatal("stale listing should not prove failure")
	}
	for i := range m.Slots {
		m.Slots[i].ListAt = in.Now
	}
	if got := Decide(in).Ended; !slices.Equal(got, []End{{7, EndFailed}}) {
		t.Fatal(got)
	}
}

func TestSharedStartPreservesSlot(t *testing.T) {
	m := shared(off("a", 1), true)
	m.Slots = append([]Slot{{Serves: map[string]bool{"other": true}}}, m.Slots...)
	open := Open{ID: 7, Machine: "a", Requires: ci, At: t0.Add(-time.Minute), Takes: []string{"1"}}
	in := Input{Settings: rules(), Now: t0, Machines: []Machine{m, shared(off("b", 2), true)}, Open: []Open{open}, Demand: []Demand{waits("1", time.Hour), waits("2", time.Hour)}}
	if got := did(Decide(in)); !slices.Equal(got, []string{"no start b route_covered"}) {
		t.Fatal(got)
	}
	in.Demand = in.Demand[1:]
	if got := Decide(in).Actions; len(got) != 0 {
		t.Fatalf("cancelled job kept its slot: %v", got)
	}
}
