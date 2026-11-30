package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/redact"
	"github.com/agent-grid/agentsmith/internal/store"
)

// perfServer is a dashboard on a file database (as in production, not
// :memory:) holding a busy week (issue #189): the demo fleet (four machines,
// nine runners, two repos), agent samples every 10 s for 7 days, about 1,500
// jobs a day, and a queue sample a minute with per-repo rows. Jobs are
// never pruned, so a dashboard that has run for a while holds far more job
// history than samples: eight more weeks of jobs and runs sit before it.
func perfServer(tb testing.TB) *Server { return perfServerSized(tb, 8, 10) }

// perfServerSized: historyWeeks of jobs before the sampled week, and agent
// samples every sampleS seconds.
func perfServerSized(tb testing.TB, historyWeeks int, sampleS int) *Server {
	tb.Helper()
	dir := tb.TempDir()
	st, err := store.Open(filepath.Join(dir, "agentsmith.db"))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = st.Close() })
	s, err := New(Config{Demo: true, Listen: "127.0.0.1:7878"}, st, nil)
	if err != nil {
		tb.Fatal(err)
	}
	now := time.Date(2026, 1, 9, 16, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	ctx := context.Background()
	if err := s.seedDemo(ctx); err != nil {
		tb.Fatal(err)
	}
	if err := seedBusyWeek(ctx, st, now, historyWeeks, sampleS); err != nil {
		tb.Fatal(err)
	}
	if err := seedLiveShapes(ctx, st, now); err != nil {
		tb.Fatal(err)
	}
	// Connected and syncing, as on a live dashboard: the overview then also
	// reads earlier jobs for the outside-the-fleet series, and open jobs are
	// confirmed.
	if err := st.PutSecret(ctx, store.SecretGitHubToken, "ghp_TESTTOKENNOTREAL"); err != nil {
		tb.Fatal(err)
	}
	if err := st.PutState(ctx, "github_status", api.GitHubStatus{Configured: true, LastSuccessAt: &now}); err != nil {
		tb.Fatal(err)
	}
	return s
}

