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
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/redact"
	"github.com/agent-grid/agentsmith/internal/store"
)

// perfSize is how busy a perf dataset is (issue #189).
type perfSize struct {
	historyWeeks int           // weeks of jobs before the sampled week
	sample       time.Duration // agent samples per machine (agents send one every 10 s)
	jobs         time.Duration // a run per repo, three jobs each
	queue        time.Duration // queue samples
}

var (
	// busyWeek backs the benchmarks and the AGENTSMITH_PERF numbers: samples
	// every 10 s for 7 days, about 4,300 jobs a day, a queue sample a minute,
	// and eight more weeks of jobs (never pruned) before them.
	busyWeek = perfSize{historyWeeks: 8, sample: 10 * time.Second, jobs: 2 * time.Minute, queue: time.Minute}
	// guardWeek is the timing guard's: a week, lighter.
	guardWeek = perfSize{sample: 30 * time.Second, jobs: 2 * time.Minute, queue: time.Minute}
	// testWeek is the shared fixture of the equivalence and logging tests:
	// a full week, so 1h, 24h and 7d each have rows and boundary rows (the
	// cadences divide the hour and line up on the window edges; the first
	// job sits on the 7d edge, so history starts there), plus the LIVE-like
	// shapes. The demo under it already holds about LIVE's 78k samples, so
	// its own jobs come once an hour (#218): no test counts them, and fewer
	// keep the package fast under -race on 2-core CI.
	// liveMonth is LIVE's shape over a month (issue #189, the long Overview
	// windows): about LIVE's 78k samples (four machines every 30 s for the 7
	// days kept) and about 580 jobs a day for five weeks, so a 30-day window
	// is full of jobs.
	liveMonth = perfSize{historyWeeks: 4, sample: 30 * time.Second, jobs: 15 * time.Minute, queue: time.Minute}
	testWeek  = perfSize{sample: 5 * time.Minute, jobs: time.Hour, queue: 30 * time.Minute}
)

// perfNow is every perf dataset's "now": jobTestServer's clock, so a perf
// dataset starts from a copy of the demo template (demoTestServer) instead
// of seeding the demo again (#218). Every expectation is relative to it.
var perfNow = jobTestNow

// perfServer is a dashboard on a file database (as in production, not
// :memory:) holding a busy week: the demo fleet (four machines, nine
// runners, two repos) plus busyWeek and the LIVE-like shapes.
func perfServer(tb testing.TB) *Server { return perfServerSized(tb, busyWeek) }

// perfServerSized builds a private dataset of the given size.
func perfServerSized(tb testing.TB, size perfSize) *Server {
	tb.Helper()
	st, err := openPerfStore(filepath.Join(tb.TempDir(), "agentsmith.db"))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = st.Close() })
	if err := seedPerf(st, size); err != nil {
		tb.Fatal(err)
	}
	return perfServerOn(tb, st)
}

// sharedPerf is testWeek with its samples thinned (thinPerfSamples), built
// once per test binary and shared by the tests that only read it (CI took
// 290 s building one per test under -race).
// It lives in the private HOME that TestMain removes at the end.
//
// New points the store's clock at each new Server's Now, so two tests on the
// shared store must never run at once: sharedPerfServer holds inUse for the
// test's whole run, and a t.Parallel() test simply waits its turn.
var sharedPerf struct {
	once  sync.Once
	st    *store.Store
	err   error
	inUse sync.Mutex
}

// perfSlabInts is the size of the slabs store.JobSamples packs runner
// counts into: a new slab of this many ints whenever fewer than 2 are left.
const perfSlabInts = 8192

// jobSampleSlabs replays store.JobSamples's slab rule over the samples it
// returned, in its order: the slots the read fills and the slabs it
// allocates for them.
func jobSampleSlabs(samples []store.JobSample) (slots, slabs int) {
	left := 0
	for _, x := range samples {
		need := 0
		if x.Online != nil {
			need++
		}
		if x.Busy != nil {
			need++
		}
		if need == 0 {
			continue
		}
		if left < 2 {
			slabs++
			left = perfSlabInts
		}
		slots += need
		left -= need
	}
	return slots, slabs
}

