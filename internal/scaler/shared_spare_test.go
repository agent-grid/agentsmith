package scaler

import (
	"slices"
	"strings"
	"testing"
	"time"
)

const docs = "acme/web: docs"

// A listener that its agent reports free, but that no current list confirms,
// holds back a shared start. So it also keeps the last machine on: the restart
// that the stop counts on would be refused. What a current list does confirm,
// or a start that is under way, keeps none on.
func TestSharedRestartUnconfirmed(t *testing.T) {
	peer := func(f func(*Machine)) Machine {
		return with(Machine{ID: "p", Power: On, Busy: BusyNotKnown, Slots: []Slot{{Serves: map[string]bool{ci: true}, Free: true}}}, f)
	}
	starting := func(req string) []Open {
		return []Open{{ID: 7, Machine: "p", Requires: req, At: t0.Add(-time.Minute), Takes: []string{"9"}}}
	}
	for _, c := range []struct {
		name string
		peer Machine
		open []Open
		stop string // why the last shared machine stays on
	}{
		{name: "no list confirms it, nothing works", peer: peer(func(*Machine) {}), stop: LastOn},
		{name: "no list confirms it, another listener works", peer: peer(func(m *Machine) {
			m.Busy = Working
			m.Slots = append(m.Slots, Slot{Serves: map[string]bool{docs: true}, Online: true, Working: true})
		}), stop: LastOn},
		{name: "on a machine without an agent, on an old list", peer: peer(func(m *Machine) { m.ID, m.Busy = "", BusyNotKnown }), stop: LastOn},
		{name: "it came up after a list that has it offline", peer: peer(func(m *Machine) { m.Busy, m.Slots[0].Offline = Working, true })},
		{name: "starting for the same route", open: starting(ci),
			peer: with(shared(off("p", 1), true), func(m *Machine) { m.Slots[0].Free = true })},
		{name: "shared, starting for other work with a listener to spare", open: starting(docs),
			peer: with(shared(off("p", 1), true), func(m *Machine) { m.Slots = append(m.Slots, Slot{Serves: map[string]bool{docs: true}}) })},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := Input{Now: t0, Settings: rules(), Open: c.open, Machines: []Machine{shared(idle("a", 1, time.Hour), true), c.peer}}
			in.Settings.Starts, in.Settings.Stops = true, true
			if got := Recheck(in, "a", true, "").Reason; got != c.stop {
				t.Errorf("last check of the stop %q, want %q", got, c.stop)
			}
			if got := did(Decide(in)); slices.Contains(got, "stop a") != (c.stop == "") {
				t.Errorf("decided %v, want a refusal %q", got, c.stop)
			}
			in.Machines[0] = shared(off("a", 1), true)
			if got := Recheck(in, "a", false, ci).Reason; got != RouteCovered {
				t.Errorf("last check of the start %q, want %q", got, RouteCovered)
			}
		})
	}
}

