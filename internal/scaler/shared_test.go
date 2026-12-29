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

func TestSharedRestart(t *testing.T) {
	for _, scenario := range []string{"unknown peer power", "unknown peer busy", "earlier refusal"} {
		t.Run(scenario, func(t *testing.T) {
			in := Input{Now: t0, Settings: rules(), Machines: []Machine{shared(idle("a", 1, time.Hour), false), shared(off("b", 1), true)}}
			in.Settings.Starts, in.Settings.Stops = true, true
			peer := off("c", 1)
			switch scenario {
			case "unknown peer power":
				peer.Power = PowerNotKnown
				in.Machines = append(in.Machines, peer)
			case "unknown peer busy":
				peer.Power, peer.Busy = On, BusyNotKnown
				in.Machines = append(in.Machines, peer)
			case "earlier refusal":
				in.Machines[1].CantStart = "tag_missing"
			}
			stop := Recheck(in, "a", true, "")
			before := Decide(in)
			in.Machines[0] = shared(off("a", 1), false)
			in.Demand = []Demand{waits("1", time.Hour)}
			after := Decide(in)

			if len(after.Actions) != 0 || len(before.Actions) != 0 || stop.Reason != LastOn || !slices.ContainsFunc(before.Refusals, func(r Refusal) bool { return r.Reason == LastOn }) {
				t.Error("counted an impossible restart")
			}
		})
	}
}

func TestSharedPeers(t *testing.T) {
	for _, tc := range []string{"working peer", "different wake with matching spare", "unlisted unknown", "busy without agent", "offline registration", "one affordable machine"} {
		t.Run(tc, func(t *testing.T) {
			in := Input{Now: t0, Settings: rules(), Demand: []Demand{waits("1", time.Hour)}}
			in.Settings.Starts = true
			a, b := shared(off("a", 1), true), shared(off("b", 1), true)
			switch tc {
			case "working peer", "different wake with matching spare":
				a.Slots = append(a.Slots, Slot{Serves: map[string]bool{"other": true}})
				in.Open = []Open{{ID: 7, Machine: "a", Requires: "other", At: t0.Add(-time.Minute), Takes: []string{"2"}}}
				if tc == "working peer" {
					a.Power = On
					a.Busy = Working
					a.Slots[0].Online, a.Slots[0].Working = true, true
				}
			case "unlisted unknown", "busy without agent", "offline registration":
				a.Listed = false
				a.WakeLabels = nil
				a.Power, a.Busy = On, BusyNotKnown
				if tc == "busy without agent" {
					a.ID = ""
					a.Slots[0].Online, a.Slots[0].Working = true, true
				}
				if tc == "offline registration" {
					a.Power = PowerNotKnown
					a.Slots[0].Offline = true
				}
			case "one affordable machine":
				in.Spend.USD = 99
			}
			in.Machines = []Machine{a, b}
			got := Decide(in)
			re := Recheck(in, "b", false, ci)

			switch tc {
			case "working peer", "busy without agent", "offline registration":
				if len(got.Actions) != 1 || got.Actions[0].Machine != "b" || re.Reason != "" {
					t.Error("working listener treated as spare")
				}
			case "different wake with matching spare":
				if len(got.Actions) != 0 || re.Reason != RouteCovered {
					t.Error("spare on the way not counted consistently")
				}
			case "unlisted unknown":
				if len(got.Actions) != 0 || re.Reason != BusyUnknown {
					t.Error("unlisted peer with unknown busy state ignored")
				}
			case "one affordable machine":
				if len(got.Actions) != 1 || len(got.Refusals) != 0 {
					t.Error("spurious refusal")
				}
			}
		})
	}
}
