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
	case "busy on the list":
		s.Online, s.Working = true, true
	case "busy by its agent":
		s.Online, s.AgentWorking = true, true
	case "has a job", "had a job":
		s.Online, s.Free, s.JobAt = true, true, t0.Add(map[string]time.Duration{"has a job": time.Minute, "had a job": -time.Hour}[state])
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
		{name: "job 2 was released from here and has its replacement, late", now: late, slots: []Slot{listener("working", ci), listener("missing", ci)}, waits: []Demand{two},
			change: func(in *Input) {
				in.Open[0].Released, in.Replace, in.Woken = true, map[string]string{"2": "a"}, map[string]bool{"2": true}
			}, ended: EndOn, covers: []string{"1", "2"}},
		{name: "job 2 was released from here and has no alternative yet, late", now: late, slots: []Slot{listener("working", ci), listener("missing", ci)}, waits: []Demand{two},
			change: func(in *Input) { in.Open[0].Released, in.Replace = true, map[string]string{"2": "a"} }, starts: []string{"2"}},
		{name: "a job of another start was not read again, late", now: late, slots: []Slot{listener("working", ci), listener("missing", ci)}, waits: []Demand{two, {ID: "3", Since: two.Since, Requires: ci, StopOnly: true}}, ended: EndOn, covers: []string{"1"}, starts: []string{"2"}},
		{name: "job 2 is older, late", now: late, slots: []Slot{listener("free", ci), listener("missing", ci)}, waits: []Demand{one, {ID: "2", Since: t0.Add(-2 * time.Hour), Requires: ci}}, ended: EndOn, covers: []string{"2"}, starts: []string{"1"}},
		{name: "one back, busy on the list only", now: early, slots: []Slot{listener("busy on the list", ci), listener("missing", ci)}, waits: []Demand{two}},
		{name: "one back, busy by its agent only", now: early, slots: []Slot{listener("busy by its agent", ci), listener("missing", ci)}, waits: []Demand{two}},
		{name: "one back, job 1 in progress on it, nothing else says so", now: late, slots: []Slot{listener("has a job", ci), listener("missing", ci)}, waits: []Demand{two}, ended: EndOn, covers: []string{"1"}, starts: []string{"2"}},
		{name: "one back, a job from before the start still listed on it", now: late, slots: []Slot{listener("had a job", ci), listener("missing", ci)}, waits: []Demand{two}, ended: EndOn},
		{name: "job 2 was not read again, late", now: late, slots: []Slot{listener("working", ci), listener("working", ci)}, waits: []Demand{{ID: "2", Since: two.Since, Requires: ci, StopOnly: true}}},
		{name: "job 2 is held, late", now: late, slots: []Slot{listener("working", ci), listener("missing", ci)}, waits: []Demand{{ID: "2", Since: two.Since, Requires: ci, StopOnly: true, Held: true}}, ended: EndOn, covers: []string{"1"}},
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

// The start holds back other jobs of its shared route only until its listener
// is back, and then with the slots that its own jobs leave.
func TestSharedStartHoldsItsRoute(t *testing.T) {
	early := t0.Add(StartTimeout - time.Second)
	for _, c := range []struct {
		name  string
		slots []Slot
		waits []string
		hold  string
	}{
		{"none back", []Slot{listener("missing", ci), listener("missing", ci)}, []string{"1", "2", "3"}, RouteCovered},
		{"one back at work, job 2 waits for the other", []Slot{listener("working", ci), listener("missing", ci)}, []string{"2", "3"}, ""},
		{"one back at work, nobody waits for the other", []Slot{listener("working", ci), listener("missing", ci)}, []string{"3"}, ""},
		{"one back and free, jobs 1 and 2 take both", []Slot{listener("free", ci), listener("missing", ci)}, []string{"1", "2", "3"}, ""},
		{"one back and free, two to come for jobs 2 and 3", []Slot{listener("free", ci), listener("missing", ci), listener("missing", ci)}, []string{"1", "2", "3"}, RouteCovered},
		{"the only one back at work on job 3, job 1 waits", []Slot{listener("working", ci)}, []string{"1", "4"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := twoFor(early, true, false, c.slots...)
			in.Machines[1] = shared(in.Machines[1], true)
			for _, id := range c.waits {
				in.Demand = append(in.Demand, Demand{ID: id, Since: t0.Add(-time.Hour), Requires: ci})
			}
			if r := Recheck(in, "b", false, ci); r.Reason != c.hold {
				t.Errorf("start of b: %+v, want %q", r, c.hold)
			}
		})
	}
}