// thinPerfSamples deliberately thins the shared fixture's sample density
// (#218): one sample every 5 minutes per machine, plus each machine's
// latest, which the demo keeps in step with its runners. (The fixture has
// no sample gap: the busy week's own 5-minute samples fill the demo's
// 45-minute outage.) Its tests compare two paths over the same data, so
// they need samples in and on the edge of every window, not LIVE's
// density. The 7d read must still fill at least one and a half slabs, so
// the JobSamples slab rollover stays covered with half a slab to spare:
// the guard below replays the read's own slab rule. Timing that depends on
// density lives in TestOverviewPerfGuard and TestOverviewLiveShapedTimings,
// on their own full-density datasets.
func thinPerfSamples(st *store.Store) error {
	if _, err := st.DB.Exec(`DELETE FROM samples WHERE t % 300 != 0
		AND t < (SELECT MAX(s2.t) FROM samples s2 WHERE s2.machine_id = samples.machine_id)`); err != nil {
		return err
	}
	samples, err := st.JobSamples(context.Background(), perfNow.Add(-7*24*time.Hour), perfNow)
	if err != nil {
		return err
	}
	if slots, slabs := jobSampleSlabs(samples); slabs < 2 || slots < perfSlabInts+perfSlabInts/2 {
		return fmt.Errorf("the shared perf fixture's 7d JobSamples read fills %d slab slots in %d slabs, want at least %d (one and a half slabs) so the slab rolls over", slots, slabs, perfSlabInts+perfSlabInts/2)
	}
	return nil
}

// sharedPerfServer is a fresh Server over the shared testWeek store. The
// store is READ-ONLY for its users: a test that writes to it (a setting, a
// row) would change what every later test sees. The Server is the test's
// own, so it may set its logger or MCP timeout.
func sharedPerfServer(tb testing.TB) *Server {
	tb.Helper()
	sharedPerf.once.Do(func() {
		dir, err := os.MkdirTemp(os.Getenv("HOME"), "perf-*")
		if err != nil {
			sharedPerf.err = err
			return
		}
		st, err := openPerfStore(filepath.Join(dir, "agentsmith.db"))
		if err != nil {
			sharedPerf.err = err
			return
		}
		sharedPerf.st = st
		if sharedPerf.err = seedPerf(st, testWeek); sharedPerf.err == nil {
			sharedPerf.err = thinPerfSamples(st)
		}
	})
	if sharedPerf.err != nil {
		tb.Fatal(sharedPerf.err)
	}
	sharedPerf.inUse.Lock()
	tb.Cleanup(sharedPerf.inUse.Unlock)
	return perfServerOn(tb, sharedPerf.st)
}

// perfServerOn is a demo Server over st at perfNow. New starts no
// background loop (Start does); its one write is idempotent.
func perfServerOn(tb testing.TB, st *store.Store) *Server {
	tb.Helper()
	s, err := New(Config{Demo: true, Listen: "127.0.0.1:7878"}, st, nil)
	if err != nil {
		tb.Fatal(err)
	}
	s.Now = func() time.Time { return perfNow }
	return s
}

// openPerfStore opens a new perf database at path: a private, writable copy
// of the demo template, seeded at perfNow like seedDemo would.
func openPerfStore(path string) (*store.Store, error) {
	tpl, err := demoTemplatePath()
	if err != nil {
		return nil, err
	}
	return openTemplateStore(tpl, path)
}

// seedPerf fills st, which already holds the demo (openPerfStore): the busy
// week of the given size, the LIVE-like shapes, and a connected, syncing
// GitHub (the overview then also reads earlier jobs for the
// outside-the-fleet series, and open jobs are confirmed).
func seedPerf(st *store.Store, size perfSize) error {
	ctx := context.Background()
	now := perfNow
	if err := seedBusyWeek(ctx, st, now, size); err != nil {
		return err
	}
	if err := seedLiveShapes(ctx, st, now); err != nil {
		return err
	}
	if err := st.PutSecret(ctx, store.SecretGitHubToken, "ghp_TESTTOKENNOTREAL"); err != nil {
		return err
	}
	return st.PutState(ctx, "github_status", api.GitHubStatus{Configured: true, LastSuccessAt: &now})
}

