package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

func TestJobsEndpointsPaginationAndNulls(t *testing.T) {
	s := jobTestServer(t, true)
	ctx := t.Context()
	now := s.Now()
	if _, err := s.Store.DB.ExecContext(ctx, `INSERT INTO machines(id,display_name,os,created_at,last_seen_at)
		VALUES ('build-1','Build','darwin',?,?)`, now.Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.DB.ExecContext(ctx, `INSERT INTO runners(machine_id,root_hash,name,scope,github_runner_id,listener,busy,first_seen_at,last_seen_at)
		VALUES ('build-1','1','runner-1','acme/web',100,1,1,?,?)`, now.Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}

	created := now.Add(-5 * time.Minute)
	started := created.Add(30 * time.Second)
	completed := started.Add(65 * time.Second)
	id := int64(100)
	run := github.Run{ID: 10, Name: "Checks", Branch: "main", Created: created, Updated: now, Status: "in_progress", Attempt: 1}
	if err := s.Store.UpsertPollRun(ctx, "acme/web", run); err != nil {
		t.Fatal(err)
	}
	jobs := []github.Job{
		{ID: 1, Name: "Lint", Created: created, Status: "queued"},
		{ID: 2, Name: "Test", Created: created, Status: "completed", Conclusion: "success", RunnerID: &id, Started: &started, Completed: &completed},
		{ID: 3, Name: "Skipped", Created: created, Status: "completed", Conclusion: "skipped"},
	}
	if err := s.Store.SavePollJobs(ctx, "acme/web", run, jobs, now); err != nil {
		t.Fatal(err)
	}

	request := jobEndpointRequests(t, s)
	var page api.List[api.Job]
	decodeEndpoint(t, request("/api/ui/jobs?repo=acme/web&workflow=Checks&branch=main&limit=1"), &page)
	if len(page.Items) != 1 || page.NextCursor == "" || page.Items[0].ID != 2 || page.Items[0].MachineName != "Build" {
		t.Fatalf("first page = %+v", page)
	}
	var last struct {
		Items      []map[string]json.RawMessage
		NextCursor string `json:"next_cursor"`
	}
	decodeEndpoint(t, request("/api/ui/jobs?repo=acme/web&workflow=Checks&branch=main&limit=1&cursor="+page.NextCursor), &last)
	if len(last.Items) != 1 || last.NextCursor != "" || string(last.Items[0]["id"]) != "1" {
		t.Fatalf("last page = %+v", last)
	}
	for _, name := range []string{"started_at", "completed_at", "queue_s", "duration_s", "runner_id"} {
		if string(last.Items[0][name]) != "null" {
			t.Errorf("%s = %s, want null", name, last.Items[0][name])
		}
	}
	for _, name := range []string{"runner_name", "ran_on", "machine_id", "machine_name", "conclusion"} {
		if _, ok := last.Items[0][name]; ok {
			t.Errorf("unexpected key %s", name)
		}
	}
	var overview api.Overview
	decodeEndpoint(t, request("/api/ui/overview?window=1h"), &overview)
	if overview.Window != "1h" || len(overview.Timeseries) != 60 || overview.Jobs.Count != 1 ||
		overview.UtilizationPct != nil || overview.Machines.Busy != 1 || overview.Runners.Busy != 1 ||
		len(overview.Recent) != 1 || overview.Recent[0].ID != 2 || len(overview.Running) != 1 || overview.Running[0].ID != 1 {
		t.Fatal("unexpected overview data")
	}
	for _, url := range []string{"/api/ui/jobs?cursor=broken", "/api/ui/jobs?limit=0", "/api/ui/overview?window=10m"} {
		resp := request(url)
		var envelope api.ErrorResponse
		if resp.Code != http.StatusBadRequest || json.Unmarshal(resp.Body.Bytes(), &envelope) != nil || envelope.Error.Code != "bad_request" {
			t.Fatalf("error response for %s = %d %s", url, resp.Code, resp.Body)
		}
	}
}

func TestJobsDashboardContract(t *testing.T) {
	s := jobTestServer(t, true)
	ctx := t.Context()
	now := s.Now()
	if err := s.Store.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web", "acme/api"}); err != nil {
		t.Fatal(err)
	}
	insert := func(id int, machine, status string, created time.Time, completedAt any) {
		t.Helper()
		if _, err := s.Store.DB.ExecContext(ctx, `INSERT INTO jobs(id,run_id,repo,name,head_branch,status,created_at,completed_at,machine_id)
			VALUES (?,1,'acme/web','Test unit','main',?,?,?,NULLIF(?,''))`, id, status, created.Unix(), completedAt, machine); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 21; i++ {
		// Job 1 was created first and completed last.
		insert(i, "build-1", "completed", now.Add(-time.Hour+time.Duration(i)*time.Second), now.Add(-time.Duration(i)*time.Second).Unix())
	}
	for i, status := range []string{"in_progress", "queued", "waiting", "pending", "requested", "completed"} {
		insert(30+i, "", status, now.Add(-time.Minute+time.Duration(i)*time.Second), nil)
	}
	insert(41, "build-1", "pending", now.Add(-8*24*time.Hour), nil)
	insert(42, "build-1", "pending", now.Add(-31*24*time.Hour), nil)
	request := jobEndpointRequests(t, s)
	var overview api.Overview
	decodeEndpoint(t, request("/api/ui/overview?window=1h"), &overview)
	if len(overview.Recent) != 20 || len(overview.Running) != 5 || len(overview.Timeseries) != 60 {
		t.Fatalf("overview has %d recent jobs, %d active jobs and %d points", len(overview.Recent), len(overview.Running), len(overview.Timeseries))
	}
	for i, job := range overview.Recent {
		if job.ID != int64(i+1) {
			t.Fatalf("recent job %d has id %d", i, job.ID)
		}
	}
	for i, job := range overview.Running {
		if job.ID != int64(34-i) {
			t.Fatalf("active job %d has id %d", i, job.ID)
		}
	}
	for _, point := range overview.Timeseries {
		if point.CPUPct != nil || point.OnlineRunners != nil || point.BusyRunners != nil {
			t.Fatal("empty sample bucket has CPU or runner data")
		}
	}

	var page api.List[api.Job]
	decodeEndpoint(t, request("/api/ui/jobs?machine=build-1&name=Test+unit&branch=main&limit=1"), &page)
	if len(page.Items) != 1 || page.Items[0].ID != 21 {
		t.Fatalf("jobs filtered by machine, name and branch = %+v", page)
	}
	for _, query := range []string{"name=Test", "branch=mai", "machine=Build"} {
		decodeEndpoint(t, request("/api/ui/jobs?"+query), &page)
		if len(page.Items) != 0 {
			t.Fatalf("partial filter %q matched jobs", query)
		}
	}
	decodeEndpoint(t, request("/api/ui/jobs?repo=ACME/WEB&status=pending&machine=build-1"), &page)
	if len(page.Items) != 1 || page.Items[0].ID != 41 {
		t.Fatalf("default jobs window returned %+v", page)
	}
	decodeEndpoint(t, request("/api/ui/jobs?status=pending&machine=build-1&window=7d"), &page)
	if len(page.Items) != 0 {
		t.Fatal("7d jobs filter returned an older job")
	}
	if response := request("/api/ui/jobs?window=2d"); response.Code != http.StatusBadRequest {
		t.Fatal("invalid jobs window accepted")
	}
	insert(43, "", "in_progress", now.Add(-2*time.Hour), nil)
	insert(44, "", "queued", now.Add(-73*time.Hour), nil)
	decodeEndpoint(t, request("/api/ui/overview?window=1h"), &overview)
	if len(overview.Running) != 6 || overview.Running[5].ID != 43 {
		t.Fatal("active jobs did not use the independent 72-hour window")
	}
	// The 30d chart has 240 three-hour periods plus one clipped edge
	// (this clock is 16:00 UTC). Raw samples still cover seven days.
	decodeEndpoint(t, request("/api/ui/overview?window=30d"), &overview)
	if overview.Window != "30d" || overview.SampleWindow != "7d" || len(overview.Timeseries) != 241 || len(overview.Running) != 6 {
		t.Fatalf("overview 30d: window %q, sample_window %q, %d buckets", overview.Window, overview.SampleWindow, len(overview.Timeseries))
	}
	var wide, narrow api.Capacity
	decodeEndpoint(t, request("/api/ui/capacity?window=30d"), &wide)
	decodeEndpoint(t, request("/api/ui/capacity?window=7d"), &narrow)
	// Capacity answers 30d for the last 7 days, echoing the window asked for
	// and naming the span covered.
	if wide.Window != "30d" || wide.EffectiveWindow != "7d" || narrow.EffectiveWindow != "7d" {
		t.Fatalf("capacity 30d: window %q, effective_window %q", wide.Window, wide.EffectiveWindow)
	}
	wide.Window, narrow.Window = "", ""
	w, _ := json.Marshal(wide)
	n, _ := json.Marshal(narrow)
	if string(w) != string(n) {
		t.Fatal("capacity 30d is not the 7-day answer")
	}

	var repos api.List[api.RepoRollup]
	decodeEndpoint(t, request("/api/ui/repos"), &repos)
	if len(repos.Items) != 2 || repos.Items[0].Repo != "acme/api" || repos.Items[0].Stats != (api.RollupStats{}) ||
		repos.Items[0].Workflows == nil || len(repos.Items[0].Workflows) != 0 {
		t.Fatalf("watched repo without jobs = %+v", repos.Items)
	}
}

func TestBenchmarksScheduledRunsAndCounts(t *testing.T) {
	s := jobTestServer(t, true)
	start := s.Now().Add(-time.Hour).Unix()
	add := func(repo, workflow, event, job, machine, conclusion string, n, seconds int) {
		t.Helper()
		for range n {
			if _, err := s.Store.DB.ExecContext(t.Context(), `INSERT INTO jobs(run_id,repo,workflow_name,event,name,machine_id,
				ran_on,runner_name,status,conclusion,created_at,started_at,completed_at) VALUES (1,?,?,?,?,?,'fleet','runner-1','completed',?,?,?,?)`,
				repo, workflow, event, job, machine, conclusion, start-5, start, start+int64(seconds)); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The fast changed-story checks outnumber the full sweeps on the same runner.
	add("acme/web", "Checks", "push", "Storybook", "build-1", "success", 4, 2)
	add("acme/web", "Checks", "Schedule", "Storybook", "build-1", "success", 1, 2)
	add("acme/web", "Checks", "schedule", "Storybook", "build-1", "success", 3, 120)
	add("acme/web", "Checks", "schedule", "Storybook", "build-2", "success", 1, 1)
	add("acme/web", "Checks", "schedule", "Storybook", "build-3", "success", 2, 1)
	add("acme/web", "Checks", "push", "Storybook", "build-3", "success", 1, 1)
	add("acme/web", "Checks", "schedule", "Storybook", "build-4", "failure", 1, 1)
	add("acme/web", "Checks", "schedule", "Storybook", "build-4", "success", 1, -1)
	// Lint qualifies those three columns. Smoke and build-5 never qualify.
	for _, machine := range []string{"build-2", "build-3", "build-4"} {
		add("acme/web", "Checks", "schedule", "Lint", machine, "success", 3, 10)
	}
	add("acme/web", "Checks", "schedule", "Smoke", "build-1", "success", 1, 1)
	add("acme/web", "Checks", "schedule", "Storybook", "build-5", "success", 1, 1)
	add("acme/web", "Other", "schedule", "Test", "build-1", "success", 3, 30)
	add("acme/api", "Build", "push", "Test", "build-1", "success", 30, 10)

	request := jobEndpointRequests(t, s)
	get := func(query string) api.Benchmarks {
		t.Helper()
		var b api.Benchmarks
		decodeEndpoint(t, request("/api/ui/benchmarks"+query), &b)
		return b
	}
	if all := get(""); all.Repo != "acme/api" || all.Workflow != "Build" || len(all.Options) != 3 {
		t.Fatalf("all runs picked %s/%s from %+v", all.Repo, all.Workflow, all.Options)
	}
	all := get("?repo=acme/web&workflow=Checks")
	if c, ok := benchCell(all, "Storybook", "build-1"); !ok || c.N != 8 || c.P50S != 2 {
		t.Fatalf("all Storybook runs = %+v", c)
	}
	if c, ok := benchCell(all, "Storybook", "build-3"); !ok || c.N != 3 {
		t.Fatalf("push should qualify build-3 for all runs: %+v", c)
	}
	b := get("?scheduled=1")
	want := []api.BenchOption{
		{Repo: "acme/web", Workflow: "Checks", Jobs: 19},
		{Repo: "acme/web", Workflow: "Other", Jobs: 3},
	}
	if b.Repo != "acme/web" || b.Workflow != "Checks" || !slices.Equal(b.Options, want) {
		t.Fatalf("scheduled runs picked %s/%s from %+v", b.Repo, b.Workflow, b.Options)
	}
	if len(b.Machines) != 4 || len(b.Rows) != 2 || b.Rows[1].Job != "Storybook" {
		t.Fatalf("scheduled matrix = %+v", b)
	}
	row := b.Rows[1]
	c := row.Cells["build-1"]
	if len(row.Cells) != 1 || c.N != 3 || c.P50S != 120 || row.Fastest != "build-1" || c.Ratio == nil || *c.Ratio != 1 {
		t.Fatalf("scheduled Storybook durations = %+v", row)
	}
	if !maps.Equal(row.UnderThreshold, map[string]int{"build-2": 1, "build-3": 2}) {
		t.Fatalf("under-threshold counts = %v, want 1 and 2 with zero implicit", row.UnderThreshold)
	}
	if other := get("?scheduled=1&repo=acme/web&workflow=Other"); len(other.Rows) != 1 || other.Rows[0].Job != "Test" {
		t.Fatalf("explicit workflow = %+v", other)
	}
	if empty := get("?scheduled=1&repo=acme/api&workflow=Build"); len(empty.Rows) != 0 || len(empty.Machines) != 0 {
		t.Fatalf("push-only pair has scheduled results = %+v", empty)
	}
}

func TestOverviewActiveJobsAreCapped(t *testing.T) {
	s := jobTestServer(t, true)
	created := s.Now().Add(-2 * time.Hour).Unix()
	if _, err := s.Store.DB.ExecContext(t.Context(), `WITH RECURSIVE seq(id) AS (SELECT 1 UNION ALL SELECT id+1 FROM seq WHERE id<205)
		INSERT INTO jobs(id,run_id,repo,name,status,created_at)
		SELECT id,1,'acme/web','test','queued',? FROM seq`, created); err != nil {
		t.Fatal(err)
	}
	var overview api.Overview
	decodeEndpoint(t, jobEndpointRequests(t, s)("/api/ui/overview?window=1h"), &overview)
	if len(overview.Running) != 200 || overview.Running[0].ID != 205 || overview.Running[199].ID != 6 {
		t.Fatal("active jobs cap did not retain the newest 200 jobs")
	}
}

func TestDemoMakesEachJobsEndpointUseful(t *testing.T) {
	s := jobTestServer(t, true)
	ctx := t.Context()
	for range 2 {
		if err := s.seedDemo(ctx); err != nil {
			t.Fatal(err)
		}
	}
	request := jobEndpointRequests(t, s)
	var overview api.Overview
	decodeEndpoint(t, request("/api/ui/overview?window=7d"), &overview)
	// mini-2 drains in the demo: counted as draining, not online (§6).
	if overview.Machines.Total != 4 || overview.Machines.Online != 2 || overview.Machines.Draining != 1 || overview.Runners.Total != 9 ||
		len(overview.Draining) != 1 || overview.Draining[0].MachineID != "mini-2" ||
		len(overview.Running) == 0 || overview.UtilizationPct == nil || overview.Jobs.Count < 1200 ||
		overview.HostedMinutes <= 0 || overview.OtherMinutes <= 0 {
		t.Fatal("demo overview is missing fleet and job data")
	}
	// The demo's fleet-wide outage reads as no data (null), never 0.
	decodeEndpoint(t, request("/api/ui/overview?window=24h"), &overview)
	gaps := 0
	for _, p := range overview.Timeseries {
		if p.BusyRunners == nil {
			gaps++
		}
	}
	if gaps < 8 || gaps > 10 {
		t.Fatalf("demo 24h series has %d null buckets, want the 45 min outage", gaps)
	}
	var jobs api.List[api.Job]
	decodeEndpoint(t, request("/api/ui/jobs?status=queued"), &jobs)
	if len(jobs.Items) == 0 || jobs.Items[0].RunnerID != nil {
		t.Fatal("demo has no unassigned queued jobs")
	}

	var repos api.List[api.RepoRollup]
	decodeEndpoint(t, request("/api/ui/repos"), &repos)
	if len(repos.Items) != 2 || len(repos.Items[0].Workflows) < 4 || len(repos.Items[0].Workflows[0].Jobs) == 0 {
		t.Fatal("demo repos are missing rollups")
	}

	var benchmarks api.Benchmarks
	decodeEndpoint(t, request("/api/ui/benchmarks"), &benchmarks)
	if len(benchmarks.Rows) == 0 || len(benchmarks.Options) == 0 || len(benchmarks.Machines) < 2 {
		t.Fatal("demo benchmarks are missing comparisons")
	}
	if _, ok := benchmarks.Rows[0].Cells[benchmarks.Rows[0].Fastest]; !ok {
		t.Fatal("fastest machine is missing from the cells")
	}
	var capacity api.Capacity
	decodeEndpoint(t, request("/api/ui/capacity?window=30d"), &capacity)
	if capacity.Window != "30d" || capacity.EffectiveWindow != "7d" || len(capacity.Pools) != 2 || capacity.Fleet.MergesPerDayObserved <= 0 ||
		capacity.WallP95S == nil || len(capacity.QueueByLabels) == 0 || len(capacity.Hints) == 0 {
		t.Fatalf("demo capacity is missing estimates: %+v", capacity)
	}
	next := s.Now().Add(10 * time.Second)
	if err := s.Store.RefreshJobDemo(ctx, next); err != nil {
		t.Fatal(err)
	}
	var refreshed, offline int
	if err := s.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM machines WHERE last_seen_at=?`, next.Unix()).Scan(&refreshed); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM samples WHERE t=?`, next.Unix()).Scan(&offline); err != nil {
		t.Fatal(err)
	}
	if refreshed != 3 || offline != 3 {
		t.Fatalf("demo refresh updated %d machines and inserted %d samples", refreshed, offline)
	}
}

func jobEndpointRequests(t *testing.T, s *Server) func(string) *httptest.ResponseRecorder {
	t.Helper()
	const session = "asa_TESTSESSION_NOT_A_REAL_SESSION_TOKEN"
	hash := sha256.Sum256([]byte(session))
	now := s.Now()
	// Add a session that works whether or not the fleet middleware is present.
	if _, err := s.Store.DB.ExecContext(t.Context(), `INSERT INTO sessions(hash,created_at,expires_at) VALUES (?,?,?)`,
		hex.EncodeToString(hash[:]), now.Unix(), time.Now().Add(24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	return func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "localhost:7878" // passes the Host check for any listen address on :7878
		req.AddCookie(&http.Cookie{Name: s.sessionCookieName(), Value: session})
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		return w
	}
}

func decodeEndpoint(t *testing.T, resp *httptest.ResponseRecorder, out any) {
	t.Helper()
	if resp.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", resp.Code, resp.Body)
	}
	if err := json.Unmarshal(resp.Body.Bytes(), out); err != nil {
		t.Fatal(err)
	}
}
