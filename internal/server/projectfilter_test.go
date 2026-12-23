package server

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"slices"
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
		job := github.Job{ID: int64(100 + i), Name: "Test", RunnerName: "runner-1", Created: created, Status: "completed", Conclusion: "success", Started: &started, Completed: &done}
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

// PR 2 of the project filter: Repos lists only the selected repos,
// Benchmarks offers them and checks its own repo= pick against them,
// Capacity narrows demand and keeps supply fleet-wide, and Machines marks
// the machines that serve the filter.
func TestProjectFilterReposBenchmarksCapacity(t *testing.T) {
	s := jobTestServer(t, true)
	ctx := t.Context()
	now := s.Now()
	if err := s.Store.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web", "acme/api"}); err != nil {
		t.Fatal(err)
	}
	created := now.Add(-10 * time.Minute)
	started, done := created.Add(10*time.Second), created.Add(70*time.Second)
	for i, repo := range []string{"acme/web", "acme/web", "acme/api"} {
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

	var all, web api.List[api.RepoRollup]
	decodeEndpoint(t, request("/api/ui/repos?window=24h"), &all)
	decodeEndpoint(t, request("/api/ui/repos?window=24h&repos=acme/web"), &web)
	if len(all.Items) != 2 || len(web.Items) != 1 || web.Items[0].Repo != "acme/web" {
		t.Fatalf("repos: all %d, filtered %+v", len(all.Items), web.Items)
	}

	for path, want := range map[string]int{
		"/api/ui/benchmarks?window=24h&repos=acme/web":               http.StatusOK,
		"/api/ui/benchmarks?window=24h&repos=acme/web&repo=acme/web": http.StatusOK,
		"/api/ui/benchmarks?window=24h&repos=acme/web&repo=acme/api": http.StatusBadRequest,
		"/api/ui/benchmarks?window=24h&repo=acme/api":                http.StatusOK,
		"/api/ui/benchmarks?window=24h&repos=other/x":                http.StatusBadRequest,
		"/api/ui/capacity?window=24h&repos=acme/web&repo=acme/api":   http.StatusBadRequest,
	} {
		if code := request(path).Code; code != want {
			t.Errorf("%s: %d, want %d", path, code, want)
		}
	}
	var bench api.Benchmarks
	decodeEndpoint(t, request("/api/ui/benchmarks?window=24h&repos=acme/api"), &bench)
	for _, o := range bench.Options {
		if o.Repo != "acme/api" {
			t.Fatalf("benchmarks with repos=acme/api offered %q", o.Repo)
		}
	}

	var capAll, capWeb api.Capacity
	decodeEndpoint(t, request("/api/ui/capacity?window=24h"), &capAll)
	decodeEndpoint(t, request("/api/ui/capacity?window=24h&repos=acme/web"), &capWeb)
	if capAll.Fleet.Machines != capWeb.Fleet.Machines || capAll.Fleet.RunnersOnlineAvg != capWeb.Fleet.RunnersOnlineAvg ||
		capAll.Fleet.RunnerMinutesAvailable != capWeb.Fleet.RunnerMinutesAvailable {
		t.Fatal("capacity supply changed with the filter")
	}
	if len(capAll.FleetWide) != 0 || len(capWeb.FleetWide) == 0 || !reflect.DeepEqual(capWeb.Repos, []string{"acme/web"}) {
		t.Fatalf("capacity fleet_wide/repos: %v %v", capWeb.FleetWide, capWeb.Repos)
	}
}