// An ordinary machine that is starting has to spare what the jobs it was started
// for leave, by route. For listeners without a route in common, as here, their
// order in the list makes no difference.
func TestOrdinaryStartSpares(t *testing.T) {
	slot := func(req string, gone bool) Slot { return Slot{Serves: map[string]bool{req: true}, Gone: gone} }
	job := func(id, req string) Demand { return Demand{ID: id, Since: t0.Add(-time.Hour), Requires: req} }
	for _, c := range []struct {
		name    string
		slots   []Slot
		waits   []Demand // beside job 1, for which the machine was started
		covered bool
	}{
		{"the spare one is first", []Slot{slot(docs, false), slot(ci, false)}, []Demand{job("2", docs)}, true},
		{"the spare one is last", []Slot{slot(ci, false), slot(docs, false)}, []Demand{job("2", docs)}, true},
		{"none to spare for the same route", []Slot{slot(docs, false), slot(ci, false)}, []Demand{job("2", ci)}, false},
		{"one to spare, two jobs", []Slot{slot(docs, false), slot(ci, false)}, []Demand{job("2", docs), job("3", docs)}, false},
		{"the spare one is gone", []Slot{slot(ci, false), slot(docs, true)}, []Demand{job("2", docs)}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := with(off("a", 1), func(m *Machine) { m.Slots = c.slots })
			b := with(off("b", 1), func(m *Machine) { m.Slots = []Slot{slot(ci, false), slot(docs, false)} })
			in := Input{Now: t0, Settings: rules(), Machines: []Machine{a, b}, Demand: append([]Demand{job("1", ci)}, c.waits...),
				Open: []Open{{ID: 7, Machine: "a", Requires: ci, At: t0.Add(-time.Minute), Takes: []string{"1"}}}}
			in.Settings.Starts = true
			spares := newDecider(in).pendingSlots(a, in.Open[0])
			covered := true
			for _, w := range c.waits {
				covered = take(spares, w.Requires) && covered
			}
			if covered != c.covered {
				t.Errorf("spares cover all other jobs: got %v, want %v", covered, c.covered)
			}
			// Even a matching spare has not picked up the other overdue
			// work. An ordinary machine may wake for that work alone.
			if got := Decide(in).Actions; len(got) != 1 || got[0].Machine != "b" || !slices.Equal(got[0].Takes, []string{"2"}) {
				t.Errorf("ordinary wake for job 2: %+v", got)
			}
		})
	}

	// Only a shared machine asks about its peers again right before its start.
	for _, gone := range []bool{false, true} {
		a := with(off("a", 1), func(m *Machine) { m.Slots = []Slot{slot(ci, false), slot(docs, gone)} })
		b := with(shared(off("b", 1), true), func(m *Machine) { m.Slots, m.Wake = []Slot{slot(docs, false)}, map[string]bool{docs: true} })
		in := Input{Now: t0, Settings: rules(), Machines: []Machine{a, b}, Demand: []Demand{job("1", ci), job("2", docs)},
			Open: []Open{{ID: 7, Machine: "a", Requires: ci, At: t0.Add(-time.Minute), Takes: []string{"1"}}}}
		in.Settings.Starts = true
		want := map[bool]string{false: RouteCovered, true: ""}[gone]
		if got := Recheck(in, "b", false, docs).Reason; got != want || slices.Contains(did(Decide(in)), "start b") != gone {
			t.Errorf("gone %v: last check %q, want %q; decided %v", gone, got, want, did(Decide(in)))
		}
	}
}

// Two jobs wait for the one listener that a starting ordinary machine has to
// spare. A shared machine waits for the second one too, as beside a shared
// peer, but no longer than a start may take.
func TestSharedWaitsForSpareUntilLate(t *testing.T) {
	a := with(off("a", 1), func(m *Machine) { m.Slots = append(m.Slots, Slot{Serves: map[string]bool{docs: true}}) })
	b := with(shared(off("b", 1), true), func(m *Machine) {
		m.Slots, m.Wake = []Slot{{Serves: map[string]bool{docs: true}}}, map[string]bool{docs: true}
	})
	job := func(id, req string) Demand { return Demand{ID: id, Since: t0.Add(-time.Hour), Requires: req} }
	in := Input{Settings: rules(), Machines: []Machine{a, b}, Demand: []Demand{job("1", ci), job("2", docs), job("3", docs)},
		Open: []Open{{ID: 7, Machine: "a", Requires: ci, At: t0, Takes: []string{"1"}}}}
	in.Settings.Starts = true
	for _, c := range []struct {
		after time.Duration
		why   string
	}{{StartTimeout - time.Second, RouteCovered}, {StartTimeout, ""}} {
		in.Now = t0.Add(c.after)
		if got := Recheck(in, "b", false, docs).Reason; got != c.why || slices.Contains(did(Decide(in)), "start b") != (c.why == "") {
			t.Errorf("after %v: last check %q, want %q; decided %v", c.after, got, c.why, did(Decide(in)))
		}
	}
}

// One missing look is insufficient to release a job on either kind of
// machine. The registration counts as no spare for other work.
func TestStartedJobListenerGone(t *testing.T) {
	for _, c := range []struct {
		name          string
		first, second bool // shared
		want          []string
	}{
		{"ordinary, beside an ordinary one", false, false, []string{}},
		{"ordinary, beside a shared one", false, true, []string{}},
		{"shared, beside an ordinary one", true, false, []string{}},
		{"shared, beside a shared one", true, true, []string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, b := off("a", 1), off("b", 1)
			a.Slots[0].Gone = true
			if c.first {
				a = shared(a, true)
			}
			if c.second {
				b = shared(b, true)
			}
			in := Input{Now: t0, Settings: rules(), Machines: []Machine{a, b}, Demand: []Demand{waits("1", time.Hour)},
				Open: []Open{{ID: 7, Machine: "a", Requires: ci, At: t0.Add(-time.Minute), Takes: []string{"1"}}}}
			in.Settings.Starts = true
			if got := did(Decide(in)); !slices.Equal(got, c.want) {
				t.Errorf("decided %v, want %v", got, c.want)
			}
		})
	}
}

