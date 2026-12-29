package burst

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

var now = time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)

func ages(minutes ...int) []time.Time {
	var out []time.Time
	for _, m := range minutes {
		out = append(out, now.Add(-time.Duration(m)*time.Minute))
	}
	return out
}

func settings() api.BurstSettings {
	return api.BurstSettings{Mode: api.BurstDryRun, MaxVMs: 3, WaitS: 600, MaxVMHoursPerDay: 48, MaxUSDPerDay: 10, Pools: []api.BurstPool{
		{Repos: []string{"acme/web"}, Group: "ci", Labels: []string{"self-hosted", "linux", "x64", "big"}},
	}}
}

// Every reason of SPEC.md §3.7 "Trigger", and that the order between them
// holds.
func TestDecideReasons(t *testing.T) {
	big := []string{"self-hosted", "Linux", "BIG"}
	for _, tc := range []struct {
		name        string
		group       Group
		edit        func(*Input)
		wanted      int
		overdue     int
		unserved    int
		reason, all string
	}{
		{name: "overdue", group: Group{Repo: "Acme/Web", Labels: big, Jobs: ages(30, 11, 5)}, wanted: 2, overdue: 2},
		{name: "exactly the wait is not overdue", group: Group{Repo: "acme/web", Labels: big, Jobs: ages(10)}, reason: api.BurstReasonNotOverdue},
		{name: "another repo", group: Group{Repo: "acme/api", Labels: big, Jobs: ages(30)}, overdue: 1, reason: api.BurstReasonNoPool},
		{name: "a label the pool lacks", group: Group{Repo: "acme/web", Labels: []string{"linux", "gpu"}, Jobs: ages(30)}, overdue: 1, reason: api.BurstReasonNoPool},
		{name: "no pools", group: Group{Repo: "acme/web", Labels: big, Jobs: ages(30)}, edit: func(in *Input) { in.Settings.Pools = nil }, overdue: 1, reason: api.BurstReasonNoPool},
		{name: "public, in a pool", group: Group{Repo: "acme/web", Labels: big, Jobs: ages(30), Idle: []int{0}, Public: true}, overdue: 1, reason: api.BurstReasonPublicRepo},
		{name: "public, in no pool", group: Group{Repo: "acme/api", Labels: big, Jobs: ages(30), Public: true}, overdue: 1, reason: api.BurstReasonPublicRepo},
		{name: "public, not overdue", group: Group{Repo: "acme/web", Labels: big, Jobs: ages(5), Public: true}, reason: api.BurstReasonNotOverdue},
		{name: "public, old GitHub data", group: Group{Repo: "acme/web", Labels: big, Jobs: ages(30), Public: true}, edit: func(in *Input) { in.Stale = true }, overdue: 1, reason: api.BurstReasonStale, all: api.BurstReasonStale},
		{name: "a runner of ours is idle", group: Group{Repo: "acme/web", Labels: big, Jobs: ages(30), Idle: []int{0}}, overdue: 1, reason: api.BurstReasonIdleRunner},
		{name: "one idle runner takes one job, not all", group: Group{Repo: "acme/web", Labels: big, Jobs: ages(30, 29, 28), Idle: []int{0}}, wanted: 2, overdue: 3, reason: api.BurstReasonIdleRunner},
		{name: "more idle runners than jobs", group: Group{Repo: "acme/web", Labels: big, Jobs: ages(30, 29), Idle: []int{0, 1, 2}}, overdue: 2, reason: api.BurstReasonIdleRunner},
		{name: "idle runners first, then the VM limit", group: Group{Repo: "acme/web", Labels: big, Jobs: ages(30, 29, 28, 27, 26), Idle: []int{0}}, wanted: 3, overdue: 5, unserved: 1, reason: api.BurstReasonMaxVMs, all: api.BurstReasonMaxVMs},
		{name: "more jobs than VMs", group: Group{Repo: "acme/web", Labels: big, Jobs: ages(30, 29, 28, 27)}, wanted: 3, overdue: 4, unserved: 1, reason: api.BurstReasonMaxVMs, all: api.BurstReasonMaxVMs},
		{name: "exactly as many jobs as VMs", group: Group{Repo: "acme/web", Labels: big, Jobs: ages(30, 29, 28)}, wanted: 3, overdue: 3},
		{name: "the day's hours are used", group: Group{Repo: "acme/web", Labels: big, Jobs: ages(30)}, edit: func(in *Input) { in.VMHours = 48 }, overdue: 1, unserved: 1, reason: api.BurstReasonHoursCap, all: api.BurstReasonHoursCap},
		{name: "the day's money is spent", group: Group{Repo: "acme/web", Labels: big, Jobs: ages(30)}, edit: func(in *Input) { in.USD = 10 }, overdue: 1, unserved: 1, reason: api.BurstReasonSpendCap, all: api.BurstReasonSpendCap},
		{name: "old GitHub data", group: Group{Repo: "acme/web", Labels: big, Jobs: ages(30)}, edit: func(in *Input) { in.Stale = true }, overdue: 1, reason: api.BurstReasonStale, all: api.BurstReasonStale},
	} {
		in := Input{Now: now, Settings: settings(), Groups: []Group{tc.group}}
		if tc.edit != nil {
			tc.edit(&in)
		}
		d := Decide(in)
		if len(d.Groups) != 1 {
			t.Fatalf("%s: groups %+v", tc.name, d.Groups)
		}
		g := d.Groups[0]
		if d.Wanted != tc.wanted || g.Wanted != tc.wanted || g.Overdue != tc.overdue || g.Waiting != len(tc.group.Jobs) || g.Reason != tc.reason || d.Reason != tc.all || d.Unserved != tc.unserved {
			t.Errorf("%s: wanted %d, unserved %d (%q), group %+v", tc.name, d.Wanted, d.Unserved, d.Reason, g)
		}
	}
}

