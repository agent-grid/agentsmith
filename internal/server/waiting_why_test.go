package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
)

// #187: seven jobs on acme/web wait 49 minutes for [self-hosted, macOS,
// mac-ci]. The two runners that match are busy on mac-1, whose disk is 94%
// full and which swaps. Idle beside them: four Linux ARM64 runners for
// acme/api, two acme/web macOS runners without mac-ci, two release-only.
type saturatedFixture struct {
	e                     *testEnv
	mac, arm, laptop, rel api.EnrollResponse
}

func newSaturatedFixture(t *testing.T) *saturatedFixture {
	t.Helper()
	e := newTestEnv(t)
	e.freeze()
	e.watch("acme/web", "acme/api")
	f := &saturatedFixture{e: e, mac: e.mustEnroll(), arm: e.mustEnroll(), laptop: e.mustEnroll(), rel: e.mustEnroll()}
	e.login()
	now := e.now()
	beat := func(er api.EnrollResponse, name, goos, arch string, sample api.Sample, runners ...api.RunnerState) {
		t.Helper()
		if _, err := e.st.DB.Exec(`UPDATE machines SET display_name = ? WHERE id = ?`, name, er.MachineID); err != nil {
			t.Fatal(err)
		}
		h := testHost(name)
		h.OS, h.Arch, h.Cores, h.MemTotal = goos, arch, 8, 16<<30
		sample.T = now.Add(-5 * time.Second)
		if code, out := e.heartbeat(er.AgentToken, api.Heartbeat{SentAt: now, Host: h, RunnersOK: true, Runners: runners, Samples: []api.Sample{sample}}); code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", code, out)
		}
	}
	calm := api.Sample{CPUPct: 5, Load1: 0.5, MemUsed: 6 << 30, DiskTotal: 500 << 30, DiskUsed: 100 << 30}
	full := api.Sample{CPUPct: 90, Load1: 3, MemUsed: 16<<30 - 100<<20, SwapUsed: 35 << 30, DiskTotal: 500 << 30, DiskUsed: 470 << 30}
	rs := func(prefix, scope string, n int, busy bool, labels ...string) []api.RunnerState {
		var out []api.RunnerState
		for i := range n {
			out = append(out, api.RunnerState{RootHash: fmt.Sprintf("%x%011x", prefix[0]%16, i), Name: prefix + "-" + string(rune('a'+i)),
				Scope: scope, Managed: true, Listener: true, Busy: busy, Labels: labels})
		}
		return out
	}
	beat(f.mac, "mac-1", "darwin", "arm64", full, rs("a", "acme/web", 2, true, "mac-ci")...)
	beat(f.arm, "build-1", "linux", "arm64", calm, rs("b", "acme/api", 4, false)...)
	beat(f.laptop, "laptop-1", "darwin", "arm64", calm, rs("c", "acme/web", 2, false)...)
	beat(f.rel, "release-1", "darwin", "arm64", calm, rs("d", "acme/web", 2, false, "acme-release")...)
	for i := range 7 {
		if _, err := e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, labels_json, synced_at)
			VALUES (?, 1, 'acme/web', 'CI', 'test', 'queued', ?, '["self-hosted","macOS","mac-ci"]', ?)`,
			500+i, now.Add(-time.Duration(49-i)*time.Minute).Unix(), now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	status, err := e.st.JobGitHubStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	status.Configured, status.LastSuccessAt = true, &now
	if err := e.st.PutState(t.Context(), "github_status", status); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestWaitingWhySaturated(t *testing.T) {
	f := newSaturatedFixture(t)
	ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	if len(ov.Waiting.Groups) != 1 {
		t.Fatalf("groups: %+v", ov.Waiting.Groups)
	}
	g := ov.Waiting.Groups[0]
	if g.Ask == nil || g.Ask.OS != "macOS" || g.Ask.Arch != "" || !slices.Equal(g.Ask.Labels, []string{"mac-ci"}) {
		t.Fatalf("ask: %+v", g.Ask)
	}
	if g.Cause != api.WaitingSaturated {
		t.Fatalf("cause %q, want saturated", g.Cause)
	}
	if len(g.Matching) != 1 {
		t.Fatalf("matching: %+v", g.Matching)
	}
	m := g.Matching[0]
	if m.MachineID != f.mac.MachineID || m.Machine != "mac-1" || m.Runners != 2 || m.Busy != 2 ||
		!slices.Equal(m.Pressure, []string{api.PressureDisk, api.PressureMemory}) || m.DiskPct == nil || *m.DiskPct < 93 || *m.DiskPct > 95 {
		t.Fatalf("matching machine: %+v", m)
	}
	type row struct {
		reason, os, arch, scope, missing, reserved string
		n                                          int
	}
	var got []row
	for _, it := range g.Idle {
		got = append(got, row{it.Reason, it.OS, it.Arch, it.Scope, join(it.Missing), it.ReservedLabel, it.Runners})
	}
	want := []row{
		{"other_repo", "Linux", "ARM64", "acme/api", "", "", 4},
		{"missing_labels", "macOS", "ARM64", "", "mac-ci", "", 2},
		{"release_only", "macOS", "ARM64", "", "", "acme-release", 2},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("idle:\n got %+v\nwant %+v", got, want)
	}

	// Machines rows tell the same story.
	ms := decode[api.List[api.Machine]](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil))
	byID := map[string]api.Machine{}
	for _, m := range ms.Items {
		byID[m.ID] = m
	}
	if w := byID[f.mac.MachineID].Waiting; w == nil || w.MatchRunners != 2 || w.MatchBusy != 2 || !slices.Contains(w.Pressure, api.PressureDisk) {
		t.Fatalf("mac-1 waiting: %+v", w)
	}
	if w := byID[f.arm.MachineID].Waiting; w == nil || w.MatchRunners != 0 || len(w.Idle) != 1 || w.Idle[0].Reason != "other_repo" || w.Idle[0].Runners != 4 {
		t.Fatalf("build-1 waiting: %+v", w)
	}

	// MCP: over 30 minutes is critical, with the same reasons as codes.
	att, err := f.e.srv.attention(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var item *mcp.AttentionItem
	for i := range att.Items {
		if att.Items[i].Kind == mcp.KindQueueRising && att.Items[i].Evidence.WaitS != nil {
			item = &att.Items[i]
		}
	}
	if item == nil || item.Severity != mcp.SeverityCritical || item.Evidence.Cause != "saturated" ||
		len(item.Evidence.Matching) != 1 || item.Evidence.Matching[0].MachineID != f.mac.MachineID || len(item.Evidence.Idle) != 3 {
		raw, _ := json.Marshal(item)
		t.Fatalf("attention item: %s", raw)
	}
}

// A queue whose matching runners are busy on a calm machine is "busy", not
// "saturated"; with none matching it is "no_match".
func TestWaitingWhyBusyAndNoMatch(t *testing.T) {
	f := newSaturatedFixture(t)
	h := testHost("mac-1")
	h.OS, h.Arch, h.Cores, h.MemTotal = "darwin", "arm64", 8, 16<<30
	now := f.e.now()
	calm := api.Sample{T: now, CPUPct: 50, Load1: 2, MemUsed: 8 << 30, DiskTotal: 500 << 30, DiskUsed: 100 << 30}
	runners := []api.RunnerState{
		{RootHash: "aa0000000000", Name: "m-a", Scope: "acme/web", Managed: true, Listener: true, Busy: true, Labels: []string{"mac-ci"}},
		{RootHash: "aa0000000001", Name: "m-b", Scope: "acme/web", Managed: true, Listener: true, Busy: true, Labels: []string{"mac-ci"}},
	}
	if code, out := f.e.heartbeat(f.mac.AgentToken, api.Heartbeat{SentAt: now, Host: h, RunnersOK: true, Runners: runners, Samples: []api.Sample{calm}}); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	if g := ov.Waiting.Groups[0]; g.Cause != api.WaitingBusy || len(g.Matching[0].Pressure) != 0 {
		t.Fatalf("calm: %+v", g)
	}
	if code, out := f.e.heartbeat(f.mac.AgentToken, api.Heartbeat{SentAt: now, Host: h, RunnersOK: true, Runners: []api.RunnerState{}, Samples: []api.Sample{}}); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	ov = decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	if g := ov.Waiting.Groups[0]; g.Cause != api.WaitingNoMatch || len(g.Matching) != 0 {
		t.Fatalf("no runner: %+v", g)
	}
}

func join(l []string) string {
	out := ""
	for i, s := range l {
		if i > 0 {
			out += ","
		}
		out += s
	}
	return out
}

// Pressure at its boundaries (SPEC.md §7 "Waiting jobs"): disk at 90%,
// memory at 90% with 1 GiB of swap, 5-minute load above 100% of the cores
// (a busy machine at 70–100% is not saturated; the 1-minute load is not read).
func TestMachinePressureBoundaries(t *testing.T) {
	h := api.Host{Cores: 10, MemTotal: 100 << 30}
	cases := []struct {
		name string
		s    api.Sample
		want []string
	}{
		{"calm", api.Sample{DiskTotal: 100, DiskUsed: 89, MemUsed: 89 << 30, SwapUsed: 2 << 30, Load5: 7}, []string{}},
		{"busy, not overloaded", api.Sample{Load1: 25, Load5: 9.5}, []string{}},
		{"load at exactly the cores", api.Sample{Load5: 10}, []string{}},
		{"disk at 90%", api.Sample{DiskTotal: 100, DiskUsed: 90}, []string{api.PressureDisk}},
		{"memory full, little swap", api.Sample{MemUsed: 95 << 30, SwapUsed: 1<<30 - 1}, []string{}},
		{"memory full and swapping", api.Sample{MemUsed: 90 << 30, SwapUsed: 1 << 30}, []string{api.PressureMemory}},
		{"5-minute load above the cores", api.Sample{Load5: 10.1}, []string{api.PressureLoad}},
	}
	for _, c := range cases {
		if got := machinePressure(h, &c.s).codes; !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if got := machinePressure(h, nil).codes; len(got) != 0 {
		t.Errorf("no sample: %v", got)
	}
}
