//go:build !windows

package server

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/scaler"
)

// otherRepo is what GitHub says of acme/api, which the runner group does not
// name: access is possible, never known.
type otherRepo struct {
	labels []string // of its one queued job
	runs   int      // active runs
	down   bool
	asked  int
}

// otherJob makes a job of acme/api wait beside job 1 of roomFixture.
func (l *liveFixture) otherJob(labels string) *otherRepo {
	l.t.Helper()
	id := l.job("queued", "", 30*time.Minute)
	l.exec(`UPDATE jobs SET repo='acme/api', labels_json=? WHERE id=?`, labels, id)
	o := &otherRepo{labels: []string{"self-hosted", "linux", "gpu"}, runs: 1}
	l.hub(func() {
		web := l.gh.stopRead
		l.gh.stopRead = func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, "/repos/acme/api/") {
				web(w, r)
				return
			}
			o.asked++
			runs := []any{}
			switch {
			case o.down:
				w.WriteHeader(http.StatusBadGateway)
				return
			case strings.HasSuffix(r.URL.Path, "/jobs"):
				testJSON(l.t, w, map[string]any{"total_count": 1, "jobs": []any{map[string]any{"id": id, "status": "queued", "labels": o.labels}}})
				return
			case r.URL.Query().Get("status") == "queued":
				for i := range o.runs {
					runs = append(runs, map[string]any{"id": 10 + i})
				}
			}
			testJSON(l.t, w, map[string]any{"total_count": len(runs), "workflow_runs": runs})
		}
	})
	return o
}

// The machine lacks a label of the other repo's job. That rules the job out
// whatever the access is, for the stop. For the start it does not matter (#789).
func TestScalerRoomLabelsRuleOut(t *testing.T) {
	l := roomFixture(t)
	o := l.otherJob(`["self-hosted","linux","gpu"]`)
	l.minute()
	l.wantSent("deallocate 1")
	if o.asked == 0 {
		t.Error("never read the jobs of the repository that was ruled out")
	}
	l.off(0)
	l.look()
	l.minute()
	l.wantSent("deallocate 1", "start 2")
}

// These never get as far as a try.
func TestScalerRoomLabelsHold(t *testing.T) {
	for name, c := range map[string]struct {
		labels string
		change func(*liveFixture)
	}{
		"fits":                      {labels: `["self-hosted","docs"]`},
		"fits in other letter case": {labels: `["Self-Hosted","DOCS"]`},
		"no labels":                 {labels: `[]`},
		// GitHub gives a job with only runs-on.group no labels.
		"names only a group": {labels: `[]`, change: func(l *liveFixture) {
			l.exec(`UPDATE jobs SET runner_group_name='ci' WHERE repo='acme/api'`)
		}},
		"ambiguous": {labels: `["self-hosted, gpu"]`},
	} {
		t.Run(name, func(t *testing.T) {
			l := roomFixture(t)
			o := l.otherJob(c.labels)
			if c.change != nil {
				c.change(l)
			}
			l.minute()
			l.wantSent()
			if o.asked != 0 {
				t.Errorf("%d requests for a stop that must not be tried", o.asked)
			}
		})
	}
}