func TestProjectFilterMachinesServing(t *testing.T) {
	e := newTestEnv(t)
	ms := e.seedFleet() // build-1, build-2
	ctx := context.Background()
	if err := e.st.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web", "acme/api", "acme/docs"}); err != nil {
		t.Fatal(err)
	}
	// build-1 has a runner registered to acme/web.
	if _, err := e.st.DB.Exec(`UPDATE runners SET scope='acme/web' WHERE machine_id=? AND name='build-1-r1'`, ms[0].MachineID); err != nil {
		t.Fatal(err)
	}
	// build-2 ran a job of acme/api an hour ago.
	now := e.now()
	created := now.Add(-time.Hour)
	run := github.Run{ID: 7, Name: "Checks", Branch: "main", Created: created, Updated: now, Status: "completed", Attempt: 1}
	if err := e.st.UpsertPollRun(ctx, "acme/api", run); err != nil {
		t.Fatal(err)
	}
	job := github.Job{ID: 70, Name: "Test", Created: created, Status: "completed", Conclusion: "success"}
	if err := e.st.SavePollJobs(ctx, "acme/api", run, []github.Job{job}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DB.Exec(`UPDATE jobs SET machine_id=? WHERE id=70`, ms[1].MachineID); err != nil {
		t.Fatal(err)
	}
	e.login()
	serves := func(q string) map[string]*bool {
		list := decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines"+q, nil))
		out := map[string]*bool{}
		for _, m := range list.Items {
			out[m.DisplayName] = m.ServesFilter
		}
		return out
	}
	is := func(p *bool, want bool) bool { return p != nil && *p == want }
	if got := serves(""); got["build-1"] != nil || got["build-2"] != nil {
		t.Fatal("serves_filter set without a filter")
	}
	if got := serves("?repos=acme/web"); !is(got["build-1"], true) || !is(got["build-2"], false) {
		t.Fatalf("acme/web: %v %v", got["build-1"], got["build-2"])
	}
	if got := serves("?repos=acme/api"); !is(got["build-1"], false) || !is(got["build-2"], true) {
		t.Fatalf("acme/api: %v %v", got["build-1"], got["build-2"])
	}
	if got := serves("?repos=acme/docs"); !is(got["build-1"], false) || !is(got["build-2"], false) {
		t.Fatal("acme/docs: a machine serves it")
	}
	e.mustStatus(http.StatusBadRequest, "GET", "/api/ui/machines?repos=other/x", nil)

	// By when a job ran, not when it was created (Codex slot 1, #162): created
	// 25 h ago but run in the last two hours counts; done 26 h ago doesn't.
	if err := e.st.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web", "acme/api", "acme/docs", "acme/late", "acme/old"}); err != nil {
		t.Fatal(err)
	}
	ran := func(id int64, repo string, machine string, created, started, done time.Time) {
		t.Helper()
		run := github.Run{ID: id, Name: "Checks", Branch: "main", Created: created, Updated: now, Status: "completed", Attempt: 1}
		if err := e.st.UpsertPollRun(ctx, repo, run); err != nil {
			t.Fatal(err)
		}
		job := github.Job{ID: id * 10, Name: "Test", Created: created, Status: "completed", Conclusion: "success", Started: &started, Completed: &done}
		if err := e.st.SavePollJobs(ctx, repo, run, []github.Job{job}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.DB.Exec(`UPDATE jobs SET machine_id=? WHERE id=?`, machine, id*10); err != nil {
			t.Fatal(err)
		}
	}
	ran(8, "acme/late", ms[0].MachineID, now.Add(-25*time.Hour), now.Add(-2*time.Hour), now.Add(-time.Hour))
	ran(9, "acme/old", ms[1].MachineID, now.Add(-30*time.Hour), now.Add(-27*time.Hour), now.Add(-26*time.Hour))
	if got := serves("?repos=acme/late"); !is(got["build-1"], true) {
		t.Fatalf("acme/late: a job created 25 h ago that ran an hour ago doesn't count: %v", got["build-1"])
	}
	if got := serves("?repos=acme/old"); !is(got["build-2"], false) {
		t.Fatal("acme/old: a job done 26 h ago still counts")
	}

	// An older open job counts only while it is really running (Codex slot
	// 1 round 3, #176): in progress and confirmed by a syncing GitHub, the
	// "Running? · since" rule. Stale (GitHub stopped confirming) or marked
	// gone, it doesn't.
	if err := e.st.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web", "acme/api", "acme/live"}); err != nil {
		t.Fatal(err)
	}
	started25 := now.Add(-25 * time.Hour)
	liveRun := github.Run{ID: 11, Name: "Checks", Branch: "main", Created: started25, Updated: now, Status: "in_progress", Attempt: 1}
	if err := e.st.UpsertPollRun(ctx, "acme/live", liveRun); err != nil {
		t.Fatal(err)
	}
	liveJob := github.Job{ID: 110, Name: "Test", Created: started25, Status: "in_progress", Started: &started25}
	if err := e.st.SavePollJobs(ctx, "acme/live", liveRun, []github.Job{liveJob}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DB.Exec(`UPDATE jobs SET machine_id=? WHERE id=110`, ms[1].MachineID); err != nil {
		t.Fatal(err)
	}
	setSync := func(success time.Time) {
		t.Helper()
		if err := e.st.PutState(ctx, "github_status", api.GitHubStatus{Configured: true, LastSuccessAt: &success}); err != nil {
			t.Fatal(err)
		}
	}
	setSync(now)
	if got := serves("?repos=acme/live"); !is(got["build-2"], true) {
		t.Fatalf("acme/live: a confirmed running job started 25 h ago doesn't count: %v", got["build-2"])
	}
	setSync(now.Add(time.Minute)) // a later sync didn't read it: its run waits its turn (#588)
	if got := serves("?repos=acme/live"); !is(got["build-2"], true) {
		t.Fatal("acme/live: a running job read a minute before the last sync doesn't count")
	}
	setSync(now.Add(10 * time.Minute)) // past the bound: GitHub stopped confirming it
	if got := serves("?repos=acme/live"); !is(got["build-2"], false) {
		t.Fatal("acme/live: an unconfirmed (stale) open job still counts")
	}
	setSync(now)
	if err := e.st.MarkRunGone(ctx, "acme/live", 11, now); err != nil {
		t.Fatal(err)
	}
	if got := serves("?repos=acme/live"); !is(got["build-2"], false) {
		t.Fatal("acme/live: a job marked gone still counts")
	}
}

