package server

import (
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
)

// #607: an idle entry says which of the jobs' labels all its runners lack,
// whatever the reason, and never guesses for a runner whose labels are not
// known. It stays one entry when they lack different ones.
func TestIdleEntryLacksWhatAllItsRunnersLack(t *testing.T) {
	g := routing.Group{Repo: "acme/web", Labels: []string{"self-hosted", "chromium", "macOS", "browser"}}
	linux := func(more ...string) routing.Runner {
		return routing.Runner{Scope: "acme/web", Labels: append([]string{"self-hosted", "Linux", "X64"}, more...)}
	}
	away := func(unknown bool, labels ...string) routing.Runner {
		return routing.Runner{Scope: "acme/api", Labels: labels, LabelsUnknown: unknown}
	}
	for _, c := range []struct {
		name    string
		runners []routing.Runner
		reason  string
		lacks   []string
	}{
		{"one lacks fewer", []routing.Runner{linux(), linux("Chromium"), linux()}, routing.WhyPlatform, []string{"macOS", "browser"}},
		{"the first lacks fewest", []routing.Runner{linux("chromium", "browser"), linux()}, routing.WhyPlatform, []string{"macOS"}},
		{"nothing in common", []routing.Runner{away(false, "self-hosted", "macOS"), away(false, "self-hosted", "chromium", "browser")}, routing.WhyScope, nil},
		{"one's labels are not known", []routing.Runner{away(false, "self-hosted"), away(true, "self-hosted")}, routing.WhyScope, nil},
		{"the first's labels are not known", []routing.Runner{away(true, "self-hosted"), away(false, "self-hosted")}, routing.WhyScope, nil},
		{"another repo's that has them all", []routing.Runner{away(false, g.Labels...)}, routing.WhyScope, nil},
	} {
		var list []api.WaitingIdle
		index := map[string]int{}
		for _, r := range c.runners {
			addIdle(&list, index, idleOf(routing.Explain(r, g), r, routeMachine{}))
		}
		if len(list) != 1 || list[0].Reason != c.reason || list[0].Runners != len(c.runners) || !slices.Equal(list[0].Lacks, c.lacks) || list[0].Missing != nil {
			t.Errorf("%s: %+v, want one %s entry that lacks %v", c.name, list, c.reason, c.lacks)
		}
	}
}

// Whatever runners an entry merges, it names exactly the labels that the
// router's own matching (routing.Fits, one label at a time) says none of them
// carries.
func TestIdleEntryLacksAgreesWithTheRouter(t *testing.T) {
	rnd := rand.New(rand.NewPCG(607, 1))
	words := []string{"self-hosted", "macOS", "Linux", "X64", "ARM64", "chromium", "gpu", "acme-release"}
	pick := func(p float64) []string {
		var out []string
		for _, w := range words {
			if rnd.Float64() < p {
				out = append(out, w)
			}
		}
		return out
	}
	for range 2000 {
		g := routing.Group{Repo: "acme/web", Labels: append(pick(0.4), "browser")}
		var list []api.WaitingIdle
		index, in := map[string]int{}, map[int][]routing.Runner{}
		for range 1 + rnd.IntN(8) {
			r := routing.Runner{Scope: []string{"acme/web", "acme", "acme/api"}[rnd.IntN(3)], Labels: pick(0.5), LabelsUnknown: rnd.IntN(6) == 0}
			before := slices.Clone(list)
			addIdle(&list, index, idleOf(routing.Explain(r, g), r, routeMachine{}))
			at := len(before)
			for i := range before {
				if list[i].Runners != before[i].Runners {
					at = i
				}
			}
			in[at] = append(in[at], r)
		}
		for i, it := range list {
			var want []string
			for _, l := range g.Labels {
				if !slices.ContainsFunc(in[i], func(r routing.Runner) bool {
					fit, _ := routing.Fits(r.Labels, r.LabelsUnknown, []string{l})
					return fit != routing.FitNo
				}) {
					want = append(want, l)
				}
			}
			got := it.Lacks
			if it.Reason == routing.WhyLabels {
				got = it.Missing
			}
			if !slices.Equal(got, want) {
				t.Fatalf("jobs %v, runners %+v: %+v, want %v", g.Labels, in[i], it, want)
			}
		}
	}
}
