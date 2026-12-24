package server

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Under a runner filter a waiting group keeps what the fleet picture knows of
// the runners the filter leaves out, so that "no online runner fits" is said
// only when the whole fleet has none (#621). The filter selects small-1, which
// never fits.
func TestScopedWaitingKeepsWhatIsOutside(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	gpu := []string{"self-hosted", "gpu"}
	small := routeRunner{rootHash: "small-1", scope: "acme/web", listener: true, labels: []string{"self-hosted", "small"}}
	read := func() fleetListing {
		return fleetListing{watched: []string{"acme/web"}, unread: map[string]api.NoAgentUnknown{}, lists: map[string]listRead{"acme/web": {at: now, fresh: true}}}
	}
	for _, tc := range []struct {
		name    string
		other   *routeRunner // beside small-1, outside the filter
		listing func(*fleetListing)
		outside int
		want    api.WaitingOutside
	}{
		{name: "truly none"},
		{name: "eligible outside", other: &routeRunner{scope: "acme/web", labels: gpu}, outside: 1},
		{name: "group access not verified", other: &routeRunner{scope: "acme", labels: gpu}, want: api.WaitingOutside{Possible: 1}},
		{name: "labels not known", other: &routeRunner{scope: "acme/web", unknown: "list_not_read"}, want: api.WaitingOutside{Possible: 1}},
		{name: "without an agent", listing: func(l *fleetListing) {
			l.noAgent = []listedRunner{{scope: "acme/web", id: 7, name: "bare-1", os: "Linux", labels: gpu, listRead: listRead{at: now, fresh: true}}}
		}, want: api.WaitingOutside{EligibleNoAgent: 1}},
		{name: "list not read", listing: func(l *fleetListing) {
			l.lists = nil
			l.unread["acme/web"] = api.NoAgentUnknown{Scope: "acme/web", Reason: "list_not_read"}
		}, want: api.WaitingOutside{ListUnknown: true}},
		{name: "old list", listing: func(l *fleetListing) {
			l.lists["acme/web"] = listRead{at: now.Add(-3 * time.Hour)}
		}, want: api.WaitingOutside{ListUnknown: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := waitPicture{jobs: []routing.Job{{Repo: "acme/web", Labels: gpu, CreatedAt: now.Add(-time.Minute)}}, listing: read(),
				pressure: func(routeMachine) (pressureFacts, error) { return pressureFacts{}, nil }}
			add := func(id string, r routeRunner) {
				p.runners, p.online = append(p.runners, r.routing(id)), append(p.online, r)
				p.hosts = append(p.hosts, routeMachine{row: store.MachineRow{ID: id, DisplayName: id}})
			}
			add("m-1", small)
			if tc.other != nil {
				r := *tc.other
				r.rootHash, r.listener = "other-1", true
				add("m-2", r)
			}
			if tc.listing != nil {
				tc.listing(&p.listing)
			}
			if _, err := p.classify(); err != nil {
				t.Fatal(err)
			}
			got, err := p.scoped(&overviewScope{runners: []scopedRunner{{RunnerLabelSnapshot: store.RunnerLabelSnapshot{MachineID: "m-1", RootHash: "small-1"}}}})
			if err != nil {
				t.Fatal(err)
			}
			g := got.now.Groups[0]
			if g.Outside == nil || *g.Outside != tc.want || g.EligibleOutside != tc.outside {
				t.Errorf("outside %+v, eligible %d; want %+v, %d", g.Outside, g.EligibleOutside, tc.want, tc.outside)
			}
			// The rest stays the selected runners'.
			if g.Eligible+g.Possible+g.EligibleNoAgent != 0 || g.Cause != api.WaitingNoMatch || g.NoAgentUnknown != nil || g.NoAgentAsOf != nil {
				t.Errorf("the filter's own picture: %+v", g)
			}
			if p.now.Groups[0].Outside != nil {
				t.Error("the fleet picture says what is outside a filter")
			}
		})
	}
}
