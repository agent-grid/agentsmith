package routing

import (
	"slices"
	"sort"
	"strings"
	"time"
)

// Runner is one online, serving runner (listener up, machine current, not
// draining) as the waiting picture sees it.
type Runner struct {
	MachineID string
	Scope     string   // "owner/repo" or "owner"
	Labels    []string // as GitHub matches them; with LabelsUnknown, only the proven ones
	Busy      bool     // running a job now
	// Repos: for an org runner, the repos its runner group is verified to
	// allow, from fresh evidence only (Access); nil when nothing is verified.
	Repos []string
	// LabelsUnknown: its labels could not be read (Fits).
	LabelsUnknown bool
}

func (r Runner) access(repo string) (able, possible bool) { return Access(r.Scope, r.Repos, repo) }

// may is access for a runner whose labels fit (FitYes or FitUnknown): able
// only with labels that are all known or proven.
func (r Runner) may(repo string, fit Fit) (able, possible bool) {
	able, possible = r.access(repo)
	if fit == FitUnknown {
		return false, able || possible
	}
	return able, possible
}

// Job is one job no runner has started yet.
type Job struct {
	ID        int64 // GitHub's; matching does not use it
	Repo      string
	Labels    []string
	CreatedAt time.Time // since when it waits for a runner (api.Job.WaitsSince)
	// ReadAt is when a sync last read it from GitHub, zero when not known.
	// EarlierRead: that was a sync before the last one, which is only said while
	// syncing is current. Unseen: the last read of the queue did not see it
	// waiting, so it may have started and its wait is no long wait. Matching
	// uses none of them, and only Capability.TakeableSince heeds Unseen.
	ReadAt              time.Time
	EarlierRead, Unseen bool
}

// Idle runner classes (Waiting.Class), first that applies.
const (
	IdleCanTake  = "can_take" // able (Access) and its labels match a waiting job
	IdlePossible = "possible" // an org runner that matches: group access not verified
	IdleUnknown  = "unknown"  // may serve a waiting job's repo, its labels not known
	IdleReserved = "reserved" // carries a reserved label (Reserved) and matches none
	IdleLabels   = "labels"   // in scope for a waiting job's repo, labels missing
	IdleScope    = "scope"    // registered to another repo or org
	IdleFree     = "idle"     // nothing self-hosted waits: plain idle
)

// Group is the waiting jobs of one repo and label set.
type Group struct {
	Repo   string
	Labels []string
	Jobs   int
	Oldest time.Time // creation of the oldest
	Hosted bool      // names a GitHub-hosted image: no fleet runner takes it
	// Online runners that can take it (able by Access, labels match) and how
	// many of them are busy; the runners that only might (matching org
	// runners whose group access is not verified, and runners whose labels
	// are not known) and how many of those are busy.
	Eligible, EligibleBusy, Possible, PossibleBusy int
	// Idle is which of Eligible are not busy, by index into the runners
	// given: one that can take several groups is in each.
	Idle []int
	// PossibleUnknown of Possible are there for their labels, which are not
	// known; PossibleUnknownBusy of them are busy.
	PossibleUnknown, PossibleUnknownBusy int
}

// Waiting is the live picture: waiting jobs by group and why each idle
// runner is or is not free for them.
type Waiting struct {
	Groups []Group
	// Class is per runner, in the order given: "" for a busy runner, else
	// one of the Idle* classes.
	Class []string
	// Reserved counts runners with a reserved label, busy or idle.
	Reserved int
}

// Count is how many idle runners have class c.
func (w Waiting) Count(c string) int {
	n := 0
	for _, x := range w.Class {
		if x == c {
			n++
		}
	}
	return n
}

// Jobs is the number of waiting jobs.
func (w Waiting) Jobs() int {
	n := 0
	for _, g := range w.Groups {
		n += g.Jobs
	}
	return n
}

// Classify groups jobs by repo and label set and classifies every runner.
// A job with no labels joins its repo's unlabelled group, which no runner
// is counted against.
func Classify(runners []Runner, jobs []Job) Waiting {
	var out Waiting
	index := map[string]int{}
	for _, j := range jobs {
		key := GroupKey(j.Repo, j.Labels)
		i, ok := index[key]
		if !ok {
			i = len(out.Groups)
			index[key] = i
			out.Groups = append(out.Groups, Group{Repo: j.Repo, Labels: j.Labels, Oldest: j.CreatedAt, Hosted: Hosted(j.Labels)})
		}
		g := &out.Groups[i]
		g.Jobs++
		if j.CreatedAt.Before(g.Oldest) {
			g.Oldest = j.CreatedAt
		}
	}
	// Only self-hosted groups with labels explain idle runners.
	fleetWaits := slices.ContainsFunc(out.Groups, func(g Group) bool { return !g.Hosted && len(g.Labels) > 0 })
	out.Class = make([]string, len(runners))
	for ri, r := range runners {
		reserved := Reserved(r.Labels)
		if reserved {
			out.Reserved++
		}
		canTake, possible, unknown, inScope := false, false, false, false
		for gi := range out.Groups {
			g := &out.Groups[gi]
			if g.Hosted || len(g.Labels) == 0 {
				continue
			}
			able, may := r.access(g.Repo)
			if !able && !may {
				continue
			}
			inScope = true
			fit, _ := Fits(r.Labels, r.LabelsUnknown, g.Labels)
			if fit == FitNo {
				continue
			}
			if fit == FitUnknown {
				g.Possible++
				g.PossibleUnknown++
				if r.Busy {
					g.PossibleBusy++
					g.PossibleUnknownBusy++
				}
				unknown = true
				continue
			}
			if may {
				g.Possible++
				if r.Busy {
					g.PossibleBusy++
				}
				possible = true
				continue
			}
			g.Eligible++
			if r.Busy {
				g.EligibleBusy++
			} else {
				g.Idle = append(g.Idle, ri)
			}
			canTake = true
		}
		switch {
		case r.Busy:
			out.Class[ri] = ""
		case canTake:
			out.Class[ri] = IdleCanTake
		case possible:
			out.Class[ri] = IdlePossible
		case unknown:
			out.Class[ri] = IdleUnknown
		case reserved:
			out.Class[ri] = IdleReserved
		case !fleetWaits:
			out.Class[ri] = IdleFree
		case inScope:
			out.Class[ri] = IdleLabels
		default:
			out.Class[ri] = IdleScope
		}
	}
	// Oldest first: the group that waited longest leads.
	sort.SliceStable(out.Groups, func(a, b int) bool {
		x, y := out.Groups[a], out.Groups[b]
		if !x.Oldest.Equal(y.Oldest) {
			return x.Oldest.Before(y.Oldest)
		}
		return x.Repo < y.Repo
	})
	return out
}

// LabelKey is the same for equal label sets: case, order and duplicates are
// ignored.
func LabelKey(labels []string) string {
	l := make([]string, len(labels))
	for i, s := range labels {
		l[i] = strings.ToLower(s)
	}
	slices.Sort(l)
	return strings.Join(slices.Compact(l), "\x00")
}
