package scaler

import (
	"slices"
	"testing"
	"time"
)

func roomInput() Input {
	set := rules()
	set.Starts, set.Stops, set.MaxOn = true, true, 1
	a := idle("a", 2, time.Hour)
	a.Slots[0].Serves, a.Covers = map[string]bool{docs: true}, nil
	b := off("b", 1)
	b.RoomServes = map[string]bool{ci: true}
	return Input{Now: t0, Settings: set, Machines: []Machine{a, b}, Demand: []Demand{waits("1", time.Hour)}}
}

func TestRoomForWait(t *testing.T) {
	for _, cap := range []string{MaxOn, MaxUSD} {
		t.Run(cap, func(t *testing.T) {
			in := roomInput()
			if cap == MaxUSD {
				in.Settings.MaxOn, in.Settings.MaxUSDPerDay = 3, 2
			}
			d := Decide(in)
			if len(d.Actions) != 1 || !d.Actions[0].Stop || d.Actions[0].Machine != "a" ||
				!slices.Equal(d.Actions[0].Demand, []string{"1"}) || d.On != 1 ||
				!slices.Contains(d.Refusals, Refusal{Reason: cap, Requires: ci}) {
				t.Fatalf("expected one stop to make room and no start: %+v", d)
			}
			// A restart can see the stop row and an offline listener before
			// the cloud confirms off. Both caps must still charge for a.
			in.Machines[0].Power = Off
			in.Open = []Open{{Machine: "a", Stop: true, At: t0}}
			if d := Decide(in); len(d.Actions) != 0 || d.On != 1 {
				t.Fatalf("released before confirmation: %+v", d)
			}
			in.Open = nil
			if d := Decide(in); len(d.Actions) != 1 || d.Actions[0].Stop || d.Actions[0].Machine != "b" || d.On != 1 {
				t.Fatalf("did not replan after confirmation: %+v", d)
			}
		})
	}
	in := roomInput()
	c := in.Machines[0]
	c.ID, c.USDPerHour = "c", usd(3)
	in.Machines = append(in.Machines, c)
	in.Settings.MaxOn = 2
	if d := Decide(in); len(d.Actions) != 1 || !d.Actions[0].Stop || d.Actions[0].Machine != "c" {
		t.Fatalf("expected only the more expensive stop: %+v", d)
	}
	in.Open = []Open{{Machine: "c", Stop: true, At: t0}}
	if d := Decide(in); len(d.Actions) != 0 {
		t.Fatalf("another stop in flight: %+v", d)
	}
}

func TestRoomHeldRun(t *testing.T) {
	in := roomInput()
	held := unsure("2")
	held.Held = true
	in.Demand = append(in.Demand, held)
	check := func(want bool) {
		t.Helper()
		d := Decide(in)
		got := len(d.Actions) == 1 && d.Actions[0].Stop && d.Actions[0].Machine == "a" && d.Actions[0].Room == MaxOn &&
			slices.Equal(d.Actions[0].Demand, []string{"1"})
		if got != want || !want && len(d.Actions) != 0 {
			t.Fatalf("expected room stop %t with %+v, got %+v", want, in.Demand, d)
		}
		r := RecheckRoom(in, "a", ci, MaxOn, []string{"1"})
		if (r.Reason == "") != want {
			t.Fatalf("recheck for %+v: %+v", in.Demand, r)
		}
	}
	check(true)
	in.Demand[1].Requires = docs
	check(false)
	in.Demand[1].Requires = ci
	in.Demand[1].Unknown = true
	check(false)

	// Without the ready job, nothing holds the ordinary idle stop on a.
	// The held job alone must neither make room nor authorize a wake.
	in.Demand = []Demand{held}
	d := Decide(in)
	if len(d.Actions) != 1 || !d.Actions[0].Stop || d.Actions[0].Machine != "a" ||
		d.Actions[0].Room != "" || len(d.Actions[0].Demand) != 0 {
		t.Fatalf("expected an ordinary idle stop only, got %+v", d)
	}
	if r := RecheckRoom(in, "a", ci, MaxOn, []string{"2"}); r.Reason != WorkWaits {
		t.Fatalf("held job supplied a trigger: %+v", r)
	}
	in.Machines[0].Power = Off
	if d := Decide(in); len(d.Actions) != 0 {
		t.Fatalf("held job started a machine: %+v", d)
	}
}

