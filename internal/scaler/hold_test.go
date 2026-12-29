package scaler

import (
	"slices"
	"testing"
	"time"
)

func leaving(m Machine) Machine { m.Leaving = true; return m }

// A machine whose runners are held takes no job any more: it is no capacity for
// anyone else. Its own stop goes on being wanted, and what only it could do still
// holds that stop.
func TestLeavingIsNoCapacity(t *testing.T) {
	hour, other := time.Hour, "acme/web: other"
	serves := func(m Machine, reqs ...string) Machine {
		m.Slots[0].Serves = map[string]bool{}
		for _, r := range reqs {
			m.Slots[0].Serves[r] = true
		}
		m.Covers = reqs
		return m
	}
	for name, c := range map[string]struct {
		machines []Machine
		demand   []Demand
		change   func(*Settings)
		want     []string
	}{
		"it goes, the one that works stays": {machines: []Machine{leaving(idle("a", 1, hour)), busy("b", 1)}, want: []string{"stop a"}},
		"the last one beside it stays": {machines: []Machine{leaving(idle("a", 1, hour)), idle("b", 1, hour)},
			change: func(s *Settings) { s.Starts = false }, want: []string{"no stop b last_on", "stop a"}},
		"the set minimum does not count it": {machines: []Machine{leaving(idle("a", 1, hour)), idle("b", 1, hour)},
			change: func(s *Settings) { s.MinOn = map[string]int{ci: 1} }, want: []string{"no stop b min_on", "stop a"}},
		"work that another can take holds that one": {machines: []Machine{leaving(idle("a", 1, hour)), idle("b", 9, hour)},
			demand: []Demand{waits("1", 90*time.Second)}, want: []string{"stop a"}},
		"work that only it can take holds it": {machines: []Machine{leaving(idle("a", 1, hour)), serves(idle("b", 9, hour), other), busy("c", 1)},
			demand: []Demand{waits("1", 90*time.Second)}, want: []string{"stop b"}},
		"one that nobody can hold leaves its turn to the next": {machines: []Machine{with(idle("a", 9, hour), func(m *Machine) { m.CantStop = "no_hold" }), idle("b", 1, hour)},
			change: func(s *Settings) { s.MinOn = map[string]int{ci: 1} }, want: []string{"no stop a no_hold", "stop b"}},
		"labels not known to be back are no capacity": {machines: []Machine{idle("a", 1, hour), with(idle("b", 1, hour), func(m *Machine) { m.HoldOpen, m.CantStop = true, "no_hold" })},
			change: func(s *Settings) { s.MinOn = map[string]int{ci: 1} }, want: []string{"no stop a min_on", "no stop b no_hold"}},
		"nor is such a machine started": {machines: []Machine{with(off("a", 1), func(m *Machine) { m.HoldOpen = true }), off("b", 9)},
			demand: []Demand{waits("1", hour)}, want: []string{"no start a hold_open", "start b"}},
		"nor does it stand in for one that the limit would keep off": {machines: []Machine{idle("a", 9, hour), with(off("b", 1), func(m *Machine) { m.HoldOpen = true })},
			change: func(s *Settings) { s.MaxUSDPerDay = 5 }, want: []string{"no stop a last_on max_usd"}},
		"one with its labels back does": {machines: []Machine{idle("a", 9, hour), off("b", 1)},
			change: func(s *Settings) { s.MaxUSDPerDay = 5 }, want: []string{"stop a"}},
		"its own hold does not hold its stop": {machines: []Machine{with(leaving(idle("a", 1, hour)), func(m *Machine) { m.HoldOpen = true })},
			want: []string{"stop a"}},
		"no spare listener for a shared machine": {machines: []Machine{leaving(shared(idle("a", 1, 0), false)), shared(off("b", 1), true)},
			demand: []Demand{waits("1", hour)}, want: []string{"start b"}},
	} {
		t.Run(name, func(t *testing.T) {
			in := Input{Now: t0, Settings: rules(), Machines: c.machines, Demand: c.demand}
			in.Settings.Starts, in.Settings.Stops = true, true
			if c.change != nil {
				c.change(&in.Settings)
			}
			got := did(Decide(in))
			if slices.Sort(got); !slices.Equal(got, c.want) {
				t.Errorf("%q, want %q", got, c.want)
			}
		})
	}

	// Nor is it one that only its labels keep from the work, or one that will do it.
	near := idle("a", 1, 0)
	near.Slots[0].Serves, near.Slots[0].Near, near.Covers = nil, map[string]bool{ci: true}, nil
	in := Input{Now: t0, Settings: rules(), Machines: []Machine{leaving(near)}, Demand: []Demand{waits("1", hour)}}
	if got := Decide(in).Mismatch; len(got) != 0 {
		t.Errorf("reported as the wrong pool: %+v", got)
	}
	in.Machines = []Machine{near, leaving(idle("b", 1, 0))}
	if got := Decide(in).Mismatch; len(got) != 1 || !slices.Equal(got[0].Machines, []string{"a"}) {
		t.Errorf("beside a held machine that serves the job, the wrong pool is %+v", got)
	}
}