// A listener that is back ends the early check, also when another is missing.
func TestAwaitingListenersWithOneBack(t *testing.T) {
	for state, want := range map[string]bool{"missing": true, "working": false} {
		in := twoFor(t0.Add(time.Minute), true, false, listener(state, ci), listener("missing", ci))
		in.Demand = []Demand{waits("2", time.Hour)}
		if got := in.AwaitingListeners()["a"]; got != want {
			t.Errorf("one %s: awaits %v", state, got)
		}
	}
}

// Right before another start is sent, a late one that is still open keeps the
// jobs that have a listener by now, and no others.
func TestReleasedStartsByJob(t *testing.T) {
	late := t0.Add(StartTimeout)
	one, two := waits("1", time.Hour), waits("2", time.Minute)
	for _, c := range []struct {
		name  string
		slots []Slot
		want  []string
	}{
		{"none back", []Slot{listener("missing", ci), listener("missing", ci)}, []string{"1", "2"}},
		{"one back", []Slot{listener("free", ci), listener("missing", ci)}, []string{"2"}},
		{"both back", []Slot{listener("free", ci), listener("free", ci)}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := twoFor(late, false, false, c.slots...)
			in.Demand = []Demand{two, one}
			if got := in.ReleasedStarts()[7]; !slices.Equal(got, c.want) {
				t.Errorf("released %q, want %q", got, c.want)
			}
			in.Machines[0].Power = Off
			if got := in.ReleasedStarts()[7]; len(got) != 2 {
				t.Errorf("a machine that is off keeps jobs: released %q", got)
			}
			in.Machines[0].Power = On
			// The decision agrees while a list from before the deadline keeps it open.
			in.Machines[0].Slots[0].ListAt = late.Add(-time.Second)
			var starts []string
			for _, a := range Decide(in).Actions {
				starts = append(starts, a.Takes...)
			}
			if !slices.Equal(starts, c.want) {
				t.Errorf("started for %q, want %q", starts, c.want)
			}
		})
	}
}

