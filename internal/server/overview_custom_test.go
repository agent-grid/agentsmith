package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func customOverviewURL(from, to time.Time) string {
	return "/api/ui/overview?from=" + from.UTC().Format(time.RFC3339) + "&to=" + to.UTC().Format(time.RFC3339)
}

func TestOverviewCustomBounds(t *testing.T) {
	s := jobTestServer(t, false)
	now := s.Now().Truncate(time.Second)
	s.Now = func() time.Time { return now.Add(500 * time.Millisecond) }
	get := jobEndpointRequests(t, s)
	from := now.Add(-time.Minute).Format(time.RFC3339)
	to := now.Format(time.RFC3339)
	pair := "from=" + from + "&to=" + to
	for _, query := range []string{
		"from=" + from, "to=" + to, "from=&to=", "from&to=" + to, "window=custom",
		pair + "&window=1h", "window=&" + pair, pair + "&from=" + from, pair + "&to=" + to,
		"from=0000-12-31T23:59:45Z&to=0001-01-01T00:00:01Z",
		"from=%zz&to=%zz", "from=2026-02-30T00:00:00Z&to=" + to,
		"from=2026-01-02&to=" + to, "from=" + from[:19] + "&to=" + to,
		"from=" + from[:19] + ".000Z&to=" + to, "from=" + from + "&to=" + to[:19] + ".1Z",
		"from=" + from[:19] + "%2B01:00&to=" + to, "from=" + to + "&to=" + from,
		"from=" + to + "&to=" + to, "from=" + now.Add(-9*time.Second).Format(time.RFC3339) + "&to=" + to,
		"from=" + now.Add(-90*24*time.Hour-time.Second).Format(time.RFC3339) + "&to=" + to,
		"from=" + from + "&to=" + now.Add(time.Second).Format(time.RFC3339),
	} {
		res := get("/api/ui/overview?" + query)
		var body api.ErrorResponse
		if res.Code != http.StatusBadRequest || json.Unmarshal(res.Body.Bytes(), &body) != nil || body.Error.Code != "bad_request" {
			t.Errorf("%s: HTTP %d, error %q", query, res.Code, body.Error.Code)
		}
	}
	for _, tc := range []struct{ seconds, step int }{
		{10, 10}, {1800, 10}, {1801, 60}, {14400, 60}, {14401, 300}, {86400, 300},
		{86401, 900}, {259200, 900}, {259201, 1800}, {604800, 1800},
	} {
		start := now.Add(-time.Duration(tc.seconds) * time.Second)
		var ov api.Overview
		decodeEndpoint(t, get(customOverviewURL(start, now)), &ov)
		r := ov.Range
		if ov.Window != "custom" || ov.SampleWindow != "custom" || r == nil || !r.From.Equal(start) || !r.To.Equal(now) ||
			r.SampleFrom == nil || !r.SampleFrom.Equal(start) || r.StepS != tc.step || len(ov.QueueTrend) != 0 ||
			len(ov.Timeseries) != (tc.seconds+tc.step-1)/tc.step || slices.Contains(ov.Windows, "custom") {
			t.Fatalf("%ds: range %+v, %d points", tc.seconds, r, len(ov.Timeseries))
		}
		for i, p := range ov.Timeseries {
			if !p.T.Equal(start.Add(time.Duration(i*tc.step)*time.Second)) || p.BusyRunners != nil || p.WaitingJobs != nil || p.OutsideBusyRunners != nil {
				t.Fatalf("%ds bucket %d: %+v", tc.seconds, i, p)
			}
		}
	}
	res := get("/api/ui/overview")
	var preset api.Overview
	decodeEndpoint(t, res, &preset)
	if bytes.Contains(res.Body.Bytes(), []byte(`"range":`)) || preset.Window != "24h" || preset.SampleWindow != "24h" || len(preset.Timeseries) != 288 {
		t.Fatal("default preset changed")
	}
}