// Capacity under a project filter (SPEC §7.1, review of #162): load,
// headroom, the pools and the hints come from all demand and don't move;
// only queue_by_labels narrows, and project is the selected repos' share.
func TestProjectFilterCapacityStaysFleetWide(t *testing.T) {
	e := newTestEnv(t)
	ms := e.seedFleet() // build-1, build-2
	ctx := context.Background()
	if err := e.st.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web", "acme/api"}); err != nil {
		t.Fatal(err)
	}
	now := e.now()
	created := now.Add(-2 * time.Minute)
	started, done := created.Add(5*time.Second), created.Add(65*time.Second)
	// acme/web: one job; acme/api: two. All on the fleet, all one minute,
	// each a default-branch push.
	for i, repo := range []string{"acme/web", "acme/api", "acme/api"} {
		run := github.Run{ID: int64(20 + i), Name: "Checks", Event: "push", Branch: "main", SHA: fmt.Sprintf("%040x", 20+i),
			Created: created, Updated: now, Status: "completed", Attempt: 1}
		if err := e.st.UpsertPollRun(ctx, repo, run); err != nil {
			t.Fatal(err)
		}
		job := github.Job{ID: int64(200 + i), Name: "Test", Created: created, Status: "completed", Conclusion: "success",
			Started: &started, Completed: &done, Labels: []string{"self-hosted", "linux"}}
		if err := e.st.SavePollJobs(ctx, repo, run, []github.Job{job}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.DB.Exec(`UPDATE jobs SET machine_id=?, ran_on='fleet', runner_name='runner-1' WHERE id=?`, ms[i%2].MachineID, 200+i); err != nil {
			t.Fatal(err)
		}
	}
	// Merges count default-branch pushes.
	for _, repo := range []string{"acme/web", "acme/api"} {
		if err := e.st.SaveJobRepoBranch(ctx, repo, "main"); err != nil {
			t.Fatal(err)
		}
	}
	e.login()
	get := func(q string) api.Capacity {
		return decode[api.Capacity](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/capacity?window=24h"+q, nil))
	}
	all, web := get(""), get("&repos=acme/web")
	if all.Fleet.LoadPct == nil || *all.Fleet.LoadPct <= 0 {
		t.Fatalf("no fleet load to compare: %+v", all.Fleet)
	}
	if !reflect.DeepEqual(all.Fleet, web.Fleet) || !reflect.DeepEqual(all.Pools, web.Pools) || !reflect.DeepEqual(all.Hints, web.Hints) ||
		all.MergesPerDayTarget != web.MergesPerDayTarget {
		t.Fatalf("a fleet-wide capacity number moved with the filter:\nall %+v\nweb %+v", all.Fleet, web.Fleet)
	}
	// Demand (#302) is the fleet's too: the filtered repos' jobs are a third.
	if all.Demand == nil || !reflect.DeepEqual(all.Demand, web.Demand) {
		t.Fatalf("demand moved with the filter:\nall %+v\nweb %+v", all.Demand, web.Demand)
	}
	for _, f := range []string{"fleet", "pools", "hints", "merges_per_day_target", "demand"} {
		if !slices.Contains(web.FleetWide, f) {
			t.Errorf("fleet_wide %v lacks %s", web.FleetWide, f)
		}
	}
	if all.Project != nil || web.Project == nil || web.Project.SharePct == nil || web.Project.LoadPts == nil {
		t.Fatalf("project: all %+v, web %+v", all.Project, web.Project)
	}
	if share := *web.Project.SharePct; share < 33 || share > 34 {
		t.Fatalf("acme/web's share of runner minutes: %.2f%%, want 1 of 3", share)
	}
	if pts := *web.Project.LoadPts; pts >= *all.Fleet.LoadPct || pts <= 0 {
		t.Fatalf("acme/web's load points %.2f of %.2f", pts, *all.Fleet.LoadPct)
	}
	// An idle repo (no jobs) changes nothing fleet-wide either (Codex slot 1,
	// #162): jobs_started stays the fleet's, so the page shows its sections.
	if err := e.st.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web", "acme/api", "acme/idle"}); err != nil {
		t.Fatal(err)
	}
	idle := get("&repos=acme/idle")
	if all.JobsStarted == 0 || idle.JobsStarted != all.JobsStarted || len(idle.QueueByLabels) != 0 ||
		!reflect.DeepEqual(all.Fleet, idle.Fleet) || !reflect.DeepEqual(all.Pools, idle.Pools) {
		t.Fatalf("idle repo: jobs_started %d vs %d, queue rows %d", idle.JobsStarted, all.JobsStarted, len(idle.QueueByLabels))
	}
	if web.Project.MergesPerDayObserved >= all.Fleet.MergesPerDayObserved {
		t.Fatalf("acme/web merges/day %.2f, fleet %.2f", web.Project.MergesPerDayObserved, all.Fleet.MergesPerDayObserved)
	}
}

