package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/runner"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// fakeHandshakeServer records every request by path and answers with handler.
type fakeHandshakeServer struct {
	mu      sync.Mutex
	hits    map[string]int
	bodies  map[string][]string
	auth    map[string][]string
	handler func(w http.ResponseWriter, r *http.Request)
	*httptest.Server
}

func newFakeHandshakeServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) *fakeHandshakeServer {
	t.Helper()
	f := &fakeHandshakeServer{hits: map[string]int{}, bodies: map[string][]string{}, auth: map[string][]string{}, handler: handler}
	f.Server = testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.hits[r.URL.Path]++
		f.bodies[r.URL.Path] = append(f.bodies[r.URL.Path], string(data))
		f.auth[r.URL.Path] = append(f.auth[r.URL.Path], r.Header.Get("Authorization"))
		h := f.handler
		f.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(data))
		h(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeHandshakeServer) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[path]
}

func (f *fakeHandshakeServer) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, v := range f.hits {
		n += v
	}
	return n
}

func (f *fakeHandshakeServer) setHandler(h func(w http.ResponseWriter, r *http.Request)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handler = h
}

func writeJSONReply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func refusal(reason, serverVersion string) api.UpgradeRequired {
	return api.UpgradeRequired{
		Error:  api.ErrorBody{Code: "upgrade_required", Message: "fixed"},
		Reason: reason,
		Server: api.ServerInfo{Version: serverVersion, ProtocolVersion: 3, ProtocolMin: 2},
	}
}

func enrolledHandshakeHome(t *testing.T, serverURL string) string {
	t.Helper()
	home := testAgentHome(t)
	if err := config.Update(home, func(cfg *config.Config) error {
		cfg.ServerURL, cfg.AllowHTTP, cfg.MachineID, cfg.AgentToken = serverURL, true, "m_build1", "asa_TESTTOKEN"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return home
}

func testLoop(t *testing.T, home string, keeperTicks *int) *agentLoop {
	t.Helper()
	cfg, info, err := config.LoadVersion(home)
	if err != nil {
		t.Fatal(err)
	}
	return &agentLoop{
		home: home, cfg: cfg, cfgFile: info, client: newClient(), keeper: runner.NewKeeper(), started: time.Now(),
		sample: func(_ context.Context, now time.Time) (api.Sample, api.Host, error) {
			return api.Sample{T: now}, api.Host{Hostname: "build-1"}, nil
		},
		list: func(context.Context) ([]runner.Process, error) {
			*keeperTicks++
			return nil, nil
		},
	}
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &buf
}

func TestRequestsCarryProtocolVersion(t *testing.T) {
	srv := newFakeHandshakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/agent/v1/enroll":
			writeJSONReply(w, 200, api.EnrollResponse{MachineID: "m_build1", AgentToken: "asa_TESTTOKEN"})
		default:
			writeJSONReply(w, 200, api.HeartbeatResponse{Server: &api.ServerInfo{Version: "v0.4.0", ProtocolVersion: 2, ProtocolMin: 1}})
		}
	})
	home := testAgentHome(t)
	if err := join(t.Context(), home, []string{srv.URL, "-"}, ioStreams(strings.NewReader("asj_TESTTOKEN\n"), io.Discard)); err != nil {
		t.Fatal(err)
	}
	ticks := 0
	a := testLoop(t, home, &ticks)
	a.tick(t.Context(), time.Now())
	for _, path := range []string{"/api/agent/v1/enroll", "/api/agent/v1/heartbeat"} {
		var body map[string]any
		if err := json.Unmarshal([]byte(srv.bodies[path][0]), &body); err != nil {
			t.Fatal(err)
		}
		if body["protocol_version"] != float64(api.ProtocolVersion) {
			t.Fatalf("%s sent protocol_version %v", path, body["protocol_version"])
		}
	}
	state, _, err := config.ReadState(home)
	if err != nil || state.Server.State != config.StateOK || state.Server.Version != "v0.4.0" {
		t.Fatalf("agent.state after an accepted heartbeat: %+v %v", state, err)
	}
}