func TestOverviewCustomJobs(t *testing.T) {
	f := newWaitingFixture(t)
	e := f.e
	from := e.now().Add(-40 * time.Minute)
	to := from.Add(25 * time.Second)
	linux := `["self-hosted","linux"]`
	f.usageBeat(t, f.addMeasured(t, 301, linux, 40, 2, 100), f.addMeasured(t, 302, linux, 39, 8, 800))
	// The first job was created at from and ran from +5 to +30. Its
	// complete duration and usage belong to the selected population.
	job := func(id int, repo, ranOn, runner, group string, created, start, end int64) {
		t.Helper()
		if _, err := e.st.DB.Exec(`INSERT INTO jobs(id,run_id,repo,name,status,conclusion,created_at,started_at,completed_at,
			ran_on,runner_name,runner_group_name,labels_json) VALUES (?,?,?,'test','completed','success',?,?,?,?,?,?,?)`,
			id, id, repo, from.Unix()+created, from.Unix()+start, from.Unix()+end, ranOn, runner, group, linux); err != nil {
			t.Fatal(err)
		}
	}
	job(310, "acme/web", "fleet", "build-1-a", "", -40, 0, 5)
	job(311, "acme/web", "fleet", "build-1-a", "", -45, 25, 35)
	job(312, "acme/web", "fleet", "build-1-a", "", 25, 25, 45)
	job(313, "acme/web", "hosted", "runner-1", "GitHub Actions", 2, 10, 19)
	job(314, "acme/web", "other", "blacksmith-1", "", 9, 22, 82)
	job(315, "acme/web", "hosted", "runner-2", "GitHub Actions", -10, -8, 3)
	job(316, "acme/web", "hosted", "runner-3", "GitHub Actions", 24, 24, 25)
	job(317, "acme/api", "fleet", "build-2-a", "", 1, 2, 3)
	job(318, "acme/api", "hosted", "runner-4", "GitHub Actions", 1, 2, 30)
	for i, end := range []int64{24, 25} {
		if _, err := e.st.DB.Exec(`INSERT INTO jobs(id,run_id,repo,name,status,conclusion,created_at,completed_at,labels_json)
			VALUES (?,1,'acme/web','test','completed','cancelled',?,?,?)`, 320+i, from.Unix()-55, from.Unix()+end, linux); err != nil {
			t.Fatal(err)
		}
	}
	get := func(path string) api.Overview {
		t.Helper()
		return decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", path+"&repos=acme/web&runner_labels=linux", nil))
	}
	ov := get(customOverviewURL(from, to))
	if len(ov.QueueTimes) != 1 || ov.QueueTimes[0].N != 3 || ov.QueueTimes[0].JobsStarted != 2 || deref(ov.QueueTimes[0].P50S) != 40.0 {
		t.Fatalf("waits (including cancellation) and fleet starts: %+v", ov.QueueTimes)
	}
	j := ov.Jobs
	if j.Count != 1 || deref(j.SuccessPct) != 100.0 || j.DurationJobs != 1 || deref(j.DurationMeanS) != 25.0 || !near(j.Minutes, 25.0/60) ||
		j.QueueJobs != 3 || j.CancelledWaiting.Count != 1 || deref(j.QueueP50S) != 40.0 || deref(j.QueueMeanS) != (5.0+40+79)/3 {
		t.Fatalf("created jobs and waits ending in the selection: %+v", j)
	}
	if ov.RunnerMinutes != (api.RunnerMinutes{Fleet: 25.0 / 60, Outside: 70.0 / 60, Total: 95.0 / 60}) ||
		!near(ov.HostedMinutes, 10.0/60) || ov.OtherMinutes != 1 || len(ov.Providers) != 2 ||
		ov.Providers[0].Provider != api.ProviderGitHub || ov.Providers[0].Jobs != 2 || !near(ov.Providers[0].Minutes, 10.0/60) ||
		ov.Providers[1].Provider != api.ProviderBlacksmith || ov.Providers[1].Minutes != 1 {
		t.Fatalf("minutes %+v, providers %+v", ov.RunnerMinutes, ov.Providers)
	}
	if len(ov.Recent) != 4 || ov.Recent[0].ID != 314 || ov.Recent[1].ID != 301 || ov.Recent[1].Usage == nil ||
		ov.Recent[1].Usage.AvgCores != 2 || ov.Recent[2].ID != 316 || ov.Recent[3].ID != 313 {
		t.Fatalf("recent jobs: %+v", ov.Recent)
	}
	if len(ov.Capability) != 2 || ov.Capability[0].Waiting != 3 || ov.Capability[1].Jobs != 1 ||
		ov.Capability[1].Usage == nil || ov.Capability[1].Usage.N != 1 || ov.Capability[1].Usage.AvgCoresP50 != 2 {
		t.Fatalf("label history and current waits: %+v", ov.Capability)
	}
	// At +22 a job starts and keeps running beyond to. It contributes
	// 3 of the final 5 seconds, and another job adds 1 of those seconds.
	if len(ov.Timeseries) != 3 {
		t.Fatalf("got %d points", len(ov.Timeseries))
	}
	for i, p := range ov.Timeseries {
		if p.JobsStarted != []int{2, 1, 2}[i] || deref(p.OutsideBusyRunners) != []float64{.3, .9, .8}[i] {
			t.Errorf("bucket %d: %d starts, %v outside", i, p.JobsStarted, deref(p.OutsideBusyRunners))
		}
	}
	current := get("/api/ui/overview?window=1h")
	if ov.Live.Waiting != 3 || len(ov.Running) == 0 || ov.Runners.Online != 2 || !sameJSON(t, ov.Live, current.Live) ||
		!sameJSON(t, ov.Running, current.Running) || !sameJSON(t, ov.Waiting, current.Waiting) || !sameJSON(t, ov.GitHub, current.GitHub) ||
		!sameJSON(t, ov.MachineAlerts, current.MachineAlerts) || ov.Machines != current.Machines || ov.Runners != current.Runners {
		t.Fatal("custom range changed the live view")
	}
}