// Without work to do nothing is started for a machine that is held, and once it
// is let go without a stop everything is as it was before.
func TestLeavingStartsNothing(t *testing.T) {
	in := Input{Now: t0, Settings: rules(), Machines: []Machine{idle("a", 1, time.Hour), off("b", 1), busy("c", 1)}}
	in.Settings.Starts, in.Settings.Stops, in.Settings.MinOn = true, true, map[string]int{ci: 2}
	before := did(Decide(in))
	held := in
	held.Machines = slices.Clone(in.Machines)
	held.Machines[0].Leaving = true
	if got := did(Decide(held)); slices.ContainsFunc(got, func(s string) bool { return s[:5] == "start" }) {
		t.Errorf("held: %q", got)
	}
	if got := did(Decide(in)); !slices.Equal(got, before) {
		t.Errorf("let go again: %q, before %q", got, before)
	}
}

// Three that can't be stopped, tried again after a while each, leave their turn to
// the fourth: for a minimum, to make room, and when a waiting job keeps one on.
func TestStopTurns(t *testing.T) {
	four := func(change func(*Machine)) (out []Machine) {
		for i, id := range []string{"a", "b", "c", "d"} {
			m := idle(id, float64(9-i), time.Hour)
			if change != nil {
				change(&m)
			}
			out = append(out, m)
		}
		return out
	}
	for name, in := range map[string]Input{
		"minimum": func() Input {
			in := Input{Settings: rules(), Machines: four(nil)}
			in.Settings.MinOn = map[string]int{ci: 3}
			return in
		}(),
		"room": func() Input {
			in := roomInput()
			in.Machines = append(four(func(m *Machine) { m.Slots[0].Serves, m.Covers = map[string]bool{docs: true}, nil }), in.Machines[1])
			in.Settings.MaxOn = 4
			return in
		}(),
		"a job waits": func() Input {
			in := Input{Settings: rules(), Machines: four(nil), Demand: []Demand{waits("1", 90*time.Second)}}
			in.Settings.MinOn = map[string]int{ci: 3}
			return in
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			in.Now, in.Settings.Starts, in.Settings.Stops = t0, true, true
			var got []string
			for n := range 8 {
				now := time.Duration(n) * time.Minute
				for i := range in.Machines {
					m := &in.Machines[i]
					if m.CantStop = ""; !m.Tried.IsZero() && t0.Add(now).Sub(m.Tried) < 2*time.Minute {
						m.CantStop = "no_hold"
					}
				}
				for _, a := range Decide(in).Actions {
					if !a.Stop {
						continue
					}
					if got = append(got, a.Machine); a.Machine == "d" {
						return
					}
					i := slices.IndexFunc(in.Machines, func(m Machine) bool { return m.ID == a.Machine })
					in.Machines[i].Tried = t0.Add(now)
				}
			}
			t.Errorf("tried: %q", got)
		})
	}

	// One that is asked for keeps its turn, also when it failed before.
	in := Input{Now: t0, Settings: rules(), Machines: four(nil)}
	in.Settings.Starts, in.Settings.Stops, in.Settings.MinOn = true, true, map[string]int{ci: 3}
	in.Machines[2].Asked, in.Machines[2].Tried = true, t0.Add(-time.Minute)
	if d := Decide(in); len(d.Actions) != 1 || d.Actions[0].Machine != "c" {
		t.Errorf("%+v", d.Actions)
	}

	// A hold that is there goes before one that is only asked for. Among those, one
	// that did not fail goes first.
	for want, change := range map[string]func(m []Machine){
		"d": func(m []Machine) { m[0].Asked, m[3].Leaving, m[3].Tried = true, true, t0.Add(-time.Hour) },
		"b": func(m []Machine) { m[0].Asked, m[0].Tried, m[1].Asked = true, t0.Add(-time.Hour), true },
	} {
		m := four(nil)
		change(m)
		if got := stopTurns(m)[0].ID; got != want {
			t.Errorf("first %q, want %q", got, want)
		}
	}
}
