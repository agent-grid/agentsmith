package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// TestIntegrationEnrollHeartbeatMachines runs the real flow: init, serve,
// log in, create a join token, enroll, heartbeat with one fake runner, then
// read the machines list and the machine detail through the UI API.
func TestIntegrationEnrollHeartbeatMachines(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "srv")
	cfg, pw, err := newTestCLI("").initServer(initOptions{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if cfg, err = loadConfig(dir); err != nil {
		t.Fatal(err)
	}
	st, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv, err := New(cfg, st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	srv.Cfg.Listen = ts.Listener.Addr().String()
	jar, _ := cookiejar.New(nil)
	e := &testEnv{t: t, srv: srv, st: st, ts: ts, client: &http.Client{Jar: jar}}
	srv.Now = e.now

	e.mustStatus(http.StatusOK, "POST", "/api/ui/login", api.LoginRequest{Password: pw})
	st0 := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	st0.WatchedRepos = []string{"acme/web"}
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", st0)
	jt := decode[api.JoinTokenResponse](t, e.mustStatus(http.StatusOK, "POST", "/api/ui/join-tokens", api.JoinTokenRequest{}))
	code, er := e.enroll(jt.Token)
	if code != http.StatusOK {
		t.Fatalf("enroll: %d", code)
	}

	now := e.now().Truncate(time.Second)
	var samples []api.Sample
	for i := 5; i >= 0; i-- {
		samples = append(samples, sampleAt(now.Add(-time.Duration(i)*10*time.Second), intp(1), intp(1)))
	}
	hb := api.Heartbeat{SentAt: now, Host: testHost("build-1"), Samples: samples, RunnersOK: true,
		Runners: []api.RunnerState{{RootHash: "0123456789ab", Name: "build-1-a1b2", Scope: "acme/web", GitHubRunnerID: 7,
			Listener: true, Busy: true, Managed: true, Version: "2.300.0", Labels: []string{"fleet-test"}}}}
	if code, out := e.heartbeat(er.AgentToken, hb); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}

	list := decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil))
	if len(list.Items) != 1 || list.NextCursor != "" {
		t.Fatalf("machines: %+v", list)
	}
	m := list.Items[0]
	if m.ID != er.MachineID || m.DisplayName != "build-1" || m.Status != api.MachineBusy || m.Host.OS != "linux" {
		t.Fatalf("machine: %+v", m)
	}
	if m.Runners != (api.Counts{Total: 1, Online: 1, Busy: 1, Offline: 0}) {
		t.Fatalf("runner counts: %+v", m.Runners)
	}
	if m.Latest == nil || !m.Latest.T.Equal(now) || m.LastSeenAt == nil {
		t.Fatalf("latest/last seen: %+v %v", m.Latest, m.LastSeenAt)
	}
	if m.UtilizationPct == nil || *m.UtilizationPct != 100 || len(m.CPUSpark) == 0 {
		t.Fatalf("utilization %v spark %v", m.UtilizationPct, m.CPUSpark)
	}
	if len(m.SparkT) != len(m.CPUSpark) || len(m.MemSpark) != len(m.CPUSpark) || len(m.DiskSpark) != len(m.CPUSpark) ||
		m.MemSpark[len(m.MemSpark)-1] != 50 || m.SparkT[len(m.SparkT)-1].After(now) {
		t.Fatalf("sparks t=%v mem=%v disk=%v", m.SparkT, m.MemSpark, m.DiskSpark)
	}

	d := decode[api.MachineDetail](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+er.MachineID+"?window=1h", nil))
	if d.Window != "1h" || len(d.Series) == 0 || d.Series[0].CPUPct != 50 || d.Series[0].MemPct != 50 || d.Series[0].BusyRunners != 1 {
		t.Fatalf("series: %+v", d.Series)
	}
	if len(d.RunnerList) != 1 {
		t.Fatalf("runner list: %+v", d.RunnerList)
	}
	r := d.RunnerList[0]
	if r.Name != "build-1-a1b2" || r.MachineID != er.MachineID || !r.Busy || !r.Managed || r.GitHubRunnerID != 7 || len(r.Labels) != 1 {
		t.Fatalf("runner: %+v", r)
	}
	if d.RecentJobs == nil {
		t.Fatal("recent_jobs must be [] not null")
	}
	e.mustStatus(http.StatusBadRequest, "GET", "/api/ui/machines/"+er.MachineID+"?window=2h", nil)
	e.mustStatus(http.StatusNotFound, "GET", "/api/ui/machines/m_doesnotexist", nil)

	renamed := decode[api.Machine](t, e.mustStatus(http.StatusOK, "PATCH", "/api/ui/machines/"+er.MachineID, api.MachinePatch{DisplayName: "  build-1 (rack 2) "}))
	if renamed.DisplayName != "build-1 (rack 2)" {
		t.Fatalf("rename: %q", renamed.DisplayName)
	}
	e.mustStatus(http.StatusBadRequest, "PATCH", "/api/ui/machines/"+er.MachineID, api.MachinePatch{DisplayName: " "})

	// After 30 s without a heartbeat the machine and its runners are offline.
	e.advance(31 * time.Second)
	m = decode[api.List[api.Machine]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil)).Items[0]
	if m.Status != api.MachineOffline || m.Runners != (api.Counts{Total: 1, Offline: 1}) {
		t.Fatalf("offline machine: %s %+v", m.Status, m.Runners)
	}
}