func TestReadUpgradeRequiredBounds(t *testing.T) {
	good, _ := json.Marshal(refusal(api.ReasonAgentTooOld, "v0.5.0"))
	big := append([]byte(`{"error":{"code":"upgrade_required"},"reason":"agent_too_old","pad":"`), bytes.Repeat([]byte("x"), 5000)...)
	big = append(big, []byte(`"}`)...)
	forged, _ := json.Marshal(refusal(api.ReasonAgentTooOld, "v0.5.0\nforged line"))
	for _, tc := range []struct {
		name        string
		body        []byte
		known       bool
		reason, ver string
	}{
		{"well formed", good, true, api.ReasonAgentTooOld, "v0.5.0"},
		{"over 4 KiB", big, false, "unknown", "unknown"},
		{"not JSON", []byte("<html>"), false, "unknown", "unknown"},
		{"empty", nil, false, "unknown", "unknown"},
		{"escape in version", forged, true, api.ReasonAgentTooOld, "invalid"},
		{"unknown reason", []byte(`{"error":{"code":"upgrade_required"},"reason":"something","server":{"version":"v1.0.0"}}`), true, "unknown", "v1.0.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeHandshakeServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusUpgradeRequired)
				w.Write(tc.body)
			})
			base, _ := parseServerURL(srv.URL, true)
			status, err := newClient().request(t.Context(), base, "/api/agent/v1/heartbeat", "asa_TESTTOKEN", api.Heartbeat{}, nil)
			refused, ok := err.(*upgradeRequiredError)
			if status != http.StatusUpgradeRequired || !ok {
				t.Fatalf("status %d err %v", status, err)
			}
			if refused.Known != tc.known || refused.Reason != tc.reason || refused.ServerVersion != tc.ver {
				t.Fatalf("got %+v", refused)
			}
		})
	}
}

