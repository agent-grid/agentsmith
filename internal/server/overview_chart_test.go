package server

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func TestOverviewChartPeriods(t *testing.T) {
	s := jobTestServer(t, false)
	now := s.Now().Add(13*time.Minute + 17*time.Second)
	s.Now = func() time.Time { return now.Add(500 * time.Millisecond) }
	get := jobEndpointRequests(t, s)
	const day = 24 * time.Hour
	for _, tc := range []struct {
		preset            string
		d, runners, queue time.Duration
	}{
		{"1h", time.Hour, time.Minute, 5 * time.Minute},
		{"24h", day, 5 * time.Minute, time.Hour},
		{"7d", 7 * day, time.Hour, 6 * time.Hour},
		{"14d", 14 * day, time.Hour, 6 * time.Hour},
		{"30d", 30 * day, 3 * time.Hour, 12 * time.Hour},
		{"90d", 90 * day, 6 * time.Hour, day},
		{"", 30 * time.Minute, 10 * time.Second, time.Minute},
		{"", 4 * time.Hour, time.Minute, 10 * time.Minute},
		{"", 3 * day, 15 * time.Minute, 3 * time.Hour},
		{"", 7*day + time.Second, time.Hour, 6 * time.Hour},
		{"", 14 * day, time.Hour, 6 * time.Hour},
		{"", 14*day + time.Second, 3 * time.Hour, 12 * time.Hour},
		{"", 30*day + time.Second, 6 * time.Hour, day},
		{"", 90 * day, 6 * time.Hour, day},
	} {
		from := now.Add(-tc.d)
		path := customOverviewURL(from, now)
		if tc.preset != "" {
			path = "/api/ui/overview?window=" + tc.preset
		}
		var ov api.Overview
		decodeEndpoint(t, get(path), &ov)
		if !ov.ChartEnd.Equal(now) || ov.ChartStepS != int(tc.runners/time.Second) ||
			(tc.preset == "" && (ov.Range == nil || ov.Range.StepS != ov.ChartStepS)) ||
			(len(ov.QueueTrend) > 0) != (tc.d >= 14*day) {
			t.Fatalf("%s: end %v step %d range %+v trend %d", path, ov.ChartEnd, ov.ChartStepS, ov.Range, len(ov.QueueTrend))
		}
		check := func(step time.Duration, n int, at func(int) time.Time) {
			t.Helper()
			// Only one second of expired samples in the 7d + 1s case.
			next := from
			for i := range n {
				if !at(i).Equal(next) || !next.Before(now) {
					t.Fatalf("%s %v bucket %d: %v, want %v before end", path, step, i, at(i), next)
				}
				if tc.d >= 14*day {
					next = next.Truncate(step)
				}
				next = next.Add(step)
			}
			if next.Before(now) || n > 361 {
				t.Fatalf("%s %v: %d buckets through %v", path, step, n, next)
			}
		}
		check(tc.runners, len(ov.Timeseries), func(i int) time.Time { return ov.Timeseries[i].T })
		check(tc.queue, len(ov.QueueTimes), func(i int) time.Time { return ov.QueueTimes[i].T })
	}
}

func chartJob(t *testing.T, st *store.Store, id int, repo, ranOn string, created, start, end time.Time) {
	t.Helper()
	group := ""
	if ranOn == api.RanOnHosted {
		group = "GitHub Actions"
	}
	if _, err := st.DB.Exec(`INSERT INTO jobs(id,run_id,repo,name,status,conclusion,created_at,started_at,completed_at,ran_on,runner_name,runner_group_name)
		VALUES (?,1,?,'test','completed','success',?,?,?,?,'build-1-a',?)`,
		id, repo, created.Unix(), start.Unix(), end.Unix(), ranOn, group); err != nil {
		t.Fatal(err)
	}
}