func overviewSample(t *testing.T, st *store.Store, machine string, at time.Time, online, busy, cpu int) {
	t.Helper()
	if _, err := st.DB.Exec(`INSERT INTO samples(machine_id,t,cpu_pct,mem_used,swap_used,disk_total,disk_used,runners_online,runners_busy)
		VALUES (?,?,?,0,0,0,0,?,?)`, machine, at.Unix(), cpu, online, busy); err != nil {
		t.Fatal(err)
	}
}

func TestOverviewCustomSamplesScoped(t *testing.T) {
	f := newWaitingFixture(t)
	e := f.e
	from := e.now().Add(-2 * time.Hour)
	at := func(s int) time.Time { return from.Add(time.Duration(s) * time.Second) }
	// Two Linux runners of acme/web. The selection excludes the Mac and
	// acme/api. The end sample and its queue reading must stay out too.
	id := f.build1.MachineID
	overviewSample(t, e.st, id, at(-1), 9, 9, 90)
	overviewSample(t, e.st, id, at(5), 3, 1, 10)
	overviewSample(t, e.st, id, at(15), 2, 0, 20)
	overviewSample(t, e.st, id, at(21), 4, 4, 30)
	overviewSample(t, e.st, id, at(25), 1, 0, 90)
	overviewSample(t, e.st, f.mac.MachineID, at(5), 2, 2, 90)
	overviewSample(t, e.st, f.build2.MachineID, at(5), 1, 1, 90)
	if _, err := e.st.DB.Exec(`INSERT INTO drains(machine_id,rev,requested_at,until,ended_at)
		VALUES (?,1,?,'manual',?)`, id, at(5).Unix(), at(15).Unix()); err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct{ second, count int }{{-3, 2}, {10, 0}, {23, 4}, {25, 99}} {
		fleet := store.QueueSample{T: at(q.second), Waiting: q.count + 3, IdleCantTake: 1}
		repo := store.QueueSample{Waiting: q.count, OldestWaitS: new(int64(q.count * 5))}
		if err := e.st.AddQueueSample(t.Context(), fleet, map[string]store.QueueSample{"acme/web": repo}); err != nil {
			t.Fatal(err)
		}
	}
	path := customOverviewURL(from, at(25)) + "&repos=acme/web&runner_labels=linux"
	ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", path, nil))
	// 5 + 6 observed seconds outside the drain. 1 of 2 busy for the
	// first 5 seconds, 2 of 2 for the last 6.
	if ov.RunnerScope == nil || !ov.RunnerScope.Scoped || ov.Runners.Online != 2 || len(ov.Timeseries) != 3 ||
		ov.UtilizationPct == nil || !near(*ov.UtilizationPct, 100.0*17/22) || !near(ov.CoveragePct, 100.0*11/15) {
		t.Fatalf("scope %+v, utilization %v, coverage %v", ov.RunnerScope, deref(ov.UtilizationPct), ov.CoveragePct)
	}
	for i, p := range ov.Timeseries {
		n := []int{2, 0, 4}[i]
		if deref(p.BusyRunners) != []any{1.0, nil, 2.0}[i] || deref(p.OnlineRunners) != []any{2.0, nil, 2.0}[i] ||
			deref(p.CPUPct) != float64((i+1)*10) || p.WaitingJobs == nil || *p.WaitingJobs != n ||
			deref(p.WaitingOldestS) != float64(n*5) || p.IdleCantTake != nil {
			t.Errorf("bucket %d: busy %v online %v cpu %v waiting %v oldest %v", i, deref(p.BusyRunners),
				deref(p.OnlineRunners), deref(p.CPUPct), p.WaitingJobs, deref(p.WaitingOldestS))
		}
	}
}

