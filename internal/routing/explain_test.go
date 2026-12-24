package routing

import (
	"slices"
	"testing"
)

func TestExplain(t *testing.T) {
	g := Group{Repo: "acme/web", Labels: []string{"self-hosted", "macOS", "mac-ci"}}
	mac := []string{"self-hosted", "macOS", "ARM64"}
	cases := []struct {
		name    string
		r       Runner
		reason  string
		missing []string
	}{
		{"match", Runner{Scope: "acme/web", Labels: append(mac, "mac-ci")}, WhyCanTake, nil},
		{"org match", Runner{Scope: "acme", Labels: append(mac, "MAC-CI")}, WhyPossible, nil},
		{"org match, group verified for the repo", Runner{Scope: "acme", Labels: append(mac, "mac-ci"), Repos: []string{"acme/api", "Acme/Web"}}, WhyCanTake, nil},
		{"org match, group verified for another repo only", Runner{Scope: "acme", Labels: append(mac, "mac-ci"), Repos: []string{"acme/api"}}, WhyPossible, nil},
		{"another org's runner, whatever it lists", Runner{Scope: "other", Labels: append(mac, "mac-ci"), Repos: []string{"acme/web"}}, WhyScope, nil},
		{"another org's runner of another platform", Runner{Scope: "other", Labels: []string{"self-hosted", "Windows", "X64"}}, WhyScope, []string{"macOS", "mac-ci"}},
		{"another org's runner, its labels not known", Runner{Scope: "other", Labels: []string{"self-hosted"}, LabelsUnknown: true}, WhyScope, nil},
		{"reserved, elsewhere, its labels not known", Runner{Scope: "other", Labels: []string{"mac-release"}, LabelsUnknown: true}, WhyReserved, nil},
		{"group verified, label missing", Runner{Scope: "acme", Labels: mac, Repos: []string{"acme/web"}}, WhyLabels, []string{"mac-ci"}},
		{"reserved, no match", Runner{Scope: "acme/web", Labels: append(mac, "mac-release")}, WhyReserved, []string{"mac-ci"}},
		{"reserved that matches is free", Runner{Scope: "acme/web", Labels: append(mac, "mac-ci", "acme-release")}, WhyCanTake, nil},
		{"lacks a label", Runner{Scope: "acme/web", Labels: mac}, WhyLabels, []string{"mac-ci"}},
		{"Linux in scope: platform, not labels", Runner{Scope: "acme/web", Labels: []string{"self-hosted", "Linux", "X64", "mac-ci"}}, WhyPlatform, []string{"macOS"}},
		{"org runner, other arch", Runner{Scope: "acme", Labels: []string{"self-hosted", "Linux", "X64"}}, WhyPlatform, []string{"macOS", "mac-ci"}},
		{"other repo", Runner{Scope: "acme/api", Labels: append(mac, "mac-ci")}, WhyScope, nil},
	}
	for _, c := range cases {
		got := Explain(c.r, g)
		if got.Reason != c.reason || !slices.Equal(got.Missing, c.missing) {
			t.Errorf("%s: %+v, want %s %v", c.name, got, c.reason, c.missing)
		}
	}
}

func TestAskOf(t *testing.T) {
	a := AskOf([]string{"self-hosted", "macos", "arm64", "mac-ci", "gpu"})
	if a.OS != "macOS" || a.Arch != "ARM64" || !slices.Equal(a.Extra, []string{"mac-ci", "gpu"}) {
		t.Fatalf("%+v", a)
	}
	if a := AskOf([]string{"self-hosted", "agentsmith-ci"}); a.OS != "" || a.Arch != "" || !slices.Equal(a.Extra, []string{"agentsmith-ci"}) {
		t.Fatalf("%+v", a)
	}
	if GroupKey("Acme/Web", []string{"macOS", "self-hosted", "macos"}) != GroupKey("acme/web", []string{"self-hosted", "MACOS"}) {
		t.Fatal("GroupKey must ignore case, order and duplicates")
	}
}
