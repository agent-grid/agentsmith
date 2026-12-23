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