// Only independent complete evidence can release a job before the deadline.
func TestSharedMissingListener(t *testing.T) {
	one := func(at time.Time) ListenerMiss {
		return ListenerMiss{Report: at, Oldest: at, Newest: at, Listeners: []string{"one"}}
	}
	first := t0.Add(-time.Minute)
	o := Open{ID: 7, Machine: "a", Requires: ci, At: t0.Add(-3 * time.Minute), Confirmed: t0.Add(-2 * time.Minute), Takes: []string{"1"}, Miss: one(first)}
	a := shared(listedAt(booting("a"), first), true)
	a.Heartbeat = first
	in := Input{Settings: rules(), Now: first, Machines: []Machine{a, off("b", 1), off("c", 1)}, Demand: []Demand{waits("1", time.Hour)}, Open: []Open{o}}
	in.Settings.Starts = true
	d := Decide(in)
	if len(d.Actions) != 0 || len(d.Ended) != 0 || len(d.Misses) != 1 {
		t.Fatalf("first observation %+v", d)
	}
	in.Misses, in.Now = d.Misses, t0
	for _, tc := range []struct {
		name   string
		change func(*Input)
	}{
		{"reused list", func(i *Input) { i.Open[0].Miss.Oldest = first }},
		{"same report", func(i *Input) { i.Open[0].Miss.Report = first }},
		{"59 seconds", func(i *Input) { i.Open[0].Miss = one(t0.Add(-time.Second)) }},
		{"59.9 seconds", func(i *Input) { i.Open[0].Miss = one(t0.Add(-100 * time.Millisecond)) }},
		{"changed identity", func(i *Input) { i.Open[0].Miss.Listeners = []string{"other"} }},
		{"routine sync contradicts", func(i *Input) {
			i.Open[0].Miss.Listeners, i.Open[0].Miss.Deferred = []string{"other"}, true
		}},
		{"routine sync from earlier", func(i *Input) {
			i.Open[0].Miss = one(first.Add(-time.Second))
			i.Open[0].Miss.Deferred = true
		}},
		{"no running confirmation", func(i *Input) { i.Open[0].Confirmed = time.Time{} }},
		{"incomplete", func(i *Input) { i.Open[0].Miss = ListenerMiss{} }},
		{"stale queue", func(i *Input) { i.Stale = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := in
			v.Open = []Open{o}
			v.Open[0].Miss = one(t0)
			tc.change(&v)
			got := Decide(v)
			if len(got.Actions) != 0 || len(got.Ended) != 0 {
				t.Fatalf("released prematurely %+v", got)
			}
			if tc.name == "incomplete" || tc.name == "stale queue" {
				v.Stale, v.Misses, v.Open[0].Miss = false, got.Misses, one(t0)
				if d := Decide(v); len(d.Ended) != 0 || len(d.Actions) != 0 {
					t.Fatalf("carried across a gap %+v", d)
				}
			}
			if tc.name == "59.9 seconds" { // the first look stays, so the next decision is enough
				v.Now, v.Misses, v.Open[0].Miss = t0.Add(time.Second), got.Misses, one(t0)
				if d := Decide(v); !slices.Equal(d.Ended, []End{{7, EndMissing}}) {
					t.Fatalf("the first observation was lost: %+v", d)
				}
			}
			if strings.HasPrefix(tc.name, "routine sync") { // the next checked read is a first one
				v.Now, v.Misses, v.Open[0].Miss = t0.Add(time.Second), got.Misses, one(t0.Add(time.Second))
				if d := Decide(v); len(d.Ended) != 0 || len(d.Actions) != 0 || len(d.Misses) != 1 {
					t.Fatalf("carried across a contradiction: %+v", d)
				}
			}
		})
	}
	in.Open[0].Miss = one(t0)
	in.Machines[0].Heartbeat = t0
	got := Decide(in)
	if !slices.Equal(got.Ended, []End{{7, EndMissing}}) || len(got.Actions) != 1 || got.Actions[0].Machine != "b" || !slices.Equal(got.Actions[0].Takes, []string{"1"}) {
		t.Fatalf("two observations exactly a minute apart %+v", got)
	}
}