// GitHub said that a runner took a job. By a list from before that, a listener
// it may have gone to is free for no other job yet.
func TestStartWaitsForAListFromAfterATakenJob(t *testing.T) {
	early, late := t0.Add(StartTimeout-time.Second), t0.Add(StartTimeout+time.Minute)
	free, gone := listener("free", ci), listener("missing", ci)
	other := listener("free", docs)
	for _, c := range []struct {
		name   string
		now    time.Time
		slots  []Slot
		takes  string        // what job 1 required
		said   time.Duration // after the list
		req    string        // of job 2, which waits
		ended  string
		covers []string
	}{
		{"after the list", early, []Slot{free, gone}, ci, time.Second, ci, "", nil},
		{"at the time of the list", early, []Slot{free, gone}, ci, 0, ci, "", nil},
		{"before the list", early, []Slot{free, gone}, ci, -time.Second, ci, EndOn, nil},
		{"after the list, late", late, []Slot{free, gone}, ci, time.Second, ci, "", nil},
		{"before the list, late", late, []Slot{free, gone}, ci, -time.Second, ci, EndOn, nil},
		{"two free", early, []Slot{free, free}, ci, time.Second, ci, "", nil},
		{"the free one can't have taken it", early, []Slot{gone, other}, ci, time.Second, docs, EndOn, nil},
		{"another free one serves the job that waits", early, []Slot{free, other}, ci, time.Second, docs, EndOn, nil},
		{"nothing is free, late", late, []Slot{listener("working", ci), gone}, ci, time.Second, ci, EndOn, []string{"1"}},
	} {
		for _, kind := range []string{"ordinary", "shared", "dry run"} {
			if kind == "shared" && c.req != ci {
				continue
			}
			t.Run(kind+"/"+c.name, func(t *testing.T) {
				in := twoFor(c.now, kind == "shared", kind == "dry run", slices.Clone(c.slots)...)
				in.Demand = []Demand{{ID: "2", Since: t0.Add(-time.Hour), Requires: c.req}}
				in.Taken = []Taken{{c.takes, c.now.Add(c.said)}}
				d := Decide(in)
				want := []End(nil)
				if c.ended != "" {
					want = []End{{7, c.ended}}
				}
				if !slices.Equal(d.Ended, want) || !slices.Equal(d.Short[7], c.covers) {
					t.Errorf("ended %+v, covers %q, want %+v, %q", d.Ended, d.Short[7], want, c.covers)
				}
				if slices.ContainsFunc(d.Actions, func(a Action) bool { return !a.Stop }) != (c.covers != nil) {
					t.Errorf("actions %+v", d.Actions)
				}
			})
		}
	}
}

// A listener that was back and is offline at the deadline is no failed start.
func TestStartRemembersAReturn(t *testing.T) {
	early, late := t0.Add(time.Minute), t0.Add(StartTimeout)
	waits := []Demand{{ID: "1", Since: t0.Add(-time.Hour), Requires: ci}, {ID: "2", Since: t0.Add(-time.Hour), Requires: ci}}
	for _, kind := range []string{"ordinary", "shared", "dry run"} {
		decide := func(now time.Time, was map[int64]bool, waits []Demand, change func(*Input), slots ...Slot) Decision {
			in := twoFor(now, kind == "shared", kind == "dry run", slots...)
			in.Demand, in.Returned = waits, was
			if change != nil {
				change(&in)
			}
			return Decide(in)
		}
		free, gone := listener("free", ci), listener("missing", ci)
		t.Run(kind, func(t *testing.T) {
			back := decide(early, nil, waits, nil, free, gone).Returned
			if !back[7] {
				t.Fatal("the return is not kept")
			}
			if d := decide(early, back, waits, nil, gone, gone); len(d.Ended) != 0 || !d.Returned[7] {
				t.Errorf("before the deadline: %+v, kept %v", d.Ended, d.Returned)
			}
			d := decide(late, back, waits, nil, gone, gone)
			if !slices.Equal(d.Ended, []End{{7, EndOn}}) || d.Short[7] == nil || len(d.Short[7]) != 0 || d.Returned[7] {
				t.Errorf("at the deadline: %+v, covers %v, kept %v", d.Ended, d.Short, d.Returned)
			}
			// No job lacks a runner any more, so none ran short.
			if d := decide(late, back, nil, nil, gone, gone); !slices.Equal(d.Ended, []End{{7, EndOn}}) || d.Short != nil {
				t.Errorf("nothing waits: %+v, covers %v", d.Ended, d.Short)
			}
			if kind != "dry run" {
				d := decide(late, back, waits, func(in *Input) { in.Open[0].Released = true }, gone, gone)
				if !slices.Equal(d.Ended, []End{{7, EndFailed}}) {
					t.Errorf("released before: %+v", d.Ended)
				}
			}
			if d := decide(late, nil, waits, nil, gone, gone); !slices.Equal(d.Ended, []End{{7, EndFailed}}) {
				t.Errorf("never back: %+v", d.Ended)
			}
			// While a job was not read again nothing is released, nor forgotten.
			unread := slices.Clone(waits)
			unread[1].StopOnly = true
			if d := decide(late, back, unread, nil, gone, gone); len(d.Ended) != 0 || !d.Returned[7] {
				t.Errorf("unread: %+v, kept %v", d.Ended, d.Returned)
			}
			for name, change := range map[string]func(*Input){
				"an old list":     func(in *Input) { in.Machines[0].Slots[0].ListAt = t0.Add(-time.Minute) },
				"another's route": func(in *Input) { in.Machines[0].Slots[0].Serves = map[string]bool{docs: true} },
				"a machine off":   func(in *Input) { in.Machines[0].Power = Off },
			} {
				if d := decide(early, nil, waits, change, free, gone); d.Returned[7] {
					t.Errorf("%s counts as a return", name)
				}
			}
		})
	}
}

