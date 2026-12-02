package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Round 2 (Claude slot 2): identical unordered version strings are current,
// except the unstamped 0.0.0-dev; and an agent on an older protocol than
// the server is behind when the version strings cannot be ordered.
func TestR2DriftBareSHAAndOlderProtocol(t *testing.T) {
	old := api.Version
	api.Version = "abc1234" // a bare-SHA deploy: VERSION=<sha>
	t.Cleanup(func() { api.Version = old })
	e := newTestEnv(t)
	clock := pinClock(e)
	e.login()
	ctx := context.Background()

	type row struct {
		version  string
		protocol int
		want     string
	}
	rows := []row{
		{"abc1234", api.ProtocolVersion, api.DriftCurrent},      // same SHA: current
		{"def5678", api.ProtocolVersion, api.DriftUnknown},      // other SHA, same protocol: unknown
		{"def5678", api.ProtocolVersion - 1, api.DriftBehind},   // other SHA, older protocol: behind
		{"0.0.0-dev", api.ProtocolVersion - 1, api.DriftBehind}, // unstamped, older protocol: behind
		{"0.0.0-dev", api.ProtocolVersion, api.DriftUnknown},    // unstamped, same protocol: unknown
		{"v0.9.0", api.ProtocolVersion - 1, api.DriftBehind},    // ordered vs bare SHA: unknown → behind
		{"abc1234", api.ProtocolVersion - 1, api.DriftCurrent},  // identical strings stay current
		{"v9.0.0", api.ProtocolVersion + 1, api.DriftUnknown},   // newer protocol is never called behind
	}
	ids := map[string]string{}
	for i, r := range rows {
		er := e.mustEnroll()
		h := testHost("build")
		h.AgentVersion = r.version
		if _, err := e.st.ApplyHeartbeat(ctx, er.MachineID, clock.now(), api.Heartbeat{SentAt: clock.now(), Host: h, ProtocolVersion: max(r.protocol, 1)}); err != nil {
			t.Fatal(err)
		}
		if r.protocol > api.ProtocolVersion { // stored by a refusal, as the server would
			if err := e.st.RecordRefusal(ctx, er.MachineID, clock.now().Add(time.Second), store.Refusal{ProtocolVersion: r.protocol, Reason: api.ReasonAgentTooNew}); err != nil {
				t.Fatal(err)
			}
		}
		ids[er.MachineID] = rows[i].want
	}
	list := decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil))
	if len(list.Items) != len(rows) {
		t.Fatalf("%d machines", len(list.Items))
	}
	for _, m := range list.Items {
		if m.Agent.Drift != ids[m.ID] {
			t.Errorf("agent %s protocol %d: drift %s, want %s", m.Agent.Version, m.Agent.ProtocolVersion, m.Agent.Drift, ids[m.ID])
		}
	}
	ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview", nil))
	if ov.Agents != (api.AgentCounts{Behind: 3, Ahead: 0, Rejected: 1}) {
		t.Fatalf("agents: %+v", ov.Agents)
	}
}

// A "different" build (same tuple, other string) on an older protocol is
// behind; on the same protocol it stays different.
func TestR2DriftDifferentWithOlderProtocol(t *testing.T) {
	old := api.Version
	api.Version = "v0.4.0"
	t.Cleanup(func() { api.Version = old })
	s := &Server{}
	for _, c := range []struct {
		protocol int
		want     string
	}{{api.ProtocolVersion - 1, api.DriftBehind}, {api.ProtocolVersion, api.DriftDifferent}} {
		m := store.MachineRow{ProtocolVersion: c.protocol}
		m.Host.AgentVersion = "v0.4.0-dirty"
		if got := s.agentInfo(m).Drift; got != c.want {
			t.Errorf("protocol %d: drift %s, want %s", c.protocol, got, c.want)
		}
	}
}

// Round 2: with dist current and the installer ok, a public_url that cannot
// sit in a pasted command gives no upgrade command; the rest of the release
// is still reported.
func TestR2ReleaseNoCommandForUnusablePublicURL(t *testing.T) {
	d := newDistEnv(t)
	d.login()
	d.makeDist(allTargets...)
	rel := decode[api.Release](t, d.mustStatus(http.StatusOK, "GET", "/api/ui/release", nil))
	if rel.UpgradeCommand == "" || rel.Dist != api.DistCurrent || rel.Installer != api.InstallerOK {
		t.Fatalf("baseline release: %+v", rel)
	}
	for _, bad := range []string{"https://ci.example.com/it's", `https://ci.example.com/a\b`, "https://ci.example.com/a\nb", ""} {
		d.srv.Cfg.PublicURL = bad
		rel := decode[api.Release](t, d.mustStatus(http.StatusOK, "GET", "/api/ui/release", nil, withHeader("Origin", "")))
		if rel.UpgradeCommand != "" {
			t.Errorf("public_url %q: command %q", bad, rel.UpgradeCommand)
		}
		if rel.Dist != api.DistCurrent || rel.Installer != api.InstallerOK || len(rel.Targets) != len(allTargets) {
			t.Errorf("public_url %q: release %+v", bad, rel)
		}
	}
}