func TestRoomGuards(t *testing.T) {
	for name, change := range map[string]func(*Input){
		"fits":                             func(in *Input) { in.Machines[0].Slots[0].Serves[ci] = true },
		"new job fits":                     func(in *Input) { in.Demand = append(in.Demand, Demand{ID: "2", Since: t0, Requires: docs}) },
		"unknown request":                  func(in *Input) { in.Demand = append(in.Demand, Demand{ID: "2", Unknown: true}) },
		"unconfirmed job":                  func(in *Input) { in.Demand = append(in.Demand, unsure("2")) },
		"unknown access":                   func(in *Input) { in.Machines[0].OffersUnknown = true },
		"stale":                            func(in *Input) { in.Stale = true },
		"partial":                          func(in *Input) { in.StopsHeld = "incomplete" },
		"history":                          func(in *Input) { in.HistoryUnknown = true },
		"minimum":                          func(in *Input) { in.Settings.MinOn[docs] = 1 },
		"held":                             func(in *Input) { in.Machines[0].Hold = "maintenance" },
		"no cap":                           func(in *Input) { in.Settings.MaxOn = 2 },
		"starts off":                       func(in *Input) { in.Settings.Starts = false },
		"cannot wake":                      func(in *Input) { in.Machines[1].CantStart = Held },
		"uncertain stop target":            func(in *Input) { in.Machines[0].RoomUnknown = true },
		"start is not proven to help":      func(in *Input) { in.Machines[1].RoomServes = map[string]bool{docs: true} },
		"already covered":                  func(in *Input) { in.Woken = map[string]bool{"1": true} },
		"too little money even after stop": func(in *Input) { in.Spend.USD = 99.5 },
		"already over cap":                 func(in *Input) { in.Machines = append(in.Machines, busy("c", 1)) },
		"last coverage": func(in *Input) {
			in.Machines[0].Covers = []string{docs}
			in.Open = []Open{{Machine: "a", Failed: true, Ended: t0}}
		},
		"failed stop": func(in *Input) { in.Open = []Open{{Machine: "a", Stop: true, Failed: true, Ended: t0}} },
	} {
		t.Run(name, func(t *testing.T) {
			in := roomInput()
			change(&in)
			if d := Decide(in); slices.ContainsFunc(d.Actions, func(a Action) bool { return a.Stop }) {
				t.Fatalf("unexpected stop: %+v", d)
			}
		})
	}
}

// The dearest makes room, but not in place of one whose hold is under way, nor
// when it can't be held.
func TestRoomGoesOnWithAHold(t *testing.T) {
	for name, c := range map[string]struct {
		change func(a, c *Machine)
		want   string
	}{
		"the dearest":           {func(_, _ *Machine) {}, "c"},
		"the other one is held": {func(a, _ *Machine) { a.Leaving, a.HoldOpen = true, true }, "a"},
		"it can't be held":      {func(_, c *Machine) { c.CantStop = "no_hold" }, "a"},
	} {
		t.Run(name, func(t *testing.T) {
			in := roomInput()
			dear := in.Machines[0]
			dear.ID, dear.USDPerHour = "c", usd(3)
			in.Machines, in.Settings.MaxOn = append(in.Machines, dear), 2
			c.change(&in.Machines[0], &in.Machines[2])
			if d := Decide(in); len(d.Actions) != 1 || !d.Actions[0].Stop || d.Actions[0].Machine != c.want {
				t.Fatalf("%+v", d)
			}
		})
	}
}

// The last check says what is unknown of the machine, not that work waits.
func TestRecheckRoomUnknown(t *testing.T) {
	in := roomInput()
	in.Machines[0].Power, in.Machines[0].BusyWhy = PowerNotKnown, "list_old"
	want := Refusal{Machine: "a", Stop: true, Reason: PowerUnknown, Requires: ci, Detail: "list_old"}
	if r := RecheckRoom(in, "a", ci, MaxOn, []string{"1"}); r != want {
		t.Errorf("got %+v", r)
	}
	in.Machines[0].Power, in.Machines[0].Busy, want.Reason = On, BusyNotKnown, BusyUnknown
	if r := RecheckRoom(in, "a", ci, MaxOn, []string{"1"}); r != want {
		t.Errorf("silent, but online: %+v", r)
	}
	in.Machines[0].Busy = Working
	if r := RecheckRoom(in, "a", ci, MaxOn, []string{"1"}); r.Reason != WorkWaits {
		t.Errorf("it works: %+v", r)
	}
}

// What is missing stays known after a start: only what a list showed is over.
func TestUnknownDetailAfterAStart(t *testing.T) {
	for power, want := range map[Power]string{PowerNotKnown: "no_runners", On: ""} {
		m, pending := Machine{Power: power, BusyWhy: "no_runners", AgentAt: t0.Add(-time.Hour)}.After(Known{Started: t0})
		if !pending || m.Power != PowerNotKnown || m.BusyWhy != want {
			t.Errorf("%v: %+v", power, m)
		}
	}
}

// The last check goes by what the cloud was last asked or said, not by a picture
// from before that.
func TestRecheckRoomKnown(t *testing.T) {
	in := roomInput()
	in.Machines[0].AgentAt = t0.Add(-time.Hour)
	in.Known = map[string]Known{"a": {Started: t0.Add(-time.Minute)}}
	want := Refusal{Machine: "a", Stop: true, Reason: PowerUnknown, Requires: ci}
	if r := RecheckRoom(in, "a", ci, MaxOn, []string{"1"}); r != want {
		t.Errorf("started since: %+v", r)
	}
	in.Known["a"] = Known{Off: t0.Add(-time.Minute)}
	want.Reason = WorkWaits
	if r := RecheckRoom(in, "a", ci, MaxOn, []string{"1"}); r != want {
		t.Errorf("off since: %+v", r)
	}
}

// Off is known: nothing is missing any more.
func TestNoUnknownDetailWhenOff(t *testing.T) {
	for _, power := range []Power{PowerNotKnown, On} {
		m, _ := Machine{Power: power, BusyWhy: "no_runners", AgentAt: t0.Add(-time.Hour)}.After(Known{Off: t0})
		if m.Power != Off || m.BusyWhy != "" {
			t.Errorf("%v: %+v", power, m)
		}
	}
}
