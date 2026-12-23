package routing

import (
	"slices"
	"testing"
	"time"
)

var (
	release  = []string{"release-linux"}
	standard = []string{"self-hosted", "Linux", "X64"}
)

func TestFits(t *testing.T) {
	for _, tc := range []struct {
		name    string
		have    []string
		unknown bool
		want    []string
		fit     Fit
		missing []string
	}{
		{"known, no self-hosted", release, false, []string{"RELEASE-linux"}, FitYes, nil},
		{"known, no self-hosted, asked for", release, false, []string{"self-hosted", "release-linux"}, FitNo, []string{"self-hosted"}},
		{"all proven", []string{"release-linux", "signing"}, true, []string{"Signing"}, FitYes, nil},
		{"one not proven", release, true, []string{"release-linux", "gpu"}, FitUnknown, []string{"gpu"}},
		{"self-hosted is not assumed", release, true, []string{"self-hosted", "release-linux"}, FitUnknown, []string{"self-hosted"}},
		{"nothing proven", nil, true, standard, FitUnknown, standard},
	} {
		if fit, missing := Fits(tc.have, tc.unknown, tc.want); fit != tc.fit || !slices.Equal(missing, tc.missing) {
			t.Errorf("%s: %v %v, want %v %v", tc.name, fit, missing, tc.fit, tc.missing)
		}
	}
}

// Runners whose labels are not known: able for what past jobs proved,
// possible for the rest of the repos they may serve, never a mismatch.
func TestUnknownLabels(t *testing.T) {
	now := time.Unix(1000, 0)
	job := func(repo string, labels []string) Job { return Job{Repo: repo, Labels: labels, CreatedAt: now} }
	proven := Runner{Scope: "acme/web", Labels: release, LabelsUnknown: true}
	blank := Runner{Scope: "acme/web", LabelsUnknown: true, Busy: true}
	org := Runner{Scope: "acme", Labels: release, LabelsUnknown: true}
	runners := []Runner{proven, blank, org}

	// The proven label: able, the org runner possible for its group only.
	w := Classify(runners, []Job{job("acme/web", release)})
	g := w.Groups[0]
	if g.Eligible != 1 || g.EligibleBusy != 0 || g.Possible != 2 || g.PossibleBusy != 1 || g.PossibleUnknown != 1 || g.PossibleUnknownBusy != 1 {
		t.Errorf("proven: %+v", g)
	}
	if want := []string{IdleCanTake, "", IdlePossible}; !slices.Equal(w.Class, want) || w.Reserved != 2 {
		t.Errorf("proven: %v reserved %d", w.Class, w.Reserved)
	}
	c, _ := Capabilities(runners, []Job{job("acme/web", release)}, nil)
	if x := c[0]; x.Runners != 1 || x.IdleCanTake != 1 || x.Possible != 2 || x.PossibleUnknown != 1 || x.PossibleUnknownBusy != 1 || x.WaitingPossible != 2 || x.WaitingUnknown != 1 {
		t.Errorf("proven row: %+v", x)
	}

	// Another label set: only possible, and counted reserved, not spare.
	w = Classify(runners, []Job{job("acme/web", standard)})
	g = w.Groups[0]
	if g.Eligible != 0 || g.Possible != 3 || g.PossibleUnknown != 3 || g.PossibleUnknownBusy != 1 {
		t.Errorf("unproven: %+v", g)
	}
	if want := []string{IdleUnknown, "", IdleUnknown}; !slices.Equal(w.Class, want) || w.Reserved != 2 || w.Count(IdleLabels) != 0 {
		t.Errorf("unproven: %v reserved %d", w.Class, w.Reserved)
	}
	c, _ = Capabilities(runners, nil, []Job{job("acme/web", standard)})
	if x := c[0]; x.Runners != 0 || x.Possible != 3 || x.PossibleUnknown != 3 || x.PossibleUnknownBusy != 1 {
		t.Errorf("unproven row: %+v", x)
	}
	for i, want := range []string{WhyUnknown, WhyUnknown, WhyUnknown} {
		if why := Explain(runners[i], g); why.Reason != want || why.Missing != nil {
			t.Errorf("runner %d: %+v", i, why)
		}
	}

	// Another repo's jobs: its registration still decides.
	g = Classify(runners, []Job{job("zeta/web", release)}).Groups[0]
	if g.Eligible+g.Possible != 0 || Explain(blank, g).Reason != WhyScope || Explain(proven, g).Reason != WhyReserved {
		t.Errorf("another repo: %+v", g)
	}
	// Nothing waits: a reserved runner is still reserved, never plain idle.
	if w = Classify(runners[:1], nil); w.Class[0] != IdleReserved {
		t.Errorf("nothing waits: %v", w.Class)
	}
}

// A runner registered without GitHub's default labels, its labels known.
func TestNoSelfHostedLabel(t *testing.T) {
	r := Runner{Scope: "acme/web", Labels: release}
	want := Group{Repo: "acme/web", Labels: release}
	if why := Explain(r, want); why.Reason != WhyCanTake {
		t.Errorf("its label: %+v", why)
	}
	if c, _ := Capabilities([]Runner{r}, nil, []Job{{Repo: "acme/web", Labels: release}}); c[0].Runners != 1 {
		t.Errorf("row: %+v", c[0])
	}
	if w := Classify([]Runner{r}, []Job{{Repo: "acme/web", Labels: standard}}); w.Class[0] != IdleReserved || w.Groups[0].Possible != 0 {
		t.Errorf("standard labels: %+v", w)
	}
}

// A runner registered without GitHub's default labels carries no OS label, so
// a job that asks for one is short of a label, not of a platform.
func TestExplainNoPlatformLabel(t *testing.T) {
	g := Group{Repo: "acme/web", Labels: []string{"self-hosted", "Linux"}}
	for _, c := range []struct {
		labels []string
		want   string
	}{
		{[]string{"signing-linux"}, WhyLabels},
		{[]string{"self-hosted", "X64"}, WhyLabels},
		{[]string{"self-hosted", "macOS"}, WhyPlatform},
	} {
		if got := Explain(Runner{Scope: "acme/web", Labels: c.labels}, g); got.Reason != c.want {
			t.Errorf("%v: %s, want %s", c.labels, got.Reason, c.want)
		}
	}
}
