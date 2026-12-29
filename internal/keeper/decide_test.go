package keeper

import (
	"reflect"
	"slices"
	"testing"
	"time"
)

var t0 = time.Date(2030, 1, 2, 3, 4, 0, 0, time.UTC)

func testFile(t *testing.T) File {
	t.Helper()
	f, err := parse([]byte(goodFile))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func holdOf(m Machine, id int64, phase string) Hold {
	return Hold{ID: id, MachineID: m.ID, Phase: phase, Since: t0, Runners: slices.Clone(m.Runners)}
}

func answer(holds ...Hold) *Holds {
	return &Holds{AsOf: t0, Complete: true, LastDecisionAt: t0, HoldLabel: "stop-hold", Holds: holds}
}

// seen is what GitHub shows of a machine: per runner "normal", "held" or other labels.
func seen(m Machine, states ...string) []Runner {
	out := slices.Clone(m.Runners)
	for i, s := range states {
		switch s {
		case "normal":
		case "held":
			out[i].Labels = []string{"stop-hold"}
		default:
			out[i].Labels = []string{s}
		}
	}
	return out
}

func allNormal(f File) map[string][]Runner {
	out := map[string][]Runner{}
	for _, m := range f.Machines {
		out[m.ID] = seen(m)
	}
	return out
}

func set(m Machine, runner int, to string) Write {
	labels := m.Runners[runner].Labels
	if to == "held" {
		labels = []string{"stop-hold"}
	}
	return Write{MachineID: m.ID, Runner: m.Runners[runner], Hold: to == "held", Labels: labels}
}

// Every row of the table in SPEC.md "The keeper".
func TestDecideTable(t *testing.T) {
	f := testFile(t)
	m1, m2 := f.Machines[0], f.Machines[1]
	otherRoster := holdOf(m1, 1, PhaseHold)
	otherRoster.Runners = otherRoster.Runners[:1]
	otherLabels := holdOf(m1, 1, PhaseRelease)
	otherLabels.Runners[0].Labels = []string{"linux"}
	renamed := seen(m1)
	renamed[0].Name = "build-9-a"
	extra := append(seen(m1), Runner{GitHubID: 99, Name: "x", Scope: "acme", Labels: []string{"linux"}})
	unlisted := Hold{ID: 9, MachineID: "m9", Phase: PhaseHold, Since: t0, Runners: m2.Runners}

	for _, c := range []struct {
		name    string
		holds   *Holds
		m1, m2  []Runner
		writes  []Write
		reports []Report
	}{
		{name: "no hold, normal", holds: answer(), m1: seen(m1), m2: seen(m2)},
		{name: "wanted, normal", holds: answer(holdOf(m1, 1, PhaseHold)), m1: seen(m1), m2: seen(m2),
			writes: []Write{set(m1, 0, "held"), set(m1, 1, "held")}},
		{name: "wanted, partly held", holds: answer(holdOf(m1, 1, PhaseHold)), m1: seen(m1, "held", "normal"), m2: seen(m2),
			writes: []Write{set(m1, 1, "held")}},
		{name: "wanted, all held", holds: answer(holdOf(m1, 1, PhaseHold)), m1: seen(m1, "held", "held"), m2: seen(m2)},
		{name: "wanted, an operator's label", holds: answer(holdOf(m1, 1, PhaseHold)), m1: seen(m1, "normal", "my-hold"), m2: seen(m2),
			reports: []Report{{"m1", LabelsChanged}}},
		{name: "wanted, other runners", holds: answer(otherRoster), m1: seen(m1), m2: seen(m2), reports: []Report{{"m1", RosterDiffers}}},
		{name: "wanted, another machine is held", holds: answer(holdOf(m2, 1, PhaseHold), holdOf(m1, 2, PhaseHold)), m1: seen(m1), m2: seen(m2, "held"),
			reports: []Report{{"m1", HeldEnough}}},
		{name: "wanted twice at once", holds: answer(holdOf(m1, 1, PhaseHold), holdOf(m2, 2, PhaseHold)), m1: seen(m1), m2: seen(m2),
			writes: []Write{set(m1, 0, "held"), set(m1, 1, "held")}, reports: []Report{{"m2", HeldEnough}}},
		{name: "wanted, the other machine is not read", holds: answer(holdOf(m1, 1, PhaseHold)), m1: seen(m1),
			reports: []Report{{"m1", HeldEnough}, {"m2", NotRead}}},
		{name: "stop sent, held", holds: answer(holdOf(m1, 1, PhaseStopSent)), m1: seen(m1, "held", "held"), m2: seen(m2)},
		{name: "release, held", holds: answer(holdOf(m1, 1, PhaseRelease)), m1: seen(m1, "held", "held"), m2: seen(m2),
			writes: []Write{set(m1, 0, "normal"), set(m1, 1, "normal")}},
		{name: "release, partly", holds: answer(holdOf(m1, 1, PhaseRelease)), m1: seen(m1, "normal", "held"), m2: seen(m2),
			writes: []Write{set(m1, 1, "normal")}},
		{name: "release, back", holds: answer(holdOf(m1, 1, PhaseRelease)), m1: seen(m1), m2: seen(m2)},
		{name: "release, an operator's label", holds: answer(holdOf(m1, 1, PhaseRelease)), m1: seen(m1, "my-hold", "held"), m2: seen(m2),
			writes: []Write{set(m1, 1, "normal")}, reports: []Report{{"m1", LabelsChanged}}},
		{name: "release, the file has other labels", holds: answer(otherLabels), m1: seen(m1, "held", "held"), m2: seen(m2),
			reports: []Report{{"m1", RosterDiffers}}},
		{name: "same id, other name", holds: answer(holdOf(m1, 1, PhaseHold)), m1: renamed, m2: seen(m2), reports: []Report{{"m1", RosterDiffers}}},
		{name: "a runner missing", holds: answer(holdOf(m1, 1, PhaseHold)), m1: seen(m1)[:1], m2: seen(m2), reports: []Report{{"m1", RosterDiffers}}},
		{name: "a runner too many", holds: answer(holdOf(m1, 1, PhaseHold)), m1: extra, m2: seen(m2), reports: []Report{{"m1", RosterDiffers}}},
		{name: "wanted, not read", holds: answer(holdOf(m1, 1, PhaseHold)), m2: seen(m2), reports: []Report{{"m1", NotRead}}},
		{name: "a machine that is not listed", holds: answer(unlisted), m1: seen(m1), m2: seen(m2), reports: []Report{{"m9", NotListed}}},
		{name: "no hold, held", holds: answer(), m1: seen(m1, "held", "normal"), m2: seen(m2), reports: []Report{{"m1", HeldAlone}}},
		{name: "no answer", m1: seen(m1, "held", "normal"), m2: seen(m2), reports: []Report{{"", NoAnswer}, {"m1", HeldAlone}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := Decide(Input{File: f, Holds: c.holds, Seen: map[string][]Runner{"m1": c.m1, "m2": c.m2}, Now: t0})
			if len(got.Writes)+len(c.writes) > 0 && !reflect.DeepEqual(got.Writes, c.writes) {
				t.Errorf("writes %+v\nwant   %+v", got.Writes, c.writes)
			}
			if len(got.Reports)+len(c.reports) > 0 && !reflect.DeepEqual(got.Reports, c.reports) {
				t.Errorf("reports %+v, want %+v", got.Reports, c.reports)
			}
		})
	}
}

// Case and order of the labels say nothing.
func TestDecideComparesLabelsAsGitHub(t *testing.T) {
	f := testFile(t)
	m := f.Machines[0]
	now := allNormal(f)
	now["m1"][0].Labels = []string{"X64", "Linux"}
	h := holdOf(m, 1, PhaseHold)
	h.Runners[0].Labels = []string{"x64", "LINUX"}
	if got := Decide(Input{File: f, Holds: answer(h), Seen: now, Now: t0}); len(got.Writes) != 2 {
		t.Fatalf("%+v", got)
	}
}

// Server down, answer cut off, old, or not to be understood: no write, whatever the labels.
func TestDecideNeedsAWholeRecentAnswer(t *testing.T) {
	f := testFile(t)
	m := f.Machines[0]
	for name, change := range map[string]func(*Holds){
		"61 s old":          func(h *Holds) { h.AsOf = t0.Add(-61 * time.Second) },
		"from the future":   func(h *Holds) { h.AsOf = t0.Add(61 * time.Second) },
		"no time":           func(h *Holds) { h.AsOf = time.Time{} },
		"not complete":      func(h *Holds) { h.Complete = false },
		"unknown phase":     func(h *Holds) { h.Holds[0].Phase = "paused" },
		"no phase":          func(h *Holds) { h.Holds[0].Phase = "" },
		"no machine":        func(h *Holds) { h.Holds[0].MachineID = "" },
		"no id":             func(h *Holds) { h.Holds[0].ID = 0 },
		"two for a machine": func(h *Holds) { h.Holds = append(h.Holds, holdOf(m, 2, PhaseRelease)) },
	} {
		t.Run(name, func(t *testing.T) {
			a := answer(holdOf(m, 1, PhaseHold))
			change(a)
			got := Decide(Input{File: f, Holds: a, Seen: allNormal(f), Now: t0})
			if len(got.Writes) != 0 || !reflect.DeepEqual(got.Reports, []Report{{"", NoAnswer}}) {
				t.Fatalf("%+v", got)
			}
		})
	}
	for _, label := range []string{"", "Stop-Hold", "other-hold"} {
		a := answer(holdOf(m, 1, PhaseHold))
		a.HoldLabel = label
		got := Decide(Input{File: f, Holds: a, Seen: allNormal(f), Now: t0})
		if len(got.Writes) != 0 || !reflect.DeepEqual(got.Reports, []Report{{"", HoldLabel}}) {
			t.Fatalf("hold label %q: %+v", label, got)
		}
	}
	a := answer(holdOf(m, 1, PhaseHold))
	a.AsOf = t0.Add(-60 * time.Second)
	if got := Decide(Input{File: f, Holds: a, Seen: allNormal(f), Now: t0}); len(got.Writes) != 2 {
		t.Fatalf("an answer 60 s old: %+v", got)
	}
}

// A held machine that no hold explains: the server forgot it (a restored
// database) or is silent, and a stop may be under way. The labels come back
// late, and only when the cloud said the same settled thing for a minute.
func TestDecideHeldAlone(t *testing.T) {
	f := testFile(t)
	m := f.Machines[0]
	held := allNormal(f)
	held["m1"] = seen(m, "held", "held")
	const min = time.Minute
	type read struct {
		at    time.Duration
		power string
	}
	run := func(answers bool, reads ...read) (last Decision) {
		var alone map[string]Alone
		for _, r := range reads {
			in := Input{File: f, Seen: held, Now: t0.Add(r.at), Power: map[string]string{"m1": r.power}, Alone: alone}
			if answers {
				in.Holds = answer()
				in.Holds.AsOf = in.Now
			}
			last = Decide(in)
			alone = last.Alone
		}
		return last
	}
	for _, c := range []struct {
		name  string
		reads []read
		back  bool
	}{
		{"at once", []read{{0, "running"}}, false},
		{"too early", []read{{0, "running"}, {20*min - time.Second, "running"}}, false},
		{"running", []read{{0, "running"}, {20 * min, "running"}}, true},
		{"off", []read{{0, "deallocated"}, {20 * min, "deallocated"}}, true},
		{"one read only", []read{{0, ""}, {20 * min, "running"}}, false},
		{"two reads 59 s apart", []read{{0, ""}, {20 * min, "running"}, {21*min - time.Second, "running"}}, false},
		{"two reads a minute apart", []read{{0, ""}, {20 * min, "running"}, {21 * min, "running"}}, true},
		{"another state between", []read{{0, "running"}, {20 * min, "stopping"}, {21 * min, "deallocated"}}, false},
		{"running, then off", []read{{0, "running"}, {20 * min, "deallocated"}}, false},
		{"stopping", []read{{0, "stopping"}, {24 * time.Hour, "stopping"}}, false},
		{"starting", []read{{0, "starting"}, {24 * time.Hour, "starting"}}, false},
		{"stopped", []read{{0, "stopped"}, {24 * time.Hour, "stopped"}}, false},
		{"unknown", []read{{0, "unknown"}, {24 * time.Hour, "unknown"}}, false},
		{"a read that failed", []read{{0, "running"}, {20 * min, ""}}, false},
	} {
		for _, answers := range []bool{true, false} {
			got := run(answers, c.reads...)
			if (len(got.Writes) == 2) != c.back || len(got.Writes) == 2 && got.Writes[0].Hold {
				t.Errorf("%s, server answers %t: %+v", c.name, answers, got)
			}
			cloud := slices.Contains(got.Reports, Report{"m1", CloudNotRead})
			if want := c.name == "a read that failed"; cloud != want {
				t.Errorf("%s, server answers %t: cloud not read %t", c.name, answers, cloud)
			}
		}
	}

	waited := map[string]Alone{"m1": {Since: t0.Add(-time.Hour), Power: "running", PowerSince: t0.Add(-time.Hour)}}
	in := Input{File: f, Holds: answer(), Seen: held, Now: t0, Power: map[string]string{"m1": "running"}, Alone: waited}
	if got := Decide(in); len(got.Writes) != 2 {
		t.Fatalf("after an hour: %+v", got)
	}
	// A hold that turns up again ends the wait.
	in.Holds = answer(holdOf(m, 1, PhaseStopSent))
	if got := Decide(in); len(got.Alone) != 0 || len(got.Writes) != 0 {
		t.Fatalf("with a hold again: %+v", got)
	}
	// Only what we hold: an operator's label stays, and so does another roster.
	in.Holds = nil
	in.Seen = map[string][]Runner{"m1": seen(m, "my-hold", "held")}
	if got := Decide(in); len(got.Writes) != 1 || got.Writes[0].Runner.GitHubID != 12 {
		t.Fatalf("an operator's label: %+v", got)
	}
	in.Seen["m1"] = seen(m, "held", "held")[:1]
	if got := Decide(in); len(got.Writes) != 0 {
		t.Fatalf("a runner missing: %+v", got)
	}
	// GitHub not read: no write, and the wait goes on, but not the cloud's minute.
	in.Seen["m1"] = nil
	if got := Decide(in); len(got.Writes) != 0 || !got.Alone["m1"].Since.Equal(t0.Add(-time.Hour)) || got.Alone["m1"].Power != "" {
		t.Fatalf("not read: %+v", got)
	}
}

// However it is interrupted, the next round goes on from what the two lists say.
func TestDecideAfterEachWrite(t *testing.T) {
	f := testFile(t)
	m := f.Machines[0]
	for _, c := range []struct{ phase, from, to string }{{PhaseHold, "normal", "held"}, {PhaseRelease, "held", "normal"}} {
		now := allNormal(f)
		now["m1"] = seen(m, c.from, c.from)
		for rounds := 0; ; rounds++ {
			got := Decide(Input{File: f, Holds: answer(holdOf(m, 1, c.phase)), Seen: now, Now: t0})
			if len(got.Writes) == 0 {
				if rounds != 2 || !reflect.DeepEqual(now["m1"], seen(m, c.to, c.to)) {
					t.Fatalf("%s: ended after %d with %+v", c.phase, rounds, now["m1"])
				}
				break
			}
			// Killed after the first write.
			w := got.Writes[0]
			i := slices.IndexFunc(now["m1"], func(r Runner) bool { return r.GitHubID == w.Runner.GitHubID })
			now["m1"][i].Labels = w.Labels
		}
	}
}

func TestDecideHoldsAtMostMaxHeld(t *testing.T) {
	f := testFile(t)
	holds := answer(holdOf(f.Machines[0], 1, PhaseHold), holdOf(f.Machines[1], 2, PhaseHold))
	for limit, want := range map[int]int{0: 0, 1: 2, 2: 3} {
		f.MaxHeld = limit
		if got := Decide(Input{File: f, Holds: holds, Seen: allNormal(f), Now: t0}); len(got.Writes) != want {
			t.Errorf("max_held %d: %+v", limit, got.Writes)
		}
	}
	// A machine whose labels are on their way back is still held.
	f.MaxHeld = 1
	now := allNormal(f)
	now["m2"] = seen(f.Machines[1], "held")
	got := Decide(Input{File: f, Holds: answer(holdOf(f.Machines[0], 1, PhaseHold), holdOf(f.Machines[1], 2, PhaseRelease)), Seen: now, Now: t0})
	if len(got.Writes) != 1 || got.Writes[0].Hold {
		t.Fatalf("%+v", got)
	}
}

// The server sends no stop under a hold asked for over 15 minutes ago. Setting
// one then, as after an outage, only takes the machine away.
func TestDecideSetsNoOldHold(t *testing.T) {
	f := testFile(t)
	for age, want := range map[time.Duration]int{15 * time.Minute: 2, 15*time.Minute + time.Second: 0} {
		h := holdOf(f.Machines[0], 1, PhaseHold)
		h.Since = t0.Add(-age)
		got := Decide(Input{File: f, Holds: answer(h), Seen: allNormal(f), Now: t0})
		if len(got.Writes) != want || (want == 0) != reflect.DeepEqual(got.Reports, []Report{{"m1", HoldOld}}) {
			t.Errorf("%s old: %+v", age, got)
		}
	}
}