// Hosted and unlabelled jobs are never burst's.
func TestDecideLeavesOutHostedAndUnlabelled(t *testing.T) {
	d := Decide(Input{Now: now, Settings: settings(), Groups: []Group{
		{Repo: "acme/web", Labels: []string{"ubuntu-latest"}, Jobs: ages(30)},
		{Repo: "acme/web", Jobs: ages(30)},
	}})
	if d.Wanted != 0 || len(d.Groups) != 0 || d.Reason != "" {
		t.Fatalf("%+v", d)
	}
}

// The oldest jobs get the VMs, across groups; a group with no VM left says why.
func TestDecideOldestFirstAcrossGroups(t *testing.T) {
	d := Decide(Input{Now: now, Settings: settings(), Groups: []Group{
		{Repo: "acme/web", Labels: []string{"big"}, Jobs: ages(20, 40)},
		{Repo: "acme/web", Labels: []string{"linux"}, Jobs: ages(50, 30, 15)},
		{Repo: "acme/web", Labels: []string{"x64"}, Jobs: ages(12)},
	}})
	if d.Wanted != 3 || d.Unserved != 3 || d.Groups[0].Wanted != 1 || d.Groups[1].Wanted != 2 || d.Groups[2].Wanted != 0 {
		t.Fatalf("%+v", d)
	}
	for i, g := range d.Groups {
		if g.Reason != api.BurstReasonMaxVMs {
			t.Errorf("group %d: reason %q", i, g.Reason)
		}
	}
	if !d.Groups[0].Oldest.Equal(now.Add(-40 * time.Minute)) {
		t.Errorf("oldest %v", d.Groups[0].Oldest)
	}
}

// An idle runner that can serve several label sets takes one job of one of
// them, and as many jobs as possible find an idle runner.
func TestDecideSharesIdleRunners(t *testing.T) {
	in := func(a, b, c Group) Input {
		a.Repo, b.Repo, c.Repo = "acme/web", "acme/web", "acme/web"
		a.Labels, b.Labels, c.Labels = []string{"big"}, []string{"linux"}, []string{"x64"}
		return Input{Now: now, Settings: settings(), Groups: []Group{a, b, c}}
	}
	for _, tc := range []struct {
		name string
		in   Input
		want [3]int
	}{
		{"one runner for all three takes the oldest job", in(Group{Jobs: ages(20), Idle: []int{7}}, Group{Jobs: ages(30), Idle: []int{7}}, Group{Jobs: ages(15), Idle: []int{7}}), [3]int{1, 0, 1}},
		{"the oldest job leaves the runner another one needs", in(Group{Jobs: ages(30), Idle: []int{1, 2}}, Group{Jobs: ages(20), Idle: []int{1}}, Group{}), [3]int{0, 0, 0}},
		{"a chain of three", in(Group{Jobs: ages(30), Idle: []int{1, 2}}, Group{Jobs: ages(20), Idle: []int{2, 3}}, Group{Jobs: ages(15), Idle: []int{1, 2}}), [3]int{0, 0, 0}},
		{"an idle runner for one set leaves the others alone", in(Group{Jobs: ages(30, 29)}, Group{Jobs: ages(20), Idle: []int{1}}, Group{}), [3]int{2, 0, 0}},
	} {
		d, total := Decide(tc.in), 0
		for i, g := range d.Groups {
			total += g.Wanted
			if g.Wanted != tc.want[i] {
				t.Errorf("%s: group %d wants %d, want %d", tc.name, i, g.Wanted, tc.want[i])
			}
		}
		if d.Wanted != total || d.Unserved != 0 {
			t.Errorf("%s: %+v", tc.name, d)
		}
	}
}

