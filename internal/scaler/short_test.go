package scaler

import (
	"slices"
	"testing"
	"time"
)

// twoFor is machine a, started for jobs 1 and 2 of ci, which confirmed that it
// is on at t0. b is off and could take any of them. Every list is from now.
func twoFor(now time.Time, sharedHost, dry bool, slots ...Slot) Input {
	a := with(off("a", 1), func(m *Machine) {
		m.Power, m.Busy, m.OnFrom, m.AgentAt, m.Heartbeat = On, BusyNotKnown, t0, now, now
		m.Slots = slots
		for i := range m.Slots {
			m.Slots[i].ListAt = now
			m.Busy = map[bool]Busy{true: Working, false: m.Busy}[m.Slots[i].Working]
		}
	})
	b := with(off("b", 1), func(m *Machine) {
		m.Slots = []Slot{{Serves: map[string]bool{ci: true, docs: true}}, {Serves: map[string]bool{ci: true, docs: true}}}
	})
	if sharedHost {
		a = shared(a, true)
	}
	o := Open{ID: 7, Machine: "a", Requires: ci, At: t0.Add(-time.Second), DryRun: dry, Takes: []string{"1", "2"}}
	if !dry {
		o.Sent, o.Confirmed = o.At, t0
	}
	in := Input{Now: now, Settings: rules(), Machines: []Machine{a, b}, Open: []Open{o}}
	in.Settings.Starts = !dry
	return in
}

func listener(state string, routes ...string) Slot {
	s := Slot{Serves: map[string]bool{}}
	for _, r := range routes {
		s.Serves[r] = true
	}
	switch state {
	case "free":
		s.Online, s.Free = true, true
	case "working":
		s.Online, s.Working, s.AgentWorking = true, true, true
	case "missing":
		s.Offline = true
	}
	return s
}

func TestStartCoversEachJobOnce(t *testing.T) {
	early, late := t0.Add(StartTimeout-time.Second), t0.Add(StartTimeout)
	job := func(id, req string) Demand { return Demand{ID: id, Since: t0.Add(-time.Hour), Requires: req} }
	one, two := job("1", ci), job("2", ci)
	for _, c := range []struct {
		name   string
		now    time.Time
		slots  []Slot
		waits  []Demand
		change func(*Input)
		ended  string
		covers []string // nil: not short
		starts []string // what b is started for
	}{
		{name: "both back", now: early, slots: []Slot{listener("free", ci), listener("free", ci)}, waits: []Demand{one, two}, ended: EndOn},
		{name: "both back, one at work on job 1", now: early, slots: []Slot{listener("working", ci), listener("free", ci)}, waits: []Demand{two}, ended: EndOn},
		{name: "both at work, nothing waits", now: early, slots: []Slot{listener("working", ci), listener("working", ci)}, ended: EndOn},
		{name: "one back and free", now: early, slots: []Slot{listener("free", ci), listener("missing", ci)}, waits: []Demand{one, two}},
		{name: "one back and free, late", now: late, slots: []Slot{listener("free", ci), listener("missing", ci)}, waits: []Demand{one, two}, ended: EndOn, covers: []string{"1"}, starts: []string{"2"}},
		{name: "one back, at work on job 1", now: early, slots: []Slot{listener("working", ci), listener("missing", ci)}, waits: []Demand{two}},
		{name: "one back, at work on job 1, late", now: late, slots: []Slot{listener("working", ci), listener("missing", ci)}, waits: []Demand{two}, ended: EndOn, covers: []string{"1"}, starts: []string{"2"}},
		{name: "one back, at work on other work, late", now: late, slots: []Slot{listener("working", ci), listener("missing", ci)}, waits: []Demand{one, two}, ended: EndOn, covers: []string{}, starts: []string{"1", "2"}},
		{name: "none back, late", now: late, slots: []Slot{listener("missing", ci), listener("missing", ci)}, waits: []Demand{one, two}, ended: EndFailed, starts: []string{"1", "2"}},
		{name: "overlapping routes, the narrow one last", now: early, slots: []Slot{listener("free", ci, docs), listener("free", ci)}, waits: []Demand{one, job("2", docs)}, ended: EndOn},
		{name: "overlapping routes, one back, late", now: late, slots: []Slot{listener("free", ci, docs), listener("missing", ci)}, waits: []Demand{one, job("2", docs)}, ended: EndOn, covers: []string{"1"}, starts: []string{"2"}},
		{name: "different routes, one back, late", now: late, slots: []Slot{listener("missing", ci), listener("free", docs)}, waits: []Demand{one, job("2", docs)}, ended: EndOn, covers: []string{"2"}, starts: []string{"1"}},
		{name: "old queue, late", now: late, slots: []Slot{listener("working", ci), listener("missing", ci)}, waits: []Demand{one, two}, change: func(in *Input) { in.Stale = true }},
		{name: "a list from before the deadline, late", now: late, slots: []Slot{listener("free", ci), listener("missing", ci)}, waits: []Demand{one, two},
			change: func(in *Input) { in.Machines[0].Slots[1].ListAt = t0.Add(time.Minute) }, starts: []string{"2"}},
		{name: "job 2 had its one replacement, late", now: late, slots: []Slot{listener("working", ci), listener("missing", ci)}, waits: []Demand{two},
			change: func(in *Input) { in.Replace = map[string]string{"2": "c"} }, ended: EndOn, covers: []string{"1", "2"}},
	} {
		for _, kind := range []string{"ordinary", "shared", "dry run"} {
			if kind == "shared" && slices.ContainsFunc(c.waits, func(w Demand) bool { return w.Requires != ci }) || // one route a start
				kind == "dry run" && c.name == "a list from before the deadline, late" { // it has no such check
				continue
			}
			t.Run(kind+"/"+c.name, func(t *testing.T) {
				in := twoFor(c.now, kind == "shared", kind == "dry run", slices.Clone(c.slots)...)
				in.Demand = c.waits
				if c.change != nil {
					c.change(&in)
				}
				d := Decide(in)
				want := []End(nil)
				if c.ended != "" {
					want = []End{{7, c.ended}}
				}
				got, short := d.Short[7]
				if !slices.Equal(d.Ended, want) || short != (c.covers != nil) || !slices.Equal(got, c.covers) {
					t.Errorf("ended %+v, covers %q %v, want %+v, %q", d.Ended, got, short, want, c.covers)
				}
				var starts []string
				for _, a := range d.Actions {
					if !a.Stop {
						starts = append(starts, a.Takes...)
					}
				}
				if !slices.Equal(starts, c.starts) {
					t.Errorf("started for %q, want %q", starts, c.starts)
				}
			})
		}
	}
}
