package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/agent/provision"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runner"
)

// The agent advertises provision only while the root-owned allowlist names
// something; an order in a heartbeat response runs in the background and is
// reported on the following heartbeats until the server stops listing it.
// Without the allowlist, orders are ignored and nothing is advertised.
func TestProvisionOrdersThroughHeartbeats(t *testing.T) {
	home := filepath.Join(t.TempDir(), "agent")
	if err := config.EnsureHome(home); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	order := api.ProvisionOrder{ID: "0123456789abcdef0123456789abcdef", Kind: api.ProvisionAdd, Repo: "acme/web", Count: 1,
		Labels: []string{"agentsmith"}, RegistrationToken: "REGTOKEN_FAKE", ExpiresAt: now.Add(time.Hour)}
	var mu sync.Mutex
	var beats []api.Heartbeat
	listed := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var beat api.Heartbeat
		if r.URL.Path != "/api/agent/v1/heartbeat" || json.NewDecoder(r.Body).Decode(&beat) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		beats = append(beats, beat)
		resp := api.HeartbeatResponse{ServerTime: now}
		if listed {
			resp.Provision = []api.ProvisionOrder{order}
		}
		mu.Unlock()
		json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	var adds []api.RunnerSpec
	var addsMu sync.Mutex
	exec, err := provision.NewExecutor(t.Context(), provision.Machine{
		Home: home,
		Add: func(_ context.Context, _ string, spec api.RunnerSpec, _ []int, _ string, _ io.Writer) ([]api.AddedRunner, error) {
			addsMu.Lock()
			defer addsMu.Unlock()
			adds = append(adds, spec)
			return []api.AddedRunner{{Name: "build-1-3f2a", Repo: spec.Repo}}, nil
		},
		Remove:   func(context.Context, string, string, string, io.Writer) error { return nil },
		RunnerID: func(string, string) int64 { return 42 },
		Managed:  func() int { return 0 }, Draining: func() bool { return false }, Root: func() bool { return false },
		Allow: func() ([]string, error) { return []string{"acme/web"}, nil },
		Now:   time.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	allow := []string{}
	a := agentLoop{
		home: home, cfg: config.Config{ServerURL: server.URL, MachineID: "build-1", AgentToken: "asa_TESTTOKEN", AllowHTTP: true},
		client: newClient(), keeper: runner.NewKeeper(), prov: exec,
		loadAllow: func() ([]string, error) {
			if len(allow) == 0 {
				return nil, os.ErrNotExist
			}
			return allow, nil
		},
		sample: func(_ context.Context, t time.Time) (api.Sample, api.Host, error) {
			return api.Sample{T: t}, api.Host{}, nil
		},
		list: func(context.Context) ([]runner.Process, error) { return nil, nil },
	}
	last := func() api.Heartbeat {
		mu.Lock()
		defer mu.Unlock()
		return beats[len(beats)-1]
	}
	// Off: not advertised, and the order the server sends anyway is ignored.
	a.tick(t.Context(), now)
	if last().Provision != nil {
		t.Fatal("advertised provision without an allowlist")
	}
	time.Sleep(50 * time.Millisecond)
	if len(adds) != 0 || len(exec.Recent(5)) != 0 {
		t.Fatal("an order ran without an allowlist")
	}
	// On: advertised with the allowlist; the order runs once.
	allow = []string{"acme/web"}
	a.tick(t.Context(), now.Add(10*time.Second))
	if p := last().Provision; p == nil || len(p.Allow) != 1 || p.Allow[0] != "acme/web" {
		t.Fatalf("capability %+v", p)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && (len(exec.Recent(1)) == 0 || exec.Recent(1)[0].State != api.ProvisionRegistered) {
		time.Sleep(10 * time.Millisecond)
	}
	a.tick(t.Context(), now.Add(20*time.Second))
	reports := last().Provision.Reports
	if len(reports) != 1 || reports[0].State != api.ProvisionRegistered || reports[0].RunnerNames[0] != "build-1-3f2a" || reports[0].RunnerIDs[0] != 42 {
		t.Fatalf("reports %+v", reports)
	}
	data, _ := json.Marshal(last())
	if strings.Contains(string(data), "REGTOKEN_FAKE") {
		t.Fatal("a heartbeat carried the token")
	}
	// The server drops it: acknowledged after the reported final state.
	mu.Lock()
	listed = false
	mu.Unlock()
	a.tick(t.Context(), now.Add(30*time.Second))
	a.tick(t.Context(), now.Add(40*time.Second))
	if got := last().Provision.Reports; len(got) != 0 {
		t.Fatalf("still reported: %+v", got)
	}
	if len(adds) != 1 || adds[0].Repo != "acme/web" || adds[0].Labels[0] != "agentsmith" {
		t.Fatalf("adds %+v", adds)
	}
	// A bad allowlist file is logged once and treated as off.
	a.loadAllow = func() ([]string, error) { return nil, errors.New("/etc/agentsmith/provision.json is owned by uid 501") }
	a.tick(t.Context(), now.Add(50*time.Second))
	if last().Provision != nil {
		t.Fatal("advertised with an untrusted allowlist")
	}
}
