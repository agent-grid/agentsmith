package server

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
)

const gib = uint64(1) << 30

func TestFullestDisk(t *testing.T) {
	d := func(mount string, total, used uint64) api.DiskMount {
		return api.DiskMount{Mount: mount, Total: total, Used: used}
	}
	for _, c := range []struct {
		name  string
		s     *api.Sample
		mount string
		pct   float64
		home  bool
		ok    bool
	}{
		{"no sample", nil, "", 0, false, false},
		{"no reading", &api.Sample{}, "", 0, false, false},
		{"older agent", &api.Sample{DiskTotal: 100, DiskUsed: 40}, "", 40, true, true},
		{"home fullest, readings apart", &api.Sample{DiskTotal: 100, DiskUsed: 51, Disks: []api.DiskMount{d("/", 100, 50), d("/mnt", 200, 20)}}, "/", 50, true, true},
		{"data disk", &api.Sample{DiskTotal: 100, DiskUsed: 50, Disks: []api.DiskMount{d("/", 100, 50), d("/mnt", 200, 190)}}, "/mnt", 95, false, true},
		{"twin disks", &api.Sample{DiskTotal: 100, DiskUsed: 50, Disks: []api.DiskMount{d("/", 100, 50), d("/mnt", 100, 90)}}, "/mnt", 90, false, true},
		{"home not listed", &api.Sample{DiskTotal: 100, DiskUsed: 97, Disks: []api.DiskMount{d("/mnt", 200, 20)}}, "", 97, true, true},
	} {
		got, ok := fullestDisk(c.s)
		if ok != c.ok || got.mount != c.mount || got.pct != c.pct || got.home != c.home {
			t.Errorf("%s: %+v %v", c.name, got, ok)
		}
	}
}

// #510: a full data disk raises the alert, the attention item and the
// pressure code with its mount, though the agent home's volume is half empty.
// A machine with an older agent beside it is unchanged.
func TestDataDiskAndSwapEndToEnd(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	build, old := e.mustEnroll(), e.mustEnroll()
	e.login()
	now := e.now().Truncate(time.Second)
	h := testHost("build-1")
	h.SwapTotal = new(uint64(0))
	var samples []api.Sample
	for i, used := range []uint64{800, 930, 0, 940} { // 30, 20, 10 and 0 minutes ago
		sm := api.Sample{T: now.Add(-time.Duration(30-10*i) * time.Minute), DiskTotal: 100 * gib, DiskUsed: 50 * gib}
		if used > 0 { // one sample whose disk read timed out
			sm.Disks = []api.DiskMount{{Mount: "/", Total: 100 * gib, Used: 50 * gib}, {Mount: "/mnt/data", Total: 1000 * gib, Used: used * gib}}
		}
		samples = append(samples, sm)
	}
	if code, out := e.heartbeat(build.AgentToken, api.Heartbeat{SentAt: now, Host: h, RunnersOK: true, Samples: samples}); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	oldSample := api.Sample{T: now, SwapUsed: 2 * gib, DiskTotal: 100 * gib, DiskUsed: 92 * gib}
	if b, _ := json.Marshal(api.Heartbeat{Host: testHost("build-2"), Samples: []api.Sample{oldSample}}); strings.Contains(string(b), "swap_total") || strings.Contains(string(b), `"disks"`) {
		t.Fatalf("an unset field is on the wire: %s", b)
	}
	if code, out := e.heartbeat(old.AgentToken, api.Heartbeat{SentAt: now, Host: testHost("build-2"), RunnersOK: true, Samples: []api.Sample{oldSample}}); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}

	ms := decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil))
	for _, m := range ms.Items {
		if len(m.Alerts) != 1 || m.Alerts[0].Kind != api.AlertDiskFull {
			t.Fatalf("%s alerts: %+v", m.ID, m.Alerts)
		}
		a := m.Alerts[0]
		if m.ID == old.MachineID {
			if m.Host.SwapTotal != nil || m.Latest.Disks != nil || a.DiskMount != "" || *a.DiskPct != 92 {
				t.Errorf("older agent: %+v %+v %+v", m.Host, m.Latest, a)
			}
			continue
		}
		if m.Host.SwapTotal == nil || *m.Host.SwapTotal != 0 || len(m.Latest.Disks) != 2 || m.Latest.DiskUsed != 50*gib {
			t.Errorf("new agent: %+v %+v", m.Host, m.Latest)
		}
		if a.DiskMount != "/mnt/data" || *a.DiskPct != 94 || *a.DiskFree != 60*gib || a.Severity != "warning" ||
			a.Since == nil || !a.Since.Equal(now.Add(-20*time.Minute)) {
			t.Errorf("alert: %+v since %v", a, a.Since)
		}
		if p := machinePressure(m.Host, m.Latest, nil, m.Latest.T); !slices.Equal(p.codes, []string{api.PressureDisk}) || p.diskMount != "/mnt/data" {
			t.Errorf("pressure: %+v", p)
		}
	}

	att, err := e.srv.attention(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	mounts := map[string]string{}
	for _, it := range att.Items {
		if it.Kind == mcp.KindDiskFull {
			mounts[it.Subject.Machine.ID] = it.Evidence.DiskMount
			if strings.Contains(it.Summary, "/mnt") {
				t.Errorf("agent text in the summary: %s", it.Summary)
			}
		}
	}
	if len(mounts) != 2 || mounts[build.MachineID] != "/mnt/data" || mounts[old.MachineID] != "" {
		t.Errorf("attention: %v", mounts)
	}

	_, tok := e.apiToken("disks")
	got := e.mcpCall(tok, "get_machine", map[string]any{"machine": build.MachineID})
	if v, has := got["host"].(map[string]any)["swap_total"]; !has || v != 0.0 {
		t.Errorf("get_machine swap_total: %v %v", v, has)
	}
	if d, _ := got["disks"].([]any); len(d) != 2 || d[1].(map[string]any)["mount"] != "/mnt/data" {
		t.Errorf("get_machine disks: %v", got["disks"])
	}
	got = e.mcpCall(tok, "get_machine", map[string]any{"machine": old.MachineID})
	if _, has := got["host"].(map[string]any)["swap_total"]; has || got["disks"] != nil {
		t.Errorf("older agent in get_machine: %v %v", got["host"], got["disks"])
	}
}