// An incomplete read lowers nothing (SPEC.md §3.7 rule 7): the count stays at
// the last one, within the limits.
func TestDecideKeepsTheLastCountOnAnIncompleteRead(t *testing.T) {
	for _, tc := range []struct {
		name               string
		jobs, last         int
		edit               func(*Input)
		wanted, kept, seen int
	}{
		{name: "complete", jobs: 1, last: 3, edit: func(in *Input) { in.Incomplete = false }, wanted: 1, seen: 1},
		{name: "fewer jobs seen", jobs: 1, last: 3, wanted: 3, kept: 2, seen: 1},
		{name: "none seen", last: 3, wanted: 3, kept: 3},
		{name: "more jobs seen", jobs: 3, last: 2, wanted: 3, seen: 3},
		{name: "nothing recorded", jobs: 1, wanted: 1, seen: 1},
		{name: "a lower VM limit", jobs: 1, last: 3, edit: func(in *Input) { in.Settings.MaxVMs = 2 }, wanted: 2, kept: 1, seen: 1},
		{name: "the day's hours are used", jobs: 1, last: 3, edit: func(in *Input) { in.VMHours = 48 }},
		{name: "the day's money is spent", jobs: 1, last: 3, edit: func(in *Input) { in.USD = 10 }},
		{name: "just under half of the hours", jobs: 1, last: 3, edit: func(in *Input) { in.VMHours = 23.9 }, wanted: 3, kept: 2, seen: 1},
		{name: "half of the hours", jobs: 2, last: 3, edit: func(in *Input) { in.VMHours = 24 }, wanted: 2, seen: 2},
		{name: "just under half of the money", jobs: 1, last: 3, edit: func(in *Input) { in.USD = 4.99 }, wanted: 3, kept: 2, seen: 1},
		{name: "half of the money", jobs: 2, last: 3, edit: func(in *Input) { in.USD = 5 }, wanted: 2, seen: 2},
		{name: "half of the money, none seen", last: 3, edit: func(in *Input) { in.USD = 5 }},
		{name: "half of the money, stale", jobs: 1, last: 3, edit: func(in *Input) { in.USD, in.Stale = 5, true }},
		{name: "half of the money, more jobs than the last count", jobs: 3, last: 1, edit: func(in *Input) { in.USD = 9.99 }, wanted: 3, seen: 3},
		{name: "stale", jobs: 1, last: 3, edit: func(in *Input) { in.Stale = true }, wanted: 3, kept: 3},
		{name: "no pools", jobs: 1, last: 3, edit: func(in *Input) { in.Settings.Pools = nil }},
	} {
		in := Input{Now: now, Settings: settings(), Incomplete: true, Last: tc.last}
		if tc.jobs > 0 {
			in.Groups = []Group{{Repo: "acme/web", Labels: []string{"linux", "big"}, Jobs: ages([]int{30, 29, 28}[:tc.jobs]...)}}
		}
		if tc.edit != nil {
			tc.edit(&in)
		}
		d := Decide(in)
		seen := 0
		for _, g := range d.Groups {
			seen += g.Wanted
		}
		if d.Wanted != tc.wanted || d.Kept != tc.kept || seen != tc.seen {
			t.Errorf("%s: wanted %d, kept %d, %d in groups; want %d, %d, %d", tc.name, d.Wanted, d.Kept, seen, tc.wanted, tc.kept, tc.seen)
		}
	}
}
