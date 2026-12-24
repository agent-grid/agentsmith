package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// #188: memory pressure is sustained, not one spike: at least 3 samples
// spanning 10 minutes, all at ≥ 90% memory with ≥ 1 GiB swap.
func TestMemPressureRun(t *testing.T) {
	const total = 16 << 30
	at := func(min int, mem, swap uint64) store.UtilSample {
		return store.UtilSample{T: int64(1_800_000_000 + min*60), MemUsed: mem, SwapUsed: swap}
	}
	full, calm := uint64(15<<30), uint64(8<<30)
	cases := []struct {
		name string
		s    []store.UtilSample
		want bool
	}{
		{"one spike", []store.UtilSample{at(0, calm, 0), at(1, full, 2<<30)}, false},
		{"9 minutes", []store.UtilSample{at(0, full, 2<<30), at(5, full, 2<<30), at(9, full, 2<<30)}, false},
		{"10 minutes, 3 samples", []store.UtilSample{at(0, full, 2<<30), at(5, full, 2<<30), at(10, full, 2<<30)}, true},
		{"full but no swap", []store.UtilSample{at(0, full, 0), at(5, full, 0), at(10, full, 0)}, false},
		{"broken run", []store.UtilSample{at(0, full, 2<<30), at(5, calm, 2<<30), at(10, full, 2<<30)}, false},
	}
	for _, c := range cases {
		if _, _, got := memPressureRun(total, c.s); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// Stalls and the pressure level win over swap in use, which stays after a
// shortage; samples without either keep the old rule, also within one run.
func TestMemPressureEvidence(t *testing.T) {
	const total = 16 << 30
	run := func(step, n int, of func(i int) store.UtilSample) (out []store.UtilSample) {
		for i := range n {
			s := of(i)
			s.T = int64(1_800_000_000 + i*step)
			out = append(out, s)
		}
		return out
	}
	swapped := store.UtilSample{MemUsed: 15 << 30, SwapUsed: 35 << 30}
	stall := func(v float64) store.UtilSample { s := swapped; s.MemStallPct = &v; return s }
	level := func(v int) store.UtilSample { s := swapped; s.MemLevel = &v; return s }
	for name, c := range map[string]struct {
		s    []store.UtilSample
		want bool
	}{
		"old swap, no stalls":     {run(10, 90, func(int) store.UtilSample { return stall(0) }), false},
		"old swap, normal level":  {run(10, 90, func(int) store.UtilSample { return level(1) }), false},
		"stalls":                  {run(10, 90, func(int) store.UtilSample { return stall(12) }), true},
		"stalls, no swap in use":  {run(10, 90, func(int) store.UtilSample { return store.UtilSample{MemStallPct: new(12.0)} }), true},
		"stalls with quiet ticks": {run(10, 90, func(i int) store.UtilSample { return stall(float64(i%3) * 15) }), true},
		"stalls below 10%":        {run(10, 90, func(int) store.UtilSample { return stall(9.9) }), false},
		"one minute of stalls": {run(10, 90, func(i int) store.UtilSample {
			if i >= 84 {
				return stall(80)
			}
			return stall(0)
		}), false},
		"high level":     {run(10, 90, func(int) store.UtilSample { return level(2) }), true},
		"critical level": {run(10, 90, func(int) store.UtilSample { return level(4) }), true},
		"updated agent, still short": {run(10, 90, func(i int) store.UtilSample {
			if i < 45 {
				return swapped
			}
			return level(2)
		}), true},
		"updated agent, never short": {run(10, 90, func(i int) store.UtilSample {
			if i < 85 {
				return swapped
			}
			return level(1)
		}), false},
	} {
		if _, _, got := memPressureRun(total, c.s); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// A sample without stalls, as the first after an agent start, says nothing: it
// neither ends nor extends a run, also as the latest, and never starts one.
func TestMemPressureUnknownSample(t *testing.T) {
	const total, start = 16 << 30, 1_800_000_000
	// n samples 10 s apart with this stall share, but for the one at blank.
	run := func(n, blank int, stall float64) (out []store.UtilSample) {
		for i := range n {
			s := store.UtilSample{T: int64(start + i*10), MemUsed: 8 << 30, MemStallPct: &stall}
			if i == blank {
				s.MemStallPct = nil
			}
			out = append(out, s)
		}
		return out
	}
	for name, c := range map[string]struct{ blank, last int }{"middle": {45, 89}, "latest": {89, 88}} {
		since, last, ok := memPressureRun(total, run(90, c.blank, 40))
		if !ok || !since.Equal(store.Time(start)) || last != c.last {
			t.Errorf("%s: since %v, last %d, sustained %v", name, since, last, ok)
		}
	}
	// 9m50s of stalls and a blank sample are not 10 minutes.
	if _, _, ok := memPressureRun(total, run(61, 60, 40)); ok {
		t.Error("a blank sample extended the run")
	}
	// Nor does old swap turn a blank sample into a shortage.
	calm := run(90, 89, 0)
	calm[89].MemUsed, calm[89].SwapUsed = 15<<30, 35<<30
	if e, known := memEvidenceAt(calm, 89); known {
		t.Errorf("blank sample judged: %+v", e)
	}
	// An agent put back to an older version: the old rule, after 10 minutes.
	old := run(200, -1, 0)
	for i := range old {
		old[i].MemUsed, old[i].SwapUsed = 15<<30, 35<<30
		if i > 20 {
			old[i].MemStallPct = nil
		}
	}
	if since, _, ok := memPressureRun(total, old); !ok || !since.Equal(store.Time(start+810)) {
		t.Errorf("older agent: since %v, sustained %v", since, ok)
	}
	if _, _, ok := memPressureRun(total, nil); ok {
		t.Error("no samples")
	}
}

// The alert says what it rests on, on the Overview and in MCP, and needs no
// memory total for it.
func TestMemPressureAlertEvidence(t *testing.T) {
	for name, c := range map[string]struct {
		p    *api.Pressure
		want string
	}{
		"linux": {&api.Pressure{MemSomePct: new(23.0)}, "tasks waited for it 23% of the last minute"},
		"macos": {&api.Pressure{MemLevel: new(4)}, "macOS reports critical memory pressure"},
	} {
		e := newTestEnv(t)
		e.freeze()
		m := e.mustEnroll()
		e.login()
		now := e.now()
		h := testHost("build-1")
		h.MemTotal = 0
		var samples []api.Sample
		for i := range 4 {
			samples = append(samples, api.Sample{T: now.Add(-time.Duration(3-i) * 5 * time.Minute), DiskTotal: 100, DiskUsed: 1, Pressure: c.p})
		}
		if code, out := e.heartbeat(m.AgentToken, api.Heartbeat{SentAt: now, Host: h, RunnersOK: true, Samples: samples}); code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", code, out)
		}
		ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
		if len(ov.MachineAlerts) != 1 {
			t.Fatalf("%s: %+v", name, ov.MachineAlerts)
		}
		a := ov.MachineAlerts[0]
		if a.Kind != api.AlertMemoryPressure || a.MemPct != nil || (a.MemStallPct == nil) != (c.p.MemSomePct == nil) || (a.MemLevel == nil) != (c.p.MemLevel == nil) {
			t.Errorf("%s: %+v", name, a)
		}
		if it := mcpMachineAlert(a, 0, now); !strings.Contains(it.Summary, c.want) {
			t.Errorf("%s: %q", name, it.Summary)
		}
	}
}

// jobs_slow: p50 over 2× the machine's own baseline, at least 10 jobs on
// each side; from job records only.
func TestSlowJobs(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	job := func(ago time.Duration, dur float64) store.JobRecord {
		var r store.JobRecord
		r.Status, r.CreatedAt, r.DurationS = "completed", now.Add(-ago), &dur
		return r
	}
	mk := func(recent, base int, rd, bd float64) []store.JobRecord {
		var out []store.JobRecord
		for i := range recent {
			out = append(out, job(time.Duration(i+1)*time.Minute, rd))
		}
		for i := range base {
			out = append(out, job(slowWindow+time.Duration(i+1)*time.Hour, bd))
		}
		return out
	}
	if p, b, _, _, ok := slowJobs(mk(10, 10, 900, 300), now); !ok || *p != 900 || *b != 300 {
		t.Fatalf("3x: %v %v %v", p, b, ok)
	}
	if _, _, n, _, ok := slowJobs(mk(9, 10, 900, 300), now); ok || n != 9 {
		t.Fatal("9 recent jobs must not be enough")
	}
	if _, _, _, nb, ok := slowJobs(mk(10, 9, 900, 300), now); ok || nb != 9 {
		t.Fatal("9 baseline jobs must not be enough")
	}
}

// End to end: a disk-full, swapping machine and one whose jobs got 3×
// slower show on the Overview, Machines and MCP with the same severity.
func TestMachineAlerts(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	e.watch("acme/web")
	mac, slow := e.mustEnroll(), e.mustEnroll()
	e.login()
	now := e.now()
	h := testHost("mac-1")
	h.MemTotal = 16 << 30
	var samples []api.Sample
	for i := range 4 {
		// 75 minutes of pressure up to a fresh sample now.
		samples = append(samples, api.Sample{T: now.Add(-time.Duration(75-i*25) * time.Minute), MemUsed: 16<<30 - 100<<20, SwapUsed: 35 << 30,
			DiskTotal: 500 << 30, DiskUsed: 480 << 30})
	}
	if code, out := e.heartbeat(mac.AgentToken, api.Heartbeat{SentAt: now, Host: h, RunnersOK: true, Samples: samples}); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	if code, out := e.heartbeat(slow.AgentToken, api.Heartbeat{SentAt: now, Host: testHost("build-1"), RunnersOK: true,
		Samples: []api.Sample{sampleAt(now.Add(-time.Minute), intp(0), intp(0))}}); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	id := 900
	addJob := func(ago time.Duration, dur int) {
		created := now.Add(-ago)
		if _, err := e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, conclusion, created_at, started_at, completed_at, machine_id, ran_on, runner_name, labels_json)
			VALUES (?, 1, 'acme/web', 'CI', 'test', 'completed', 'success', ?, ?, ?, ?, 'fleet', 'runner-1', '["self-hosted"]')`,
			id, created.Unix(), created.Unix(), created.Add(time.Duration(dur)*time.Second).Unix(), slow.MachineID); err != nil {
			t.Fatal(err)
		}
		id++
	}
	for i := range 12 {
		addJob(time.Duration(i+1)*20*time.Minute, 900)
		addJob(slowWindow+time.Duration(i+1)*6*time.Hour, 300)
	}

	ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	got := map[string]string{}
	for _, a := range ov.MachineAlerts {
		got[a.MachineID+":"+a.Kind] = a.Severity
	}
	want := map[string]string{
		mac.MachineID + ":disk_full":       "critical", // 96%
		mac.MachineID + ":memory_pressure": "critical", // 60 min and more
		slow.MachineID + ":jobs_slow":      "warning",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %q, want %q (all %v)", k, got[k], v, got)
		}
	}
	if len(got) != len(want) {
		t.Errorf("alerts: %v", got)
	}
	for _, a := range ov.MachineAlerts {
		if a.Kind == api.AlertJobsSlow && (a.Factor == nil || *a.Factor != 3 || a.Jobs != 12 || a.BaselineJobs != 12) {
			t.Errorf("jobs_slow: %+v", a)
		}
	}

	ms := decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil))
	for _, m := range ms.Items {
		if m.ID == mac.MachineID && len(m.Alerts) != 2 {
			t.Errorf("mac-1 alerts: %+v", m.Alerts)
		}
	}

	att, err := e.srv.attention(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	sev := map[string]string{}
	for _, it := range att.Items {
		sev[it.ID] = it.Severity
	}
	if sev[mcp.KindMemoryPressure+":"+mac.MachineID] != mcp.SeverityCritical || sev[mcp.KindDiskFull+":"+mac.MachineID] != mcp.SeverityCritical ||
		sev[mcp.KindJobsSlow+":"+slow.MachineID] != mcp.SeverityWarning {
		t.Fatalf("MCP: %v", sev)
	}
}

// Slot 2 on #204: an offline machine keeps no pressure row. Its stale
// readings neither stay "disk 94% full" nor count memory pressure up; only
// machine_offline remains, in MCP too.
func TestMachineAlertsOffline(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	mac := e.mustEnroll()
	e.login()
	now := e.now()
	h := testHost("mac-1")
	h.MemTotal = 16 << 30
	var samples []api.Sample
	for i := range 4 {
		samples = append(samples, api.Sample{T: now.Add(-time.Duration(30-i*10) * time.Minute), MemUsed: 16<<30 - 100<<20, SwapUsed: 35 << 30,
			DiskTotal: 500 << 30, DiskUsed: 470 << 30})
	}
	if code, out := e.heartbeat(mac.AgentToken, api.Heartbeat{SentAt: now, Host: h, RunnersOK: true, Samples: samples}); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	alerts, _, err := e.srv.machineAlerts(t.Context(), now)
	if err != nil || len(alerts) != 2 {
		t.Fatalf("online: %+v %v", alerts, err)
	}
	for _, a := range alerts {
		if a.Hint == "" || a.LastAt == nil {
			t.Errorf("%s: hint %q last %v", a.Kind, a.Hint, a.LastAt)
		}
		if a.Kind == api.AlertDiskFull && (a.DiskFree == nil || *a.DiskFree != 30<<30) {
			t.Errorf("disk free: %v", a.DiskFree)
		}
		if a.Kind == api.AlertMemoryPressure && a.Severity != "warning" {
			t.Errorf("30 min of pressure is a warning: %s", a.Severity)
		}
	}

	// Three hours later, silent: no pressure rows, only offline.
	e.advance(3 * time.Hour)
	later := e.now()
	alerts, _, err = e.srv.machineAlerts(t.Context(), later)
	if err != nil || len(alerts) != 0 {
		t.Fatalf("offline machine kept pressure rows: %+v %v", alerts, err)
	}
	att, err := e.srv.attention(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range att.Items {
		if it.Kind == mcp.KindDiskFull || it.Kind == mcp.KindMemoryPressure {
			t.Fatalf("MCP kept %s for an offline machine", it.ID)
		}
	}
}