func seedBusyWeek(ctx context.Context, st *store.Store, now time.Time, size perfSize) error {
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
		for at := start; at.Before(now); at = at.Add(size.sample) {
			busy := (at.Unix()/600 + int64(i)) % 3
			// Now and then discovery failed: no runner counts (NULL).
			var online, busyN any = 3, busy
			if (at.Unix()/60+int64(i))%37 == 0 {
				online, busyN = nil, nil
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO samples(machine_id,t,cpu_pct,load1,load5,load15,mem_used,swap_used,disk_total,disk_used,runners_online,runners_busy)
				VALUES (?,?,?,1,1,1,1000,0,100000,50000,?,?) ON CONFLICT(machine_id,t) DO NOTHING`, m, at.Unix(), float64(20+busy*20), online, busyN); err != nil {
				return err
			}
		}
	}
	// About 1,500 jobs a day: a run every 2 minutes per repo, 3 jobs each,
	// for nine weeks (the last one beside the samples).
	repos := []string{"acme/web", "acme/api"}
	runID, jobID := int64(9_000_000), int64(90_000_000)
	for at := start.Add(-time.Duration(size.historyWeeks) * 7 * 24 * time.Hour); at.Before(now); at = at.Add(size.jobs) {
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
	for at := start; at.Before(now); at = at.Add(size.queue) {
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
	// At each window's start (1h, 24h, 7d): outside jobs from before it that
	// end 1 s and 3 min into it, one that ends exactly on it (out: it did not
	// run into the window), and two GitHub stopped confirming: last seen 5 min
	// into the window (in) and 10 min before it (out). A query cut a few
	// minutes short, or one that ignores confirmation, misses or keeps them.
	for _, w := range []time.Duration{time.Hour, 24 * time.Hour, 7 * 24 * time.Hour} {
		start := now.Add(-w)
		created, started := start.Add(-2*time.Hour), start.Add(-time.Hour)
		for _, end := range []time.Duration{time.Second, 3 * time.Minute, 0} {
			done := start.Add(end)
			if err := hosted("completed", created, started, &done, now); err != nil {
				return err
			}
		}
		for _, seen := range []time.Duration{5 * time.Minute, -10 * time.Minute} {
			if err := hosted("in_progress", created, started, nil, start.Add(seen)); err != nil {
				return err
			}
		}
	}
	// A revoked machine whose samples stay stored: every read leaves them out.
	if _, err := tx.ExecContext(ctx, `INSERT INTO machines (id, display_name, token_hash, os, created_at, revoked_at) VALUES ('m_revoked', 'gone-1', 'hash-revoked', 'linux', ?, ?)`,
		now.Add(-8*24*time.Hour).Unix(), now.Add(-2*24*time.Hour).Unix()); err != nil {
		return err
	}
	for at := now.Add(-store.SampleRetention); at.Before(now); at = at.Add(time.Hour) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO samples(machine_id,t,cpu_pct,load1,load5,load15,mem_used,swap_used,disk_total,disk_used,runners_online,runners_busy)
			VALUES ('m_revoked',?,90,1,1,1,1000,0,100000,99000,2,2)`, at.Unix()); err != nil {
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

// The Overview on a LIVE-shaped month, 7d and 30d.
func BenchmarkOverviewLive7d(b *testing.B)  { benchOverviewLive(b, "7d") }
func BenchmarkOverviewLive30d(b *testing.B) { benchOverviewLive(b, "30d") }

func benchOverviewLive(b *testing.B, window string) {
	s := perfServerSized(b, liveMonth)
	d := 7 * 24 * time.Hour
	switch window {
	case "30d":
		d = 30 * 24 * time.Hour
	}
	b.ResetTimer()
	for range b.N {
		if _, err := s.computeOverview(context.Background(), window, d); err != nil {
			b.Fatal(err)
		}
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
	s := perfServerSized(t, guardWeek)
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
	s := sharedPerfServer(t)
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
	s := sharedPerfServer(t)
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
	s := sharedPerfServer(t)
	ctx := context.Background()
	now := s.Now().UTC()
	for _, d := range []time.Duration{time.Hour, 24 * time.Hour, 7 * 24 * time.Hour} {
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
		// At least the three edge jobs that run into the window (1 s and
		// 3 min in, and the one confirmed 5 min in).
		if len(want) < 3 || !reflect.DeepEqual(got, want) {
			t.Fatalf("%v: %d jobs, want %d", d, len(got), len(want))
		}
	}
}

// A slow request logs one line of step names and milliseconds (issue #189):
// fixed names only, no repo, job, runner or machine name.
func TestSlowRequestLogsSteps(t *testing.T) {
	s := sharedPerfServer(t)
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
	if err := s.Store.DB.QueryRow(`SELECT id FROM machines WHERE revoked_at IS NULL ORDER BY id LIMIT 1`).Scan(&id); err != nil {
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
	// A slow tool with no named steps says so rather than logging nothing.
	buf.Reset()
	_, done = s.withSteps(context.Background(), "mcp list_machines")
	done()
	if !strings.Contains(buf.String(), "steps=none") {
		t.Errorf("a slow request without steps: %s", buf.String())
	}
	if n := strings.Count(out, "slow request"); n != 4 {
		t.Errorf("%d slow-request lines, want 4 (one per request, nested steps in the outer one):\n%s", n, out)
	}
}