// Capacity.demand reads jobs created before the window that were still
// running when it opened (SPEC §6 job demand, review of #306): they count
// in concurrency from the window's start, not as jobs started in it.
func TestCapacityDemandCountsJobsRunningAcrossTheWindowStart(t *testing.T) {
	e := newTestEnv(t)
	ms := e.seedFleet()
	ctx := context.Background()
	now := e.now()
	add := func(id int64, created, started time.Time, completed *time.Time) {
		run := github.Run{ID: id, Name: "Checks", Event: "pull_request", Branch: "f", SHA: fmt.Sprintf("%040x", id), Created: created, Updated: now, Status: "completed", Attempt: 1}
		if err := e.st.UpsertPollRun(ctx, "acme/web", run); err != nil {
			t.Fatal(err)
		}
		job := github.Job{ID: id * 10, Name: "Test", Created: created, Status: "completed", Conclusion: "success", Started: &started, Completed: completed, Labels: []string{"self-hosted", "linux"}}
		if completed == nil {
			job.Status, job.Conclusion = "in_progress", ""
		}
		if err := e.st.SavePollJobs(ctx, "acme/web", run, []github.Job{job}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.DB.Exec(`UPDATE jobs SET machine_id=?, ran_on='fleet', runner_name='runner-1' WHERE id=?`, ms[0].MachineID, id*10); err != nil {
			t.Fatal(err)
		}
	}
	early := now.Add(-2 * time.Hour)
	done := now.Add(-30 * time.Minute) // 30 min into the 1h window
	add(31, early, early.Add(time.Minute), &done)
	add(32, early, early.Add(time.Minute), func() *time.Time { t := early.Add(10 * time.Minute); return &t }()) // ended before it
	queuedLong := now.Add(-90 * time.Minute)
	add(33, queuedLong, now.Add(-40*time.Minute), nil) // created before, started in it, running: overlaps job 31 for 10 min
	e.login()
	c := decode[api.Capacity](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/capacity?window=1h", nil))
	d := c.Demand
	if d == nil || d.Jobs != 1 || d.Concurrency.Max != 2 || len(d.Concurrency.MinutesAt) != 3 || d.Concurrency.MinutesAt[2] < 9 || d.Concurrency.MinutesAt[2] > 11 {
		t.Fatalf("demand %+v", d)
	}
}
