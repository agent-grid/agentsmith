package routing

import (
	"maps"
	"slices"
	"sort"
	"strings"
	"time"
)

// Capability is one distinct label set that jobs ask for, and the runners
// that can take it (SPEC.md §7 "Runners by what jobs ask for"). It is built
// from the jobs alone: no label or class name is special.
type Capability struct {
	Labels []string // as the first job asking for them wrote them
	// Runners are the online runners that can take these jobs: they carry
	// every label and are able (Access) to serve a repo that asks for them.
	// Busy of them run a job now. Possible are the runners that only might:
	// other matching org runners (group access not verified) and runners
	// whose labels are not known (Fits), never counted as able; PossibleBusy
	// of them run a job now.
	Runners, Busy, Possible, PossibleBusy int
	// PossibleUnknown of Possible, and PossibleUnknownBusy of PossibleBusy,
	// are there for their unknown labels. They are never in Runners.
	PossibleUnknown, PossibleUnknownBusy int
	// Waiting jobs ask for the set now; Oldest is when the oldest of them
	// began to wait (zero with none).
	Waiting int
	Oldest  time.Time
	// WaitingRunners are the Runners able to serve a repo whose jobs wait:
	// the only ones that can take a waiting job, not those of a repo that
	// only asked for the set before. WaitingUnmatched are the waiting jobs
	// whose repo has none of the Runners.
	WaitingRunners, WaitingUnmatched int
	// WaitingPossible are the possible runners that might take a waiting
	// job (WaitingPossibleBusy of them busy). An org runner verified for one
	// repo and not for another that waits is among them and in Runners.
	WaitingPossible, WaitingPossibleBusy int
	// WaitingUnknown of WaitingPossible, WaitingUnknownBusy of them busy, are
	// there for their unknown labels.
	WaitingUnknown, WaitingUnknownBusy int
	// IdleCanTake are the idle runners among WaitingRunners.
	// TakeableSince is when the oldest waiting job such a runner can take
	// began to wait, of those the last read saw (Job.Unseen; zero with none).
	IdleCanTake   int
	TakeableSince time.Time
	// Jobs is how many of the window's jobs asked for the set.
	Jobs int
	// Repos are those that ask for the set, lower-case and sorted.
	Repos []string
}

// Capabilities groups demand by label set (case, order and duplicates
// ignored) and counts the runners that can take each: waiting is the jobs
// waiting now, window the fleet's jobs in the selected window. Hosted label
// sets are left out: no fleet runner takes them. Jobs that name no label
// can't be matched (they may ask for a runner group, and GitHub's job record
// does not say which, #495); they are only counted, in unlabelled. Sets with
// waiting jobs come first, oldest first, then by jobs in the window.
func Capabilities(runners []Runner, waiting, window []Job) (sets []Capability, unlabelled int) {
	// asker is a repo asking for a label set: its waiting jobs, the oldest's
	// creation, and whether an online runner able to serve it has the labels.
	type asker struct {
		waiting int
		oldest  time.Time
		matched bool
	}
	type demand struct {
		Capability
		key   string
		repos map[string]*asker // by lower-case name
	}
	var all []*demand
	byKey := map[string]*demand{}
	// A long window holds many jobs and few distinct sets: labels as
	// written are looked up first, so only new spellings are normalised.
	raw := map[string]*demand{}
	find := func(labels []string) *demand {
		rk := strings.Join(labels, "\x00")
		if d, ok := raw[rk]; ok {
			return d
		}
		var d *demand
		if !Hosted(labels) {
			k := LabelKey(labels)
			if d = byKey[k]; d == nil {
				d = &demand{Capability: Capability{Labels: labels}, key: k, repos: map[string]*asker{}}
				byKey[k] = d
				all = append(all, d)
			}
		}
		raw[rk] = d // nil: hosted
		return d
	}
	repoOf := func(d *demand, repo string) *asker {
		repo = strings.ToLower(repo)
		a := d.repos[repo]
		if a == nil {
			a = &asker{}
			d.repos[repo] = a
		}
		return a
	}
	for _, j := range waiting {
		if len(j.Labels) == 0 {
			unlabelled++
			continue
		}
		d := find(j.Labels)
		if d == nil {
			continue
		}
		d.Waiting++
		if d.Oldest.IsZero() || j.CreatedAt.Before(d.Oldest) {
			d.Oldest = j.CreatedAt
		}
		a := repoOf(d, j.Repo)
		if a.waiting++; !j.Unseen && (a.oldest.IsZero() || j.CreatedAt.Before(a.oldest)) {
			a.oldest = j.CreatedAt
		}
	}
	for _, j := range window {
		if len(j.Labels) == 0 {
			unlabelled++
			continue
		}
		d := find(j.Labels)
		if d == nil {
			continue
		}
		d.Jobs++
		repoOf(d, j.Repo)
	}
	for _, d := range all {
		for _, r := range runners {
			fit, _ := Fits(r.Labels, r.LabelsUnknown, d.Labels)
			if fit == FitNo {
				continue
			}
			unknown := fit == FitUnknown
			able, possible, ableWaiting, possibleWaiting := false, false, false, false
			var takeable time.Time // the oldest waiting job it can take
			for repo, a := range d.repos {
				can, may := r.may(repo, fit)
				possible = possible || may
				possibleWaiting = possibleWaiting || may && a.waiting > 0
				if !can {
					continue
				}
				able, a.matched = true, true
				ableWaiting = ableWaiting || a.waiting > 0
				if a.waiting > 0 && !a.oldest.IsZero() && (takeable.IsZero() || a.oldest.Before(takeable)) {
					takeable = a.oldest
				}
			}
			switch {
			case able:
				d.Runners++
				if r.Busy {
					d.Busy++
				}
			case possible:
				d.Possible++
				if r.Busy {
					d.PossibleBusy++
				}
				if unknown {
					d.PossibleUnknown++
					if r.Busy {
						d.PossibleUnknownBusy++
					}
				}
			}
			if ableWaiting {
				d.WaitingRunners++
				if !r.Busy {
					d.IdleCanTake++
					if !takeable.IsZero() && (d.TakeableSince.IsZero() || takeable.Before(d.TakeableSince)) {
						d.TakeableSince = takeable
					}
				}
			}
			if possibleWaiting {
				d.WaitingPossible++
				if r.Busy {
					d.WaitingPossibleBusy++
				}
				if unknown {
					d.WaitingUnknown++
					if r.Busy {
						d.WaitingUnknownBusy++
					}
				}
			}
		}
		for _, a := range d.repos {
			if !a.matched {
				d.WaitingUnmatched += a.waiting
			}
		}
	}
	sort.SliceStable(all, func(a, b int) bool {
		x, y := all[a], all[b]
		if (x.Waiting > 0) != (y.Waiting > 0) {
			return x.Waiting > 0
		}
		if !x.Oldest.Equal(y.Oldest) {
			return x.Oldest.Before(y.Oldest)
		}
		if x.Jobs != y.Jobs {
			return x.Jobs > y.Jobs
		}
		return x.key < y.key
	})
	sets = make([]Capability, 0, len(all))
	for _, d := range all {
		d.Labels, d.Repos = slices.Clone(d.Labels), slices.Sorted(maps.Keys(d.repos))
		sets = append(sets, d.Capability)
	}
	return sets, unlabelled
}
