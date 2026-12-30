package scaler

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)

const ci = "acme/web: linux"

func usd(v float64) *float64 { return &v }

func rules() Settings {
	return Settings{Wait: 2 * time.Minute, Idle: 10 * time.Minute, StartTime: 40 * time.Second, MaxOn: 10, Step: 2, MaxUSDPerDay: 100, MinOn: map[string]int{}}
}

// off, idle and busy are listed machines with one slot for ci.
func off(id string, price float64) Machine {
	return Machine{ID: id, Listed: true, Power: Off, Slots: []Slot{{Serves: map[string]bool{ci: true}}}, USDPerHour: usd(price)}
}

func idle(id string, price float64, since time.Duration) Machine {
	m := off(id, price)
	m.Power, m.Busy, m.IdleFrom, m.Covers = On, Idle, t0.Add(-since), []string{ci}
	m.Slots[0].Online, m.Slots[0].Free = true, true
	return m
}

func busy(id string, price float64) Machine {
	m := idle(id, price, 0)
	m.Busy, m.IdleFrom, m.Slots[0].Free = Working, time.Time{}, false
	return m
}

// unsure is demand that waited long, but was not read again now.
func unsure(id string) Demand {
	d := waits(id, time.Hour)
	d.StopOnly = true
	return d
}

// booting is a machine that just came on and that no work reaches yet.
func booting(id string) Machine {
	return with(idle(id, 1, time.Minute), func(m *Machine) { m.Slots[0].Online, m.Slots[0].Free = false, false })
}

// seen is one that came on so long ago and has no idle runner yet.
func seen(id string, ago time.Duration) Machine {
	return with(booting(id), func(m *Machine) { m.Busy, m.IdleFrom, m.OnFrom = BusyNotKnown, time.Time{}, t0.Add(-ago) })
}

func with(m Machine, f func(*Machine)) Machine { f(&m); return m }

// listedAt is m with its runners on a list that was read at at.
func listedAt(m Machine, at time.Time) Machine {
	m.Slots[0].ListAt = at
	if m.Slots[0].Online {
		m.OnlineAt = at
	}
	return m
}

func waits(id string, d time.Duration) Demand { return Demand{ID: id, Since: t0.Add(-d), Requires: ci} }

// The decision and the check right before a stop must agree on why the last
// machine stays on. Only an otherwise possible restart counts against the limit.
func TestLastOnBudget(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*Input)
		reason string
		detail string
	}{
		"not enough for an hour": {nil, LastOn, MaxUSD},
		"already spent":          {func(in *Input) { in.Spend.USD = 100 }, LastOn, MaxUSD},
		"exactly enough":         {func(in *Input) { in.Spend.USD = 99 }, "", ""},
		"cheaper restart":        {func(in *Input) { in.Machines = append(in.Machines, off("b2", 0.5)) }, "", ""},
		"another on":             {func(in *Input) { in.Machines = append(in.Machines, busy("b2", 1)) }, "", ""},
		"starts off":             {func(in *Input) { in.Settings.Starts = false }, LastOn, ""},
		"no limit":               {func(in *Input) { in.Settings.MaxUSDPerDay = 0 }, LastOn, ""},
		"max on":                 {func(in *Input) { in.Settings.MaxOn = 0 }, LastOn, ""},
		"no price":               {func(in *Input) { in.Machines[0].USDPerHour = nil }, LastOn, ""},
		"unknown spend":          {func(in *Input) { in.Spend.Failed = true }, LastOn, ""},
		"start blocked":          {func(in *Input) { in.Machines[0].CantStart = "tag_missing" }, LastOn, ""},
		"stop blocked":           {func(in *Input) { in.Machines[0].CantStop = "tag_missing" }, LastOn, ""},
		"history unavailable":    {func(in *Input) { in.HistoryUnknown = true }, HistoryUnknown, ""},
		"queue incomplete":       {func(in *Input) { in.StopsHeld = "incomplete" }, QueueNotRead, "incomplete"},
		"start failed": {func(in *Input) {
			in.Open = []Open{{Machine: "b1", Failed: true, Ended: t0.Add(-time.Minute)}}
		}, LastOn, ""},
	} {
		t.Run(name, func(t *testing.T) {
			in := Input{Now: t0, Settings: rules(), Machines: []Machine{idle("b1", 1, time.Hour)}, Spend: Spend{USD: 99.5}}
			in.Settings.Starts, in.Settings.Stops = true, true
			if c.change != nil {
				c.change(&in)
			}
			d := Decide(in)
			r := Recheck(in, "b1", true, "")
			if c.reason == "" {
				if !slices.Equal(did(d), []string{"stop b1"}) || r.Reason != "" {
					t.Fatalf("decision %v, recheck %+v", did(d), r)
				}
				return
			}
			want := Refusal{Machine: "b1", Stop: true, Reason: c.reason, Detail: c.detail}
			if c.reason == LastOn {
				want.Requires = ci
			}
			if len(d.Actions) != 0 || !slices.Equal(d.Refusals, []Refusal{want}) || r != want {
				t.Errorf("decision %v %+v, recheck %+v, want %+v", did(d), d.Refusals, r, want)
			}
		})
	}
}

// did is a decision in short: "start b1", "stop b2 held", "no start b1 price_unknown".
func did(d Decision) []string {
	out := []string{}
	word := func(stop bool) string {
		if stop {
			return "stop"
		}
		return "start"
	}
	for _, a := range d.Actions {
		out = append(out, strings.TrimSpace(word(a.Stop)+" "+a.Machine+" "+a.Refused))
	}
	for _, r := range d.Refusals {
		out = append(out, strings.Join(strings.Fields("no "+word(r.Stop)+" "+r.Machine+" "+r.Reason+" "+r.Detail), " "))
	}
	return out
}

func TestLastOnBudgetAllRequirements(t *testing.T) {
	const other = "acme/web: small"
	for _, order := range [][]string{{ci, other}, {other, ci}} {
		m := idle("b1", 1, time.Hour)
		m.Covers, m.Slots[0].Serves[other] = order, true
		alt := off("b2", 1)
		in := Input{Now: t0, Settings: rules(), Machines: []Machine{m, alt}, Spend: Spend{USD: 100},
			Open: []Open{{Machine: m.ID, Failed: true, Ended: t0.Add(-time.Minute)}}}
		in.Settings.Starts, in.Settings.Stops = true, true
		check := func(req, detail string) {
			t.Helper()
			want := Refusal{Machine: m.ID, Stop: true, Reason: LastOn, Requires: req, Detail: detail}
			d, r := Decide(in), Recheck(in, m.ID, true, "")
			if len(d.Actions) != 0 || !slices.Equal(d.Refusals, []Refusal{want}) || r != want {
				t.Errorf("order %q: decision %+v, recheck %+v, want %+v", order, d.Refusals, r, want)
			}
		}
		check(order[0], "") // more money cannot cover the other requirement
		in.Settings.MaxUSDPerDay = 1000
		check(other, "")
		in.Settings.MaxUSDPerDay = 100
		alt.Slots[0].Serves[other] = true
		check(order[0], MaxUSD)
	}
}

