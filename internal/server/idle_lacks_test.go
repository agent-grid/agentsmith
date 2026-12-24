package server

import (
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
