package keeper

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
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

func holdOf(m Machine, id int, phase string) Hold {
	return Hold{ID: fmt.Sprint(id), MachineID: m.ID, Phase: phase, Since: t0, Runners: slices.Clone(m.Runners)}
}

func answer(holds ...Hold) *Holds {
	if holds == nil {
		holds = []Hold{}
	}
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
	swapped := seen(m1)
	swapped[0].GitHubID, swapped[1].GitHubID = 12, 11
	moved := seen(m1)
	moved[0].Scope = "other"
	goneHeld := seen(m1, "held", "held")[1:]
	renamedHeld := seen(m1, "held", "held")
	renamedHeld[0].Name = "build-9-a"
	unlisted9 := holdOf(m1, 1, PhaseHold)
	unlisted9.MachineID = "m9"
	extra := append(seen(m1), Runner{GitHubID: 99, Name: "x", Scope: "acme", Labels: []string{"linux"}})
	unlisted := Hold{ID: "9", MachineID: "m9", Phase: PhaseHold, Since: t0, Runners: m2.Runners}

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
		{name: "ids swapped", holds: answer(holdOf(m1, 1, PhaseHold)), m1: swapped, m2: seen(m2), reports: []Report{{"m1", RosterDiffers}}},
		{name: "another organization", holds: answer(holdOf(m1, 1, PhaseHold)), m1: moved, m2: seen(m2), reports: []Report{{"m1", RosterDiffers}}},
		{name: "a stop sent, partly held", holds: answer(holdOf(m1, 1, PhaseStopSent)), m1: seen(m1, "normal", "held"), m2: seen(m2)},
		{name: "release, one is gone", holds: answer(holdOf(m1, 1, PhaseRelease)), m1: goneHeld, m2: seen(m2),
			writes: []Write{set(m1, 1, "normal")}, reports: []Report{{"m1", RosterDiffers}}},
		{name: "release, one has another name", holds: answer(holdOf(m1, 1, PhaseRelease)), m1: renamedHeld, m2: seen(m2),
			writes: []Write{set(m1, 1, "normal")}, reports: []Report{{"m1", RosterDiffers}}},
		{name: "a refused hold takes no place", holds: answer(otherRoster, holdOf(m2, 2, PhaseHold)), m1: seen(m1), m2: seen(m2),
			writes: []Write{set(m2, 0, "held")}, reports: []Report{{"m1", RosterDiffers}}},
		{name: "the oldest first, whatever the order", holds: answer(holdOf(m1, 10, PhaseHold), holdOf(m2, 9, PhaseHold)), m1: seen(m1), m2: seen(m2),
			writes: []Write{set(m2, 0, "held")}, reports: []Report{{"m1", HeldEnough}}},
		{name: "our runners under another machine", holds: answer(unlisted9), m1: seen(m1), m2: seen(m2),
			reports: []Report{{"", NotListed}, {"m1", RosterDiffers}}},
		{name: "a runner missing", holds: answer(holdOf(m1, 1, PhaseHold)), m1: seen(m1)[:1], m2: seen(m2), reports: []Report{{"m1", RosterDiffers}}},
		{name: "a runner too many", holds: answer(holdOf(m1, 1, PhaseHold)), m1: extra, m2: seen(m2), reports: []Report{{"m1", RosterDiffers}}},
		{name: "wanted, not read", holds: answer(holdOf(m1, 1, PhaseHold)), m2: seen(m2), reports: []Report{{"m1", NotRead}}},
		{name: "a machine that is not listed", holds: answer(unlisted), m1: seen(m1), m2: seen(m2), reports: []Report{{"", NotListed}, {"m2", RosterDiffers}}},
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

func write2(m Machine, to string) []Write { return []Write{set(m, 0, to), set(m, 1, to)} }

func sameWrites(a, b []Write) bool { return len(a)+len(b) == 0 || reflect.DeepEqual(a, b) }

// cloudSays is a read of m1 that took no time.
func cloudSays(state string, at time.Time) map[string]Reading {
	if state == "" {
		return nil
	}
	return map[string]Reading{"m1": {State: state, From: at, To: at}}
}

// waited is a wait that is over.
func waited(f File, m Machine) map[string]Alone {
	return map[string]Alone{m.ID: {For: f.waitKey(m), Since: t0.Add(-time.Hour), Power: "running", PowerSince: t0.Add(-time.Hour)}}
}

// Without a whole, recent answer the server is silent. With one that does not
// fit it is there and may be stopping machines: then even a held machine whose
// wait is over keeps its hold, and the wait begins again.
func TestDecideAnswers(t *testing.T) {
	f := testFile(t)
	m := f.Machines[0]
	for name, c := range map[string]struct {
		change func(*Holds)
		code   string // "" : a good answer
	}{
		"30 s old":             {func(h *Holds) { h.AsOf = t0.Add(-30 * time.Second) }, ""},
		"31 s old":             {func(h *Holds) { h.AsOf = t0.Add(-31 * time.Second) }, NoAnswer},
		"from the future":      {func(h *Holds) { h.AsOf = t0.Add(31 * time.Second) }, NoAnswer},
		"no time":              {func(h *Holds) { h.AsOf = time.Time{} }, NoAnswer},
		"not complete":         {func(h *Holds) { h.Complete = false }, NoAnswer},
		"unknown phase":        {func(h *Holds) { h.Holds[0].Phase = "paused" }, BadAnswer},
		"no phase":             {func(h *Holds) { h.Holds[0].Phase = "" }, BadAnswer},
		"no machine":           {func(h *Holds) { h.Holds[0].MachineID = "" }, BadAnswer},
		"no id":                {func(h *Holds) { h.Holds[0].ID = "" }, BadAnswer},
		"an id with a zero":    {func(h *Holds) { h.Holds[0].ID = "01" }, BadAnswer},
		"no number":            {func(h *Holds) { h.Holds[0].ID = "x" }, BadAnswer},
		"no since":             {func(h *Holds) { h.Holds[0].Since = time.Time{} }, BadAnswer},
		"since after the read": {func(h *Holds) { h.Holds[0].Since = h.AsOf.Add(time.Second) }, BadAnswer},
		"two for a machine":    {func(h *Holds) { h.Holds = append(h.Holds, holdOf(m, 2, PhaseRelease)) }, BadAnswer},
		"one id twice":         {func(h *Holds) { h.Holds = append(h.Holds, holdOf(f.Machines[1], 1, PhaseHold)) }, BadAnswer},
		"no list":              {func(h *Holds) { h.Holds = nil }, BadAnswer},
		"an empty list":        {func(h *Holds) { h.Holds[0].Runners = []Runner{} }, BadAnswer},
		"no runners":           {func(h *Holds) { h.Holds[0].Runners = nil }, BadAnswer},
		"runner without id":    {func(h *Holds) { h.Holds[0].Runners[1].GitHubID = 0 }, BadAnswer},
		"runner without name":  {func(h *Holds) { h.Holds[0].Runners[1].Name = "" }, BadAnswer},
		"runner without scope": {func(h *Holds) { h.Holds[0].Runners[1].Scope = "" }, BadAnswer},
		"scope of no form":     {func(h *Holds) { h.Holds[0].Runners[1].Scope = "acme/web/x" }, BadAnswer},
		"no labels":            {func(h *Holds) { h.Holds[0].Runners[1].Labels = nil }, BadAnswer},
		"an empty label":       {func(h *Holds) { h.Holds[0].Runners[1].Labels = []string{"linux", ""} }, BadAnswer},
		"no hold label":        {func(h *Holds) { h.HoldLabel = "" }, HoldLabel},
		"other case":           {func(h *Holds) { h.HoldLabel = "Stop-Hold" }, HoldLabel},
		"other hold label":     {func(h *Holds) { h.HoldLabel = "other-hold" }, HoldLabel},
	} {
		t.Run(name, func(t *testing.T) {
			h := holdOf(m, 1, PhaseHold)
			h.Since = t0.Add(-2 * time.Minute)
			h.Runners = slices.Clone(h.Runners)
			a := answer(h)
			c.change(a)
			got := Decide(Input{File: f, Holds: a, Seen: allNormal(f), Now: t0})
			var want []Write
			if c.code == "" {
				want = write2(m, "held")
			} else if !reflect.DeepEqual(got.Reports, []Report{{"", c.code}}) {
				t.Errorf("reports %+v, want %s", got.Reports, c.code)
			}
			if !sameWrites(got.Writes, want) {
				t.Errorf("writes %+v, want %+v", got.Writes, want)
			}
			// The same with the machine held and the wait over.
			held := allNormal(f)
			held["m1"] = seen(m, "held", "held")
			got = Decide(Input{File: f, Holds: a, Seen: held, Now: t0, Power: cloudSays("running", t0), Alone: waited(f, m)})
			want = nil
			if c.code == NoAnswer {
				want = write2(m, "normal")
			}
			if !sameWrites(got.Writes, want) || c.code != NoAnswer && len(got.Alone) != 0 {
				t.Errorf("held: %+v, want %+v", got, want)
			}
		})
	}
}

// The example of SPEC.md §5.5, as the server's tests have it.
func TestHoldsExample(t *testing.T) {
	const example = `{
  "as_of": "2026-12-28T09:15:00Z",
  "complete": true,
  "last_decision_at": "2026-12-28T09:14:31Z",
  "hold_label": "stop-hold",
  "holds": [
    {
      "id": "12",
      "machine_id": "m_0a1b2c3d",
      "phase": "hold",
      "since": "2026-12-28T09:12:04Z",
      "runners": [
        {"github_id": 101, "name": "build-1-a", "scope": "acme", "labels": ["linux-checks", "Docs"]},
        {"github_id": 101, "name": "build-1-b", "scope": "acme/web", "labels": ["linux-checks"]}
      ]
    }
  ]
}`
	var h Holds
	if err := json.Unmarshal([]byte(example), &h); err != nil {
		t.Fatal(err)
	}
	if !h.recent(h.AsOf.Add(30*time.Second)) || !h.understood() || h.HoldLabel != "stop-hold" || h.LastDecisionAt.IsZero() ||
		len(h.Holds) != 1 || h.Holds[0].number() != 12 || !reflect.DeepEqual(h.Holds[0].Runners, []Runner{
		{GitHubID: 101, Name: "build-1-a", Scope: "acme", Labels: []string{"linux-checks", "Docs"}},
		{GitHubID: 101, Name: "build-1-b", Scope: "acme/web", Labels: []string{"linux-checks"}}}) {
		t.Fatalf("%+v", h)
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
	// run returns the last round, and how many before it wrote anything.
	run := func(answers bool, reads ...read) (last Decision, early int) {
		var alone map[string]Alone
		for i, r := range reads {
			in := Input{File: f, Seen: held, Now: t0.Add(r.at), Power: cloudSays(r.power, t0.Add(r.at)), Alone: alone}
			if answers {
				in.Holds = answer()
				in.Holds.AsOf = in.Now
			}
			last = Decide(in)
			alone = last.Alone
			if i < len(reads)-1 && len(last.Writes) > 0 {
				early++
			}
		}
		return last, early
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
			got, early := run(answers, c.reads...)
			var want []Write
			if c.back {
				want = write2(m, "normal")
			}
			if !sameWrites(got.Writes, want) || early != 0 {
				t.Errorf("%s, server answers %t: %+v, %d early", c.name, answers, got, early)
			}
			cloud := slices.Contains(got.Reports, Report{"m1", CloudNotRead})
			if want := c.name == "a read that failed"; cloud != want {
				t.Errorf("%s, server answers %t: cloud not read %t", c.name, answers, cloud)
			}
		}
	}

	in := Input{File: f, Holds: answer(), Seen: held, Now: t0, Power: cloudSays("running", t0), Alone: waited(f, m)}
	if got := Decide(in); !sameWrites(got.Writes, write2(m, "normal")) {
		t.Fatalf("after an hour: %+v", got)
	}
	// A hold that turns up again ends the wait, under whatever machine id.
	in.Holds = answer(holdOf(m, 1, PhaseStopSent))
	if got := Decide(in); len(got.Alone) != 0 || len(got.Writes) != 0 {
		t.Fatalf("with a hold again: %+v", got)
	}
	in.Holds.Holds[0].MachineID = "m9"
	if got := Decide(in); len(got.Alone) != 0 || len(got.Writes) != 0 {
		t.Fatalf("held as another machine: %+v", got)
	}
	in.Holds.Holds[0].MachineID = "m1"
	in.Holds.Holds[0].Runners = in.Holds.Holds[0].Runners[:1]
	if got := Decide(in); len(got.Alone) != 0 || len(got.Writes) != 0 {
		t.Fatalf("held with other runners: %+v", got)
	}
	// Another VM or roster under the same machine id waits for itself.
	in.Holds = nil
	for name, change := range map[string]func(*File, *Machine){
		"another VM":           func(_ *File, m *Machine) { m.AzureID = testAzure + "build-7" },
		"other normal labels":  func(_ *File, m *Machine) { m.Runners[0].Labels = []string{"linux"} },
		"changed in place":     func(_ *File, m *Machine) { m.Runners[0].Labels[0] = "other" },
		"another runner":       func(_ *File, m *Machine) { m.Runners[0].GitHubID = 14 },
		"another name":         func(_ *File, m *Machine) { m.Runners[0].Name = "build-1-x" },
		"another organization": func(_ *File, m *Machine) { m.Runners[0].Scope = "other" },
		"one runner less":      func(_ *File, m *Machine) { m.Runners = m.Runners[1:] },
		"another hold label": func(f *File, _ *Machine) {
			f.HoldLabel = "my-hold"
			held["m1"] = seen(m, "held", "my-hold")
		},
	} {
		held["m1"] = seen(m, "held", "held")
		other := in
		other.File = testFile(t)
		change(&other.File, &other.File.Machines[0])
		if got := Decide(other); len(got.Writes) != 0 || !got.Alone["m1"].Since.Equal(t0) {
			t.Fatalf("%s: %+v", name, got)
		}
	}
	held["m1"] = seen(m, "held", "held")
	// Also when the very file changes that the wait came from.
	own := in
	own.File = testFile(t)
	own.Alone = waited(own.File, own.File.Machines[0])
	own.File.Machines[0].Runners[0].Labels[0] = "other"
	if got := Decide(own); len(got.Writes) != 0 {
		t.Fatalf("the file of the wait was changed: %+v", got)
	}
	// The same entry in another order goes on waiting.
	same := in
	same.File = testFile(t)
	slices.Reverse(same.File.Machines[0].Runners)
	slices.Reverse(same.File.Machines[0].Runners[1].Labels)
	if got := Decide(same); len(got.Writes) != 2 {
		t.Fatalf("another order: %+v", got)
	}
	// Only what we hold, and each runner for itself.
	in.Seen = map[string][]Runner{"m1": seen(m, "my-hold", "held")}
	if got := Decide(in); !sameWrites(got.Writes, []Write{set(m, 1, "normal")}) {
		t.Fatalf("an operator's label: %+v", got)
	}
	in.Seen["m1"] = seen(m, "held", "held")[:1]
	if got := Decide(in); !sameWrites(got.Writes, []Write{set(m, 0, "normal")}) {
		t.Fatalf("a runner gone: %+v", got)
	}
}

// GitHub not read: no write, but both waits go on. A read that fails now and
// then must not keep a machine held for ever.
func TestDecideHeldAloneWithGaps(t *testing.T) {
	f := testFile(t)
	m := f.Machines[0]
	var alone map[string]Alone
	for i := range 90 {
		in := Input{File: f, Seen: allNormal(f), Now: t0.Add(time.Duration(i) * 15 * time.Second), Power: cloudSays("running", t0.Add(time.Duration(i)*15*time.Second)), Alone: alone}
		in.Seen["m1"] = seen(m, "held", "held")
		if i%2 == 0 && i > 0 {
			in.Seen = nil
		}
		got := Decide(in)
		alone = got.Alone
		if len(got.Writes) == 0 {
			continue
		}
		if i != 81 || !sameWrites(got.Writes, write2(m, "normal")) {
			t.Fatalf("round %d: %+v", i, got.Writes)
		}
		return
	}
	t.Fatal("never put back")
}

// However it is interrupted, the next round goes on from what the two lists say.
func TestDecideAfterEachWrite(t *testing.T) {
	f := testFile(t)
	m := f.Machines[0]
	for _, c := range []struct{ phase, from, to string }{{PhaseHold, "normal", "held"}, {PhaseRelease, "held", "normal"}} {
		now := allNormal(f)
		now["m1"] = seen(m, c.from, c.from)
		done := false
		for rounds := range 9 {
			got := Decide(Input{File: f, Holds: answer(holdOf(m, 1, c.phase)), Seen: now, Now: t0})
			if len(got.Writes) == 0 {
				if rounds != 2 || !reflect.DeepEqual(now["m1"], seen(m, c.to, c.to)) {
					t.Fatalf("%s: ended after %d with %+v", c.phase, rounds, now["m1"])
				}
				done = true
				break
			}
			// Killed after the first write.
			w := got.Writes[0]
			i := slices.IndexFunc(now["m1"], func(r Runner) bool { return sameRunner(r, w.Runner) })
			now["m1"][i].Labels = w.Labels
		}
		if !done {
			t.Fatalf("%s: never ended", c.phase)
		}
	}
}

func TestDecideHoldsAtMostMaxHeld(t *testing.T) {
	f := testFile(t)
	holds := answer(holdOf(f.Machines[0], 1, PhaseHold), holdOf(f.Machines[1], 2, PhaseHold))
	m1, m2 := f.Machines[0], f.Machines[1]
	for limit, want := range map[int][]Write{0: nil, 1: write2(m1, "held"), 2: append(write2(m1, "held"), set(m2, 0, "held"))} {
		f.MaxHeld = limit
		if got := Decide(Input{File: f, Holds: holds, Seen: allNormal(f), Now: t0}); !sameWrites(got.Writes, want) {
			t.Errorf("max_held %d: %+v", limit, got.Writes)
		}
	}
	// A machine whose labels are on their way back is still held.
	f.MaxHeld = 1
	now := allNormal(f)
	now["m2"] = seen(f.Machines[1], "held")
	got := Decide(Input{File: f, Holds: answer(holdOf(f.Machines[0], 1, PhaseHold), holdOf(f.Machines[1], 2, PhaseRelease)), Seen: now, Now: t0})
	if !sameWrites(got.Writes, []Write{set(m2, 0, "normal")}) {
		t.Fatalf("%+v", got)
	}
	// So is one with a held runner that is not in the file, or not in its machine.
	now = allNormal(f)
	in := Input{File: f, Holds: answer(holdOf(m2, 2, PhaseHold)), Seen: now, Now: t0}
	if got := Decide(in); !sameWrites(got.Writes, []Write{set(m2, 0, "held")}) {
		t.Fatalf("%+v", got)
	}
	now["m1"] = append(now["m1"], Runner{GitHubID: 99, Name: "build-1-z", Scope: "acme", Labels: []string{"stop-hold"}})
	if got := Decide(in); len(got.Writes) != 0 || !slices.Contains(got.Reports, Report{"m2", HeldEnough}) {
		t.Fatalf("with an unknown held runner: %+v", got)
	}
	// The hold label with another one: nothing is put back, and it still counts.
	mixed := []string{"STOP-HOLD", "manual"}
	in.Holds = answer(holdOf(m1, 1, PhaseRelease), holdOf(m2, 2, PhaseHold))
	for name, change := range map[string]func([]Runner) []Runner{
		"listed":               func(r []Runner) []Runner { r[0].Labels = mixed; return r },
		"renamed":              func(r []Runner) []Runner { r[0].Labels, r[0].Name = mixed, "x"; return r },
		"another organization": func(r []Runner) []Runner { r[0].Labels, r[0].Scope = mixed, "x"; return r },
		"extra": func(r []Runner) []Runner {
			return append(r, Runner{GitHubID: 99, Name: "x", Scope: "acme", Labels: mixed})
		},
	} {
		now["m1"] = change(seen(m1))
		if got := Decide(in); len(got.Writes) != 0 || !slices.Contains(got.Reports, Report{"m2", HeldEnough}) {
			t.Errorf("%s with the hold label and another: %+v", name, got)
		}
	}
	in.Holds = answer(holdOf(m2, 2, PhaseHold))
	now["m1"] = seen(m1)
	in.Strays = 1
	if got := Decide(in); len(got.Writes) != 0 || !slices.Contains(got.Reports, Report{"m2", HeldEnough}) {
		t.Fatalf("with a held runner elsewhere: %+v", got)
	}
}

// GitHub counts the runners of each organization for itself. The file allows only
// one; the decision does not count on that.
func TestDecideSameNumberInTwoOrganizations(t *testing.T) {
	f := testFile(t)
	f.Machines[0].Runners[1] = Runner{GitHubID: 11, Name: "build-1-a", Scope: "other", Labels: []string{"docs"}}
	m := f.Machines[0]
	now := allNormal(f)
	for range 2 {
		now["m1"] = seen(m, "held", "normal")
		want := []Write{{MachineID: "m1", Runner: m.Runners[0], Labels: m.Runners[0].Labels}}
		slices.Reverse(m.Runners) // the order in the file
		got := Decide(Input{File: f, Holds: answer(holdOf(m, 1, PhaseRelease)), Seen: now, Now: t0})
		slices.Reverse(now["m1"])
		again := Decide(Input{File: f, Holds: answer(holdOf(m, 1, PhaseRelease)), Seen: now, Now: t0})
		if len(now["m1"]) != 2 || !sameWrites(got.Writes, want) || !sameWrites(again.Writes, want) || len(got.Reports)+len(again.Reports) != 0 {
			t.Fatalf("%+v\n%+v", got, again)
		}
	}
}

// The server sends no stop under a hold asked for over 15 minutes ago. Setting
// one then, as after an outage, only takes the machine away.
func TestDecideSetsNoOldHold(t *testing.T) {
	f := testFile(t)
	for _, c := range []struct {
		age, ahead time.Duration // of the hold by our clock, and the server's clock before ours
		writes     int
	}{
		{15 * time.Minute, 0, 2},
		{15*time.Minute + time.Second, 0, 0},
		{15 * time.Minute, time.Second, 0},                     // too old by the server's clock
		{15*time.Minute + time.Second, -time.Second, 0},        // by ours
		{14*time.Minute + 45*time.Second, 30 * time.Second, 0}, // by the server's
	} {
		h := holdOf(f.Machines[0], 1, PhaseHold)
		h.Since = t0.Add(-c.age)
		a := answer(h)
		a.AsOf = t0.Add(c.ahead)
		got := Decide(Input{File: f, Holds: a, Seen: allNormal(f), Now: t0})
		if len(got.Writes) != c.writes || (c.writes == 0) != reflect.DeepEqual(got.Reports, []Report{{"m1", HoldOld}}) {
			t.Errorf("%+v: %+v", c, got)
		}
	}
}

func TestFoldIsEqualFold(t *testing.T) {
	texts := []string{"stop-hold", "STOP-HOLD", "\u017ftop-hold", "i", "I", "\u0130", "\u0131", "k", "\u212a", "\u03c3", "\u03c2", "\u03a3", "linux"}
	for _, a := range texts {
		for _, b := range texts {
			if (fold(a) == fold(b)) != strings.EqualFold(a, b) {
				t.Errorf("%q and %q", a, b)
			}
		}
	}
}

// The minute of the cloud lies between two reads, not between two rounds: a
// round can end long after it read.
func TestDecideCloudMinuteIsBetweenReads(t *testing.T) {
	f := testFile(t)
	m := f.Machines[0]
	held := allNormal(f)
	held["m1"] = seen(m, "held", "held")
	const s = time.Second
	alone := map[string]Alone{"m1": {For: f.waitKey(m), Since: t0.Add(-time.Hour)}}
	for _, r := range []struct {
		from, to, decided time.Duration
		back              bool
	}{
		{0, 5 * s, 6 * s, false},
		{45 * s, 46 * s, 70 * s, false},
		{64 * s, 70 * s, 71 * s, false}, // 59 seconds after the first was over
		{65 * s, 70 * s, 71 * s, true},
	} {
		got := Decide(Input{File: f, Holds: nil, Seen: held, Now: t0.Add(r.decided), Alone: alone,
			Power: map[string]Reading{"m1": {State: "running", From: t0.Add(r.from), To: t0.Add(r.to)}}})
		if alone = got.Alone; (len(got.Writes) > 0) != r.back {
			t.Fatalf("read at %s: %+v", r.from, got.Writes)
		}
	}
}

// A name of the server that can't be one of ours is another form, and even a
// possible one is in no report.
func TestDecideMachineOfTheServer(t *testing.T) {
	f := testFile(t)
	h := holdOf(f.Machines[0], 1, PhaseHold)
	h.Runners = []Runner{{GitHubID: 99, Name: "x", Scope: "acme", Labels: []string{"linux"}}}
	for id, want := range map[string]string{"": BadAnswer, "a b": BadAnswer, "m9\n": BadAnswer, "ask_FAKE": NotListed} {
		h.MachineID = id
		got := Decide(Input{File: f, Holds: answer(h), Seen: allNormal(f), Now: t0})
		if !reflect.DeepEqual(got.Reports, []Report{{"", want}}) {
			t.Errorf("%q: %v", id, got.Reports)
		}
	}
}

// How long a decision may be acted on, by each clock on its own.
func TestStands(t *testing.T) {
	const s = time.Second
	f := testFile(t)
	m := f.Machines[0]
	for name, c := range map[string]struct {
		silent           bool
		hold             bool
		asOf, since, now time.Duration // from the decision at t0
		want             bool
	}{
		"hold":                         {hold: true, now: 10 * s, want: true},
		"the answer gets old":          {hold: true, asOf: -29 * s, since: -60 * s, now: 32 * s},
		"its clock is ahead":           {hold: true, asOf: 29 * s, since: -866 * s, now: 6 * s},
		"its clock is ahead, in time":  {hold: true, asOf: 29 * s, since: -866 * s, now: 5 * s, want: true},
		"its clock is behind":          {hold: true, asOf: -29 * s, since: -895 * s, now: 6 * s},
		"its clock is behind, in time": {hold: true, asOf: -29 * s, since: -895 * s, now: 5 * s, want: true},
		"back":                         {since: -time.Hour, now: 60 * s, want: true},
		"back, the answer gets old":    {since: -time.Hour, now: 61 * s},
		"silent":                       {silent: true, now: 60 * s, want: true},
		"silent, a minute ago":         {silent: true, now: 61 * s},
		"silent, the clock was set":    {silent: true, now: -61 * s},
	} {
		h := holdOf(m, 1, PhaseHold)
		h.Since = t0.Add(c.since)
		in := Input{File: f, Now: t0, Holds: answer(h)}
		in.Holds.AsOf = t0.Add(c.asOf)
		if c.silent {
			in.Holds = nil
		}
		if got := in.stands(Write{MachineID: "m1", Hold: c.hold}, t0.Add(c.now)); got != c.want {
			t.Errorf("%s: %t", name, got)
		}
	}
}

// An answer that took over a minute is none, however recent it says it is.
func TestDecideSlowAnswer(t *testing.T) {
	f := testFile(t)
	for ago, want := range map[time.Duration]int{time.Minute: 2, 61 * time.Second: 0} {
		h := holdOf(f.Machines[0], 1, PhaseHold)
		h.Since = t0.Add(-2 * time.Minute)
		got := Decide(Input{File: f, Holds: answer(h), Seen: allNormal(f), Now: t0, Asked: t0.Add(-ago)})
		if len(got.Writes) != want || want == 0 && !slices.Contains(got.Reports, Report{"", NoAnswer}) {
			t.Errorf("%s: %+v", ago, got)
		}
	}
}