func TestDecide(t *testing.T) {
	old := waits("1", 3*time.Minute)
	long := 11 * time.Minute
	starts := func(s *Settings) { s.Starts = true }
	for _, c := range []struct {
		name     string
		set      func(*Settings)
		demand   []Demand
		machines []Machine
		open     []Open
		spend    Spend
		dry      float64
		ended    string
		stale    bool
		history  bool // unknown
		now      time.Time
		want     []string
	}{
		// Trigger.
		{name: "wait at the limit", demand: []Demand{waits("1", 2*time.Minute)}, machines: []Machine{off("b1", 1)}},
		{name: "wait just over the limit", demand: []Demand{waits("1", 2*time.Minute+time.Second)}, machines: []Machine{off("b1", 1)}, want: []string{"start b1"}},
		{name: "stale demand", stale: true, demand: []Demand{old}, machines: []Machine{off("b1", 1), idle("b2", 1, long)}},
		{name: "an idle slot has not taken it", demand: []Demand{old}, machines: []Machine{off("b1", 1), idle("b2", 1, 0)}, want: []string{"start b1"}},
		{name: "one idle slot, two pieces", demand: []Demand{old, waits("2", 4*time.Minute)}, machines: []Machine{off("b1", 1), idle("b2", 1, 0)}, want: []string{"start b1"}},
		{name: "an idle slot of a machine not listed", demand: []Demand{old}, machines: []Machine{off("b1", 1), with(idle("x", 1, 0), func(m *Machine) { m.Listed = false })}, want: []string{"start b1"}},
		{name: "only busy ones on", demand: []Demand{old}, machines: []Machine{off("b1", 1), busy("b2", 1)}, want: []string{"start b1"}},
		{name: "only machines that are off serve it, cheapest first, two at a time", demand: []Demand{old, waits("2", 3*time.Minute)}, machines: []Machine{off("b1", 3), off("b2", 1), off("b3", 2)}, want: []string{"start b2", "start b3"}},
		{name: "one match with step 2", demand: []Demand{old}, machines: []Machine{off("b1", 1), with(off("b2", 1), func(m *Machine) { m.Slots = nil })}, want: []string{"start b1"}},
		{name: "step 1", set: func(s *Settings) { s.Step = 1 }, demand: []Demand{old}, machines: []Machine{off("b1", 1), off("b2", 1)}, want: []string{"start b1"}},
		{name: "nothing serves it", demand: []Demand{{ID: "1", Since: t0.Add(-time.Hour), Requires: "acme/web: gpu"}}, machines: []Machine{off("b1", 1)}, want: []string{"no start no_machine"}},
		// Machine states.
		{name: "not known to be off", demand: []Demand{old}, machines: []Machine{with(off("b1", 1), func(m *Machine) { m.Power, m.UnknownFrom = PowerNotKnown, t0 })}, want: []string{"no start b1 power_unknown"}},
		{name: "power unknown for almost too long", machines: []Machine{with(idle("b1", 1, long), func(m *Machine) { m.Power, m.UnknownFrom = PowerNotKnown, t0.Add(time.Second-UnknownKept) })}},
		{name: "power unknown for too long is a missed stop", machines: []Machine{with(idle("b1", 1, long), func(m *Machine) { m.Power, m.UnknownFrom = PowerNotKnown, t0.Add(-UnknownKept) })}, want: []string{"no stop b1 power_unknown"}},
		{name: "power unknown for a month is no stop", machines: []Machine{with(idle("b1", 1, long), func(m *Machine) { m.Power, m.UnknownFrom = PowerNotKnown, t0.Add(-30*24*time.Hour) })}, want: []string{"no stop b1 power_unknown"}},
		{name: "power unknown, dropped before", machines: []Machine{with(idle("b1", 1, long), func(m *Machine) { m.Power, m.UnknownFrom, m.CantStop = PowerNotKnown, t0, PowerUnknown })}, want: []string{"no stop b1 power_unknown"}},
		{name: "power unknown, seen off before", machines: []Machine{with(idle("b1", 1, long), func(m *Machine) { m.Power, m.OffAt = PowerNotKnown, t0.Add(-time.Hour) })}},
		{name: "labels unreadable", demand: []Demand{old}, machines: []Machine{with(off("b1", 1), func(m *Machine) { m.OffersUnknown = true })}, want: []string{"no start b1 offers_unknown"}},
		{name: "reserved", demand: []Demand{old}, machines: []Machine{with(off("b1", 1), func(m *Machine) { m.Reserved = true })}, want: []string{"no start b1 reserved"}},
		{name: "held is recorded", demand: []Demand{old}, machines: []Machine{with(off("b1", 1), func(m *Machine) { m.Hold = "keep" })}, want: []string{"start b1 held"}},
		{name: "a held one comes after a dearer one", set: func(s *Settings) { s.Step = 1 }, demand: []Demand{old}, machines: []Machine{with(off("b1", 1), func(m *Machine) { m.Hold = "keep" }), off("b2", 5)}, want: []string{"start b2"}},
		{name: "unknown price", demand: []Demand{old}, machines: []Machine{with(off("b1", 1), func(m *Machine) { m.USDPerHour = nil }), off("b2", 9)}, want: []string{"start b2", "no start b1 price_unknown"}},
		{name: "draining", demand: []Demand{old}, machines: []Machine{with(idle("b1", 1, long), func(m *Machine) { m.Draining = true })}, want: []string{"no start no_machine", "no stop b1 draining"}},
		{name: "draining and off", demand: []Demand{old}, machines: []Machine{with(off("b1", 1), func(m *Machine) { m.Draining = true })}, want: []string{"no start b1 draining"}},
		{name: "not confirmed now starts nothing", demand: []Demand{unsure("1")}, machines: []Machine{off("b1", 1)}},
		{name: "not confirmed now blocks a stop", demand: []Demand{unsure("1")}, machines: []Machine{idle("b1", 1, long), busy("b2", 1)}},
		{name: "not confirmed now keeps a start open", demand: []Demand{unsure("1")}, machines: []Machine{off("b1", 1), off("b2", 1)},
			open: []Open{{ID: 1, Machine: "b1", DryRun: true, At: t0.Add(-time.Hour), Demand: []string{"1"}, Takes: []string{"1"}}}, ended: ""},
		// Limits.
		{name: "what the dry run would have spent counts", spend: Spend{USD: 50}, dry: 49.5, demand: []Demand{old}, machines: []Machine{off("b1", 1)}, want: []string{"no start max_usd"}},
		{name: "max on", set: func(s *Settings) { s.MaxOn = 1 }, demand: []Demand{old}, machines: []Machine{off("b1", 1), busy("b2", 1)}, want: []string{"no start max_on"}},
		{name: "max on leaves room for one", set: func(s *Settings) { s.MaxOn = 2 }, demand: []Demand{old, waits("2", 3*time.Minute)}, machines: []Machine{off("b1", 1), off("b3", 1), busy("b2", 1)}, want: []string{"start b1", "no start max_on"}},
		{name: "one not known to be off counts as on", set: func(s *Settings) { s.MaxOn = 1 }, demand: []Demand{old}, machines: []Machine{off("b1", 1), with(off("b2", 1), func(m *Machine) { m.Power, m.Slots, m.UnknownFrom = PowerNotKnown, nil, t0 })}, want: []string{"no start max_on"}},
		{name: "no limit set", set: func(s *Settings) { s.MaxUSDPerDay = 0 }, demand: []Demand{old}, machines: []Machine{off("b1", 1)}, want: []string{"no start no_limit_set"}},
		{name: "an hour of the new one just fits", spend: Spend{USD: 99}, demand: []Demand{old}, machines: []Machine{off("b1", 1)}, want: []string{"start b1"}},
		{name: "an hour of those on counts", spend: Spend{USD: 99}, demand: []Demand{old}, machines: []Machine{off("b1", 1), busy("b2", 0.01)}, want: []string{"no start max_usd"}},
		{name: "room for one of two", spend: Spend{USD: 98.5}, demand: []Demand{old, waits("2", 3*time.Minute)}, machines: []Machine{off("b1", 1), off("b2", 1)}, want: []string{"start b1", "no start max_usd"}},
		{name: "over the limit stops nothing", spend: Spend{USD: 500}, demand: []Demand{old}, machines: []Machine{off("b1", 1), busy("b2", 1), idle("b3", 1, long)}, want: []string{"no start max_usd"}},
		{name: "not recorded, but the bound fits", spend: Spend{USD: 80, NotRecorded: []string{"b2"}}, demand: []Demand{old}, machines: []Machine{off("b1", 1), busy("b2", 1)}, want: []string{"start b1"}},
		{name: "not recorded counts as on since midnight", spend: Spend{USD: 87, NotRecorded: []string{"b2"}}, demand: []Demand{old}, machines: []Machine{off("b1", 1), busy("b2", 1)}, want: []string{"no start max_usd"}},
		{name: "the same right after midnight", now: time.Date(2026, 3, 10, 23, 5, 0, 0, time.FixedZone("", -3600)), spend: Spend{USD: 87, NotRecorded: []string{"b2"}},
			demand: []Demand{old}, machines: []Machine{off("b1", 1), busy("b2", 1)}, want: []string{"start b1"}},
		{name: "no price and on today", spend: Spend{NoPrice: []string{"b3", "b2"}}, demand: []Demand{old}, machines: []Machine{off("b1", 1)}, want: []string{"no start spend_unknown b2, b3"}},
		{name: "not recorded and no price", spend: Spend{NotRecorded: []string{"b2"}}, demand: []Demand{old}, machines: []Machine{off("b1", 1), with(off("b2", 1), func(m *Machine) { m.USDPerHour = nil })}, want: []string{"no start spend_unknown b2"}},
		{name: "spend not readable", spend: Spend{Failed: true}, demand: []Demand{old}, machines: []Machine{off("b1", 1), busy("b2", 1)}, want: []string{"no start spend_unknown"}},
		{name: "an unknown spend stops nothing", spend: Spend{Failed: true}, machines: []Machine{idle("b1", 1, 0), busy("b2", 1)}},
		// Stop.
		{name: "idle under the limit", machines: []Machine{idle("b1", 1, 10*time.Minute-time.Second), busy("b2", 1)}},
		{name: "idle at the limit", machines: []Machine{idle("b1", 1, 10*time.Minute), busy("b2", 1)}, want: []string{"stop b1"}},
		{name: "the dearest first", machines: []Machine{idle("b1", 1, long), idle("b2", 5, long), idle("b3", 2, long)}, want: []string{"stop b2", "stop b3", "no stop b1 last_on"}},
		{name: "held", machines: []Machine{with(idle("b1", 1, long), func(m *Machine) { m.Hold = "keep" }), busy("b2", 1)}, want: []string{"stop b1 held"}},
		{name: "busy not known", machines: []Machine{with(idle("b1", 1, long), func(m *Machine) { m.Busy, m.BusyWhy = BusyNotKnown, "runner_not_listed" }), busy("b2", 1)}, want: []string{"no stop b1 busy_unknown runner_not_listed"}},
		{name: "reserved stays", machines: []Machine{with(idle("b1", 1, long), func(m *Machine) { m.Reserved = true }), busy("b2", 1)}, want: []string{"no stop b1 reserved"}},
		{name: "labels unreadable stays", machines: []Machine{with(idle("b1", 1, long), func(m *Machine) { m.OffersUnknown = true }), busy("b2", 1)}, want: []string{"no stop b1 offers_unknown"}},
		{name: "work waits for it", demand: []Demand{waits("1", time.Second)}, machines: []Machine{idle("b1", 1, long), busy("b2", 1)}},
		{name: "two decided together count each other", machines: []Machine{idle("b1", 1, long), idle("b2", 1, long)}, want: []string{"stop b2", "no stop b1 last_on"}},
		{name: "a set minimum", set: func(s *Settings) { s.MinOn[ci] = 2 }, machines: []Machine{idle("b1", 1, long), idle("b2", 1, long), idle("b3", 1, long)}, want: []string{"stop b3", "no stop b2 min_on", "no stop b1 min_on"}},
		{name: "a draining one does not cover it", machines: []Machine{idle("b1", 1, long), with(busy("b2", 1), func(m *Machine) { m.Draining = true })}, want: []string{"no stop b2 draining", "no stop b1 last_on"}},
		{name: "one not listed covers it", machines: []Machine{idle("b1", 1, long), with(busy("x", 1), func(m *Machine) { m.Listed = false })}, want: []string{"stop b1"}},
		// The last one on. With starts switched on it can be started again itself.
		{name: "last, starts are off", machines: []Machine{idle("b1", 1, long), off("b2", 1)}, want: []string{"no stop b1 last_on"}},
		{name: "last and alone, starts are on", set: starts, machines: []Machine{idle("b1", 1, long)}, want: []string{"stop b1"}},
		{name: "last two together", set: starts, machines: []Machine{idle("b1", 1, long), idle("b2", 1, long)}, want: []string{"stop b2", "stop b1"}},
		{name: "last, held", set: starts, machines: []Machine{with(idle("b1", 1, long), func(m *Machine) { m.Hold = "keep" })}, want: []string{"no stop b1 last_on"}},
		{name: "last, held, another can be started", set: starts, machines: []Machine{with(idle("b1", 1, long), func(m *Machine) { m.Hold = "keep" }), off("b2", 1)}, want: []string{"stop b1 held"}},
		{name: "last, no price", set: starts, machines: []Machine{with(idle("b1", 1, long), func(m *Machine) { m.USDPerHour = nil })}, want: []string{"no stop b1 last_on"}},
		{name: "last, no limit set", set: func(s *Settings) { starts(s); s.MaxUSDPerDay = 0 }, machines: []Machine{idle("b1", 1, long)}, want: []string{"no stop b1 last_on"}},
		{name: "last, the money is used up", set: starts, spend: Spend{USD: 99.5}, machines: []Machine{idle("b1", 1, long)}, want: []string{"no stop b1 last_on max_usd"}},
		{name: "last, an hour of it still fits", set: starts, spend: Spend{USD: 99}, machines: []Machine{idle("b1", 1, long)}, want: []string{"stop b1"}},
		{name: "last, none may be on", set: func(s *Settings) { starts(s); s.MaxOn = 0 }, machines: []Machine{idle("b1", 1, long)}, want: []string{"no stop b1 last_on"}},
		{name: "last, did not come on lately", set: func(s *Settings) { starts(s); s.Starts = true }, machines: []Machine{idle("b1", 1, long)},
			open: []Open{{ID: 1, Machine: "b1", At: t0.Add(-5 * time.Hour), Ended: t0.Add(-30 * time.Minute), Failed: true}}, want: []string{"no stop b1 last_on"}},
		{name: "last for nothing anyone asked for", machines: []Machine{with(idle("b1", 1, long), func(m *Machine) { m.Covers = nil })}, want: []string{"stop b1"}},
		{name: "what was asked for is not known", history: true, machines: []Machine{idle("b1", 1, long), idle("b2", 1, 0)}, want: []string{"no stop b1 history_unknown"}},
		// Real starts, for later: one under way, one that failed.
		{name: "starting covers the need", set: func(s *Settings) { s.Starts = true }, demand: []Demand{old}, machines: []Machine{off("b1", 1), off("b2", 1)},
			open: []Open{{ID: 1, Machine: "b1", At: t0.Add(-time.Minute), Demand: []string{"1"}, Takes: []string{"1"}}}},
		{name: "on, but no work reaches it yet", set: func(s *Settings) { s.Starts = true }, demand: []Demand{old}, machines: []Machine{booting("b1"), off("b2", 1), off("b3", 1)},
			open: []Open{{ID: 1, Machine: "b1", At: t0.Add(-5 * time.Minute), Demand: []string{"1"}, Takes: []string{"1"}}}},
		{name: "the same in a dry run, long after its start", demand: []Demand{old}, machines: []Machine{seen("b1", 9*time.Minute), off("b2", 1), off("b3", 1)},
			open: []Open{{ID: 1, Machine: "b1", DryRun: true, At: t0.Add(-time.Hour), Demand: []string{"1"}, Takes: []string{"1"}}}},
		{name: "the same, and it takes too long", demand: []Demand{old}, machines: []Machine{seen("b1", StartTimeout), off("b2", 1)},
			open: []Open{{ID: 1, Machine: "b1", DryRun: true, At: t0.Add(-time.Hour), Demand: []string{"1"}, Takes: []string{"1"}}}, ended: EndFailed, want: []string{"start b2", "no stop b1 busy_unknown"}},
		{name: "a real one that keeps rebooting", set: func(s *Settings) { s.Starts = true }, demand: []Demand{old}, machines: []Machine{seen("b1", time.Minute), off("b2", 1)},
			open: []Open{{ID: 1, Machine: "b1", At: t0.Add(-StartTimeout), Demand: []string{"1"}, Takes: []string{"1"}}}},
		{name: "the same, and the cloud says that it is on", set: func(s *Settings) { s.Starts = true }, demand: []Demand{old}, machines: []Machine{listedAt(seen("b1", time.Minute), t0), off("b2", 1)},
			open: []Open{{ID: 1, Machine: "b1", At: t0.Add(-StartTimeout), Confirmed: t0.Add(-StartTimeout), Demand: []string{"1"}, Takes: []string{"1"}}}, ended: EndFailed, want: []string{"start b2", "no stop b1 busy_unknown"}},
		{name: "the same, and GitHub was not read since", set: func(s *Settings) { s.Starts = true }, demand: []Demand{old}, machines: []Machine{listedAt(seen("b1", time.Minute), t0.Add(-time.Second)), off("b2", 1)},
			open: []Open{{ID: 1, Machine: "b1", At: t0.Add(-StartTimeout), Confirmed: t0.Add(-StartTimeout), Demand: []string{"1"}, Takes: []string{"1"}}}, want: []string{"start b2", "no start b1 start_failed"}},
		{name: "on, and nothing ever reached it", set: func(s *Settings) { s.Starts = true }, demand: []Demand{old}, machines: []Machine{listedAt(with(booting("b1"), func(m *Machine) { m.IdleFrom = t0.Add(-StartTimeout) }), t0), off("b2", 1)},
			open: []Open{{ID: 1, Machine: "b1", At: t0.Add(-StartTimeout - time.Minute), Confirmed: t0.Add(-StartTimeout), Demand: []string{"1"}, Takes: []string{"1"}}}, ended: EndFailed, want: []string{"start b2"}},
		{name: "on, and work reaches it", set: func(s *Settings) { s.Starts = true }, demand: []Demand{old}, machines: []Machine{idle("b1", 1, 0), off("b2", 1)},
			open: []Open{{ID: 1, Machine: "b1", At: t0.Add(-time.Minute), Demand: []string{"1"}, Takes: []string{"1"}}}, ended: EndOn},
		{name: "never came on", set: func(s *Settings) { s.Starts = true }, demand: []Demand{old}, machines: []Machine{off("b1", 1), off("b2", 2)},
			open: []Open{{ID: 1, Machine: "b1", At: t0.Add(-time.Hour), Demand: []string{"1"}, Takes: []string{"1"}}}},
		{name: "never came on, and counts as on", set: func(s *Settings) { s.Starts, s.MaxOn = true, 1 }, demand: []Demand{old}, machines: []Machine{off("b1", 1), off("b2", 2)},
			open: []Open{{ID: 1, Machine: "b1", At: t0.Add(-time.Hour), Confirmed: t0.Add(-time.Hour), Demand: []string{"1"}, Takes: []string{"1"}}}, want: []string{"no start max_on", "no start b1 start_failed"}},
		{name: "never came on, and costs money", set: func(s *Settings) { s.Starts, s.MaxUSDPerDay = true, 2.5 }, demand: []Demand{old}, machines: []Machine{off("b1", 1), off("b2", 2)},
			open: []Open{{ID: 1, Machine: "b1", At: t0.Add(-time.Hour), Confirmed: t0.Add(-time.Hour), Demand: []string{"1"}, Takes: []string{"1"}}}, want: []string{"no start max_usd", "no start b1 start_failed"}},
		{name: "one that left the list while it is stopped covers nothing", machines: []Machine{idle("b1", 1, long), with(idle("x", 1, 0), func(m *Machine) { m.Listed = false })},
			open: []Open{{ID: 1, Machine: "x", Stop: true, At: t0.Add(-time.Minute)}}, want: []string{"no stop b1 last_on"}},
		{name: "chosen again after an hour", set: func(s *Settings) { s.Starts = true }, demand: []Demand{old}, machines: []Machine{off("b1", 1)},
			open: []Open{{ID: 1, Machine: "b1", At: t0.Add(-5 * time.Hour), Ended: t0.Add(-FailedHold), Failed: true}}, want: []string{"start b1"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := Input{Now: t0, Stale: c.stale, HistoryUnknown: c.history, Settings: rules(), Demand: c.demand, Machines: c.machines, Open: c.open, Spend: c.spend, DryRunUSD: c.dry}
			if c.set != nil {
				c.set(&in.Settings)
			}
			if !c.now.IsZero() {
				in.Now = c.now
			}
			if in.Spend.Since.IsZero() {
				in.Spend.Since = in.Now.UTC().Truncate(24 * time.Hour)
			}
			d := Decide(in)
			got, ended := did(d), ""
			for _, e := range d.Ended {
				ended += e.How
			}
			if ended != c.ended {
				t.Errorf("ended %q, want %q", ended, c.ended)
			}
			slices.Sort(got)
			slices.Sort(c.want)
			if !slices.Equal(got, c.want) {
				t.Errorf("got %q\nwant %q", got, c.want)
			}
		})
	}
}