// A runner that is on no list any more keeps a late start open only until a full
// list from after the deadline says so.
func TestStartWithARunnerOnNoList(t *testing.T) {
	early, late := t0.Add(StartTimeout-time.Second), t0.Add(StartTimeout)
	jobs := []Demand{{ID: "1", Since: t0.Add(-time.Hour), Requires: ci}, {ID: "2", Since: t0.Add(-time.Hour), Requires: ci}}
	unlisted := listener("", ci)
	for _, c := range []struct {
		name   string
		now    time.Time
		other  Slot
		absent time.Time
		change func(*Input)
		ended  string
		covers []string
		starts int
	}{
		{name: "one back", now: late, other: listener("free", ci), absent: late, ended: EndOn, covers: []string{"1"}, starts: 1},
		{name: "none back", now: late, other: listener("missing", ci), absent: late, ended: EndFailed, starts: 1},
		{name: "none back now", now: late, other: listener("missing", ci), absent: late, change: func(in *Input) { in.Returned = map[int64]bool{7: true} }, ended: EndOn, covers: []string{}, starts: 1},
		{name: "a list from before the deadline", now: late, other: listener("free", ci), absent: early, starts: 1},
		{name: "no list", now: late, other: listener("free", ci), starts: 1},
		{name: "before the deadline", now: early, other: listener("free", ci), absent: early},
		{name: "old demand", now: late, other: listener("missing", ci), absent: late, change: func(in *Input) { in.Stale = true }},
	} {
		for _, kind := range []string{"ordinary", "shared"} {
			t.Run(kind+"/"+c.name, func(t *testing.T) {
				in := twoFor(c.now, kind == "shared", false, c.other, unlisted)
				in.Machines[0].Slots[1].ListAt, in.Machines[0].Slots[1].AbsentAt = time.Time{}, c.absent
				in.Demand = jobs
				if c.change != nil {
					c.change(&in)
				}
				d := Decide(in)
				var want []End
				if c.ended != "" {
					want = []End{{7, c.ended}}
				}
				if !slices.Equal(d.Ended, want) || !slices.Equal(d.Short[7], c.covers) || (d.Short[7] == nil) != (c.covers == nil) {
					t.Errorf("ended %+v, covers %q, want %+v, %q", d.Ended, d.Short[7], want, c.covers)
				}
				if len(d.Actions) != c.starts {
					t.Errorf("actions %+v, want %d", d.Actions, c.starts)
				}
			})
		}
	}
}

// secondLike adds machine c with start 8, like a and start 7, for jobs of its own.
func secondLike(in *Input) {
	o, m, w := in.Open[0], in.Machines[0], in.Demand[0]
	o.ID, o.Machine, o.Takes, m.ID, w.ID = 8, "c", []string{"3", "4"}, "c", "4"
	in.Open, in.Machines, in.Demand = append(in.Open, o), append(in.Machines, m), append(in.Demand, w)
	in.Replace["4"] = "c"
}

// idleFor is a machine idle for an hour, with one free slot for route.
func idleFor(id string, price float64, route string) Machine {
	return with(idle(id, price, time.Hour), func(m *Machine) {
		m.Slots[0].Serves, m.Covers = map[string]bool{route: true}, []string{route}
	})
}

