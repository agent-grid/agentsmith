package server

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

// The project filter (SPEC §7.1) on Jobs and Overview: jobs of the selected
// repos only, fleet-wide numbers unchanged and listed, and bad input a 400.
func TestProjectFilterJobsAndOverview(t *testing.T) {
	s := jobTestServer(t, true)
	ctx := t.Context()
	now := s.Now()
	if err := s.Store.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web", "acme/api", "acme/docs"}); err != nil {
		t.Fatal(err)
	}
	created := now.Add(-10 * time.Minute)
	started, done := created.Add(10*time.Second), created.Add(70*time.Second)
	for i, repo := range []string{"acme/web", "acme/web", "acme/api", "acme/docs"} {
		run := github.Run{ID: int64(10 + i), Name: "Checks", Branch: "main", Created: created, Updated: now, Status: "completed", Attempt: 1}
		if err := s.Store.UpsertPollRun(ctx, repo, run); err != nil {
			t.Fatal(err)
		}
		job := github.Job{ID: int64(100 + i), Name: "Test", Created: created, Status: "completed", Conclusion: "success", Started: &started, Completed: &done}
		if err := s.Store.SavePollJobs(ctx, repo, run, []github.Job{job}, now); err != nil {
			t.Fatal(err)
		}
	}
	request := jobEndpointRequests(t, s)
	count := func(path string) int {
		var page api.List[api.Job]
		decodeEndpoint(t, request(path), &page)
		return len(page.Items)
	}
	if n := count("/api/ui/jobs?window=24h"); n != 4 {
		t.Fatalf("all: %d", n)
	}
	if n := count("/api/ui/jobs?window=24h&repos=acme/web"); n != 2 {
		t.Fatalf("acme/web: %d", n)
	}
	if n := count("/api/ui/jobs?window=24h&repos=Acme/Web,acme/api"); n != 3 {
		t.Fatalf("two repos: %d", n)
	}
	if n := count("/api/ui/jobs?window=24h&repo=acme/api"); n != 1 {
		t.Fatalf("legacy repo=: %d", n)
	}
	for _, bad := range []string{"repos=acme/web&repo=acme/api", "repos=../x", "repos=other/unwatched"} {
		if code := request("/api/ui/jobs?window=24h&" + bad).Code; code != http.StatusBadRequest {
			t.Errorf("%s: %d", bad, code)
		}
	}
	// An unwatched repo has its own code, so the dashboard can recover from
	// a filter gone stale; a malformed one stays a plain bad_request.
	for bad, code := range map[string]string{"repos=other/unwatched": "unwatched_repo", "repos=../x": "bad_request"} {
		if body := request("/api/ui/jobs?window=24h&" + bad).Body.String(); !strings.Contains(body, `"code":"`+code+`"`) {
			t.Errorf("%s: %s, want code %s", bad, body, code)
		}
	}
	many := ""
	for i := range 21 {
		many += fmt.Sprintf("o/r%d,", i)
	}
	if code := request("/api/ui/jobs?repos=" + many).Code; code != http.StatusBadRequest {
		t.Errorf("21 repos: %d", code)
	}

	var all, web api.Overview
	decodeEndpoint(t, request("/api/ui/overview?window=24h"), &all)
	decodeEndpoint(t, request("/api/ui/overview?window=24h&repos=acme/web"), &web)
	if len(all.Recent) != 4 || len(web.Recent) != 2 {
		t.Fatalf("recent: all %d, web %d", len(all.Recent), len(web.Recent))
	}
	started2 := 0
	for _, p := range web.Timeseries {
		started2 += p.JobsStarted
	}
	if started2 != 2 {
		t.Fatalf("jobs started with the filter: %d", started2)
	}
	if !reflect.DeepEqual(all.Machines, web.Machines) || !reflect.DeepEqual(all.Runners, web.Runners) || all.UtilizationPct != web.UtilizationPct {
		t.Fatal("a fleet-wide number changed with the filter")
	}
	// A filter never hides a public-repo warning or the Get started list.
	if !reflect.DeepEqual(all.Exposed, web.Exposed) || all.Setup != web.Setup {
		t.Fatal("exposed or setup changed with the filter")
	}
	if len(all.FleetWide) != 0 || len(web.FleetWide) == 0 || !reflect.DeepEqual(web.Repos, []string{"acme/web"}) {
		t.Fatalf("fleet_wide/repos: all %v, web %v %v", all.FleetWide, web.FleetWide, web.Repos)
	}
}