// loop runs a dry run minute by minute as the server does: rows stay open until
// they are ended.
type loop struct {
	open []Open
	n    int64
	log  []string
}

func (l *loop) step(in Input) Decision {
	in.Open = l.open
	d := Decide(in)
	for _, e := range d.Ended {
		l.open = slices.DeleteFunc(l.open, func(o Open) bool { return o.ID == e.ID })
		l.log = append(l.log, fmt.Sprintf("%s ended %s", in.Now.Format("15:04"), e.How))
	}
	for _, a := range d.Actions {
		l.n++
		l.open = append(l.open, Open{ID: l.n, Machine: a.Machine, Stop: a.Stop, DryRun: true, At: in.Now, Demand: a.Demand, Takes: a.Takes})
		l.log = append(l.log, in.Now.Format("15:04")+" "+did(Decision{Actions: []Action{a}})[0])
	}
	return d
}

// A start of a dry run never comes on. The same waiting work gives no second
// one, held or not, and it is over once that work is gone and the idle time ran.
func TestDryRunStartsOnce(t *testing.T) {
	for _, hold := range []string{"", "keep"} {
		var l loop
		m := with(off("b1", 1), func(m *Machine) { m.Hold = hold })
		in := Input{Now: t0, Settings: rules(), Demand: []Demand{waits("1", 3*time.Minute)}, Machines: []Machine{m, off("b2", 1), off("b3", 1)}}
		in.Settings.Step = 1
		if hold != "" {
			in.Machines = in.Machines[:1]
		}
		for range 60 {
			if d := l.step(in); d.On != 1 || d.States[0].State != StateWouldStart {
				t.Fatalf("hold %q %s: on %d, %+v", hold, in.Now.Format("15:04"), d.On, d.States)
			}
			in.Now = in.Now.Add(time.Minute)
		}
		in.Demand = nil
		l.step(in)
		if want := []string{strings.TrimSpace("12:00 start b1 " + map[string]string{"": "", "keep": "held"}[hold]), "13:00 ended done"}; !slices.Equal(l.log, want) {
			t.Errorf("hold %q: %q, want %q", hold, l.log, want)
		}
	}
}