// A released start waits for the alternative of its other job. For an approval,
// which can take days, it does not keep an idle machine on.
func TestReleasedStartDoesNotWaitForAnApproval(t *testing.T) {
	late := t0.Add(StartTimeout)
	for _, c := range []struct {
		name   string
		job    Demand
		change func(*Input)
		want   []string // what is over, and the machines stopped
	}{
		{"an approval, idle", Demand{StopOnly: true, Held: true}, nil, []string{EndOn, "stop a"}},
		{"an approval, idle for less", Demand{StopOnly: true, Held: true}, func(in *Input) { in.Machines[0].IdleFrom = t0.Add(time.Second) }, nil},
		{"an approval, at work", Demand{StopOnly: true, Held: true}, func(in *Input) { in.Machines[0].Busy = Working }, nil},
		{"an approval, set aside", Demand{StopOnly: true, Held: true}, func(in *Input) { in.Machines[0].HandsOff = true }, nil},
		{"an approval, and min_on needs it", Demand{StopOnly: true, Held: true}, func(in *Input) { in.Settings.MinOn[docs] = 1 }, nil},
		{"an approval, the queue not read in full", Demand{StopOnly: true, Held: true}, func(in *Input) { in.StopsHeld = "read_failed" }, nil},
		{"an approval, history not known", Demand{StopOnly: true, Held: true}, func(in *Input) { in.HistoryUnknown = true }, nil},
		{"an approval, the last one on", Demand{StopOnly: true, Held: true}, func(in *Input) { in.Settings.Starts, in.Machines[0].Covers = false, []string{docs} }, nil},
		{"an approval, the last one on, and it can start again", Demand{StopOnly: true, Held: true}, func(in *Input) {
			in.Machines = in.Machines[:1]
			in.Machines[0].Covers = []string{docs}
		}, []string{EndOn, "stop a"}},
		{"an approval, its last stop refused", Demand{StopOnly: true, Held: true}, func(in *Input) { in.Machines[0].CantStop = "tag_missing" }, nil},
		{"an approval, its last stop failed", Demand{StopOnly: true, Held: true}, func(in *Input) {
			in.Open = append(in.Open, Open{ID: 8, Machine: "a", Stop: true, Failed: true, Ended: late})
		}, nil},
		{"an approval, the other job waits", Demand{StopOnly: true, Held: true}, func(in *Input) {
			in.Demand = append(in.Demand, Demand{ID: "1", Requires: ci, Since: t0.Add(-time.Hour)})
		}, nil},
		{"an approval, stops switched off", Demand{StopOnly: true, Held: true}, func(in *Input) { in.Settings.Stops = false }, nil},
		{"an approval, a second start like it", Demand{StopOnly: true, Held: true}, func(in *Input) {
			secondLike(in)
		}, []string{EndOn, EndOn, "stop a", "stop c"}},
		{"an approval, and min_on keeps this one, not a dearer one", Demand{StopOnly: true, Held: true}, func(in *Input) {
			in.Settings.MinOn[docs] = 1
			in.Machines = append(in.Machines, idleFor("c", 2, docs))
		}, []string{"stop c"}},
		{"an approval, and min_on keeps a cheaper one", Demand{StopOnly: true, Held: true}, func(in *Input) {
			in.Settings.MinOn[docs] = 1
			in.Machines = append(in.Machines, idleFor("c", 0.5, docs))
		}, []string{EndOn, "stop a"}},
		{"an approval, and min_on needs one of two such starts", Demand{StopOnly: true, Held: true}, func(in *Input) {
			in.Settings.MinOn[docs] = 1
			secondLike(in)
			in.Machines[0].USDPerHour = usd(2)
		}, []string{EndOn, "stop a"}},
		{"an approval, and min_on needs one of two such starts, the other dearer", Demand{StopOnly: true, Held: true}, func(in *Input) {
			in.Settings.MinOn[docs] = 1
			secondLike(in)
			in.Machines[2].USDPerHour = usd(2)
		}, []string{EndOn, "stop c"}},
		{"an approval, its runner gone, and stopped only to make room", Demand{StopOnly: true, Held: true}, func(in *Input) {
			arm := map[string]bool{"acme/web: arm": true}
			in.Settings.MaxOn, in.Machines[0].Slots = 1, in.Machines[0].Slots[:1]
			in.Machines[1].Slots, in.Machines[1].RoomServes = []Slot{{Serves: arm}}, arm
			in.Demand = append(in.Demand, Demand{ID: "3", Requires: "acme/web: arm", Since: t0.Add(-time.Hour)})
		}, []string{EndOn, "stop a"}},
		{"an approval, the last one on after another stop", Demand{StopOnly: true, Held: true}, func(in *Input) {
			in.Settings.Starts, in.Machines[0].Covers = false, []string{docs}
			in.Machines = append(in.Machines, idleFor("c", 2, docs))
		}, []string{"stop c"}},
		{"an approval, its replacement starts for other work", Demand{StopOnly: true, Held: true}, func(in *Input) {
			in.Machines[0].Covers = []string{docs}
			in.Machines[1].Slots = []Slot{{Serves: map[string]bool{docs: true, "acme/web: arm": true}}}
			in.Open = append(in.Open, Open{ID: 8, Machine: "a", Failed: true, Ended: late})
			in.Demand = append(in.Demand, Demand{ID: "3", Requires: "acme/web: arm", Since: t0.Add(-time.Hour)})
		}, []string{"start b"}},
		{"an approval, its replacement stays free", Demand{StopOnly: true, Held: true}, func(in *Input) {
			in.Machines[0].Covers = []string{docs}
			in.Open = append(in.Open, Open{ID: 8, Machine: "a", Failed: true, Ended: late})
		}, []string{EndOn, "stop a"}},
		{"an approval, and a third job not read again", Demand{StopOnly: true, Held: true}, func(in *Input) {
			in.Machines[0] = shared(in.Machines[0], true) // any other is held for a long wait
			in.Open[0].Takes = append(in.Open[0].Takes, "3")
			in.Demand = append(in.Demand, Demand{ID: "3", Requires: "acme/web: gpu", Since: t0.Add(-time.Hour), StopOnly: true})
		}, nil},
		{"not read again, idle", Demand{StopOnly: true}, nil, nil},
		{"waits for a runner, idle", Demand{}, func(in *Input) { in.Machines = in.Machines[:1] }, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := twoFor(late, false, false, listener("free", docs, ci), listener("missing", "acme/web: gpu"))
			in.Machines[0].Busy, in.Machines[0].IdleFrom = Idle, t0
			in.Settings.Stops = true
			in.Open[0].Released, in.Replace = true, map[string]string{"2": "a"}
			c.job.ID, c.job.Requires, c.job.Since = "2", "acme/web: gpu", t0.Add(-time.Hour)
			in.Demand = []Demand{c.job}
			if c.change != nil {
				c.change(&in)
			}
			d := Decide(in)
			var got []string
			for _, e := range d.Ended {
				got = append(got, e.How)
			}
			for _, a := range d.Actions {
				got = append(got, map[bool]string{true: "stop ", false: "start "}[a.Stop]+a.Machine)
			}
			if slices.Sort(got); !slices.Equal(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// WasBack knows the same of a machine as the decision: a list that is too old to
// be believed after a stop shows no return.
func TestWasBackKnowsThePower(t *testing.T) {
	now := t0.Add(time.Minute)
	in := twoFor(now, false, false, listener("free", ci))
	in.Machines[0].AgentAt, in.Machines[0].OnlineAt = t0.Add(-time.Hour), now
	if !in.WasBack(in.Open[0]) {
		t.Fatal("the return on the list is not seen")
	}
	in.Known = map[string]Known{"a": {Started: now.Add(time.Second)}}
	if in.WasBack(in.Open[0]) {
		t.Error("a list from before the machine was started again shows a return")
	}
}
