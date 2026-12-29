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
	"github.com/agent-grid/agentsmith/internal/store"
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
	calm := api.Sample{CPUPct: 5, Load1: new(float64(0.5)), MemUsed: 6 << 30, DiskTotal: 500 << 30, DiskUsed: 100 << 30}
	full := api.Sample{CPUPct: 90, Load1: new(float64(3)), MemUsed: 16<<30 - 100<<20, SwapUsed: 35 << 30, DiskTotal: 500 << 30, DiskUsed: 470 << 30}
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

// End to end: the machine of the saturated fixture has old swap in use, but
// says it is not short of memory (#657).
func TestWaitingWhyOldSwapIsNoShortage(t *testing.T) {
	f := newSaturatedFixture(t)
	if _, err := f.e.st.DB.Exec(`UPDATE samples SET mem_level = 1 WHERE machine_id = ?`, f.mac.MachineID); err != nil {
		t.Fatal(err)
	}
	ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	if m := ov.Waiting.Groups[0].Matching[0]; !slices.Equal(m.Pressure, []string{api.PressureDisk}) || m.SwapUsed == nil || *m.SwapUsed != 35<<30 {
		t.Errorf("matching machine: %+v", m)
	}
}

// The machine's memory is judged by the last sample that says something, if it is
// under 2 minutes old, like the alert's; one without evidence says nothing for 10
// minutes after one that had it (#769). The fixture's own sample, 5 s old, is
// memory full with swap in use.
func TestWaitingMemoryGoesByRecentSamples(t *testing.T) {
	for name, c := range map[string]struct {
		level int           // of an earlier sample
		ago   time.Duration // before the fixture's
		want  bool
	}{
		"short a minute ago":        {api.MemLevelWarn, time.Minute, true},
		"short just in time":        {api.MemLevelWarn, 114 * time.Second, true},
		"short 2 minutes ago":       {api.MemLevelWarn, 115 * time.Second, false},
		"calm 10 minutes before it": {1, 10 * time.Minute, false},
		"calm longer ago":           {1, 10*time.Minute + time.Second, true},
	} {
		f := newSaturatedFixture(t)
		if _, err := f.e.st.DB.Exec(`INSERT INTO samples(machine_id,t,cpu_pct,mem_used,swap_used,disk_total,disk_used,mem_level) VALUES (?,?,1,1,0,0,0,?)`,
			f.mac.MachineID, f.e.now().Add(-5*time.Second-c.ago).Unix(), c.level); err != nil {
			t.Fatal(err)
		}
		ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
		if m := ov.Waiting.Groups[0].Matching[0]; slices.Contains(m.Pressure, api.PressureMemory) != c.want {
			t.Errorf("%s: pressure %v, want memory %v", name, m.Pressure, c.want)
		}
	}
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
		reason, os, arch, scope, missing, lacks, reserved string
		n                                                 int
	}
	var got []row
	for _, it := range g.Idle {
		got = append(got, row{it.Reason, it.OS, it.Arch, it.Scope, join(it.Missing), join(it.Lacks), it.ReservedLabel, it.Runners})
	}
	want := []row{
		{"other_repo", "Linux", "ARM64", "acme/api", "", "macOS,mac-ci", "", 4},
		{"missing_labels", "macOS", "ARM64", "", "mac-ci", "", "", 2},
		{"release_only", "macOS", "ARM64", "", "", "mac-ci", "acme-release", 2},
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
		len(item.Evidence.Matching) != 1 || item.Evidence.Matching[0].MachineID != f.mac.MachineID || len(item.Evidence.Idle) != 3 ||
		!slices.Equal(item.Evidence.Idle[0].Lacks, []string{"macOS", "mac-ci"}) || item.Evidence.Idle[1].Lacks != nil {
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
	calm := api.Sample{T: now, CPUPct: 50, Load1: new(float64(2)), MemUsed: 8 << 30, DiskTotal: 500 << 30, DiskUsed: 100 << 30}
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

// utilOf is samples as store.UtilSamples reads them, 10 s apart from a minute
// before utilNow.
var utilNow = store.Time(1_800_000_060)

func utilOf(samples ...api.Sample) (out []store.UtilSample) {
	for i, s := range samples {
		u := store.UtilSample{T: int64(1_800_000_000 + i*10), MemUsed: s.MemUsed, SwapUsed: s.SwapUsed}
		if s.Pressure != nil {
			u.MemStallPct, u.MemLevel = s.Pressure.MemSomePct, s.Pressure.MemLevel
		}
		out = append(out, u)
	}
	return out
}

// A waiting job's machine is judged like the alert's samples: over the last
// minute, and past a sample that says nothing (#657).
func TestWaitingMemoryUsesTheAlertsEvidence(t *testing.T) {
	stall := func(pct float64) api.Sample { return api.Sample{Pressure: &api.Pressure{MemSomePct: &pct}} }
	blank := api.Sample{MemUsed: 95 << 30, SwapUsed: 35 << 30}
	for name, c := range map[string]struct {
		samples []api.Sample
		want    bool
	}{
		"one quiet sample in a bad minute": {[]api.Sample{stall(40), stall(40), stall(0)}, true},
		"one spike in a calm minute":       {[]api.Sample{stall(0), stall(0), stall(0), stall(0), stall(20)}, false},
		"blank after calm":                 {[]api.Sample{stall(0), blank}, false},
		"blank after stalls":               {[]api.Sample{stall(40), {}}, true},
		"never any evidence":               {[]api.Sample{blank, blank}, true},
		"no samples":                       {nil, false},
	} {
		if got := memShort(100<<30, utilOf(c.samples...), utilNow); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// Pressure at its boundaries (SPEC.md §7 "Waiting jobs"): disk at 90%,
// memory by its evidence (#657), 5-minute load above 100% of the cores
// (a busy machine at 70–100% is not saturated; the 1-minute load is not read).
func TestMachinePressureBoundaries(t *testing.T) {
	h := api.Host{Cores: 10, MemTotal: 100 << 30}
	cases := []struct {
		name string
		s    api.Sample
		want []string
	}{
		{"calm", api.Sample{DiskTotal: 100, DiskUsed: 89, MemUsed: 89 << 30, SwapUsed: 2 << 30, Load5: new(float64(7))}, []string{}},
		{"busy, not overloaded", api.Sample{Load1: new(float64(25)), Load5: new(float64(9.5))}, []string{}},
		{"load at exactly the cores", api.Sample{Load5: new(float64(10))}, []string{}},
		{"disk at 90%", api.Sample{DiskTotal: 100, DiskUsed: 90}, []string{api.PressureDisk}},
		{"memory full, little swap", api.Sample{MemUsed: 95 << 30, SwapUsed: 1<<30 - 1}, []string{}},
		{"memory full and swapping", api.Sample{MemUsed: 90 << 30, SwapUsed: 1 << 30}, []string{api.PressureMemory}},
		// Better evidence wins over swap in use, which stays after a shortage.
		{"stalls at 10%, no swap", api.Sample{MemUsed: 50 << 30, Pressure: &api.Pressure{MemSomePct: new(10.0)}}, []string{api.PressureMemory}},
		{"old swap, no stalls", api.Sample{MemUsed: 95 << 30, SwapUsed: 35 << 30, Pressure: &api.Pressure{MemSomePct: new(9.9)}}, []string{}},
		{"high pressure level", api.Sample{MemUsed: 50 << 30, Pressure: &api.Pressure{MemLevel: new(api.MemLevelWarn)}}, []string{api.PressureMemory}},
		{"old swap, normal level", api.Sample{MemUsed: 95 << 30, SwapUsed: 35 << 30, Pressure: &api.Pressure{MemLevel: new(1)}}, []string{}},
		{"5-minute load above the cores", api.Sample{Load5: new(float64(10.1))}, []string{api.PressureLoad}},
		// Windows has no load average: null is never read as overloaded,
		// even with a 1-minute value beside it.
		{"no load average", api.Sample{Load1: nil, Load5: nil, Load15: nil}, []string{}},
		{"no 5-minute load", api.Sample{Load1: new(float64(99))}, []string{}},
	}
	for _, c := range cases {
		if got := machinePressure(h, &c.s, utilOf(c.s), utilNow).codes; !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if got := machinePressure(h, nil, nil, utilNow).codes; len(got) != 0 {
		t.Errorf("no sample: %v", got)
	}
	// Its load_pct stays null, never 0.
	if p := machinePressure(h, &api.Sample{MemUsed: 1 << 30, DiskTotal: 100, DiskUsed: 1}, nil, utilNow); p.load != nil || p.mem == nil || p.disk == nil {
		t.Errorf("no load average: load %v, mem %v, disk %v", p.load, p.mem, p.disk)
	}
}

// Security review of #195: a waiting group that would run on a release-only
// runner is flagged (reserved on its matching entry, reserved_possible for
// an org runner), with counts and cause unchanged; an OS or arch word the
// agent made up reads as "".
func TestWaitingWhyReservedMatchAndUnknownOS(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	e.watch("acme/web", "acme/api")
	rel, org, odd, lnx := e.mustEnroll(), e.mustEnroll(), e.mustEnroll(), e.mustEnroll()
	e.login()
	now := e.now()
	beat := func(er api.EnrollResponse, goos, arch string, runners ...api.RunnerState) {
		t.Helper()
		h := testHost("build-1")
		h.OS, h.Arch = goos, arch
		if code, out := e.heartbeat(er.AgentToken, api.Heartbeat{SentAt: now, Host: h, RunnersOK: true, Runners: runners}); code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", code, out)
		}
	}
	beat(rel, "darwin", "arm64", api.RunnerState{RootHash: "1a0000000000", Name: "release-2-r", Scope: "acme/web", Managed: true, Listener: true, Labels: []string{"mac-release"}})
	beat(org, "darwin", "arm64", api.RunnerState{RootHash: "2a0000000000", Name: "org-r", Scope: "acme", Managed: true, Listener: true, Labels: []string{"acme-release"}})
	beat(lnx, "linux", "amd64", api.RunnerState{RootHash: "4a0000000000", Name: "lnx-r", Scope: "acme/web", Managed: true, Listener: true})
	beat(odd, "plan9", "mips", api.RunnerState{RootHash: "3a0000000000", Name: "odd-r", Scope: "acme/api", Managed: true, Listener: true})
	if _, err := e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, labels_json, synced_at)
		VALUES (601, 1, 'acme/web', 'CI', 'test', 'queued', ?, '["self-hosted","macOS"]', ?)`, now.Add(-15*time.Minute).Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	status, _ := e.st.JobGitHubStatus(t.Context())
	status.Configured, status.LastSuccessAt = true, &now
	if err := e.st.PutState(t.Context(), "github_status", status); err != nil {
		t.Fatal(err)
	}
	ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	g := ov.Waiting.Groups[0]
	if g.Eligible != 1 || g.Possible != 1 || g.Cause != api.WaitingIdleMatch {
		t.Fatalf("counts and cause must not change: %+v", g)
	}
	if len(g.Matching) != 1 || g.Matching[0].Reserved != 1 || !slices.Equal(g.Matching[0].ReservedLabels, []string{"mac-release"}) {
		t.Fatalf("matching reserved flag: %+v", g.Matching)
	}
	if len(g.ReservedPossible) != 1 || g.ReservedPossible[0].MachineID != org.MachineID || !slices.Equal(g.ReservedPossible[0].Labels, []string{"acme-release"}) {
		t.Fatalf("reserved_possible: %+v", g.ReservedPossible)
	}
	// Slot 2: a Linux runner for the repo is another platform, not a
	// missing label; no label would fix it.
	if k := slices.IndexFunc(g.Idle, func(x api.WaitingIdle) bool { return x.Reason == "wrong_platform" }); k < 0 ||
		g.Idle[k].OS != "Linux" || g.Idle[k].Arch != "X64" || len(g.Idle[k].Missing) != 0 ||
		slices.ContainsFunc(g.Idle, func(x api.WaitingIdle) bool { return x.Reason == "missing_labels" }) {
		t.Fatalf("platform mismatch: %+v", g.Idle)
	}
	i := slices.IndexFunc(g.Idle, func(x api.WaitingIdle) bool { return x.Reason == "other_repo" })
	if i < 0 || g.Idle[i].OS != "" || g.Idle[i].Arch != "" {
		t.Fatalf("unknown host words must read as empty: %+v", g.Idle)
	}

	att, err := e.srv.attention(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range att.Items {
		if it.Kind != mcp.KindQueueRising || it.Evidence.WaitS == nil {
			continue
		}
		ev := it.Evidence
		j := slices.IndexFunc(ev.Idle, func(x mcp.WaitIdle) bool { return x.Reason == "other_repo" })
		if len(ev.Matching) != 1 || ev.Matching[0].Reserved != 1 || len(ev.ReservedPossible) != 1 || j < 0 || ev.Idle[j].OS != "" || ev.Idle[j].Arch != "" {
			raw, _ := json.Marshal(ev)
			t.Fatalf("MCP evidence: %s", raw)
		}
		return
	}
	t.Fatal("no queue item")
}