// What the first start left without a slot starts the next ones at the next
// decision, without waiting for those machines to be on.
func TestDryRunNextRound(t *testing.T) {
	var l loop
	in := Input{Now: t0, Settings: rules(), Machines: []Machine{off("b1", 1), off("b2", 2), off("b3", 3), off("b4", 4)},
		Demand: []Demand{waits("1", 5*time.Minute), waits("2", 4*time.Minute), waits("3", 3*time.Minute)}}
	d := l.step(in)
	if len(d.Actions) != 2 || !slices.Equal(d.Actions[0].Demand, []string{"1", "2", "3"}) ||
		!slices.Equal(d.Actions[0].Takes, []string{"1"}) || !slices.Equal(d.Actions[1].Takes, []string{"2"}) || d.Actions[0].Waited != 5*time.Minute {
		t.Fatalf("%+v", d.Actions)
	}
	in.Now = t0.Add(time.Minute)
	l.step(in)
	in.Now = t0.Add(2 * time.Minute)
	l.step(in)
	if want := []string{"12:00 start b1", "12:00 start b2", "12:01 start b3"}; !slices.Equal(l.log, want) {
		t.Errorf("%q, want %q", l.log, want)
	}
}

// Someone else's start ends the dry run's: the machine is on.
func TestDryRunStartEndsWhenOn(t *testing.T) {
	var l loop
	in := Input{Now: t0, Settings: rules(), Machines: []Machine{off("b1", 1)}, Demand: []Demand{waits("1", 3*time.Minute)}}
	l.step(in)
	in.Now, in.Machines = t0.Add(time.Minute), []Machine{busy("b1", 1)}
	l.step(in)
	if want := []string{"12:00 start b1", "12:01 ended on"}; !slices.Equal(l.log, want) {
		t.Errorf("%q, want %q", l.log, want)
	}
}

