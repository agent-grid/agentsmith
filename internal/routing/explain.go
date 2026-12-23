package routing

import (
	"slices"
	"strings"
)

// Per-group reasons (Explain): why one runner can or can't take one group's
// jobs, first that applies. Fixed codes for the API and MCP (SPEC.md §7
// "Waiting jobs").
const (
	WhyCanTake  = "can_take"       // able (Access) and its labels match
	WhyPossible = "org_runner"     // an org runner that matches: group access not verified
	WhyUnknown  = "labels_unknown" // registered for the repo or its org, its labels not known: it might
	WhyReserved = "release_only"   // a reserved label (Reserved) and no match
	WhyPlatform = "wrong_platform" // registered for the repo or its org, another OS or arch
	WhyLabels   = "missing_labels" // registered for the repo or its org, other labels missing
	WhyScope    = "other_repo"     // registered to another repo or org
)

// Why is one runner's reason for one group.
type Why struct {
	Reason  string
	Missing []string // WhyLabels: the group's labels the runner lacks (never OS or arch)
}

// platformWord reports whether l is an OS or arch label word.
func platformWord(l string) bool {
	eq := func(w string) bool { return strings.EqualFold(w, l) }
	return slices.ContainsFunc(OSWords, eq) || slices.ContainsFunc(ArchWords, eq)
}

// Explain says why runner r can or can't take group g's jobs, with the same
// matcher as Routing (Match, Access). A reserved runner whose labels match is
// free for the job, as GitHub would give it one.
func Explain(r Runner, g Group) Why {
	able, possible := r.access(g.Repo)
	fit, missing := Fits(r.Labels, r.LabelsUnknown, g.Labels)
	ok := fit == FitYes
	switch {
	case fit == FitUnknown && (able || possible):
		return Why{Reason: WhyUnknown}
	case ok && able:
		return Why{Reason: WhyCanTake}
	case ok && possible:
		return Why{Reason: WhyPossible}
	case Reserved(r.Labels):
		return Why{Reason: WhyReserved}
	case (able || possible) && slices.ContainsFunc(missing, platformWord):
		// Another OS or arch: no label would fix it.
		return Why{Reason: WhyPlatform}
	case able || possible:
		return Why{Reason: WhyLabels, Missing: missing}
	default:
		return Why{Reason: WhyScope}
	}
}

// Ask is what a label set asks for, in GitHub's label words: the OS
// ("macOS", "Linux", "Windows"), the arch ("X64", "ARM64", "ARM"), each ""
// when it names none, and the other labels apart from self-hosted.
type Ask struct {
	OS, Arch string
	Extra    []string
}

// OSWords and ArchWords are GitHub's OS and arch label words.
var (
	OSWords   = []string{"macOS", "Linux", "Windows"}
	ArchWords = []string{"X64", "ARM64", "ARM"}
	osWords   = OSWords
	archWords = ArchWords
)

// AskOf splits a label set into OS, arch and the rest.
func AskOf(labels []string) Ask {
	var a Ask
	for _, l := range labels {
		switch {
		case strings.EqualFold(l, "self-hosted"):
		case a.OS == "" && slices.ContainsFunc(osWords, func(w string) bool { return strings.EqualFold(w, l) }):
			a.OS = osWords[slices.IndexFunc(osWords, func(w string) bool { return strings.EqualFold(w, l) })]
		case a.Arch == "" && slices.ContainsFunc(archWords, func(w string) bool { return strings.EqualFold(w, l) }):
			a.Arch = archWords[slices.IndexFunc(archWords, func(w string) bool { return strings.EqualFold(w, l) })]
		default:
			a.Extra = append(a.Extra, l)
		}
	}
	return a
}

// GroupKey is the key Classify groups jobs by: the repo and the label set,
// case-insensitive, order and duplicates ignored.
func GroupKey(repo string, labels []string) string {
	return strings.ToLower(repo) + "\x00" + labelKey(labels)
}