// A Linux host with swap configured and none of it in use keeps both facts
// on the way to the UI and MCP: 0 of 6 GiB, not no swap.
func TestSwapConfiguredButUnused(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	er := e.mustEnroll()
	e.login()
	h := testHost("build-1")
	h.OS, h.SwapTotal = "linux", new(6*gib)
	if code, out := e.heartbeat(er.AgentToken, api.Heartbeat{SentAt: e.now(), Host: h, RunnersOK: true,
		Samples: []api.Sample{sampleAt(e.now(), intp(0), intp(0))}}); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	m := decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil)).Items[0]
	if m.Host.SwapTotal == nil || *m.Host.SwapTotal != 6*gib || m.Latest == nil || m.Latest.SwapUsed != 0 {
		t.Fatalf("%+v %+v", m.Host, m.Latest)
	}
	_, tok := e.apiToken("swap")
	if v := e.mcpCall(tok, "get_machine", map[string]any{"machine": er.MachineID})["host"].(map[string]any)["swap_total"]; v != float64(6*gib) {
		t.Fatalf("get_machine swap_total: %v", v)
	}
}

func TestSanitizeDisks(t *testing.T) {
	in := []api.DiskMount{{Mount: "/", Total: 10, Used: 99}, {Mount: "/", Total: 5}, {Mount: "", Total: 1}, {Mount: "/zero"},
		{Mount: "/a\x1b[2J", Total: 1}, {Mount: "/" + strings.Repeat("a", api.MaxMountLen), Total: 1}, {Mount: "/big", Total: 1 << 63}}
	got := sanitizeDisks(in)
	if !slices.Equal(got, []api.DiskMount{{Mount: "/", Total: 10, Used: 10}, {Mount: "/big", Total: maxBytes}}) {
		t.Fatalf("%+v", got)
	}
	var many []api.DiskMount
	for i := range 20 {
		many = append(many, api.DiskMount{Mount: "/d" + string(rune('a'+i)), Total: 1})
	}
	if n := len(sanitizeDisks(many)); n != api.MaxDisks {
		t.Fatalf("%d disks", n)
	}
}

// An older server decodes a new heartbeat with its own types, which have
// neither field: everything it knows reads the same. A full queue of full
// disk lists also fits its body limit, with the CPU of each second and, in the
// newest sample as the agent sends it, the most cores.
func TestNewHeartbeatOnOlderServer(t *testing.T) {
	sm := api.Sample{T: time.Unix(100, 0).UTC(), SwapUsed: 3, DiskTotal: 100, DiskUsed: 50}
	for i := range api.MaxDisks {
		sm.Disks = append(sm.Disks, api.DiskMount{Mount: "/" + strings.Repeat(string(rune('a'+i)), api.MaxMountLen-1), Total: 9 << 40, Used: 8 << 40})
	}
	h := testHost("build-1")
	h.SwapTotal = new(4 * gib)
	hb := api.Heartbeat{Host: h}
	for range 60 {
		sm.CPU = &api.CPUStats{Seconds: 10, MaxPct: 99.9, SaturatedPct: 99.9, UserPct: 99.9, SystemPct: 99.9, IOWaitPct: new(99.9), StealPct: new(99.9), RunQueueMax: new(1000)}
		hb.Samples = append(hb.Samples, sm)
	}
	for range api.MaxCores {
		sm.CPU.CoresAvg, sm.CPU.CoresMax = append(sm.CPU.CoresAvg, 100), append(sm.CPU.CoresMax, 100)
	}
	b, err := json.Marshal(hb)
	if err != nil || len(b) > maxHeartbeatBody {
		t.Fatalf("%d bytes, %v", len(b), err)
	}
	var older struct {
		Host struct {
			Hostname string `json:"hostname"`
			MemTotal uint64 `json:"mem_total"`
		} `json:"host"`
		Samples []struct {
			SwapUsed  uint64 `json:"swap_used"`
			DiskTotal uint64 `json:"disk_total"`
			DiskUsed  uint64 `json:"disk_used"`
		} `json:"samples"`
	}
	if err := json.Unmarshal(b, &older); err != nil {
		t.Fatal(err)
	}
	if s := older.Samples[0]; older.Host.Hostname != "build-1" || older.Host.MemTotal != h.MemTotal || s.SwapUsed != 3 || s.DiskTotal != 100 || s.DiskUsed != 50 {
		t.Fatalf("%+v", older)
	}
}