// A stop of a dry run is one row until the machine works or goes off, and the
// next stop counts it.
func TestDryRunStopsOnce(t *testing.T) {
	var l loop
	in := Input{Now: t0, Settings: rules(), Machines: []Machine{idle("b1", 1, 11*time.Minute), idle("b2", 1, 0)}}
	l.step(in)
	in.Now = t0.Add(20 * time.Minute) // b2 is idle for long enough now, and the last one
	if d := l.step(in); d.States[0].State != StateWouldStop || !slices.Equal(did(d), []string{"no stop b2 last_on"}) {
		t.Errorf("%+v %q", d.States, did(d))
	}
	in.Machines[0] = busy("b1", 1)
	l.step(in)
	in.Machines[0] = with(off("b1", 1), func(m *Machine) {})
	l.step(in)
	if want := []string{"12:00 stop b1", "12:20 ended work", "12:20 stop b2"}; !slices.Equal(l.log[:3], want) {
		t.Errorf("%q, want %q", l.log, want)
	}
}

// Stale demand ends no start: that the work is gone is not known.
func TestStaleKeepsStarts(t *testing.T) {
	in := Input{Now: t0, Stale: true, Settings: rules(), Machines: []Machine{off("b1", 1)},
		Open: []Open{{ID: 1, Machine: "b1", DryRun: true, At: t0.Add(-time.Hour), Takes: []string{"1"}}}}
	if d := Decide(in); !d.Stale || len(d.Ended) != 0 {
		t.Errorf("%+v", d)
	}
}