func TestScalerRoomLabelsRecheck(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*liveFixture, *otherRepo)
		reason string
	}{
		"matching job at GitHub": {func(l *liveFixture, o *otherRepo) { o.labels = []string{"docs"} }, scaler.WorkWaits},
		"job without labels":     {func(l *liveFixture, o *otherRepo) { o.labels = []string{} }, scaler.WorkWaits},
		"matching job just before the write": {func(l *liveFixture, _ *otherRepo) {
			l.e.srv.scaler.checking = func(inside bool) {
				if inside {
					l.exec(`UPDATE jobs SET labels_json='["docs"]' WHERE repo='acme/api'`)
				}
			}
		}, scaler.WorkWaits},
		"label added": {func(l *liveFixture, _ *otherRepo) {
			l.az.set(func() {
				l.az.during = func(string) {
					l.hub(func() { l.gh.labels[101] = []string{"self-hosted", "linux", "docs", "GPU"} })
				}
			})
		}, scaler.WorkWaits},
		"a repository that began to wait after the reads": {func(l *liveFixture, _ *otherRepo) {
			l.hub(func() {
				l.gh.during = func() { l.exec(`UPDATE jobs SET repo='acme/docs' WHERE repo='acme/api'`) }
			})
		}, scaler.WorkWaits},
		"not readable": {func(l *liveFixture, o *otherRepo) { o.down = true }, refusedGitHub},
		"too much":     {func(l *liveFixture, o *otherRepo) { o.runs = ruledOutReads - 1 }, scaler.WorkWaits},
	} {
		t.Run(name, func(t *testing.T) {
			l := roomFixture(t)
			o := l.otherJob(`["self-hosted","linux","gpu"]`)
			c.change(l, o)
			l.minute()
			l.wantSent()
			if got := l.e.srv.scaler.refused[refusedKey{l.id[0], true}].why.Reason; got != c.reason {
				t.Errorf("refused with %q, want %q", got, c.reason)
			}
			if o.asked > ruledOutReads {
				t.Errorf("%d requests, at most %d are allowed", o.asked, ruledOutReads)
			}
		})
	}
	t.Run("just within the limit", func(t *testing.T) {
		l := roomFixture(t)
		o := l.otherJob(`["self-hosted","linux","gpu"]`)
		o.runs = ruledOutReads - 2
		l.minute()
		l.wantSent("deallocate 1")
		if o.asked != ruledOutReads {
			t.Errorf("%d requests, want %d", o.asked, ruledOutReads)
		}
	})
}

func TestRoomEvidence(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	good := routeRunner{githubID: 1, scope: "acme", labels: []string{"docs"}, repos: []string{"acme/web"}, accessAt: now}
	other := need{repo: "acme/api", labels: []string{"gpu"}}
	own := need{repo: "acme/web", labels: []string{"docs"}}
	needs := map[string]need{other.String(): other, own.String(): own}
	for name, c := range map[string]struct {
		change      func(*routeRunner)
		out, serves bool
	}{
		"complete and fresh": {func(*routeRunner) {}, true, true},
		"old group":          {func(r *routeRunner) { r.accessAt = now.Add(-2 * time.Minute) }, false, false},
		"labels not proven":  {func(r *routeRunner) { r.unknown = "not listed" }, false, false},
		"no labels":          {func(r *routeRunner) { r.labels = nil }, false, false},
		"no registration":    {func(r *routeRunner) { r.githubID = 0 }, false, false},
		"scope only hinted":  {func(r *routeRunner) { r.hinted = true }, false, false},
		"access not known":   {func(r *routeRunner) { r.repos = nil }, true, false},
		"disabled":           {func(r *routeRunner) { r.stopped = true }, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := good
			c.change(&r)
			m := routeMachine{runners: []routeRunner{r}}
			if got := roomRoutes(now, m, []scaler.Demand{{Requires: other.String()}}, needs, nil); got != c.out {
				t.Errorf("ruled out: %t, want %t", got, c.out)
			}
			got := roomServes(now, m, []scaler.Demand{{Requires: own.String()}, {Requires: other.String()}}, needs, nil)
			if want := c.serves; got[own.String()] != want || got[other.String()] {
				t.Errorf("serves %v, want its own route: %t", got, want)
			}
		})
	}
	hosted := routing.Job{Repo: "acme/site", Labels: []string{"ubuntu-latest"}}
	queued := []routing.Job{hosted, {Repo: "Acme/API", Labels: other.labels}, {Repo: "acme/api"}, {Repo: "acme/web"}, {Repo: "umbrella/web"}}
	if got := possibleRepos(good, queued); !slices.Equal(got, []string{"acme/api"}) {
		t.Errorf("possible repos %v, want only acme/api", got)
	}
}
