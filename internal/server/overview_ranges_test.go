package server

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// 90d is offered once job history reaches back 60 days, decided from the
// oldest job record (SPEC.md §7).
func TestOfferedWindows(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := now.Add(-d); return &v }
	base := []string{"1h", "24h", "7d", "14d", "30d"}
	for _, c := range []struct {
		name   string
		oldest *time.Time
		want   []string
	}{
		{"no jobs", nil, base},
		{"12 days of history", at(12 * 24 * time.Hour), base},
		{"a second short of 60 days", at(60*24*time.Hour - time.Second), base},
		{"exactly 60 days", at(60 * 24 * time.Hour), append(slices.Clone(base), "90d")},
		{"a year", at(365 * 24 * time.Hour), append(slices.Clone(base), "90d")},
	} {
		if got := offeredWindows(c.oldest, now); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// Longer Overview windows (SPEC.md §5.2): job numbers cover the whole
// window; utilization and coverage are exactly the 7-day answer. The daily queue
// trend covers every day of the window, with gaps before job history starts.
func TestOverviewLongWindows(t *testing.T) {
	s := sharedPerfServer(t)
	ctx := context.Background()
	now := s.Now().UTC()
	week, err := s.computeOverview(ctx, "7d", overviewWindows["7d"])
	if err != nil {
		t.Fatal(err)
	}
	if week.SampleWindow != "7d" || len(week.QueueTrend) != 0 {
		t.Fatalf("7d: sample_window %q, %d trend days (want none below 14d)", week.SampleWindow, len(week.QueueTrend))
	}
	for _, w := range []string{"14d", "30d", "90d"} {
		ov, err := s.computeOverview(ctx, w, overviewWindows[w])
		if err != nil {
			t.Fatal(err)
		}
		if ov.Window != w || ov.SampleWindow != "7d" {
			t.Fatalf("%s: window %q, sample_window %q", w, ov.Window, ov.SampleWindow)
		}
		if !sameJSON(t, ov.UtilizationPct, week.UtilizationPct) || ov.CoveragePct != week.CoveragePct {
			t.Fatalf("%s: the sample-based fields are not the 7-day answer", w)
		}
		if !ov.Timeseries[0].T.Equal(now.Add(-overviewWindows[w])) {
			t.Fatalf("%s: chart starts at %v", w, ov.Timeseries[0].T)
		}
		for _, p := range ov.Timeseries {
			if !p.T.Add(time.Duration(ov.ChartStepS)*time.Second).After(week.Timeseries[0].T) &&
				(p.OnlineRunners != nil || p.BusyRunners != nil || p.CPUPct != nil || p.WaitingJobs != nil || p.IdleCantTake != nil || p.WaitingOldestS != nil) {
				t.Fatalf("%s: no archive, yet got readings at %v", w, p.T)
			}
		}
		// This fixture has the same hourly grid and starts in the raw week.
		if w == "14d" && !sameJSON(t, ov.Timeseries[len(ov.Timeseries)-len(week.Timeseries):], week.Timeseries) {
			t.Fatal("14d: the last week differs from the 7d answer")
		}
		if ov.Jobs.Count < week.Jobs.Count || ov.RunnerMinutes.Total < week.RunnerMinutes.Total {
			t.Fatalf("%s: %d jobs, %v min; 7d has %d, %v", w, ov.Jobs.Count, ov.RunnerMinutes.Total, week.Jobs.Count, week.RunnerMinutes.Total)
		}
		days := int(overviewWindows[w] / (24 * time.Hour))
		if len(ov.QueueTrend) != days+1 || !ov.QueueTrend[0].Partial || !ov.QueueTrend[days].Partial {
			t.Fatalf("%s: %d trend days, want %d with partial ends", w, len(ov.QueueTrend), days+1)
		}
		if ov.HistoryStart == nil || !ov.HistoryStart.After(now.Add(-overviewWindows[w])) {
			t.Fatalf("%s: history_start %v should fall inside the window (the dataset holds about a week)", w, ov.HistoryStart)
		}
		startDay := ov.HistoryStart.UTC().Format(time.DateOnly)
		withData := 0
		for _, d := range ov.QueueTrend {
			switch {
			case d.Day < startDay:
				if d.N != 0 || d.JobsStarted != 0 || d.P50S != nil || d.P95S != nil || d.P99S != nil {
					t.Fatalf("%s: %s is before job history yet has data: %+v", w, d.Day, d)
				}
			case d.N > 0:
				withData++
				if d.P50S == nil || d.P99S == nil || *d.P50S > *d.P95S || *d.P95S > *d.P99S {
					t.Fatalf("%s: %s: %+v", w, d.Day, d)
				}
			default:
				if d.P50S != nil {
					t.Fatalf("%s: %s has no jobs but a p50: %+v", w, d.Day, d)
				}
			}
		}
		if withData < 7 {
			t.Fatalf("%s: %d days with queue data, want the week's", w, withData)
		}
		if !slices.Equal(ov.Windows, []string{"1h", "24h", "7d", "14d", "30d"}) {
			t.Fatalf("%s: windows %v (about a week of history: no 90d)", w, ov.Windows)
		}
	}
}

// The trend's days add up to the window's wait set: the same jobs the queue
// tile reads.
func TestOverviewQueueTrendPopulation(t *testing.T) {
	s := sharedPerfServer(t)
	ctx := context.Background()
	ov, err := s.computeOverview(ctx, "30d", overviewWindows["30d"])
	if err != nil {
		t.Fatal(err)
	}
	now := s.Now().UTC()
	records, err := s.Store.QueryJobs(ctx, store.JobQuery{From: now.Add(-overviewWindows["30d"]), To: now})
	if err != nil {
		t.Fatal(err)
	}
	waits, err := s.Store.Waits(ctx, records, now.Add(-overviewWindows["30d"]), now, store.JobQuery{})
	if err != nil {
		t.Fatal(err)
	}
	queued := len(waits)
	n := 0
	for _, d := range ov.QueueTrend {
		n += d.N
	}
	if n != queued || n != ov.Jobs.QueueJobs || n == 0 {
		t.Fatalf("trend counts %d queue times, the window has %d", n, queued)
	}
}

// The Overview answers 90d; Capacity, built from machine samples, answers
// 14d and 30d for the last 7 days and says so (effective_window), where the
// old clamp quietly answered "7d".
func TestOverviewAndCapacityWindows(t *testing.T) {
	s := sparseDemoTestServer(t)
	request := jobEndpointRequests(t, s)
	for path, want := range map[string]int{
		"/api/ui/overview?window=90d":   http.StatusOK,
		"/api/ui/overview?window=1y":    http.StatusBadRequest,
		"/api/ui/capacity?window=90d":   http.StatusBadRequest,
		"/api/ui/overview?window=bogus": http.StatusBadRequest,
	} {
		if code := request(path).Code; code != want {
			t.Errorf("%s: %d, want %d", path, code, want)
		}
	}
	var ov api.Overview
	decodeEndpoint(t, request("/api/ui/overview?window=30d"), &ov)
	if ov.Window != "30d" || ov.SampleWindow != "7d" || len(ov.QueueTrend) != 31 {
		t.Fatalf("30d: window %q, sample_window %q, %d trend days", ov.Window, ov.SampleWindow, len(ov.QueueTrend))
	}
	capacities := make(map[string]api.Capacity, 4)
	for w, eff := range map[string]string{"24h": "24h", "7d": "7d", "14d": "7d", "30d": "7d"} {
		var c api.Capacity
		decodeEndpoint(t, request("/api/ui/capacity?window="+w), &c)
		if c.Window != w || c.EffectiveWindow != eff {
			t.Errorf("capacity %s: window %q, effective_window %q, want %q", w, c.Window, c.EffectiveWindow, eff)
		}
		capacities[w] = c
	}
	c7, c30 := capacities["7d"], capacities["30d"]
	c7.Window, c30.Window = "", ""
	if !sameJSON(t, c7, c30) {
		t.Error("capacity 30d is not the 7-day answer")
	}
	// One job older than 60 days: 90d is offered.
	old := s.Now().Add(-61 * 24 * time.Hour).Unix()
	if _, err := s.Store.DB.Exec(`INSERT INTO jobs(id,run_id,repo,name,status,conclusion,created_at,ran_on) VALUES (1,1,'acme/web','test','completed','success',?,'hosted')`, old); err != nil {
		t.Fatal(err)
	}
	decodeEndpoint(t, request("/api/ui/overview?window=24h"), &ov)
	if !slices.Contains(ov.Windows, "90d") || ov.HistoryStart == nil || ov.HistoryStart.Unix() != old {
		t.Fatalf("with 61 days of history: windows %v, history_start %v", ov.Windows, ov.HistoryStart)
	}
}

// TestOverviewLiveShapedTimings prints the Overview's timings and the 30d
// step line on a LIVE-shaped month (with AGENTSMITH_PERF=1), for the PR.
func TestOverviewLiveShapedTimings(t *testing.T) {
	if os.Getenv("AGENTSMITH_PERF") == "" {
		t.Skip("set AGENTSMITH_PERF=1")
	}
	s := perfServerSized(t, liveMonth)
	var n int
	if err := s.Store.DB.QueryRow(`SELECT COUNT(*) FROM jobs`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	t.Logf("jobs: %d", n)
	var buf bytes.Buffer
	s.Log = slog.New(slog.NewTextHandler(&buf, nil))
	old := slowRequest
	slowRequest = 0
	t.Cleanup(func() { slowRequest = old })
	for _, w := range []string{"7d", "14d", "30d", "90d"} {
		best := time.Duration(1 << 62)
		for range 3 {
			ctx, done := s.withSteps(context.Background(), "overview "+w)
			t0 := time.Now()
			if _, err := s.computeOverview(ctx, w, overviewWindows[w]); err != nil {
				t.Fatal(err)
			}
			best = min(best, time.Since(t0))
			done()
		}
		t.Logf("overview %s: best of 3 %v", w, best)
	}
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, `what="overview 30d"`) {
			t.Logf("%s", line[strings.Index(line, "what="):])
			break
		}
	}
}