// The same check goes before a real stop: work that began since the decision
// stops it.
func TestCantStopReadAgain(t *testing.T) {
	m := idle("b1", 1, time.Hour)
	if due, why := CantStop(m, rules(), t0); !due || why != "" {
		t.Fatalf("idle: %v %q", due, why)
	}
	if due, _ := CantStop(busy("b1", 1), rules(), t0); due {
		t.Error("busy is due")
	}
	m.Hold = "keep"
	if due, why := CantStop(m, rules(), t0); due || why != Held {
		t.Errorf("held: %v %q", due, why)
	}
	m.Busy = BusyNotKnown
	if due, why := CantStop(m, rules(), t0); due || why != BusyUnknown {
		t.Errorf("not known: %v %q", due, why)
	}
	if (Machine{}).Busy != BusyNotKnown || (Machine{}).Power != PowerNotKnown {
		t.Error("the zero value claims to know something")
	}
	// The clock set back: idle from later on.
	if due, _ := CantStop(idle("b1", 1, -time.Hour), rules(), t0); due {
		t.Error("idle from the future is due")
	}
}

func TestEstimate(t *testing.T) {
	in := Input{Now: t0, Settings: rules(), Machines: []Machine{off("b1", 6), off("b2", 6), off("b3", 6)},
		Demand: []Demand{waits("1", 5*time.Minute), waits("2", 4*time.Minute), waits("3", 3*time.Minute)}}
	in.Settings.StartTime = 2 * time.Minute // with 10 idle minutes: 0.2 h, $1.2 a machine
	get := func() [2][4]any {
		var out [2][4]any
		for i, e := range Decide(in).Actions[0].Steps {
			out[i] = [4]any{e.Machines, *e.WaitS, *e.USD, e.Unserved}
		}
		return out
	}
	// One at a time they wait 2, 4 and 6 minutes, two at a time 2, 2 and 4.
	if got, want := get(), ([2][4]any{{3, 720.0, 1.2 * 3, 0}, {3, 480.0, 1.2 * 3, 0}}); !near(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
	in.Demand = in.Demand[:1]
	if got, want := get(), ([2][4]any{{1, 120.0, 1.2, 0}, {1, 120.0, 1.2, 0}}); !near(got, want) {
		t.Errorf("one piece: %v, want %v", got, want)
	}
	in.Settings.StartTime = 0
	raw, _ := json.Marshal(Decide(in).Actions[0].Steps)
	if strings.Contains(string(raw), "wait_s") || strings.Contains(string(raw), `"usd"`) || strings.Contains(string(raw), "assumed_start_s") {
		t.Errorf("an unknown start time gives numbers: %s", raw)
	}
}

func near(a, b [2][4]any) bool {
	for i := range a {
		for j := range a[i] {
			x, isF := a[i][j].(float64)
			if y, _ := b[i][j].(float64); isF && (x-y > 1e-9 || y-x > 1e-9) || !isF && !reflect.DeepEqual(a[i][j], b[i][j]) {
				return false
			}
		}
	}
	return true
}

// Between the handout grace and the wait limit one slot per job suffices.
func TestWaitingWorkHoldsBack(t *testing.T) {
	const long = 30 * time.Minute
	in := func(demand ...Demand) Input {
		in := Input{Now: t0, Settings: rules(), Demand: demand}
		in.Settings.Starts, in.Settings.Stops, in.Settings.MaxOn = true, true, 14
		for i := range 14 {
			in.Machines = append(in.Machines, idle(fmt.Sprintf("b%02d", i), float64(i+1)/100, long))
		}
		return in
	}
	stops := func(in Input) (out []string) {
		for _, a := range Decide(in).Actions {
			if a.Stop {
				out = append(out, a.Machine)
			}
		}
		return out
	}
	one := waits("1", 2*time.Minute)
	if got := stops(in(one)); len(got) != 13 || slices.Contains(got, "b00") { // the last to be stopped is kept
		t.Errorf("one job: %q", got)
	}
	ever := waits("1", 100*time.Hour)
	if got := stops(in(ever)); len(got) != 0 {
		t.Errorf("one that waits for good: %q", got)
	}
	if got := stops(in(unsure("1"))); len(got) != 0 {
		t.Errorf("incomplete read released a long wait: %q", got)
	}
	if got := stops(in(one, waits("2", 2*time.Minute), waits("3", 2*time.Minute))); len(got) != 11 {
		t.Errorf("three jobs: %q", got)
	}
	other := one
	other.Requires = "gpu"
	if got := stops(in(other)); len(got) != 14 {
		t.Errorf("a job that fits none: %q", got)
	}
	fresh := waits("1", 20*time.Second)
	if got := stops(in(fresh)); len(got) != 0 {
		t.Errorf("a job that is ready for 20 s: %q", got)
	}
	// One that has room on a machine that stays anyway keeps no other.
	x := in(one)
	x.Machines[5].IdleFrom = t0.Add(-time.Minute)
	if got := stops(x); len(got) != 13 || slices.Contains(got, "b05") {
		t.Errorf("room elsewhere: %q", got)
	}
	// The last check is the same rule: only the kept one is refused.
	for id, want := range map[string]string{"b00": WorkWaits, "b07": ""} {
		if r := Recheck(in(one), id, true, ""); r.Reason != want {
			t.Errorf("%s: %q, want %q", id, r.Reason, want)
		}
	}

	// Not known what it needs: one of each kind.
	x = in(one)
	x.Demand[0].Unknown, x.Demand[0].StopOnly = true, true
	for i := range x.Machines {
		x.Machines[i].Slots[0].Kind = []string{"small", "large", "gpu"}[i%3]
	}
	if got := stops(x); len(got) != 11 {
		t.Errorf("not known what it needs: %q", got)
	}

	// The first takes the machine that only the second can use, and moves on.
	x = in(one, waits("2", 2*time.Minute))
	x.Machines = x.Machines[:3]
	x.Demand[1].Requires = "gpu"
	x.Machines[0].Slots[0].Serves = map[string]bool{ci: true, "gpu": true}
	if got := stops(x); !slices.Equal(got, []string{"b02"}) {
		t.Errorf("two jobs of two kinds: %q", got)
	}
}

// A machine that is being stopped takes no work that waits, and is not started
// before it is off.
func TestStoppingIsNoCapacity(t *testing.T) {
	in := Input{Now: t0, Settings: rules(), Demand: []Demand{waits("1", time.Hour)}, Machines: []Machine{idle("b1", 1, time.Hour), off("b2", 2)},
		Open: []Open{{ID: 1, Machine: "b1", Stop: true, At: t0.Add(-time.Minute)}}}
	in.Settings.Starts, in.Settings.Stops = true, true
	for _, power := range []Power{On, Off} {
		in.Machines[0].Power = power
		if d := Decide(in); !slices.Equal(did(d), []string{"start b2", "no start b1 stopping"}) || d.On != 2 || d.States[0].State != StateStopping || len(d.Ended) != 0 {
			t.Errorf("%q, %+v", did(d), d)
		}
		if r := Recheck(in, "b1", false, ci); r.Reason != Stopping {
			t.Errorf("%+v", r)
		}
	}
}

// What was read before a machine was turned off or on says nothing about it
// since, and neither does a list that GitHub is late with.
func TestKnownPower(t *testing.T) {
	ago := func(d time.Duration) time.Time { return t0.Add(-d) }
	listed := func(online bool, at, agent time.Time) Machine {
		m := idle("b1", 1, time.Hour)
		m.Slots[0].Online, m.AgentAt = online, agent
		return listedAt(m, at)
	}
	stopped := Known{Off: ago(time.Minute), Started: ago(time.Hour)}
	started := Known{Off: ago(time.Hour), Started: ago(time.Minute)}
	again := Known{Off: ago(2 * time.Minute), Started: ago(time.Minute)}
	long := Known{Off: ago(10 * time.Minute)}
	now, before := t0, ago(2*time.Minute)
	for _, c := range []struct {
		name     string
		known    Known
		m        Machine
		power    Power
		capacity bool // work would reach it
	}{
		{"nothing known", Known{}, listed(true, before, before), On, true},
		{"off, an older list", stopped, listed(true, before, before), Off, false},
		{"off, in the same second", stopped, listed(true, stopped.Off, stopped.Off), Off, false},
		{"off, a list since has it offline", stopped, listed(false, now, before), Off, false},
		{"off, GitHub is late", stopped, listed(true, now, before), PowerNotKnown, false},
		{"off, long ago, and a list has it online", long, listed(true, now, ago(time.Hour)), On, true},
		{"off, its agent called since, an older list", stopped, listed(true, before, now), On, false},
		{"off, its agent and a list since", stopped, listed(true, now, now), On, true},
		{"started, an older list", started, listed(true, before, before), PowerNotKnown, false},
		{"started, a list since", started, listed(true, now, before), On, true},
		{"started, its agent since, an older list", started, listed(true, before, now), On, false},
		{"started right after a stop, a list from it", again, listed(true, now, before), PowerNotKnown, false},
	} {
		got, _ := c.m.After(c.known)
		if on := got.serving(ci); got.Power != c.power || on != c.capacity {
			t.Errorf("%s: power %v, capacity %v, want %v and %v", c.name, got.Power, on, c.power, c.capacity)
		}
	}

	// Another machine is not stopped for one that is off, or not up yet.
	for name, k := range map[string]Known{"off": stopped, "started": started} {
		in := Input{Now: t0, Settings: rules(), Machines: []Machine{idle("b2", 1, time.Hour), listed(true, before, before)}, Known: map[string]Known{"b1": k}}
		in.Machines[1].UnknownFrom = t0 // too short for a missed stop of its own
		if got := did(Decide(in)); !slices.Equal(got, []string{"no stop b2 last_on"}) {
			t.Errorf("%s: %q", name, got)
		}
		if r := Recheck(in, "b2", true, ""); r.Reason != LastOn {
			t.Errorf("%s: %+v", name, r)
		}
	}
	// A start that is open is over only once something newer shows the machine.
	in := Input{Now: t0, Settings: rules(), Machines: []Machine{listed(true, before, before)}, Known: map[string]Known{"b1": started},
		Open: []Open{{ID: 1, Machine: "b1", At: ago(time.Minute)}}}
	in.Settings.Starts = true
	if d := Decide(in); len(d.Ended) != 0 || d.On != 1 {
		t.Errorf("by an older list: %+v", d)
	}
	in.Machines[0] = listed(true, now, before)
	if d := Decide(in); len(d.Ended) != 1 || d.Ended[0].How != EndOn {
		t.Errorf("by a newer list: %+v", d)
	}
}

func TestLongWaitPeer(t *testing.T) {
	for _, state := range []string{"online", "held", "starting", "stopping", "group denied", "stale group", "stale list", "unconfirmed spare", "unregistered spare"} {
		t.Run(state, func(t *testing.T) {
			peer := idle("peer", 1, time.Hour)
			in := Input{Now: t0, Settings: rules(), Demand: []Demand{waits("1", 121*time.Second)}}
			in.Settings.Starts, in.Settings.Stops = true, true
			switch state {
			case "held":
				peer.Hold = "maintenance"
			case "starting":
				peer.Power = Off
				in.Open = []Open{{ID: 1, Machine: peer.ID, At: t0.Add(-time.Minute), Takes: []string{"other"}}}
			case "stopping":
				in.Open = []Open{{ID: 1, Machine: peer.ID, At: t0.Add(-time.Minute), Stop: true}}
			case "group denied", "stale group":
				peer.Slots[0].Serves = nil
			case "stale list":
				peer.Power, peer.Busy = PowerNotKnown, BusyNotKnown
				peer.Slots[0].ListAt = t0.Add(-time.Hour)
			case "unconfirmed spare", "unregistered spare":
				peer.Busy, peer.Slots[0].Online = Working, false
				peer.Slots[0].Gone = state == "unregistered spare"
				peer.Slots = append(peer.Slots, Slot{Working: true, Online: true, Serves: map[string]bool{"other": true}})
			}
			in.Machines = []Machine{peer, idle("stay", 1, time.Hour), off("wake", 2), off("extra", 3)}
			got := Decide(in)
			if len(got.Actions) != 1 || got.Actions[0].Machine != "wake" || !slices.Equal(got.Actions[0].Takes, []string{"1"}) {
				t.Fatalf("actions %+v", got.Actions)
			}
			if r := Recheck(in, "wake", false, ci); r.Reason != "" {
				t.Errorf("start refused %+v", r)
			}
			if r := Recheck(in, "stay", true, ""); r.Reason != WorkWaits {
				t.Errorf("stop check %+v", r)
			}
		})
	}
}

func TestLongWaitAssignments(t *testing.T) {
	a := off("a", 1)
	a.Slots = append(a.Slots, a.Slots[0])
	in := Input{Now: t0, Settings: rules(), Machines: []Machine{a},
		Demand:  []Demand{waits("1", time.Hour), waits("2", time.Hour)},
		Replace: map[string]string{"1": "a"}}
	// An excluded original must not block (or take part in) a start
	// for independent demand that happens to need the same labels.
	for _, id := range []string{"1", "2"} {
		in.Replace = map[string]string{id: "a"}
		got := Decide(in).Actions
		if len(got) != 1 || len(got[0].Takes) != 1 || got[0].Takes[0] == id {
			t.Fatalf("excluded for %s: %+v", id, got)
		}
	}
	// A sibling may no longer fit at the last check. Even if the
	// cheaper job came first in the plan, keep the job actually read.
	for _, change := range []string{"route", "shared", "held", "replaced", "successful", "slot gone"} {
		t.Run(change, func(t *testing.T) {
			input := Input{Now: t0, Settings: rules(), Demand: slices.Clone(in.Demand)}
			m := a
			switch change {
			case "route":
				input.Demand[0].Requires = "docs"
			case "shared":
				m.WakeLabels = []string{"linux"}
				m.Slots = append(slices.Clone(m.Slots), Slot{Serves: map[string]bool{"docs": true}})
				input.Demand[0].Requires = "docs"
			case "held":
				input.Demand[0].Held = true
			case "replaced":
				input.Replace = map[string]string{"1": "a"}
			case "successful":
				input.Woken = map[string]bool{"1": true}
			case "slot gone":
				m.Slots = m.Slots[:1]
			}
			if got := input.Assignments(m, []string{"1", "2"}, "2", ci); !slices.Equal(got, []string{"2"}) {
				t.Fatal(got)
			}
		})
	}
}

func TestLongWaitWrongListener(t *testing.T) {
	for _, tc := range []string{"online", "working", "dry run", "two routes", "now restricted"} {
		t.Run(tc, func(t *testing.T) {
			a := listedAt(booting("a"), t0)
			a.Slots = append(a.Slots, Slot{Online: true, ListAt: t0, Serves: map[string]bool{"docs": true}})
			ago := t0.Add(-StartTimeout)
			a.OnFrom = ago
			o := Open{ID: 7, At: ago, Confirmed: ago, Machine: "a", Requires: ci, Takes: []string{"1"}}
			in := Input{Now: t0, Settings: rules(), Demand: []Demand{waits("1", time.Hour)}}
			in.Settings.Starts = true
			switch tc {
			case "working":
				a.AgentBusy, a.Slots[1].Working = true, true
			case "dry run":
				o.DryRun, o.Confirmed, in.Settings.Starts = true, time.Time{}, false
			case "two routes", "now restricted":
				w := waits("2", time.Hour)
				w.Requires = "docs"
				in.Demand = append(in.Demand, w)
				o.Takes, o.Requires = []string{"2", "1"}, "docs"
				if tc == "now restricted" {
					a.WakeLabels, a.Heartbeat = []string{"docs"}, t0
				}
			}
			in.Machines, in.Open = []Machine{a, off("b", 2)}, []Open{o}
			d := Decide(in)
			if len(d.Actions) != 1 || d.Actions[0].Machine != "b" || !slices.Equal(d.Actions[0].Takes, []string{"1"}) {
				t.Fatalf("unrelated listener covered the waiting job: %+v", d)
			}
			if !o.DryRun && len(in.ReleasedStarts()[7]) == 0 {
				t.Fatal("planner and last check disagree")
			}
		})
	}
}

func TestLongWaitStepAcrossRoutes(t *testing.T) {
	in := Input{Now: t0, Settings: rules()}
	for _, req := range []string{"linux", "docs", "gpu"} {
		m, w := off(req, 1), waits(req, time.Hour)
		m.Slots[0].Serves, w.Requires = map[string]bool{req: true}, req
		in.Machines = append(in.Machines, m)
		in.Demand = append(in.Demand, w)
	}
	if got := did(Decide(in)); !slices.Equal(got, []string{"start docs", "start gpu"}) {
		t.Fatalf("step 2 across three routes: %v", got)
	}
}

func TestLongWaitAssignment(t *testing.T) {
	one, two := waits("1", time.Hour), waits("2", 3*time.Minute)
	two.Requires = "docs"
	a, b := off("a", 1), off("b", 2)
	b.Slots[0].Serves[two.Requires] = true
	in := Input{Now: t0, Settings: rules(), Demand: []Demand{one, one, two}, Machines: []Machine{a, b}}
	actions := Decide(in).Actions
	if len(actions) != 2 || !slices.Equal(actions[0].Takes, []string{"1"}) || !slices.Equal(actions[1].Takes, []string{"2"}) ||
		actions[1].Requires != two.Requires || actions[1].Waited != 3*time.Minute {
		t.Fatal(actions)
	}
	in.Machines[0].Slots = append(in.Machines[0].Slots, b.Slots[0])
	in.Settings.MaxOn = 1
	if d := Decide(in); len(d.Actions) != 1 || !slices.Equal(d.Actions[0].Takes, []string{"1", "2"}) || len(d.Refusals) != 0 {
		t.Fatalf("both jobs fit one machine: %+v", d)
	}
	in.Settings.Starts = true
	in.Open = []Open{{ID: 1, Machine: "a", At: t0.Add(-time.Hour), Takes: []string{"1", "2"}}}
	in.Settings.MaxOn = 2
	if d := Decide(in); len(d.Actions) != 0 {
		t.Fatalf("late start repeated: %+v", d)
	}
	in.Open[0].Failed, in.Open[0].Ended = true, t0
	if d := Decide(in); len(d.Actions) != 1 || d.Actions[0].Machine != "b" {
		t.Fatalf("no alternative after failure: %+v", d)
	}
}
