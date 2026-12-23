package routing

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestMatch(t *testing.T) {
	if ok, missing := Match([]string{"self-hosted", "Linux", "X64", "agentsmith"}, []string{"SELF-HOSTED", "linux"}); !ok || missing != nil {
		t.Fatalf("case-insensitive subset: %v %v", ok, missing)
	}
	if ok, missing := Match([]string{"self-hosted", "macOS"}, []string{"self-hosted", "linux", "gpu"}); ok || len(missing) != 2 {
		t.Fatalf("missing: %v %v", ok, missing)
	}
}

func TestHosted(t *testing.T) {
	for labels, want := range map[string]bool{
		"ubuntu-latest":                 true,
		"macos-14":                      true,
		"windows-2022":                  true,
		"self-hosted,ubuntu-22.04":      false, // a self-hosted runner may carry any name
		"self-hosted,agentsmith":        false,
		"agentsmith-ci":                 false,
		"ubuntu-22.04-arm64-large,gpus": true,
	} {
		if got := Hosted(strings.Split(labels, ",")); got != want {
			t.Errorf("Hosted(%s) = %v", labels, got)
		}
	}
}

func TestScope(t *testing.T) {
	cases := []struct {
		scope, repo  string
		repoRun, org bool
	}{
		{"acme/web", "Acme/Web", true, false},
		{"ACME", "acme/web", false, true},
		{"acme/api", "acme/web", false, false},
		{"other", "acme/web", false, false},
	}
	for _, c := range cases {
		r, o := Scope(c.scope, c.repo)
		if r != c.repoRun || o != c.org {
			t.Errorf("Scope(%q, %q) = %v %v", c.scope, c.repo, r, o)
		}
	}
}

func TestReserved(t *testing.T) {
	for label, want := range map[string]bool{
		"release":            true,
		"acme-release":       true,
		"Release_mac":        true,
		"releases":           true,
		"prerelease":         false, // not the word
		"released-artifacts": false,
		"agentsmith-ci":      false,
	} {
		if got := Reserved([]string{"self-hosted", "macOS", label}); got != want {
			t.Errorf("Reserved(%q) = %v", label, got)
		}
		if got := ReservedLabel([]string{"self-hosted", label}); (got == label) != want {
			t.Errorf("ReservedLabel(%q) = %q", label, got)
		}
	}
}

// The case from the Overview: six jobs ask for [self-hosted, macos,
// mac-ci]; the two runners with mac-ci are busy; a release runner, two
// Linux runners and a laptop runner without mac-ci sit idle.
func TestClassifyWaitingBesideIdle(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	mac := []string{"self-hosted", "macOS", "ARM64", "mac-ci"}
	runners := []Runner{
		{MachineID: "m1", Scope: "acme/web", Labels: mac, Busy: true},
		{MachineID: "m1", Scope: "acme/web", Labels: mac, Busy: true},
		{MachineID: "m2", Scope: "acme/web", Labels: []string{"self-hosted", "macOS", "ARM64", "acme-release"}},
		{MachineID: "m3", Scope: "acme/web", Labels: []string{"self-hosted", "Linux", "X64"}},
		{MachineID: "m3", Scope: "acme/web", Labels: []string{"self-hosted", "Linux", "X64"}},
		{MachineID: "m4", Scope: "acme/web", Labels: []string{"self-hosted", "macOS", "ARM64"}},
		{MachineID: "m5", Scope: "acme/api", Labels: mac},
		{MachineID: "m6", Scope: "acme", Labels: mac},
	}
	var jobs []Job
	for i := range 6 {
		jobs = append(jobs, Job{Repo: "acme/web", Labels: []string{"self-hosted", "macos", "mac-ci"}, CreatedAt: now.Add(-time.Duration(i) * time.Minute)})
	}
	jobs = append(jobs, Job{Repo: "acme/web", Labels: []string{"ubuntu-latest"}, CreatedAt: now})
	w := Classify(runners, jobs)
	if w.Jobs() != 7 || len(w.Groups) != 2 {
		t.Fatalf("groups: %+v", w.Groups)
	}
	g := w.Groups[0]
	if g.Jobs != 6 || g.Eligible != 2 || g.EligibleBusy != 2 || g.Possible != 1 || g.Hosted || !g.Oldest.Equal(now.Add(-5*time.Minute)) {
		t.Fatalf("mac group: %+v", g)
	}
	if !w.Groups[1].Hosted || w.Groups[1].Eligible != 0 {
		t.Fatalf("hosted group: %+v", w.Groups[1])
	}
	want := []string{"", "", IdleReserved, IdleLabels, IdleLabels, IdleLabels, IdleScope, IdlePossible}
	for i, c := range want {
		if w.Class[i] != c {
			t.Errorf("runner %d: class %q, want %q", i, w.Class[i], c)
		}
	}
	if w.Reserved != 1 || w.Count(IdleLabels) != 3 || w.Count(IdleCanTake) != 0 {
		t.Fatalf("counts: reserved %d labels %d", w.Reserved, w.Count(IdleLabels))
	}
}

// A reserved runner whose labels match a waiting job is free for it; with
// nothing self-hosted waiting, idle runners are plainly idle.
func TestClassifyReservedCanTakeAndNothingWaiting(t *testing.T) {
	rel := Runner{Scope: "acme/web", Labels: []string{"self-hosted", "Linux", "release"}}
	w := Classify([]Runner{rel}, []Job{{Repo: "acme/web", Labels: []string{"self-hosted", "release"}}})
	if w.Class[0] != IdleCanTake || w.Reserved != 1 {
		t.Fatalf("reserved matching: %+v", w)
	}
	plain := Runner{Scope: "acme/web", Labels: []string{"self-hosted", "Linux"}}
	w = Classify([]Runner{rel, plain}, []Job{{Repo: "acme/web", Labels: []string{"ubuntu-latest"}}})
	if w.Class[0] != IdleReserved || w.Class[1] != IdleFree {
		t.Fatalf("hosted only: %v", w.Class)
	}
	w = Classify([]Runner{plain}, nil)
	if w.Class[0] != IdleFree || w.Jobs() != 0 {
		t.Fatalf("nothing waiting: %v", w.Class)
	}
	// An unlabelled job explains nothing.
	w = Classify([]Runner{plain}, []Job{{Repo: "acme/web"}})
	if w.Class[0] != IdleFree {
		t.Fatalf("unlabelled: %v", w.Class)
	}
}

// An org runner whose runner group is verified to allow the job's repo is
// free or busy like a repo runner; any other matching one is only possible,
// counted apart with how many are busy.
func TestClassifyOrgRunners(t *testing.T) {
	gpu := []string{"self-hosted", "gpu"}
	org := func(busy bool, repos ...string) Runner {
		return Runner{Scope: "acme", Labels: gpu, Busy: busy, Repos: repos}
	}
	w := Classify([]Runner{org(true, "acme/web"), org(false, "acme/web"), org(true), org(false), org(false, "acme/api")},
		[]Job{{Repo: "acme/web", Labels: gpu}})
	if g := w.Groups[0]; g.Eligible != 2 || g.EligibleBusy != 1 || g.Possible != 3 || g.PossibleBusy != 1 {
		t.Fatalf("group: %+v", g)
	}
	if want := []string{"", IdleCanTake, "", IdlePossible, IdlePossible}; !slices.Equal(w.Class, want) {
		t.Fatalf("classes %q, want %q", w.Class, want)
	}
}