func TestOverviewChartHistory(t *testing.T) {
	s := jobTestServer(t, false)
	st := s.Store
	connectGitHub(t, st)
	now := s.Now().Add(5 * time.Minute)
	s.Now = func() time.Time { return now }
	cut := now.Add(15*time.Minute - store.SampleRetention) // 16:20 UTC at read time
	h := cut.Truncate(3 * time.Hour)                       // 15:00 UTC
	old := h.Add(-48 * time.Hour)
	if _, err := st.DB.Exec(`INSERT INTO machines(id,display_name,os,created_at,revoked_at)
		VALUES ('build-1','Build','linux',0,NULL),('build-2','Retired','linux',0,?)`, now.Unix()); err != nil {
		t.Fatal(err)
	}
	// The first and last hours of an old link are clipped. Their
	// readings cannot be used even when they fell inside the selection.
	from, to := old.Add(-25*time.Minute), old.Add(95*time.Minute)
	for _, at := range []time.Time{from, to.Add(-time.Second)} {
		overviewSample(t, st, "build-1", at, 99, 99, 99)
	}
	overviewSample(t, st, "build-1", old.Add(time.Minute), 0, 0, 90)
	overviewSample(t, st, "build-1", h.Add(time.Minute), 1, 1, 80)
	overviewSample(t, st, "build-1", cut.Add(-time.Second), 3, 2, 70)
	overviewSample(t, st, "build-1", cut.Add(5*time.Second), 4, 0, 60)
	for _, at := range []time.Time{h.Add(time.Minute), cut.Add(5 * time.Second)} {
		overviewSample(t, st, "build-2", at, 99, 99, 99)
	}
	for _, q := range []store.QueueSample{
		{T: from, Waiting: 99}, {T: old.Add(time.Hour - time.Second)}, {T: to.Add(-time.Second), Waiting: 99},
		{T: h.Add(time.Minute), Waiting: 5, IdleCantTake: 2}, {T: cut.Add(-time.Second), Waiting: 7},
		{T: cut, Waiting: 2, OldestWaitS: new(int64(65)), IdleCantTake: 3},
	} {
		if err := st.AddQueueSample(t.Context(), q, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Janitor(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	// Cleanup stopped at 16:05. The 16:19:59 readings have since
	// expired but are still in the raw tables.
	now = now.Add(15 * time.Minute)
	chartJob(t, st, 1, "acme/web", "hosted", from.Add(-time.Minute), from, from.Add(15*time.Minute))
	chartJob(t, st, 2, "acme/web", "hosted", old, to.Add(-30*time.Minute), to.Add(time.Hour))
	chartJob(t, st, 3, "acme/web", "fleet", old, to.Add(-time.Second), to)
	chartJob(t, st, 4, "acme/web", "fleet", old, to, to.Add(time.Minute))
	request := jobEndpointRequests(t, s)
	get := func(path string) api.Overview {
		t.Helper()
		var ov api.Overview
		decodeEndpoint(t, request(path), &ov)
		return ov
	}
	// An archived 30 s reading, a pending 30 s reading and 5 s of
	// retained data share a bucket.
	// Use the highest simultaneous count on either side of the cutoff.
	wide := get("/api/ui/overview?window=30d")
	p := wide.Timeseries[len(wide.Timeseries)-57]
	if !p.T.Equal(h) || deref(p.OnlineRunners) != 140.0/65 || deref(p.BusyRunners) != 90.0/65 || deref(p.CPUPct) != 60.0 ||
		p.WaitingJobs == nil || *p.WaitingJobs != 7 || deref(p.WaitingOldestS) != 65.0 || p.IdleCantTake == nil || *p.IdleCantTake != 3 ||
		deref(wide.UtilizationPct) != 0.0 || !near(wide.CoveragePct, 500/store.SampleRetention.Seconds()) ||
		wide.Timeseries[0].OutsideBusyRunners != nil {
		t.Errorf("mixed hour: online %v busy %v, utilization %v coverage %v", deref(p.OnlineRunners), deref(p.BusyRunners), deref(wide.UtilizationPct), wide.CoveragePct)
	}
	// A single full hour also sees both parts, without importing data
	// from the adjacent hour. Zooming into its raw tail drops the peak.
	at := cut.Truncate(time.Hour)
	mixed := get(customOverviewURL(at, at.Add(time.Hour)))
	if len(mixed.Timeseries) != 1 || deref(mixed.Timeseries[0].BusyRunners) != 60.0/35 ||
		mixed.Timeseries[0].WaitingJobs == nil || *mixed.Timeseries[0].WaitingJobs != 7 {
		t.Errorf("cutoff hour: %+v", mixed.Timeseries)
	}
	tail := get(customOverviewURL(cut, cut.Add(time.Minute)))
	if tail.ChartStepS != 10 || deref(tail.Timeseries[0].BusyRunners) != 0.0 ||
		tail.Timeseries[0].WaitingJobs == nil || *tail.Timeseries[0].WaitingJobs != 2 {
		t.Fatalf("raw tail: %+v", tail.Timeseries)
	}
	if _, err := st.Janitor(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if !sameJSON(t, wide.Timeseries, get("/api/ui/overview?window=30d").Timeseries) ||
		!sameJSON(t, mixed.Timeseries, get(customOverviewURL(at, at.Add(time.Hour))).Timeseries) {
		t.Error("cleanup changed the cutoff bucket")
	}
	ov := get(customOverviewURL(from, to))
	if ov.Range.SampleFrom != nil || ov.UtilizationPct != nil || ov.CoveragePct != 0 || ov.ChartStepS != 3600 ||
		len(ov.Timeseries) != 3 || len(ov.QueueTimes) != 13 || !ov.QueueTimes[0].T.Equal(from) ||
		!ov.QueueTimes[1].T.Equal(old.Add(-20*time.Minute)) || ov.QueueTimes[12].N != 1 || ov.QueueTimes[12].JobsStarted != 1 {
		t.Fatalf("old link: %+v, %d runner and %d queue buckets", ov.Range, len(ov.Timeseries), len(ov.QueueTimes))
	}
	for i, p := range ov.Timeseries {
		if !p.T.Equal([]time.Time{from, old, old.Add(time.Hour)}[i]) || p.JobsStarted != []int{1, 0, 2}[i] ||
			deref(p.OutsideBusyRunners) != []float64{.6, 0, 30.0 / 35}[i] || p.CPUPct != nil {
			t.Fatalf("clipped bucket %d: %+v outside %v", i, p, deref(p.OutsideBusyRunners))
		}
		if i == 1 {
			if deref(p.OnlineRunners) != 0.0 || deref(p.BusyRunners) != 0.0 || p.WaitingJobs == nil || *p.WaitingJobs != 0 {
				t.Fatal("lost measured zeros")
			}
		} else if p.OnlineRunners != nil || p.BusyRunners != nil || p.WaitingJobs != nil || p.IdleCantTake != nil || p.WaitingOldestS != nil {
			t.Fatalf("used part of an archived hour: %+v", p)
		}
	}
	narrow := get(customOverviewURL(old.Add(time.Second), old.Add(time.Hour)))
	if narrow.ChartStepS != 60 || len(narrow.Timeseries) != 60 {
		t.Fatalf("partial hour: %+v", narrow.Range)
	}
	for _, p := range narrow.Timeseries {
		if p.BusyRunners != nil || p.WaitingJobs != nil {
			t.Fatal("subdivided an hourly reading")
		}
	}
	// Reopen the same bounds after even the archive has expired, with
	// its stale rows still on disk pending cleanup.
	now = now.Add(store.OverviewRetention)
	expired, err := s.computeOverviewScoped(t.Context(), newOverviewWindow("custom", from, to, now), runnerFilter{})
	if err != nil {
		t.Fatal(err)
	}
	ov.Timeseries[1].OnlineRunners, ov.Timeseries[1].BusyRunners = nil, nil
	ov.Timeseries[1].WaitingJobs, ov.Timeseries[1].WaitingOldestS, ov.Timeseries[1].IdleCantTake = nil, nil, nil
	if !sameJSON(t, expired.Timeseries, ov.Timeseries) || !sameJSON(t, expired.QueueTimes, ov.QueueTimes) {
		t.Fatal("old link lost jobs or kept expired telemetry")
	}
}

func TestOverviewChartPendingHistory(t *testing.T) {
	s := jobTestServer(t, false)
	st, now := s.Store, s.Now()
	h := now.Add(-store.SampleRetention - 2*time.Hour)
	if _, err := st.DB.Exec(`INSERT INTO machines(id,display_name,os,created_at) VALUES ('build-1','Build','linux',0)`); err != nil {
		t.Fatal(err)
	}
	// The preceding hour sets the gap but contributes no counts. The
	// two readings weigh 15 s and 20 s (25 s less a 5 s drain).
	overviewSample(t, st, "build-1", h.Add(-5*time.Second), 99, 99, 99)
	overviewSample(t, st, "build-1", h.Add(10*time.Second), 2, 1, 80)
	overviewSample(t, st, "build-1", h.Add(35*time.Second), 9, 8, 90)
	if _, err := st.DB.Exec(`INSERT INTO drains(machine_id,rev,requested_at,until,ended_at)
		VALUES ('build-1',1,?,'manual',?)`, h.Unix()+10, h.Unix()+15); err != nil {
		t.Fatal(err)
	}
	for _, q := range []store.QueueSample{
		{T: h.Add(10 * time.Second), Waiting: 2, OldestWaitS: new(int64(60))},
		{T: h.Add(time.Hour - time.Second), Waiting: 7, IdleCantTake: 3},
	} {
		if err := st.AddQueueSample(t.Context(), q, nil); err != nil {
			t.Fatal(err)
		}
	}
	check := func(stage string) {
		t.Helper()
		ov, err := s.computeOverviewScoped(t.Context(), newOverviewWindow("custom", h, h.Add(2*time.Hour), now), runnerFilter{})
		if err != nil {
			t.Fatal(err)
		}
		p, gap := ov.Timeseries[0], ov.Timeseries[1]
		raw, _ := json.Marshal(p)
		t.Logf("%s: %s", stage, raw)
		if deref(p.OnlineRunners) != 6.0 || deref(p.BusyRunners) != 5.0 ||
			p.WaitingJobs == nil || *p.WaitingJobs != 7 || deref(p.WaitingOldestS) != 60.0 || p.IdleCantTake == nil || *p.IdleCantTake != 3 {
			t.Errorf("%s: lost measured runner weights or queue peaks", stage)
		}
		if p.CPUPct != nil || ov.UtilizationPct != nil || ov.CoveragePct != 0 || ov.Range.SampleFrom != nil ||
			gap.OnlineRunners != nil || gap.WaitingJobs != nil {
			t.Errorf("%s: extended raw metrics or filled an empty hour", stage)
		}
	}
	check("before cleanup")
	if _, err := st.Janitor(t.Context(), h.Add(store.SampleRetention+20*time.Second)); err != nil {
		t.Fatal(err)
	}
	check("partly archived")
	if _, err := st.Janitor(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	check("after cleanup")
}

func TestOverviewChartFilters(t *testing.T) {
	f := newWaitingFixture(t)
	e := f.e
	from := e.now().UTC().Truncate(time.Hour).Add(-10 * 24 * time.Hour)
	at := from.Add(10 * time.Second)
	overviewSample(t, e.st, f.build1.MachineID, at, 8, 6, 10)
	overviewSample(t, e.st, f.build1.MachineID, at.Add(10*time.Second), 1, 0, 10)
	overviewSample(t, e.st, f.mac.MachineID, at, 3, 1, 10)
	overviewSample(t, e.st, f.build2.MachineID, at, 1, 1, 10)
	chartJob(t, e.st, 301, "acme/web", "fleet", from, at, at.Add(time.Minute))
	chartJob(t, e.st, 302, "acme/api", "fleet", from, at, at.Add(time.Minute))
	if err := e.st.AddQueueSample(t.Context(), store.QueueSample{T: at, Waiting: 7, IdleCantTake: 3},
		map[string]store.QueueSample{"acme/web": {Waiting: 2, OldestWaitS: new(int64(45))}, "acme/api": {Waiting: 5}}); err != nil {
		t.Fatal(err)
	}
	get := func(filter string) api.Overview {
		t.Helper()
		path := customOverviewURL(from, from.Add(time.Hour)) + "&repos=acme/web&" + filter
		return decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", path, nil))
	}
	pending := get("runner_labels=linux")
	if _, err := e.st.Janitor(t.Context(), e.now()); err != nil {
		t.Fatal(err)
	}
	// Only build-1 serves this repo on Linux. Clip (8,6) to (2,2)
	// before averaging it with (1,0).
	scoped := get("runner_labels=linux")
	if !sameJSON(t, pending.Timeseries, scoped.Timeseries) {
		t.Error("cleanup changed the filtered chart")
	}
	p := scoped.Timeseries[0]
	if len(scoped.Timeseries) != 1 || deref(p.OnlineRunners) != 1.5 || deref(p.BusyRunners) != 1.0 || p.IdleCantTake != nil ||
		p.WaitingJobs == nil || *p.WaitingJobs != 2 || deref(p.WaitingOldestS) != 45.0 || p.JobsStarted != 1 ||
		scoped.QueueTimes[0].N != 1 || scoped.QueueTimes[0].JobsStarted != 1 || scoped.Jobs.QueueJobs != 1 {
		t.Fatalf("scoped: %+v, queue %+v", p, scoped.QueueTimes[0])
	}
	missing := get("runner_groups=acme:1")
	p = missing.Timeseries[0]
	if missing.RunnerScope == nil || missing.RunnerScope.Scoped || deref(p.OnlineRunners) != 8.5 || deref(p.BusyRunners) != 5.0 ||
		p.IdleCantTake == nil || *p.IdleCantTake != 3 || p.WaitingJobs == nil || *p.WaitingJobs != 2 {
		t.Fatalf("missing inventory: %+v, %+v", missing.RunnerScope, p)
	}
}

func TestOverviewQueueBuckets(t *testing.T) {
	s := jobTestServer(t, false)
	now := s.Now()
	from := now.Add(-time.Hour)
	// End waits exactly on each boundary. Include both attributed and
	// unattributed rows. The three measured waits are all zero.
	counts := []int{0, 2, 3, 19, 20, 99, 100}
	for i, n := range counts {
		at := from.Add(time.Duration(i) * 5 * time.Minute).Unix()
		if _, err := s.Store.DB.Exec(`WITH RECURSIVE seq(k) AS (VALUES(0) UNION ALL SELECT k+1 FROM seq WHERE k+1<?)
			INSERT INTO jobs(id,run_id,repo,name,status,conclusion,created_at,started_at,completed_at,ran_on,runner_name,machine_id)
			SELECT ?+k,1,'acme/web','test','completed','success',? - CASE WHEN ?=3 THEN 0 ELSE k END,?,?,'fleet','build-1-a',
			CASE k%3 WHEN 0 THEN 'build-1' WHEN 1 THEN 'build-2' END FROM seq WHERE k<?`,
			n, 1000+i*100, at, n, at, at+1, n); err != nil {
			t.Fatal(err)
		}
	}
	// Starts have no 35-day wait cutoff. Only the preset includes now.
	chartJob(t, s.Store, 1, "acme/web", "fleet", from.Add(-36*24*time.Hour), from, from.Add(time.Minute))
	chartJob(t, s.Store, 2, "acme/web", "fleet", now.Add(-time.Minute), now, now.Add(time.Minute))
	if err := s.Store.AddQueueSample(t.Context(), store.QueueSample{T: now, Waiting: 4}, nil); err != nil {
		t.Fatal(err)
	}
	// A skipped job and a copied start in the same range count nowhere.
	if _, err := s.Store.DB.Exec(`INSERT INTO jobs(id,run_id,run_attempt,repo,name,status,conclusion,created_at,started_at,ran_on,runner_name)
		VALUES (5,2,1,'acme/web','test','completed','skipped',?,?,'fleet','build-1-a'),
		       (6,2,2,'acme/web','test','completed','success',?,?,'fleet','build-1-a')`,
		from.Unix(), from.Unix(), from.Unix()+1, from.Unix()); err != nil {
		t.Fatal(err)
	}
	get := jobEndpointRequests(t, s)
	var preset, custom api.Overview
	decodeEndpoint(t, get("/api/ui/overview?window=1h"), &preset)
	decodeEndpoint(t, get(customOverviewURL(from, now)), &custom)
	last := preset.Timeseries[len(preset.Timeseries)-1]
	excluded := custom.Timeseries[len(custom.Timeseries)-1]
	if last.JobsStarted != 1 || last.WaitingJobs == nil || *last.WaitingJobs != 4 || excluded.JobsStarted != 0 || excluded.WaitingJobs != nil {
		t.Fatalf("endpoint: preset %+v, custom %+v", last, excluded)
	}
	for _, ov := range []api.Overview{preset, custom} {
		total := 0
		for i, p := range ov.QueueTimes {
			n, starts := 0, 0
			if i < len(counts) {
				n, starts = counts[i], counts[i]
			}
			if i == 0 {
				starts++
			}
			if i == 11 && ov.Range == nil {
				n, starts = 1, 1
			}
			if p.N != n || p.JobsStarted != starts || (p.P50S != nil) != (n >= 3) ||
				(p.P95S != nil) != (n >= 20) || (p.P99S != nil) != (n >= 100) {
				t.Fatalf("%s bucket %d: %+v", ov.Window, i, p)
			}
			total += p.N
		}
		q := ov.QueueTimes
		if len(q) != 12 || total != ov.Jobs.QueueJobs || deref(q[2].P50S) != 0.0 ||
			!near(*q[4].P95S, 18.05) || !near(*q[6].P99S, 98.01) {
			t.Fatalf("%s: %d bucket waits, %d tile waits, %+v", ov.Window, total, ov.Jobs.QueueJobs, q)
		}
	}
	// An old custom range ends at midnight. Neither the daily trend
	// nor the new queue series can include the following day's starts.
	end := now.Truncate(24 * time.Hour)
	start := end.Add(-14 * 24 * time.Hour)
	chartJob(t, s.Store, 3, "acme/web", "fleet", start.Add(-time.Minute), start, start.Add(time.Minute))
	chartJob(t, s.Store, 4, "acme/web", "fleet", end.Add(-time.Minute), end, end.Add(time.Minute))
	var old api.Overview
	decodeEndpoint(t, get(customOverviewURL(start, end)), &old)
	if len(old.QueueTrend) != 14 || old.QueueTrend[13].Partial || old.QueueTrend[0].JobsStarted != 1 ||
		old.QueueTrend[0].N != 1 || old.Jobs.QueueJobs != 1 || old.QueueTimes[0].N != 1 || old.QueueTimes[0].JobsStarted != 1 {
		t.Fatalf("fixed range trend: %+v, %d waits", old.QueueTrend, old.Jobs.QueueJobs)
	}
}
