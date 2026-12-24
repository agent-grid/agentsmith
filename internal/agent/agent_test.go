//go:build !windows

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runner"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

func TestJoinAndHeartbeat(t *testing.T) {
	const machineID = "build-1"
	const bearer = "asa_TESTTOKEN"
	const joinToken = "asj_TESTTOKEN"

	home := filepath.Join(t.TempDir(), "agent")
	now := time.Now().UTC()
	root := filepath.Join(home, "example runner")
	var mu sync.Mutex
	var beats []api.Heartbeat
	reply := http.StatusOK
	expectedBearer := bearer
	setReply := func(status int) {
		mu.Lock()
		defer mu.Unlock()
		reply = status
	}
	received := func() []api.Heartbeat {
		mu.Lock()
		defer mu.Unlock()
		return append([]api.Heartbeat(nil), beats...)
	}
	server := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/agent/v1/enroll":
			var req api.EnrollRequest
			if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&req) != nil ||
				req.JoinToken != joinToken || req.DisplayName != machineID || req.Host.Cores < 1 {
				t.Error("invalid enroll request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			json.NewEncoder(w).Encode(api.EnrollResponse{MachineID: machineID, AgentToken: bearer, ServerTime: now})
		case "/api/agent/v1/heartbeat":
			var beat api.Heartbeat
			mu.Lock()
			expected := expectedBearer
			mu.Unlock()
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+expected ||
				json.NewDecoder(r.Body).Decode(&beat) != nil {
				t.Error("invalid heartbeat request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			beats = append(beats, beat)
			status := reply
			mu.Unlock()
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(api.HeartbeatResponse{ServerTime: now})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	var printed bytes.Buffer
	if err := join(t.Context(), home, []string{server.URL, "-", "--allow-http", "--name", machineID},
		streams{stdin: strings.NewReader(joinToken + "\n"), stdout: &printed, stderr: &printed}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(printed.String(), bearer) || strings.Contains(printed.String(), joinToken) {
		t.Fatal("join printed a credential")
	}
	cfg, err := config.Load(home)
	if err != nil || cfg.MachineID != machineID || cfg.DisplayName != machineID || cfg.AgentToken != bearer || !cfg.AllowHTTP {
		t.Fatal("saved enrollment is incorrect")
	}
	listErr := errors.New("fixture ps failure")
	a := agentLoop{
		home: home, cfg: cfg, client: newClient(), keeper: runner.NewKeeper(),
		sample: func(_ context.Context, t time.Time) (api.Sample, api.Host, error) {
			return api.Sample{T: t}, api.Host{Hostname: "build-1"}, nil
		},
		list: func(context.Context) ([]runner.Process, error) {
			if listErr != nil {
				return nil, listErr
			}
			return []runner.Process{{PID: 10, Root: root}, {PID: 11, PPID: 10, Root: root, Worker: true}}, nil
		},
	}
	setReply(http.StatusServiceUnavailable)
	a.tick(t.Context(), now)
	setReply(http.StatusOK)
	listErr = nil
	a.tick(t.Context(), now.Add(10*time.Second))
	firstBeats := received()
	if len(firstBeats) != 2 || firstBeats[0].RunnersOK || len(firstBeats[0].Samples) != 1 {
		t.Fatal("failed discovery heartbeat was not sent")
	}
	if firstBeats[0].Samples[0].RunnersOnline != nil || firstBeats[0].Samples[0].RunnersBusy != nil {
		t.Fatal("failed discovery used zero instead of null runner counts")
	}
	good := firstBeats[1]
	if !good.RunnersOK || len(good.Runners) != 1 || !good.Runners[0].Busy || len(good.Samples) != 2 {
		t.Fatal("successful heartbeat did not include runners and queued samples")
	}
	online, busy := good.Samples[1].RunnersOnline, good.Samples[1].RunnersBusy
	if online == nil || *online != 1 || busy == nil || *busy != 1 || good.Samples[0].RunnersOnline != nil {
		t.Fatal("successful discovery did not preserve per-tick counts")
	}
	data, _ := json.Marshal(good)
	if bytes.Contains(data, []byte(root)) {
		t.Fatal("heartbeat leaked a local runner root")
	}
	if len(a.queued) != 0 {
		t.Fatal("acknowledged samples remain queued")
	}

	var logs bytes.Buffer
	previousLog := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previousLog)
	setReply(http.StatusUnauthorized)
	revokedAt := now.Add(20 * time.Second)
	a.tick(t.Context(), revokedAt)
	for i := 1; i < 30; i++ {
		a.tick(t.Context(), revokedAt.Add(time.Duration(i)*10*time.Second))
	}
	if len(received()) != 3 || len(a.queued) != 30 {
		t.Fatal("revocation did not pause heartbeats while queueing samples")
	}
	a.tick(t.Context(), revokedAt.Add(5*time.Minute))
	if len(received()) != 3 || len(a.queued) != 31 {
		t.Fatal("revoked agent retried or stopped local sampling")
	}
	if strings.Count(logs.String(), "credential revoked; run agentsmith join again") != 1 {
		t.Fatal("revocation message was not logged exactly once")
	}
	if err := config.Update(home, func(cfg *config.Config) error {
		cfg.DisplayName = "build-2"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a.tick(t.Context(), revokedAt.Add(6*time.Minute))
	if len(received()) != 3 || !a.revoked {
		t.Fatal("agent retried a revoked credential after a metadata edit")
	}
	const replacement = "asa_REPLACEMENT"
	if err := config.Update(home, func(cfg *config.Config) error {
		cfg.AgentToken = replacement
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	expectedBearer, reply = replacement, http.StatusOK
	mu.Unlock()
	a.tick(t.Context(), revokedAt.Add(7*time.Minute))
	if len(received()) != 4 || a.revoked || len(a.queued) != 0 {
		t.Fatal("agent did not resume after agent.json changed")
	}
}

func TestTransportPolicy(t *testing.T) {
	for _, tc := range []struct {
		url               string
		override, allowed bool
	}{
		{"http://localhost:7878", false, true},
		{"http://example.com", false, false},
		{"http://example.com", true, true},
		{"https://example.com", false, true},
		{"https://runner@example.com", true, false},
		{"https://example.com/?token=asa_TESTTOKEN", false, false},
		{"ftp://example.com", true, false},
	} {
		t.Run(fmt.Sprint(tc.url, "/", tc.override), func(t *testing.T) {
			_, err := parseServerURL(tc.url, tc.override)
			if (err == nil) != tc.allowed {
				t.Fatalf("unexpected transport outcome: %v", err)
			}
		})
	}
}

func TestQueueKeepsNewest60Samples(t *testing.T) {
	var a agentLoop
	for i := range 73 {
		a.enqueue(api.Sample{T: time.Unix(int64(i), 0)})
	}
	if len(a.queued) != 60 || a.queued[0].T.Unix() != 13 || a.queued[59].T.Unix() != 72 {
		t.Fatal("queue did not retain the newest 60 samples in order")
	}
}

func TestPlainHTTPBypassesProxy(t *testing.T) {
	destination := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/agent/v1/enroll":
			var req api.EnrollRequest
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.JoinToken != "asj_TESTTOKEN" {
				t.Error("direct connection did not receive enroll request")
			}
		case "/api/agent/v1/heartbeat":
			if r.Header.Get("Authorization") != "Bearer asa_TESTTOKEN" {
				t.Error("direct connection did not receive heartbeat authentication")
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer destination.Close()

	c := newClient()
	plain := c.plain.Transport.(*http.Transport)
	if plain.Proxy != nil {
		t.Fatal("plain HTTP transport installed a proxy selector")
	}
	plain.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "example.com:80" {
			t.Errorf("dialed unexpected address: %q", address)
		}
		return (&net.Dialer{}).DialContext(ctx, network, destination.Listener.Addr().String())
	}
	base, err := parseServerURL("http://example.com"+strings.TrimPrefix(destination.URL, "http://"+destination.Listener.Addr().String()), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.request(t.Context(), base, "/api/agent/v1/enroll", "", api.EnrollRequest{JoinToken: "asj_TESTTOKEN"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.request(t.Context(), base, "/api/agent/v1/heartbeat", "asa_TESTTOKEN", api.Heartbeat{}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestAgentStartupPreservesUmask(t *testing.T) {
	if os.Args[len(os.Args)-1] == "agent-umask-fixture" {
		syscall.Umask(0022)
		// There is no enrollment in the fixture, so Main returns before starting its loop.
		if err := Main(nil); err == nil {
			t.Fatal("unenrolled test agent started")
		}
		if err := os.WriteFile("agent-created-file", nil, 0666); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat("agent-created-file")
		if err != nil || info.Mode().Perm() != 0644 {
			t.Fatal("agent startup changed the inherited umask")
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestAgentStartupPreservesUmask$", "--", "agent-umask-fixture")
	cmd.Dir = t.TempDir()
	cmd.Env = append(cmd.Environ(), "AGENTSMITH_HOME="+filepath.Join(cmd.Dir, "unconfigured"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("umask fixture failed: %v\n%s", err, out)
	}
}

func TestAgentRefusesWritableHomeAncestor(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "shared")
	home := filepath.Join(parent, "agent")
	if err := config.Update(home, func(cfg *config.Config) error {
		cfg.ServerURL, cfg.MachineID, cfg.AgentToken = "https://example.com", "build-1", "asa_TESTTOKEN"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0770); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENTSMITH_HOME", home)
	// On Linux t.TempDir sits under the sticky, world-writable /tmp, which is
	// refused first; either way the agent must not start.
	err := Main(nil)
	if err == nil || !strings.HasPrefix(err.Error(), "unsafe agent home: ") ||
		!strings.Contains(err.Error(), "is writable by group or others") || strings.Contains(err.Error(), "\n") {
		t.Fatalf("agent started from a home under a group-writable directory: %v", err)
	}

	// A missing home under a trusted directory still reads as not enrolled.
	// Linux temp dirs sit under the untrusted /tmp, so this half needs macOS.
	base := t.TempDir()
	if config.SystemTrust().CheckPath(base) != nil {
		return
	}
	t.Setenv("AGENTSMITH_HOME", filepath.Join(base, "missing"))
	if err := Main(nil); err == nil || err.Error() != "agent is not enrolled; run agentsmith join" {
		t.Fatalf("missing home error = %v", err)
	}
}
