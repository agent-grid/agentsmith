package routing

import (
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
	// Runners are the online repo runners that can take these jobs: they
	// carry every label and are registered to a repo that asks for them.
	// Busy of them run a job now. Possible are matching org runners (group
	// access unknown), never counted as able.
	Runners, Busy, Possible int
	// Waiting jobs ask for the set now; Oldest is when the oldest of them
	// was created (zero with none).
	Waiting int
	Oldest  time.Time
	// WaitingRunners are the Runners registered to a repo whose jobs wait:
	// the only ones that can take a waiting job, not those of a repo that
	// only asked for the set before. WaitingPossible is the same of
	// Possible. WaitingUnmatched are the waiting jobs whose repo has none
	// of the Runners.
	WaitingRunners, WaitingPossible, WaitingUnmatched int
	// IdleCanTake are the idle runners among WaitingRunners.
	// TakeableSince is when the oldest waiting
	// job such a runner can take was created (zero with none).
	IdleCanTake   int
	TakeableSince time.Time
	// Jobs is how many of the window's jobs asked for the set.
	Jobs int
}

// Capabilities groups demand by label set (case, order and duplicates
// ignored) and counts the runners that can take each: waiting is the jobs
// waiting now, window the fleet's jobs in the selected window. Hosted label
// sets are left out: no fleet runner takes them. Jobs that name no label
// can't be matched (they may ask for a runner group, which is not matched
// yet, #495); they are only counted, in unlabelled. Sets with waiting jobs
// come first, oldest first, then by jobs in the window.
func Capabilities(runners []Runner, waiting, window []Job) (sets []Capability, unlabelled int) {
	// asker is a repo asking for a label set: its waiting jobs, the oldest's
	// creation, and whether an online repo runner of it has the labels.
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
			k := labelKey(labels)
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
		if a.waiting++; a.waiting == 1 || j.CreatedAt.Before(a.oldest) {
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
			if ok, _ := Match(r.Labels, d.Labels); !ok {
				continue
			}
			var own *asker // the runner's repo
			possible, possibleWaiting := false, false
			for repo, a := range d.repos {
				repoRunner, orgRunner := Scope(r.Scope, repo)
				if repoRunner {
					own = a
				}
				possible = possible || orgRunner
				possibleWaiting = possibleWaiting || orgRunner && a.waiting > 0
			}
			switch {
			case own != nil:
				own.matched = true
				d.Runners++
				if r.Busy {
					d.Busy++
				}
				if own.waiting == 0 {
					break
				}
				d.WaitingRunners++
				if !r.Busy {
					d.IdleCanTake++
					if d.TakeableSince.IsZero() || own.oldest.Before(d.TakeableSince) {
						d.TakeableSince = own.oldest
					}
				}
			case possible:
				d.Possible++
				if possibleWaiting {
					d.WaitingPossible++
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
		d.Labels = slices.Clone(d.Labels)
		sets = append(sets, d.Capability)
	}
	return sets, unlabelled
}