// The same interval gives the same outside-the-fleet runtime at 7d and
// at 30d (Codex review of #214): with a clock half past the second, hosted
// jobs created exactly on the 72-hour lookback and on the series' start,
// running into it, count the same in both.
func TestOverviewOutsideSeriesSameAt7dAnd30d(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := context.Background()
	at := time.Date(2026, 12, 1, 12, 0, 0, 500_000_000, time.UTC) // half past the second
	s.Now = func() time.Time { return at }
	if err := s.Store.PutSecret(ctx, store.SecretGitHubToken, "ghp_TESTTOKENNOTREAL"); err != nil {
		t.Fatal(err)
	}
	sfrom := at.Add(-7 * 24 * time.Hour)
	hosted := func(id int, created, done time.Time) {
		t.Helper()
		if _, err := s.Store.DB.Exec(`INSERT INTO jobs(id,run_id,repo,name,status,conclusion,created_at,started_at,completed_at,ran_on,runner_name,runner_group_name,labels_json)
			VALUES (?,?,'acme/web','release','completed','success',?,?,?,'hosted','GitHub Actions 2','GitHub Actions','["ubuntu-latest"]')`,
			id, id, created.Unix(), created.Unix(), done.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	hosted(1, time.Unix(sfrom.Add(-72*time.Hour).Unix(), 0), sfrom.Add(30*time.Minute)) // on the lookback boundary
	hosted(2, time.Unix(sfrom.Unix(), 0), sfrom.Add(40*time.Minute))                    // on the series' start
	hosted(3, time.Unix(sfrom.Unix()-1, 0), sfrom.Add(20*time.Minute))                  // a second before it
	week, err := s.computeOverview(ctx, "7d", overviewWindows["7d"])
	if err != nil {
		t.Fatal(err)
	}
	month, err := s.computeOverview(ctx, "30d", overviewWindows["30d"])
	if err != nil {
		t.Fatal(err)
	}
	if len(week.Timeseries) != 168 || len(month.Timeseries) != 240 || deref(week.Timeseries[0].OutsideBusyRunners) != 1.5 {
		t.Fatalf("7d: want 90 outside minutes in the first hour, got %d weekly and %d monthly points", len(week.Timeseries), len(month.Timeseries))
	}
	for i, p := range month.Timeseries[23*8:] {
		var sum float64
		for _, hour := range week.Timeseries[i*3 : i*3+3] {
			if hour.OutsideBusyRunners == nil {
				t.Fatalf("7d: missing job history at %v", hour.T)
			}
			sum += *hour.OutsideBusyRunners
		}
		if !p.T.Equal(week.Timeseries[i*3].T) || deref(p.OutsideBusyRunners) != sum/3 {
			t.Fatalf("%v: 7d %v, 30d %v outside runners", p.T, sum/3, deref(p.OutsideBusyRunners))
		}
	}
}

func deref(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

// Daily starts count by start time alone (Codex review of #214, twice): a
// fleet job created a minute, or 4 days, before the window that starts
// inside it counts on its start day, and so does its wait, which ended then.
// The same numbers reach MCP fleet_summary.
func TestOverviewTrendStartsByStartTime(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := context.Background()
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return at }
	from := at.Add(-14 * 24 * time.Hour)
	fleet := func(id int, created, started time.Time) {
		t.Helper()
		if _, err := s.Store.DB.Exec(`INSERT INTO jobs(id,run_id,repo,name,status,conclusion,created_at,started_at,completed_at,ran_on,runner_name,labels_json)
			VALUES (?,?,'acme/web','test','completed','success',?,?,?,'fleet','build-1-r1','["self-hosted"]')`,
			id, id, created.Unix(), started.Unix(), started.Add(time.Minute).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	fleet(1, from.Add(-time.Minute), from.Add(2*time.Minute))    // created just before the window
	fleet(2, from.Add(time.Minute), from.Add(2*time.Minute))     // created in it
	fleet(3, from.Add(-4*24*time.Hour), from.Add(3*time.Minute)) // created 4 days before it (a stale record)
	ov, err := s.computeOverview(ctx, "14d", overviewWindows["14d"])
	if err != nil {
		t.Fatal(err)
	}
	first := ov.QueueTrend[0]
	if first.JobsStarted != 3 || first.N != 3 || first.P50S == nil || *first.P50S != 180 {
		t.Fatalf("first day: %+v (want 3 started, n 3 with a median of 180 s)", first)
	}
	total := 0
	for _, d := range ov.QueueTrend {
		total += d.JobsStarted
	}
	if total != 3 {
		t.Fatalf("%d starts over the window, want 3", total)
	}
	s.mcp.srv.Timeout = time.Minute
	sum := structured(t, callTool(t, s, "fleet_summary", map[string]any{"window": "14d"}))
	days := items(sum, "queue_trend")
	if len(days) == 0 {
		t.Fatal("fleet_summary 14d: no queue_trend")
	}
	d0 := days[0].(map[string]any)
	if d0["jobs_started"] != float64(3) || d0["n"] != float64(3) {
		t.Fatalf("fleet_summary first day: %v (want jobs_started 3, n 3)", d0)
	}
}
