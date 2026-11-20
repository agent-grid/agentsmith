package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runner"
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+bearer ||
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
	if err := join(t.Context(), home, []string{server.URL, "-", "--name", machineID},
		strings.NewReader(joinToken+"\n"), &printed); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(printed.String(), bearer) || strings.Contains(printed.String(), joinToken) {
		t.Fatal("join printed a credential")
	}
	cfg, err := config.Load(home)
	if err != nil || cfg.MachineID != machineID || cfg.DisplayName != machineID || cfg.AgentToken != bearer || cfg.AllowHTTP {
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

	setReply(http.StatusUnauthorized)
	revokedAt := now.Add(20 * time.Second)
	a.tick(t.Context(), revokedAt)
	for i := 1; i < 30; i++ {
		a.tick(t.Context(), revokedAt.Add(time.Duration(i)*10*time.Second))
	}
	if len(received()) != 3 || len(a.queued) != 30 {
		t.Fatal("revocation did not back off while queueing samples")
	}
	a.tick(t.Context(), revokedAt.Add(5*time.Minute))
	if len(received()) != 4 {
		t.Fatal("revoked agent did not retry after five minutes")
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
