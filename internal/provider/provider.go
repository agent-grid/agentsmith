// Package provider names the service a workflow job ran on: the fleet, the
// operator's own runners without an agent, GitHub's own runners, a
// recognised third-party runner service, or other.
// Classification is per job, from its runs-on labels, runner name and runner
// group (SPEC.md §3.1.1).
package provider

import (
	"slices"
	"strings"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
)

// GitHubHostedGroup is the runner group GitHub's standard hosted runners
// report.
const GitHubHostedGroup = "GitHub Actions"

// gitHubLargerGroup is the runner group GitHub puts larger runners in unless
// told otherwise.
const gitHubLargerGroup = "Default Larger Runners"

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
	api.ProviderOwnNoAgent:   "Your runners without an agent",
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

// Name is a provider's display name: "custom:<name>" reads as the name, and
// unknown ids as themselves.
func Name(id string) string {
	if n, ok := names[id]; ok {
		return n
	}
	return strings.TrimPrefix(id, api.ProviderCustomPrefix)
}

// RuleID is the provider a user rule names: a built-in provider when the
// name is one of theirs (case-insensitive), else "custom:<name>".
func RuleID(name string) string {
	name = strings.TrimSpace(name)
	for id, n := range names {
		if id != api.ProviderFleet && strings.EqualFold(n, name) {
			return id
		}
	}
	return api.ProviderCustomPrefix + name
}

// Order is a provider's display position: built-ins in IDs order, custom
// providers just before other.
func Order(id string) int {
	ids := IDs()
	for i, v := range ids {
		if v == id {
			return 2 * i
		}
	}
	return 2*len(ids) - 3
}

// IDs lists the built-in provider ids in display order, fleet first and
// other last.
func IDs() []string {
	out := []string{api.ProviderFleet, api.ProviderOwnNoAgent, api.ProviderGitHub, api.ProviderGitHubLarger}
	for _, k := range known {
		out = append(out, k.id)
	}
	return append(out, api.ProviderOther)
}

// Classify returns the provider for a job. ranOn is the job's api.RanOn*
// value: an attributed fleet job is always the fleet, and a job no runner
// has picked up yet has no provider (""). User rules are checked first, in
// order, then the maintained mapping, then GitHub's own runners. What is left
// ran on a self-hosted runner no agent reports: the operator's own, unless
// nothing tells it from a GitHub larger runner or it has no name.
func Classify(ranOn string, labels []string, runnerName, runnerGroup string, rules []api.ProviderRule) string {
	switch ranOn {
	case "":
		return ""
	case api.RanOnFleet:
		return api.ProviderFleet
	}
	name, group := strings.ToLower(runnerName), strings.ToLower(runnerGroup)
	for _, r := range rules {
		p := strings.ToLower(r.Prefix)
		if p == "" {
			continue
		}
		if strings.HasPrefix(name, p) {
			return RuleID(r.Name)
		}
		for _, l := range labels {
			if strings.HasPrefix(strings.ToLower(l), p) {
				return RuleID(r.Name)
			}
		}
	}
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
	if strings.HasPrefix(runnerName, GitHubHostedGroup+" ") || strings.EqualFold(runnerGroup, gitHubLargerGroup) {
		return api.ProviderGitHubLarger
	}
	// A job that asked only for a GitHub image may be on a larger runner with
	// a name of its own.
	if strings.TrimSpace(runnerName) == "" || routing.Hosted(labels) {
		return api.ProviderOther
	}
	return api.ProviderOwnNoAgent
}

// AsksSelfHosted reports whether a job no runner has taken is for a
// self-hosted runner. A runner need not have the label self-hosted, so
// neither need the job: its labels must only not be GitHub's or another
// provider's. One that names no labels may ask for anything.
func AsksSelfHosted(labels []string, rules []api.ProviderRule) bool {
	if slices.ContainsFunc(labels, func(l string) bool { return strings.EqualFold(l, "self-hosted") }) {
		return true
	}
	if len(labels) == 0 || routing.Hosted(labels) {
		return false
	}
	// Without a runner's name it is other, unless a rule says whose it is.
	p := Classify(api.RanOnOther, labels, "", "", rules)
	return p == api.ProviderOther || p == api.ProviderOwnNoAgent
}

// NamesGitHub reports whether a job no runner took was for GitHub's runners:
// by its labels, or by the runner group GitHub lists it under.
func NamesGitHub(labels []string, runnerGroup string) bool {
	return routing.Hosted(labels) || runnerGroup == GitHubHostedGroup || strings.EqualFold(runnerGroup, gitHubLargerGroup)
}

// MayAskOwn reports whether a job cancelled before any runner took it may
// have waited for one of the operator's own runners: not when it was for
// GitHub's, nor when Classify reads its labels or group as another provider's
// and it does not say self-hosted. Unlike AsksSelfHosted it says yes to a job
// without labels. A third party's label that one of the fleet's runners
// carries is the store's to know (Store.Waits).
func MayAskOwn(labels []string, runnerGroup string, rules []api.ProviderRule) bool {
	if NamesGitHub(labels, runnerGroup) {
		return false
	}
	if slices.ContainsFunc(labels, func(l string) bool { return strings.EqualFold(l, "self-hosted") }) {
		return true
	}
	p := Classify(api.RanOnOther, labels, "", runnerGroup, rules)
	return p == api.ProviderOther || p == api.ProviderOwnNoAgent
}
