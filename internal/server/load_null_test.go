package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// Windows has no load average: its agent sends "load1": null (and load5,
// load15), SPEC.md §3.3. Null is stored as NULL and read back as null in
// every view (machine list, machine detail and its series, the Overview,
// MCP get_machine), never as 0, while a Unix agent's numbers are unchanged.
func TestNullLoadEndToEnd(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	win, lin := e.mustEnroll(), e.mustEnroll()
	now := e.now().Truncate(time.Second)
	beat := func(er api.EnrollResponse, h api.Host, load *float64) {
		t.Helper()
		var samples []api.Sample
		for i := 5; i >= 0; i-- {
			sm := sampleAt(now.Add(-time.Duration(i)*10*time.Second), intp(1), intp(0))
			sm.Load1, sm.Load5, sm.Load15 = load, load, load
			samples = append(samples, sm)
		}
		if code, out := e.heartbeat(er.AgentToken, api.Heartbeat{SentAt: now, Host: h, Samples: samples, RunnersOK: true}); code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", code, out)
		}
	}
	wh := testHost("win-1")
	wh.OS = "windows"
	beat(win, wh, nil)
	beat(lin, testHost("build-1"), new(float64(1.5)))

	// On the wire: an explicit null, so an older server decodes it as 0.
	if b, _ := json.Marshal(api.Sample{}); !bytes.Contains(b, []byte(`"load1":null,"load5":null,"load15":null`)) {
		t.Fatalf("sample JSON: %s", b)
	}

	// Store: NULL, not 0.
	var nulls, zeros int
	if err := e.st.DB.QueryRow(`SELECT COUNT(*) FILTER (WHERE load1 IS NULL AND load5 IS NULL AND load15 IS NULL),
		COUNT(*) FILTER (WHERE load1 = 0) FROM samples WHERE machine_id = ?`, win.MachineID).Scan(&nulls, &zeros); err != nil {
		t.Fatal(err)
	}
	if nulls != 6 || zeros != 0 {
		t.Fatalf("stored: %d null, %d zero", nulls, zeros)
	}
	if l, _ := e.st.LatestSample(context.Background(), win.MachineID); l == nil || l.Load1 != nil || l.Load5 != nil || l.Load15 != nil || l.CPUPct != 50 {
		t.Fatalf("latest: %+v", l)
	}

	e.login()
	// Machine list: the Windows row's latest sample says null; the Linux
	// row keeps its numbers.
	list := decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil))
	byID := map[string]api.Machine{}
	for _, m := range list.Items {
		byID[m.ID] = m
	}
	if m := byID[win.MachineID]; m.Latest == nil || m.Latest.Load1 != nil || m.Latest.Load5 != nil || m.Host.OS != "windows" {
		t.Fatalf("windows row: %+v", m.Latest)
	}
	if m := byID[lin.MachineID]; m.Latest == nil || m.Latest.Load5 == nil || *m.Latest.Load5 != 1.5 {
		t.Fatalf("linux row: %+v", m.Latest)
	}

	// Machine detail: latest and every series bucket null.
	raw := e.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+win.MachineID+"?window=1h", nil)
	d := decode[api.MachineDetail](t, raw)
	if len(d.Series) == 0 {
		t.Fatal("no series")
	}
	for _, p := range d.Series {
		if p.Load1 != nil || p.CPUPct != 50 {
			t.Fatalf("series point: %+v", p)
		}
	}
	if !bytes.Contains(raw, []byte(`"load1":null`)) {
		t.Fatalf("detail JSON has no null load: %.300s", raw)
	}
	ld := decode[api.MachineDetail](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+lin.MachineID+"?window=1h", nil))
	if p := ld.Series[len(ld.Series)-1]; p.Load1 == nil || *p.Load1 != 1.5 {
		t.Fatalf("linux series: %+v", p)
	}

	// The Overview still answers, its machine pressure unaffected.
	ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	if ov.Machines.Total != 2 {
		t.Fatalf("overview machines: %+v", ov.Machines)
	}

	// MCP get_machine: load1 absent on the Windows machine's points (the
	// output schema no longer requires it), present on the Linux one's.
	_, tok := e.apiToken("load")
	for _, c := range []struct {
		name, id string
		want     bool
	}{{"windows", win.MachineID, false}, {"linux", lin.MachineID, true}} {
		got := e.mcpCall(tok, "get_machine", map[string]any{"machine": c.id, "window": "1h"})
		series := got["series"].([]any)
		if len(series) == 0 {
			t.Fatalf("%s: no series", c.name)
		}
		for _, p := range series {
			if _, has := p.(map[string]any)["load1"]; has != c.want {
				t.Fatalf("%s: series point %v, load1 present %t, want %t", c.name, p, has, c.want)
			}
		}
	}
}