func TestOverviewCustomExpiry(t *testing.T) {
	s := jobTestServer(t, false)
	connectGitHub(t, s.Store)
	now := s.Now().UTC().Truncate(time.Second)
	cut := now.Add(-store.SampleRetention)
	from, to := cut.Add(-31*time.Minute), cut.Add(15*time.Second)
	if _, err := s.Store.DB.Exec(`INSERT INTO machines(id,display_name,os,created_at,last_seen_at)
		VALUES ('build-1','Build','linux',?,?)`, from.Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	// Leave expired rows on disk as they can be between janitor runs.
	overviewSample(t, s.Store, "build-1", cut.Add(-time.Second), 2, 2, 99)
	overviewSample(t, s.Store, "build-1", cut.Add(6*time.Second), 2, 0, 20)
	if err := s.Store.AddQueueSample(t.Context(), store.QueueSample{T: cut.Add(-time.Second), Waiting: 88}, nil); err != nil {
		t.Fatal(err)
	}
	// An expired fleet job stays in the tiles. One outside job was
	// created before from and another inside the expired portion. Both
	// run through the retained tail and must count exactly once.
	for i, job := range []struct {
		ranOn string
		start time.Time
		end   time.Time
	}{
		{"fleet", from, from.Add(time.Minute)},
		{"hosted", from.Add(-time.Minute), to.Add(time.Minute)},
		{"hosted", from.Add(time.Minute), to.Add(time.Minute)},
		{"fleet", to.Add(-time.Second), to},
	} {
		group := ""
		if job.ranOn == api.RanOnHosted {
			group = "GitHub Actions"
		}
		if _, err := s.Store.DB.Exec(`INSERT INTO jobs(id,run_id,repo,name,status,conclusion,created_at,started_at,completed_at,ran_on,runner_name,runner_group_name)
			VALUES (?,1,'acme/web','test','completed','success',?,?,?,?,'runner-1',?)`,
			i+1, job.start.Unix(), job.start.Unix(), job.end.Unix(), job.ranOn, group); err != nil {
			t.Fatal(err)
		}
	}
	s.Now = func() time.Time { return now.Add(750 * time.Millisecond) }
	get := jobEndpointRequests(t, s)
	path := customOverviewURL(from, to)
	var partial api.Overview
	decodeEndpoint(t, get(path), &partial)
	r := partial.Range
	if r == nil || r.SampleFrom == nil || !r.SampleFrom.Equal(cut) || !r.From.Equal(from) || !r.To.Equal(to) ||
		r.StepS != 60 || len(partial.Timeseries) != 32 || partial.Jobs.Count != 2 || partial.Jobs.QueueJobs != 2 ||
		len(partial.Recent) != 3 || deref(partial.UtilizationPct) != 0.0 || partial.CoveragePct != 40 {
		t.Fatalf("partial: range %+v, %d points, %d jobs, %d waits, %d recent, utilization %v, coverage %v", r,
			len(partial.Timeseries), partial.Jobs.Count, partial.Jobs.QueueJobs, len(partial.Recent), deref(partial.UtilizationPct), partial.CoveragePct)
	}
	for i, p := range partial.Timeseries[:31] {
		if !p.T.Equal(from.Add(time.Duration(i)*time.Minute)) || p.CPUPct != nil || p.BusyRunners != nil || p.OnlineRunners != nil ||
			p.WaitingJobs != nil || p.WaitingOldestS != nil || p.IdleCantTake != nil {
			t.Fatalf("expired raw readings in bucket %d: %+v", i, p)
		}
	}
	p := partial.Timeseries[31]
	if !p.T.Equal(cut) || p.WaitingJobs != nil || p.WaitingOldestS != nil || p.IdleCantTake != nil ||
		deref(p.CPUPct) != 20.0 || deref(p.BusyRunners) != 0.0 || deref(p.OutsideBusyRunners) != 2.0 || p.JobsStarted != 1 {
		t.Fatalf("retained bucket %+v, outside %v", p, deref(p.OutsideBusyRunners))
	}
	// Same link, now exactly at expiry. Only the last raw readings
	// disappear. The jobs and their results are intact.
	now = now.Add(15 * time.Second)
	res := get(path)
	var expired api.Overview
	decodeEndpoint(t, res, &expired)
	if expired.Range == nil || expired.Range.SampleFrom != nil || !bytes.Contains(res.Body.Bytes(), []byte(`"sample_from":null`)) ||
		!expired.Range.From.Equal(from) || !expired.Range.To.Equal(to) || expired.Range.StepS != 60 ||
		len(expired.Timeseries) != 32 || expired.UtilizationPct != nil || expired.CoveragePct != 0 ||
		!sameJSON(t, expired.QueueTimes, partial.QueueTimes) ||
		!sameJSON(t, expired.Jobs, partial.Jobs) || !sameJSON(t, expired.Recent, partial.Recent) ||
		!sameJSON(t, expired.Capability, partial.Capability) || !sameJSON(t, expired.Providers, partial.Providers) ||
		expired.RunnerMinutes != partial.RunnerMinutes {
		t.Fatalf("expired range %+v, %d points, %d jobs", expired.Range, len(expired.Timeseries), expired.Jobs.Count)
	}
	partial.Timeseries[31].CPUPct, partial.Timeseries[31].BusyRunners, partial.Timeseries[31].OnlineRunners = nil, nil, nil
	if !sameJSON(t, expired.Timeseries, partial.Timeseries) {
		t.Fatal("expiry changed the chart beyond removing raw readings")
	}
}
