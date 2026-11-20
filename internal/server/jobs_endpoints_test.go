package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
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
	if _, err := s.Store.UpsertPollRun(ctx, "acme/web", run); err != nil {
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
	if overview.Window != "1h" || len(overview.Timeseries) != 60 || overview.Jobs.Count != 1 || overview.EstCloudCost != .124 ||
		overview.UtilizationPct != nil || overview.Machines.Busy != 1 || overview.Runners.Busy != 1 ||
		len(overview.Recent) != 2 || overview.Running == nil {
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
	if overview.Machines.Total != 4 || overview.Machines.Online != 3 || overview.Runners.Total != 9 ||
		len(overview.Running) == 0 || overview.UtilizationPct == nil || overview.Jobs.Count < 1200 ||
		overview.EstCloudCost <= 0 || overview.HostedMinutes <= 0 || overview.OtherMinutes <= 0 {
		t.Fatal("demo overview is missing fleet and job data")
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
	if capacity.Window != "7d" || len(capacity.Pools) != 2 || capacity.Fleet.MergesPerDayObserved <= 0 ||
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
		req.AddCookie(&http.Cookie{Name: "as_session", Value: session})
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