func TestRefusedAgentBacksOffAndKeepsKeeping(t *testing.T) {
	var mu sync.Mutex
	reply := 426
	serverVersion := "v0.5.0"
	srv := newFakeHandshakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		status, sv := reply, serverVersion
		mu.Unlock()
		switch status {
		case 426:
			writeJSONReply(w, 426, refusal(api.ReasonAgentTooOld, sv))
		case 401:
			writeJSONReply(w, 401, api.ErrorResponse{})
		default:
			writeJSONReply(w, 200, api.HeartbeatResponse{})
		}
	})
	set := func(status int, sv string) {
		mu.Lock()
		reply, serverVersion = status, sv
		mu.Unlock()
	}
	logs := captureLog(t)
	home := enrolledHandshakeHome(t, srv.URL)
	ticks := 0
	a := testLoop(t, home, &ticks)
	start := time.Now()
	const heartbeat = "/api/agent/v1/heartbeat"

	for i := 0; i < 20; i++ { // 200 s of ticks
		a.tick(t.Context(), start.Add(time.Duration(i)*10*time.Second))
	}
	if srv.count(heartbeat) != 1 || ticks != 20 || len(a.queued) != 20 {
		t.Fatalf("refused: %d heartbeats, %d keeper ticks, %d queued", srv.count(heartbeat), ticks, len(a.queued))
	}
	if strings.Count(logs.String(), "server refused this agent") != 1 || !strings.Contains(logs.String(), "run: agentsmith upgrade") {
		t.Fatalf("refusal log: %q", logs.String())
	}
	state, _, err := config.ReadState(home)
	if err != nil || state.Server.State != config.StateUpgradeRequired || state.Server.Reason != api.ReasonAgentTooOld ||
		state.Server.Version != "v0.5.0" || state.PID != os.Getpid() || state.ProtocolVersion != api.ProtocolVersion {
		t.Fatalf("agent.state: %+v %v", state, err)
	}
	if info, err := os.Stat(filepath.Join(home, "agent.state")); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("agent.state is not 0600")
	}

	// After 5 minutes it tries again; a new server version logs once more.
	set(426, "v0.5.1")
	a.tick(t.Context(), start.Add(5*time.Minute))
	a.tick(t.Context(), start.Add(5*time.Minute+10*time.Second))
	if srv.count(heartbeat) != 2 || strings.Count(logs.String(), "server refused this agent") != 2 {
		t.Fatalf("backoff retry: %d heartbeats, log %q", srv.count(heartbeat), logs.String())
	}

	// A changed credential in agent.json ends the backoff at once.
	if err := config.Update(home, func(cfg *config.Config) error {
		cfg.AgentToken = "asa_REPLACEMENT"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a.tick(t.Context(), start.Add(5*time.Minute+20*time.Second))
	if srv.count(heartbeat) != 3 {
		t.Fatal("agent.json change did not end the backoff")
	}

	// Accepted again: one log line, queue delivered, state ok.
	set(200, "")
	if err := config.Update(home, func(cfg *config.Config) error {
		cfg.AgentToken = "asa_TESTTOKEN"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a.tick(t.Context(), start.Add(5*time.Minute+30*time.Second))
	a.tick(t.Context(), start.Add(5*time.Minute+40*time.Second))
	if strings.Count(logs.String(), "heartbeats accepted again") != 1 || len(a.queued) != 0 || a.refused != nil {
		t.Fatalf("recovery: log %q queued %d", logs.String(), len(a.queued))
	}

	// A 401 during a backoff means revoked, as today.
	set(426, "v0.5.1")
	a.tick(t.Context(), start.Add(6*time.Minute))
	set(401, "")
	a.tick(t.Context(), start.Add(11*time.Minute+10*time.Second))
	if !a.revoked || a.refused != nil {
		t.Fatal("401 during the backoff did not mark the agent revoked")
	}
	if state, _, _ := config.ReadState(home); state.Server.State != config.StateRevoked {
		t.Fatalf("agent.state after 401: %+v", state.Server)
	}
}

func TestAgentAboveProtocol2PreflightsLegacyServer(t *testing.T) {
	previous := protocolVersion
	protocolVersion = 3
	t.Cleanup(func() { protocolVersion = previous })
	srv := newFakeHandshakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	logs := captureLog(t)

	home := testAgentHome(t)
	err := join(t.Context(), home, []string{srv.URL, "-"}, ioStreams(strings.NewReader("asj_TESTTOKEN\n"), io.Discard))
	if err == nil || srv.count("/api/agent/v1/enroll") != 0 || srv.count("/api/agent/v1/info") != 1 {
		t.Fatalf("join against a legacy server: err=%v hits=%v", err, srv.hits)
	}

	home = enrolledHandshakeHome(t, srv.URL)
	ticks := 0
	a := testLoop(t, home, &ticks)
	for i := 0; i < 3; i++ {
		a.tick(t.Context(), time.Now().Add(time.Duration(i)*10*time.Second))
	}
	if srv.count("/api/agent/v1/heartbeat") != 0 || srv.count("/api/agent/v1/info") != 2 || ticks != 3 {
		t.Fatalf("heartbeat sent to a legacy server: %v", srv.hits)
	}
	for _, auth := range srv.auth["/api/agent/v1/info"] {
		if auth != "" {
			t.Fatal("info request carried a credential")
		}
	}
	if !strings.Contains(logs.String(), "agent_too_new") {
		t.Fatalf("no local refusal logged: %q", logs.String())
	}

	// A server whose window holds protocol 3 is used.
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/agent/v1/info" {
			writeJSONReply(w, 200, api.ServerInfo{Version: "v0.6.0", ProtocolVersion: 3, ProtocolMin: 2})
			return
		}
		writeJSONReply(w, 200, api.HeartbeatResponse{})
	})
	if err := config.Update(home, func(cfg *config.Config) error {
		cfg.AgentToken = "asa_OTHERTOKEN"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a.tick(t.Context(), time.Now().Add(time.Minute))
	if srv.count("/api/agent/v1/heartbeat") != 1 {
		t.Fatalf("heartbeat not sent after a passing preflight: %v", srv.hits)
	}
}

func TestConfigUpdateKeepsDrain(t *testing.T) {
	home := testAgentHome(t)
	if err := config.EnsureHome(home); err != nil {
		t.Fatal(err)
	}
	raw := `{"server_url":"https://ci.example.com","machine_id":"m_build1","agent_token":"asa_TESTTOKEN","managed":[],"observe":[],` +
		`"drain":{"desired":"drain","rev":1763726400000,"override":false,"stops":[{"runner":"build-1-abcd","signalled_at":"2026-11-21T12:00:00Z"}],"future":{"x":1}}}`
	if err := cliutil.WriteSecretFile(filepath.Join(home, "agent.json"), raw); err != nil {
		t.Fatal(err)
	}
	if err := config.Update(home, func(cfg *config.Config) error {
		cfg.DisplayName = "build-1"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	var want, got any
	_ = json.Unmarshal([]byte(`{"desired":"drain","rev":1763726400000,"override":false,"stops":[{"runner":"build-1-abcd","signalled_at":"2026-11-21T12:00:00Z"}],"future":{"x":1}}`), &want)
	if err := json.Unmarshal(cfg.Drain, &got); err != nil {
		t.Fatal(err)
	}
	wantJSON, _ := json.Marshal(want)
	gotJSON, _ := json.Marshal(got)
	if !bytes.Equal(wantJSON, gotJSON) || !cfg.Draining() {
		t.Fatalf("drain not kept across Update: %s", cfg.Drain)
	}
	for raw, draining := range map[string]bool{
		``:                                    false,
		`null`:                                false,
		`{"desired":"serve","rev":2}`:         false,
		`{"desired":"drain","rev":2}`:         true,
		`{"desired":"drain","override":true}`: false,
		`"garbage"`:                           true,
		`{"desired":"something-new","rev":3}`: false,
	} {
		if got := (config.Config{Drain: json.RawMessage(raw)}).Draining(); got != draining {
			t.Errorf("Draining(%s) = %t, want %t", raw, got, draining)
		}
	}
}
