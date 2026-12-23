package provider

import (
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestClassify(t *testing.T) {
	cases := []struct {
		name          string
		ranOn         string
		labels        []string
		runner, group string
		want          string
	}{
		{"not picked up", "", []string{"blacksmith-4vcpu-ubuntu-2404"}, "", "", ""},
		{"fleet wins over labels", api.RanOnFleet, []string{"blacksmith-4vcpu-ubuntu-2404"}, "build-1", "Default", api.ProviderFleet},
		// The shape GitHub's jobs API returns for a Blacksmith job.
		{"blacksmith job", api.RanOnOther, []string{"blacksmith-4vcpu-windows-2025"},
			"blacksmith-4vcpu-windows-2025-abc123", "blacksmith scale sets - blacksmith-4vcpu-windows-2025", api.ProviderBlacksmith},
		{"blacksmith by label only", api.RanOnOther, []string{"Blacksmith-8vcpu-ubuntu-2404"}, "", "", api.ProviderBlacksmith},
		{"blacksmith by runner name only", api.RanOnOther, nil, "blacksmith-2vcpu-ubuntu-2404-xyz", "Default", api.ProviderBlacksmith},
		{"blacksmith by group only", api.RanOnOther, []string{"custom"}, "runner-1", "Blacksmith scale sets", api.ProviderBlacksmith},
		{"depot", api.RanOnOther, []string{"depot-ubuntu-24.04-4"}, "", "", api.ProviderDepot},
		{"namespace profile", api.RanOnOther, []string{"namespace-profile-default"}, "", "", api.ProviderNamespace},
		{"namespace legacy", api.RanOnOther, []string{"nscloud-ubuntu-22.04-amd64-4x8"}, "", "", api.ProviderNamespace},
		{"warpbuild", api.RanOnOther, []string{"warp-ubuntu-latest-x64-4x"}, "", "", api.ProviderWarpBuild},
		{"buildjet", api.RanOnOther, []string{"buildjet-4vcpu-ubuntu-2204"}, "", "", api.ProviderBuildJet},
		{"ubicloud bare", api.RanOnOther, []string{"ubicloud"}, "", "", api.ProviderUbicloud},
		{"ubicloud sized", api.RanOnOther, []string{"ubicloud-standard-4-arm"}, "", "", api.ProviderUbicloud},
		{"github hosted", api.RanOnHosted, []string{"ubuntu-latest"}, "GitHub Actions 12", GitHubHostedGroup, api.ProviderGitHub},
		{"github macos large", api.RanOnHosted, []string{"macos-14-large"}, "GitHub Actions 3", GitHubHostedGroup, api.ProviderGitHubLarger},
		{"github macos xlarge", api.RanOnHosted, []string{"macos-latest-xlarge"}, "GitHub Actions 4", GitHubHostedGroup, api.ProviderGitHubLarger},
		{"github larger in custom group", api.RanOnOther, []string{"ubuntu-24.04-16core"}, "GitHub Actions 7", "larger-runners", api.ProviderGitHubLarger},
		{"unrecognised self-hosted", api.RanOnOther, []string{"self-hosted", "linux"}, "build-9", "Default", api.ProviderOwnNoAgent},
		{"own runner, labels of its own", api.RanOnOther, []string{"release-linux"}, "build-9", "Release", api.ProviderOwnNoAgent},
		{"own runner, no labels (group only)", api.RanOnOther, nil, "build-9", "Release", api.ProviderOwnNoAgent},
		{"own runner, a GitHub image beside self-hosted", api.RanOnOther, []string{"self-hosted", "ubuntu-24.04"}, "build-9", "Default", api.ProviderOwnNoAgent},
		{"larger runner in GitHub's default group", api.RanOnOther, []string{"big"}, "big-1", "Default Larger Runners", api.ProviderGitHubLarger},
		{"only a GitHub image on an own-named runner", api.RanOnOther, []string{"ubuntu-24.04"}, "pool-a-1", "Pool A", api.ProviderOther},
		{"no runner name", api.RanOnOther, []string{"self-hosted"}, " ", "Default", api.ProviderOther},
		{"prefix must lead", api.RanOnOther, []string{"my-blacksmith-runner"}, "my-depot", "", api.ProviderOwnNoAgent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(tc.ranOn, tc.labels, tc.runner, tc.group, nil); got != tc.want {
				t.Errorf("Classify = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNamesCoverIDs(t *testing.T) {
	ids := IDs()
	if ids[0] != api.ProviderFleet || ids[len(ids)-1] != api.ProviderOther {
		t.Fatalf("IDs order = %v", ids)
	}
	for _, id := range ids {
		if Name(id) == id {
			t.Errorf("provider %q has no display name", id)
		}
	}
	if Name("acme") != "acme" {
		t.Error("unknown id should read as itself")
	}
}

func TestClassifyUserRules(t *testing.T) {
	rules := []api.ProviderRule{{Prefix: "acme-ci-", Name: "Acme CI"}, {Prefix: "bs-", Name: "blacksmith"}, {Prefix: "", Name: "ignored"},
		{Prefix: "macos-m2", Name: "Your runners without an agent"}, {Prefix: "linux-16core", Name: "GitHub larger runners"}}
	cases := []struct {
		name, ranOn string
		labels      []string
		runner      string
		want        string
	}{
		{"custom by label", api.RanOnOther, []string{"ACME-CI-large"}, "", "custom:Acme CI"},
		{"custom by runner name", api.RanOnOther, nil, "acme-ci-7", "custom:Acme CI"},
		{"built-in name maps to built-in", api.RanOnOther, []string{"bs-4vcpu"}, "", api.ProviderBlacksmith},
		{"rules before the mapping", api.RanOnOther, []string{"depot-ubuntu-24.04", "acme-ci-x"}, "", "custom:Acme CI"},
		{"fleet still wins", api.RanOnFleet, []string{"acme-ci-x"}, "build-1", api.ProviderFleet},
		{"own runner with a GitHub-like label", api.RanOnOther, []string{"macos-m2", "xcode-16"}, "studio-1", api.ProviderOwnNoAgent},
		{"the same without a matching rule", api.RanOnOther, []string{"macos-m3", "xcode-16"}, "studio-1", api.ProviderOther},
		{"larger runner with a name of its own", api.RanOnOther, []string{"linux-16core"}, "linux-16core_ab12cd34", api.ProviderGitHubLarger},
		{"empty prefix never matches", api.RanOnOther, []string{"self-hosted"}, "build-9", api.ProviderOwnNoAgent},
	}
	for _, tc := range cases {
		if got := Classify(tc.ranOn, tc.labels, tc.runner, "Default", rules); got != tc.want {
			t.Errorf("%s: Classify = %q, want %q", tc.name, got, tc.want)
		}
	}
	if Name("custom:Acme CI") != "Acme CI" || RuleID(" GitHub-hosted ") != api.ProviderGitHub || RuleID("Fleet") != "custom:Fleet" ||
		RuleID("your runners without an agent") != api.ProviderOwnNoAgent {
		t.Error("custom names")
	}
	if !(Order(api.ProviderUbicloud) < Order("custom:x") && Order("custom:x") < Order(api.ProviderOther)) {
		t.Error("custom providers sort between built-ins and other")
	}
}

func TestAsksSelfHosted(t *testing.T) {
	rules := []api.ProviderRule{{Name: "Your runners without an agent", Prefix: "lab-"}, {Name: "Acme Cloud", Prefix: "acme-"}}
	for _, c := range []struct {
		labels []string
		want   bool
	}{
		{nil, false},
		{[]string{"Self-Hosted", "ubuntu-latest"}, true},
		{[]string{"release-linux"}, true},
		{[]string{"ubuntu-latest"}, false},
		{[]string{"blacksmith-4vcpu"}, false},
		{[]string{"acme-big"}, false},
		{[]string{"lab-big"}, true}, // a rule says these are the operator's own
	} {
		if got := AsksSelfHosted(c.labels, rules); got != c.want {
			t.Errorf("%v: %v", c.labels, got)
		}
	}
}

// A job cancelled before a runner took it waited for one of the operator's
// own, unless its labels say it was for someone else's.
func TestMayAskOwn(t *testing.T) {
	rules := []api.ProviderRule{{Name: "Your runners without an agent", Prefix: "lab-"}, {Name: "Acme Cloud", Prefix: "acme-"}}
	for _, c := range []struct {
		labels []string
		group  string
		want   bool
	}{
		{nil, "", true},
		{nil, "external", true},
		{[]string{"Self-Hosted", "ubuntu-latest"}, "", true},
		{[]string{"release-linux"}, "", true},
		{[]string{"lab-big"}, "", true},
		{[]string{"self-hosted", "acme-big"}, "", true},
		{[]string{"self-hosted", "blacksmith-4vcpu"}, "", true},
		{[]string{"ubuntu-latest"}, "", false},
		{[]string{"blacksmith-4vcpu"}, "", false},
		{[]string{"acme-big"}, "", false},
		{nil, "GitHub Actions", false}, // GitHub's group, no label that says so
		{[]string{"big"}, "GitHub Actions", false},
		{[]string{"big"}, "Default Larger Runners", false},
	} {
		if got := MayAskOwn(c.labels, c.group, rules); got != c.want {
			t.Errorf("%v in %q: %v", c.labels, c.group, got)
		}
	}
}
