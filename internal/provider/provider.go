// Package provider names the service a workflow job ran on: the fleet,
// GitHub's own runners, a recognised third-party runner service, or other.
// Classification is per job, from its runs-on labels, runner name and runner
// group (SPEC.md §3.1.1).
package provider

import (
	"strings"

	"github.com/agent-grid/agentsmith/internal/api"
)

// GitHubHostedGroup is the runner group GitHub's standard hosted runners
// report.
const GitHubHostedGroup = "GitHub Actions"

// known is the maintained mapping, checked in order. A job matches a
// provider when any label or the runner name starts with one of its
// prefixes, or its runner group contains one of its group words. All
// comparisons are case-insensitive.
var known = []struct {
	id       string
	prefixes []string // label and runner-name prefixes
	groups   []string // runner-group substrings
}{
	{api.ProviderBlacksmith, []string{"blacksmith-"}, []string{"blacksmith"}},
	{api.ProviderDepot, []string{"depot-"}, []string{"depot"}},
	{api.ProviderNamespace, []string{"namespace-profile-", "nscloud-"}, []string{"namespace"}},
	{api.ProviderWarpBuild, []string{"warp-"}, []string{"warpbuild"}},
	{api.ProviderBuildJet, []string{"buildjet-"}, []string{"buildjet"}},
	{api.ProviderUbicloud, []string{"ubicloud"}, []string{"ubicloud"}},
}

var names = map[string]string{
	api.ProviderFleet:        "Fleet",
	api.ProviderGitHub:       "GitHub-hosted",
	api.ProviderGitHubLarger: "GitHub larger runners",
	api.ProviderBlacksmith:   "Blacksmith",
	api.ProviderDepot:        "Depot",
	api.ProviderNamespace:    "Namespace",
	api.ProviderWarpBuild:    "WarpBuild",
	api.ProviderBuildJet:     "BuildJet",
	api.ProviderUbicloud:     "Ubicloud",
	api.ProviderOther:        "Other",
}

// Name is a provider's display name; unknown ids read as themselves.
func Name(id string) string {
	if n, ok := names[id]; ok {
		return n
	}
	return id
}

// IDs lists the built-in provider ids in display order, fleet first and
// other last.
func IDs() []string {
	out := []string{api.ProviderFleet, api.ProviderGitHub, api.ProviderGitHubLarger}
	for _, k := range known {
		out = append(out, k.id)
	}
	return append(out, api.ProviderOther)
}

// Classify returns the provider for a job. ranOn is the job's api.RanOn*
// value: an attributed fleet job is always the fleet, and a job no runner
// has picked up yet has no provider ("").
func Classify(ranOn string, labels []string, runnerName, runnerGroup string) string {
	switch ranOn {
	case "":
		return ""
	case api.RanOnFleet:
		return api.ProviderFleet
	}
	name, group := strings.ToLower(runnerName), strings.ToLower(runnerGroup)
	for _, k := range known {
		for _, p := range k.prefixes {
			if strings.HasPrefix(name, p) {
				return k.id
			}
			for _, l := range labels {
				if strings.HasPrefix(strings.ToLower(l), p) {
					return k.id
				}
			}
		}
		for _, g := range k.groups {
			if strings.Contains(group, g) {
				return k.id
			}
		}
	}
	if runnerGroup == GitHubHostedGroup {
		for _, l := range labels {
			l = strings.ToLower(l)
			if strings.HasSuffix(l, "-large") || strings.HasSuffix(l, "-xlarge") {
				return api.ProviderGitHubLarger
			}
		}
		return api.ProviderGitHub
	}
	// GitHub names its hosted runners "GitHub Actions <n>"; one in a custom
	// group is a larger runner.
	if strings.HasPrefix(runnerName, GitHubHostedGroup+" ") {
		return api.ProviderGitHubLarger
	}
	return api.ProviderOther
}
