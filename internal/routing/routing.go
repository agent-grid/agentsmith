// Package routing is the one matcher for "can this runner take this job"
// (SPEC.md §3.5 "Routing: see where jobs can run"). GitHub sends a job to a
// runner whose labels include all of the job's runs-on labels
// (case-insensitive), scoped to the repo or, through a runner group, its
// org. The Routing view, a job's placement and the Overview's waiting jobs
// (SPEC.md §7) all use it, so they never disagree.
package routing

import (
	"slices"
	"strings"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/provider"
)

// Match reports whether have holds every label of want, case-insensitive,
// and the labels it lacks.
func Match(have, want []string) (bool, []string) {
	var missing []string
	for _, w := range want {
		if !slices.ContainsFunc(have, func(h string) bool { return strings.EqualFold(h, w) }) {
			missing = append(missing, w)
		}
	}
	return len(missing) == 0, missing
}

// Fit is how a runner's labels stand to a job's.
type Fit int

const (
	FitNo      Fit = iota // its known labels lack one
	FitUnknown            // its labels are not known, and not all of these are proven
	FitYes                // it carries them all
)

// Fits is the one rule for labels, known or not. A runner's labels are known
// when GitHub gave them (its runner list or its runner group's membership) or
// AgentSmith registered it with them: then Match decides. Otherwise have is
// only what is proven, by the jobs it ran (a job that ran on it with a label
// proves it carried that label), and absence proves nothing: it fits a job
// whose labels are all proven, and for any other the answer is unknown, never
// no (SPEC.md §3.5 "Unknown labels"). missing is what FitNo lacks, or what
// FitUnknown has no proof of. No label is special, self-hosted included: a
// runner can be registered without GitHub's defaults.
func Fits(have []string, unknown bool, want []string) (fit Fit, missing []string) {
	ok, missing := Match(have, want)
	switch {
	case ok:
		return FitYes, nil
	case unknown:
		return FitUnknown, missing
	}
	return FitNo, missing
}

// AsksSelfHosted reports whether a job no runner has taken is for a
// self-hosted runner. A runner need not have the label self-hosted, so
// neither need the job: its labels must only not be GitHub's or another
// provider's. One that names no labels may ask for anything.
func AsksSelfHosted(labels []string, rules []api.ProviderRule) bool {
	return slices.ContainsFunc(labels, func(l string) bool { return strings.EqualFold(l, "self-hosted") }) ||
		len(labels) > 0 && !Hosted(labels) && provider.Classify(api.RanOnOther, labels, "", "", rules) == api.ProviderOther
}

// Hosted reports whether a label set names a GitHub-hosted image and not
// self-hosted.
func Hosted(labels []string) bool {
	if len(labels) == 0 || slices.ContainsFunc(labels, func(l string) bool { return strings.EqualFold(l, "self-hosted") }) {
		return false
	}
	for _, l := range labels {
		l = strings.ToLower(l)
		for _, p := range []string{"ubuntu-", "windows-", "macos-"} {
			if strings.HasPrefix(l, p) {
				return true
			}
		}
	}
	return false
}

// Scope tells how a runner registered at scope ("owner/repo" or "owner")
// relates to repo: a repo runner of it, an org runner of its owner, or
// neither. Whether an org runner may take the repo's jobs is Access's.
func Scope(scope, repo string) (repoRunner, orgRunner bool) {
	owner, _, _ := strings.Cut(repo, "/")
	return strings.EqualFold(scope, repo), owner != "" && strings.EqualFold(scope, owner)
}

// Access tells whether a runner registered at scope is known to serve
// repo's jobs, labels aside (able), or only might (possible). A repo runner
// of it is able. So is an org runner of its owner whose runner group is
// verified to allow the repo: granted lists those repos, and only from fresh
// evidence. Any other org runner of its owner is possible, never able. That
// includes a repo a fresh list leaves out: GitHub's answer was no when the
// list was read, but access given since would show only at the next refresh,
// so the runner is not called unable (SPEC.md §5.2 "Runner groups").
func Access(scope string, granted []string, repo string) (able, possible bool) {
	repoRunner, orgRunner := Scope(scope, repo)
	if orgRunner && slices.ContainsFunc(granted, func(g string) bool { return strings.EqualFold(g, repo) }) {
		return true, false
	}
	return repoRunner, orgRunner
}

// Reserved reports whether a runner is kept for one kind of work: one of
// its labels has "release" as a word ("release", "acme-release",
// "release_mac"). GitHub still gives it any job whose labels it all
// carries, and Classify counts it free for such a job; otherwise it is
// shown as reserved, apart from spare capacity (SPEC.md §7 "Waiting jobs").
func Reserved(labels []string) bool { return ReservedLabel(labels) != "" }

// ReservedLabel is the first label that makes a runner reserved, or "".
func ReservedLabel(labels []string) string {
	for _, l := range labels {
		for _, w := range strings.FieldsFunc(strings.ToLower(l), func(r rune) bool { return r == '-' || r == '_' || r == '.' || r == '/' || r == ':' }) {
			if w == "release" || w == "releases" {
				return l
			}
		}
	}
	return ""
}
