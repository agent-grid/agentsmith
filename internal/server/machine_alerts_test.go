package server

import (
	"net/http"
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
