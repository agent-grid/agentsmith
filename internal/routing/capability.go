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
	// IdleCanTake are the idle runners that can take one of the waiting
	// jobs: registered to a repo whose jobs wait, not only to one that
	// asked for the set before. TakeableSince is when the oldest waiting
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
	// demand is a label set with, per repo asking for it (lower case), the
	// creation of its oldest waiting job (zero: none waits).
	type demand struct {
		Capability
		key   string
		repos map[string]time.Time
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
				d = &demand{Capability: Capability{Labels: labels}, key: k, repos: map[string]time.Time{}}
				byKey[k] = d
				all = append(all, d)
			}
		}
		raw[rk] = d // nil: hosted
		return d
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
		repo := strings.ToLower(j.Repo)
		if t := d.repos[repo]; t.IsZero() || j.CreatedAt.Before(t) {
			d.repos[repo] = j.CreatedAt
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
		repo := strings.ToLower(j.Repo)
		if _, ok := d.repos[repo]; !ok {
			d.repos[repo] = time.Time{}
		}
	}
	for _, d := range all {
		for _, r := range runners {
			if ok, _ := Match(r.Labels, d.Labels); !ok {
				continue
			}
			able, possible := false, false
			var since time.Time // the oldest waiting job of the runner's repo
			for repo, t := range d.repos {
				repoRunner, orgRunner := Scope(r.Scope, repo)
				possible = possible || orgRunner
				if repoRunner {
					able, since = true, t
				}
			}
			switch {
			case able:
				d.Runners++
				if r.Busy {
					d.Busy++
				} else if !since.IsZero() {
					d.IdleCanTake++
					if d.TakeableSince.IsZero() || since.Before(d.TakeableSince) {
						d.TakeableSince = since
					}
				}
			case possible:
				d.Possible++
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