func seedBusyWeek(ctx context.Context, st *store.Store, now time.Time, historyWeeks, sampleS int) error {
	tx, err := st.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var machines []string
	rows, err := tx.QueryContext(ctx, `SELECT id FROM machines ORDER BY id`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		machines = append(machines, id)
	}
	rows.Close()
	start := now.Add(-store.SampleRetention)
	// Samples every sampleS seconds per machine (agents send one every 10 s;
	// the demo has one every 30 s).
	for i, m := range machines {
		for at := start; at.Before(now); at = at.Add(time.Duration(sampleS) * time.Second) {
			busy := (at.Unix()/600 + int64(i)) % 3
			if _, err := tx.ExecContext(ctx, `INSERT INTO samples(machine_id,t,cpu_pct,load1,load5,load15,mem_used,swap_used,disk_total,disk_used,runners_online,runners_busy)
				VALUES (?,?,?,1,1,1,1000,0,100000,50000,3,?) ON CONFLICT(machine_id,t) DO NOTHING`, m, at.Unix(), float64(20+busy*20), busy); err != nil {
				return err
			}
		}
	}
	// About 1,500 jobs a day: a run every 2 minutes per repo, 3 jobs each,
	// for nine weeks (the last one beside the samples).
	repos := []string{"acme/web", "acme/api"}
	runID, jobID := int64(9_000_000), int64(90_000_000)
	for at := start.Add(-time.Duration(historyWeeks) * 7 * 24 * time.Hour); at.Before(now); at = at.Add(2 * time.Minute) {
		for ri, repo := range repos {
			runID++
			event, branch := "pull_request", fmt.Sprintf("feature-%d", runID%40)
			if runID%5 == 0 {
				event, branch = "push", "main"
			}
			created := at.Add(time.Duration(ri) * 13 * time.Second)
			if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,repo,workflow_name,event,head_branch,head_sha,status,conclusion,run_attempt,created_at,run_started_at,updated_at)
				VALUES (?,?,?,?,?,?,'completed','success',1,?,?,?)`, runID, repo, "CI", event, branch, fmt.Sprintf("%040x", runID), created.Unix(), created.Unix(), created.Add(10*time.Minute).Unix()); err != nil {
				return err
			}
			for j, name := range []string{"lint", "test", "build"} {
				jobID++
				queued := time.Duration(5+jobID%40) * time.Second
				started := created.Add(queued)
				done := started.Add(time.Duration(60+jobID%240) * time.Second)
				machine := machines[int(jobID)%len(machines)]
				ranOn, mid := "fleet", any(machine)
				conclusion := "success"
				if jobID%17 == 0 {
					conclusion = "failure"
				}
				if j == 0 && jobID%7 == 0 {
					ranOn, mid = "hosted", nil
				}
				status := "completed"
				var completed any = done.Unix()
				if done.After(now) {
					status, completed, conclusion = "in_progress", nil, ""
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO jobs(id,run_id,run_attempt,repo,workflow_name,name,head_branch,head_sha,event,status,conclusion,
					created_at,started_at,completed_at,runner_name,labels_json,ran_on,machine_id,synced_at) VALUES (?,?,1,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
					jobID, runID, repo, "CI", name, branch, fmt.Sprintf("%040x", runID), event, status, conclusion,
					created.Unix(), started.Unix(), completed, fmt.Sprintf("runner-%d", jobID%9), `["self-hosted","linux"]`, ranOn, mid, now.Unix()); err != nil {
					return err
				}
			}
		}
	}
	// A queue sample a minute: the fleet row and both repos.
	for at := start; at.Before(now); at = at.Add(time.Minute) {
		w := int((at.Unix() / 60) % 5)
		for _, repo := range []string{"", "acme/web", "acme/api"} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO queue_samples(t,repo,waiting,oldest_wait_s,idle_cant_take) VALUES (?,?,?,?,0)
				ON CONFLICT(t,repo) DO NOTHING`, at.Unix(), repo, w, int64(w*30)); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// seedLiveShapes adds what a real fleet has and synthetic data lacks
// (issue #189): jobs stuck queued or in progress for days, some no longer
// confirmed by GitHub; 8 jobs queued right now for a label no runner has;
// observed runners whose scope is a service unit name; and GitHub runner
// ids that repeat across repos (#186), as GitHub numbers them per repo.
func seedLiveShapes(ctx context.Context, st *store.Store, now time.Time) error {
	tx, err := st.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var machines []string
	rows, err := tx.QueryContext(ctx, `SELECT id FROM machines ORDER BY id`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		machines = append(machines, id)
	}
	rows.Close()
	runID, jobID := int64(8_000_000), int64(80_000_000)
	open := func(repo, status string, created time.Time, started *time.Time, synced time.Time, labels string) error {
		runID++
		jobID++
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,repo,workflow_name,event,head_branch,head_sha,status,run_attempt,created_at,updated_at)
			VALUES (?,?,'CI','pull_request','feature',?,?,1,?,?)`, runID, repo, fmt.Sprintf("%040x", runID), status, created.Unix(), synced.Unix()); err != nil {
			return err
		}
		var st any
		ranOn, mid := "", any(nil)
		if started != nil {
			st, ranOn, mid = started.Unix(), "fleet", machines[int(jobID)%len(machines)]
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO jobs(id,run_id,run_attempt,repo,workflow_name,name,head_branch,head_sha,event,status,
			created_at,started_at,labels_json,ran_on,machine_id,synced_at) VALUES (?,?,1,?,'CI','test','feature',?,'pull_request',?,?,?,?,?,?,?)`,
			jobID, runID, repo, fmt.Sprintf("%040x", runID), status, created.Unix(), st, labels, ranOn, mid, synced.Unix())
		return err
	}
	ci := `["self-hosted","agentsmith-ci"]`
	for i := range 4 { // queued for days, GitHub still says so
		if err := open("acme/web", "queued", now.Add(-time.Duration(48+i*20)*time.Hour), nil, now, ci); err != nil {
			return err
		}
	}
	for i := range 3 { // queued for days, GitHub stopped confirming
		if err := open("acme/api", "queued", now.Add(-time.Duration(60+i*12)*time.Hour), nil, now.Add(-30*time.Hour), ci); err != nil {
			return err
		}
	}
	for i := range 3 { // in progress for days
		started := now.Add(-time.Duration(70+i*5) * time.Hour)
		if err := open("acme/web", "in_progress", started.Add(-time.Minute), &started, now.Add(-time.Duration(i)*24*time.Hour), `["self-hosted","linux"]`); err != nil {
			return err
		}
	}
	for i := range 8 { // queued now
		if err := open([]string{"acme/web", "acme/api"}[i%2], "queued", now.Add(-time.Duration(2+i*3)*time.Minute), nil, now, ci); err != nil {
			return err
		}
	}
	// GitHub-hosted jobs that run for a long time into the overview's
	// window from before it: done, still running, and no longer confirmed.
	hosted := func(status string, created, started time.Time, done *time.Time, synced time.Time) error {
		runID++
		jobID++
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,repo,workflow_name,event,head_branch,head_sha,status,run_attempt,created_at,updated_at)
			VALUES (?,'acme/api','Release','push','main',?,?,1,?,?)`, runID, fmt.Sprintf("%040x", runID), status, created.Unix(), synced.Unix()); err != nil {
			return err
		}
		var completed any
		conclusion := ""
		if done != nil {
			completed, conclusion = done.Unix(), "success"
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO jobs(id,run_id,run_attempt,repo,workflow_name,name,head_branch,head_sha,event,status,conclusion,
			created_at,started_at,completed_at,runner_name,runner_group_name,labels_json,ran_on,synced_at) VALUES (?,?,1,'acme/api','Release','publish','main',?,'push',?,?,?,?,?,'GitHub Actions 7','GitHub Actions','["ubuntu-latest"]','hosted',?)`,
			jobID, runID, fmt.Sprintf("%040x", runID), status, conclusion, created.Unix(), started.Unix(), completed, synced.Unix())
		return err
	}
	for _, j := range []struct {
		status                  string
		created, started, ended time.Duration // hours before now; ended 0: open
		syncedAgo               time.Duration
	}{
		{"completed", 30, 29, 20, 0}, {"completed", 3, 3, 0, 0}, {"in_progress", 50, 49, 0, 0}, {"in_progress", 40, 40, 0, 39},
	} {
		var done *time.Time
		if j.status == "completed" {
			d := now.Add(-j.ended * time.Hour)
			if j.ended == 0 {
				d = now.Add(-30 * time.Minute)
			}
			done = &d
		}
		if err := hosted(j.status, now.Add(-j.created*time.Hour), now.Add(-j.started*time.Hour), done, now.Add(-j.syncedAgo*time.Hour)); err != nil {
			return err
		}
	}
	// Observed runners with unit-name scopes, and runner ids 21–24 that
	// repeat across repos on different machines.
	ids := map[string][]int{"acme/web": {21, 22, 23, 24}, "acme/api": {21, 23, 24}}
	k := 0
	for repo, list := range ids {
		for _, id := range list {
			m := machines[k%len(machines)]
			k++
			name := fmt.Sprintf("obs-%s-%d", repo[5:], id)
			if _, err := tx.ExecContext(ctx, `INSERT INTO runners(machine_id,root_hash,name,scope,github_runner_id,listener,busy,managed,labels_json,first_seen_at,last_seen_at)
				VALUES (?,?,?,?,?,1,0,0,'["self-hosted","linux"]',?,?)`, m, fmt.Sprintf("%012x", 0xf00+k), name,
				"actions.runner."+repo[5:]+"."+name+".service", id, now.Add(-time.Hour).Unix(), now.Unix()); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO gh_runners(repo,id,name,os,status,busy,labels_json,seen_at) VALUES (?,?,?,'linux','online',0,'["self-hosted","linux"]',?)
				ON CONFLICT(repo,id) DO NOTHING`, repo, id, name, now.Unix()); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// overviewTiming measures one computeOverview call for a window.
func overviewTiming(tb testing.TB, s *Server, window string) time.Duration {
	tb.Helper()
	t0 := time.Now()
	if _, err := s.computeOverview(context.Background(), window, windows[window]); err != nil {
		tb.Fatal(err)
	}
	return time.Since(t0)
}

func BenchmarkOverview24h(b *testing.B) {
	s := perfServer(b)
	b.ResetTimer()
	for range b.N {
		overviewTiming(b, s, "24h")
	}
}

func BenchmarkOverview7d(b *testing.B) {
	s := perfServer(b)
	b.ResetTimer()
	for range b.N {
		overviewTiming(b, s, "7d")
	}
}

// BenchmarkAttention is what_needs_attention, which also counts for
// fleet_summary: its load check is a 7-day capacity.
func BenchmarkAttention(b *testing.B) {
	s := perfServer(b)
	b.ResetTimer()
	for range b.N {
		if _, err := s.attention(context.Background()); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkFleetSummary is the MCP fleet_summary at 24h: the overview plus
// the attention count.
func BenchmarkFleetSummary(b *testing.B) {
	s := perfServer(b)
	tool := s.mcpTools()
	var call func(context.Context, json.RawMessage) (any, int, error)
	for _, t := range tool {
		if t.Name == "fleet_summary" {
			call = t.Call
		}
	}
	b.ResetTimer()
	for range b.N {
		if _, _, err := call(context.Background(), json.RawMessage(`{"window":"24h"}`)); err != nil {
			b.Fatal(err)
		}
	}
}

// TestOverviewPerfDataset prints the dataset's size and the timings of the
// overview and the MCP tools (with AGENTSMITH_PERF=1), for the PR's numbers.
func TestOverviewPerfDataset(t *testing.T) {
	if os.Getenv("AGENTSMITH_PERF") == "" {
		t.Skip("set AGENTSMITH_PERF=1")
	}
	s := perfServer(t)
	for _, table := range []string{"samples", "jobs", "runs", "queue_samples"} {
		var n int
		if err := s.Store.DB.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: %d rows", table, n)
	}
	for _, w := range []string{"24h", "7d"} {
		t.Logf("overview %s: %v", w, overviewTiming(t, s, w))
	}
	s.mcp.srv.Timeout = time.Minute
	for _, tool := range []string{"queue_times", "what_needs_attention", "capacity", "fleet_summary"} {
		args := map[string]any{"window": "24h"}
		if tool == "what_needs_attention" {
			args = map[string]any{}
		}
		t0 := time.Now()
		structured(t, callTool(t, s, tool, args))
		t.Logf("mcp %s: %v", tool, time.Since(t0))
	}
}

// The regression guard (issue #189): on a lighter busy week (agent samples
// every 30 s, the LIVE-like shapes, no older history), each answer stays
// far inside generous ceilings: a 10x regression fails. Timings under the
// race detector mean nothing, so it is skipped there.
func TestOverviewPerfGuard(t *testing.T) {
	if raceEnabled {
		t.Skip("timings under -race are meaningless")
	}
	if testing.Short() {
		t.Skip("-short")
	}
	s := perfServerSized(t, 0, 30)
	s.mcp.srv.Timeout = time.Minute
	type check struct {
		name    string
		ceiling time.Duration
		run     func()
	}
	for _, c := range []check{
		{"overview 24h", 2 * time.Second, func() { overviewTiming(t, s, "24h") }},
		{"overview 7d", 5 * time.Second, func() { overviewTiming(t, s, "7d") }},
		{"what_needs_attention", 5 * time.Second, func() { structured(t, callTool(t, s, "what_needs_attention", map[string]any{})) }},
		{"fleet_summary 24h", 5 * time.Second, func() { structured(t, callTool(t, s, "fleet_summary", map[string]any{"window": "24h"})) }},
		{"queue_times 24h", 2 * time.Second, func() { structured(t, callTool(t, s, "queue_times", map[string]any{"window": "24h"})) }},
		{"capacity 24h", 2 * time.Second, func() { structured(t, callTool(t, s, "capacity", map[string]any{"window": "24h"})) }},
	} {
		c.run() // warm
		t0 := time.Now()
		c.run()
		if d := time.Since(t0); d > c.ceiling {
			t.Errorf("%s took %v, ceiling %v", c.name, d, c.ceiling)
		}
	}
}

// sameJSON compares two answers as their JSON, numbers to 12 significant
// digits: the overview's CPU series sums floats in map order, so two
// identical builds can differ in the last digit (on main too).
func sameJSON(t *testing.T, a, b any) bool {
	t.Helper()
	norm := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var x any
		if err := json.Unmarshal(raw, &x); err != nil {
			t.Fatal(err)
		}
		var walk func(any) any
		walk = func(v any) any {
			switch v := v.(type) {
			case float64:
				return strconv.FormatFloat(v, 'g', 12, 64)
			case []any:
				for i := range v {
					v[i] = walk(v[i])
				}
			case map[string]any:
				for k := range v {
					v[k] = walk(v[k])
				}
			}
			return v
		}
		out, _ := json.Marshal(walk(x))
		return string(out)
	}
	return norm(a) == norm(b)
}

// One request's shared 7-day sample read and pinned instant change nothing
// (issue #189): the overview at every window and the attention list are
// the same with and without them.
func TestSharedSamplesSameResults(t *testing.T) {
	s := perfServerSized(t, 0, 60)
	plain := context.Background()
	shared := withSamplesMemo(s.withRequestNow(plain))
	now := s.requestNow(shared)
	if _, err := s.jobSamples(shared, now.Add(-windows["7d"]), now); err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"1h", "24h", "7d"} {
		a, err := s.computeOverview(plain, w, windows[w])
		if err != nil {
			t.Fatal(err)
		}
		b, err := s.computeOverview(shared, w, windows[w])
		if err != nil {
			t.Fatal(err)
		}
		if !sameJSON(t, a, b) {
			t.Fatalf("overview %s differs with the shared samples", w)
		}
	}
	a, err := s.attention(plain)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.attention(shared)
	if err != nil {
		t.Fatal(err)
	}
	if !sameJSON(t, a, b) {
		t.Fatal("attention differs with the shared samples")
	}
	// And a cut of the shared read is exactly the store's own read.
	for _, d := range []time.Duration{time.Hour, 24 * time.Hour, 7 * 24 * time.Hour} {
		got, err := s.jobSamples(shared, now.Add(-d), now)
		if err != nil {
			t.Fatal(err)
		}
		want, err := s.Store.JobSamples(plain, now.Add(-d), now)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%v: the shared cut has %d samples, the store %d", d, len(got), len(want))
		}
	}
}

// A request's memo (issue #189, after #204) serves machineAlerts and the
// per-machine samples once: the same alerts as computing them afresh, and
// what_needs_attention the same with or without an outer memo.
func TestRequestMemoSameResults(t *testing.T) {
	s := perfServerSized(t, 0, 60)
	ctx := context.Background()
	now := s.Now().UTC()
	want, wantUnknown, err := s.computeMachineAlerts(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	memo := withRequestMemo(ctx)
	for range 2 {
		got, unknown, err := s.machineAlerts(memo, now)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(unknown, wantUnknown) {
			t.Fatal("memoized machine alerts differ")
		}
	}
	a, err := s.attention(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.attention(withRequestMemo(s.withRequestNow(ctx)))
	if err != nil {
		t.Fatal(err)
	}
	if !sameJSON(t, a, b) {
		t.Fatal("attention differs with an outer memo")
	}
}

// The narrower read of jobs before the window (issue #189) keeps exactly
// the outside-the-fleet jobs that run into it, the LIVE-like stuck and
// unconfirmed ones included.
func TestEarlierOutsideJobsSame(t *testing.T) {
	s := perfServerSized(t, 1, 300)
	ctx := context.Background()
	now := s.Now().UTC()
	for _, d := range []time.Duration{time.Hour, 24 * time.Hour} {
		from := now.Add(-d)
		all, err := s.Store.QueryJobs(ctx, store.JobQuery{From: from.Add(-72 * time.Hour), To: from.Add(-time.Second)})
		if err != nil {
			t.Fatal(err)
		}
		narrow, err := s.Store.QueryJobs(ctx, store.JobQuery{From: from.Add(-72 * time.Hour), To: from.Add(-time.Second), OutsideRunningAfter: from})
		if err != nil {
			t.Fatal(err)
		}
		want, got := runningAfter(all, from), runningAfter(narrow, from)
		if len(want) == 0 || !reflect.DeepEqual(got, want) {
			t.Fatalf("%v: %d jobs, want %d", d, len(got), len(want))
		}
	}
}

// A slow request logs one line of step names and milliseconds (issue #189):
// fixed names only, no repo, job, runner or machine name.
func TestSlowRequestLogsSteps(t *testing.T) {
	s := perfServerSized(t, 0, 300)
	var buf bytes.Buffer
	s.Log = slog.New(redact.NewHandler(slog.NewTextHandler(&buf, nil)))
	old := slowRequest
	slowRequest = 0
	t.Cleanup(func() { slowRequest = old })
	s.mcp.srv.Timeout = time.Minute
	structured(t, callTool(t, s, "fleet_summary", map[string]any{"window": "24h", "repos": []any{"acme/web"}}))
	r := httptest.NewRequest("GET", "/api/ui/overview?window=24h", nil)
	ctx, done := s.withSteps(r.Context(), "overview 24h")
	if _, err := s.computeOverview(ctx, "24h", windows["24h"]); err != nil {
		t.Fatal(err)
	}
	done()
	// The Machines list and a machine page (after #204, #205).
	s.handleMachines(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/ui/machines", nil))
	var id string
	if err := s.Store.DB.QueryRow(`SELECT id FROM machines ORDER BY id LIMIT 1`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	mr := httptest.NewRequest("GET", "/api/ui/machines/"+id, nil)
	mr.SetPathValue("id", id)
	s.handleMachineDetail(httptest.NewRecorder(), mr)
	out := buf.String()
	for _, want := range []string{`what="mcp fleet_summary"`, `what="overview 24h"`, "shared_samples=", "samples=", "waiting_routing=", "setup=",
		"machine_alerts=", "attn_machine_alerts=", "exposure=", "timeseries=", "provider_rows=", "attn_load=", "cap_samples=",
		`what=machines`, `what="machine 24h"`, "consent=", "waiting="} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	for _, leak := range []string{"acme/", "obs-", "build-", "mini-", "box-", "runner-"} {
		if strings.Contains(out, leak) {
			t.Errorf("the slow-request line names %q:\n%s", leak, out)
		}
	}
	if n := strings.Count(out, "slow request"); n != 4 {
		t.Errorf("%d slow-request lines, want 4 (one per request, nested steps in the outer one):\n%s", n, out)
	}
}
