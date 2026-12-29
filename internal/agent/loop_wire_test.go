package agent

import (
	"encoding/json"
	"net/http"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runner"
)

func TestAdminPipeTakenHeartbeat(t *testing.T) {
	srv := newFakeHandshakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSONReply(w, 200, api.HeartbeatResponse{})
	})
	home := enrolledHandshakeHome(t, srv.URL)
	ticks := 0
	a := testLoop(t, home, &ticks)
	taken := false
	a.adminPipeTaken = func() bool { return taken }
	now := time.Now()
	for i, state := range []bool{false, true, true, false} {
		taken = state
		a.tick(t.Context(), now)
		now = now.Add(time.Minute)
		srv.mu.Lock()
		bodies := srv.bodies["/api/agent/v1/heartbeat"]
		if len(bodies) != i+1 {
			srv.mu.Unlock()
			t.Fatalf("heartbeat count %d, want %d", len(bodies), i+1)
		}
		body := bodies[i]
		srv.mu.Unlock()
		var got map[string]json.RawMessage
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatal(err)
		}
		if state {
			if string(got["degraded"]) != `["admin_pipe_taken"]` {
				t.Fatalf("taken pipe report: %s", body)
			}
		} else if _, exists := got["degraded"]; exists {
			t.Fatalf("healthy/recovered heartbeat retained degraded: %s", body)
		}
	}
}

func TestAdminPipeTakenPlatformDefault(t *testing.T) {
	if runtime.GOOS != "windows" && runner.AdminPipeTakenForReport() {
		t.Fatal("non-Windows platform reported an admin pipe")
	}
}

func TestRunnerForWireSendsServiceIdentityExactlyOrNotAtAll(t *testing.T) {
	service := func(name, hint string) runner.Local {
		return runner.Local{RunnerState: api.RunnerState{RootHash: "aaaaaaaaaaaa", Name: name,
			IdentitySource: api.RunnerIdentityService, ServiceScopeHint: hint}}
	}
	exact := strings.Repeat("界", 85) // 255 bytes
	if got := runnerForWire(service(exact, "Acme-App-Web")); got.Name != exact ||
		got.IdentitySource != api.RunnerIdentityService || got.ServiceScopeHint != "Acme-App-Web" {
		t.Fatalf("a service identity within the limit changed: %+v", got)
	}
	for _, r := range []runner.Local{
		service(exact+"界", "Acme-App-Web"),
		service("build-1", strings.Repeat("a", 257)),
		service("build-\xff", "Acme-App-Web"),
	} {
		got := runnerForWire(r)
		if got.Name != "" || got.IdentitySource != "" || got.ServiceScopeHint != "" || got.RootHash != r.RootHash {
			t.Fatalf("an unsendable service identity was not dropped: %+v", got)
		}
	}
	config := runner.Local{RunnerState: api.RunnerState{RootHash: "bbbbbbbbbbbb", Name: strings.Repeat("n", 300),
		IdentitySource: api.RunnerIdentityConfig}}
	if got := runnerForWire(config); len(got.Name) != 256 || got.IdentitySource != api.RunnerIdentityConfig {
		t.Fatalf("a configured name is cut to 256 bytes: %d %q", len(got.Name), got.IdentitySource)
	}
}

func TestFlaggedServiceHeartbeatWireIdentity(t *testing.T) {
	for _, listening := range []bool{false, true} {
		// Same service snapshot contract asserted by the runner package, passed
		// through the heartbeat's actual bounds/identity conversion here.
		local := runner.Local{Root: "\x00windows-observed:service:actions.runner.acme-web.odd", RunnerState: api.RunnerState{
			RootHash: "aaaaaaaaaaaa", Name: "odd", IdentitySource: api.RunnerIdentityService, ServiceScopeHint: "acme-web", Listener: listening, Exposed: []string{api.ExposedUnknown}}}
		data, err := json.Marshal(runnerForWire(local))
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"root_hash": "aaaaaaaaaaaa", "name": "odd", "identity_source": "service", "service_scope_hint": "acme-web", "listener": listening, "busy": false, "managed": false, "exposed": []any{"unknown"}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("heartbeat runner JSON %s", data)
		}
	}
}

// The report says when a runner has none of GitHub's default labels. An older
// server knows no such field: it reads the rest as before, and a runner with the
// defaults is reported byte for byte as before.
func TestNoDefaultLabelsOnTheWire(t *testing.T) {
	for _, bare := range []bool{false, true} {
		data, err := json.Marshal(runnerForWire(runner.Local{RunnerState: api.RunnerState{RootHash: "aaaaaaaaaaaa", Name: "linux-x64-1", Managed: true, Labels: []string{"size-s"}, NoDefaultLabels: bare}}))
		if err != nil {
			t.Fatal(err)
		}
		want := `{"root_hash":"aaaaaaaaaaaa","name":"linux-x64-1","listener":false,"busy":false,"managed":true,"labels":["size-s"]}`
		if bare {
			want = `{"root_hash":"aaaaaaaaaaaa","name":"linux-x64-1","listener":false,"busy":false,"managed":true,"labels":["size-s"],"no_default_labels":true}`
		}
		if string(data) != want {
			t.Errorf("sent %s\nwant %s", data, want)
		}
		var old struct { // the fields a server from before this one reads
			RootHash string   `json:"root_hash"`
			Managed  bool     `json:"managed"`
			Labels   []string `json:"labels"`
		}
		if err := json.Unmarshal(data, &old); err != nil || old.RootHash != "aaaaaaaaaaaa" || !old.Managed || len(old.Labels) != 1 {
			t.Errorf("an older server reads %+v, %v", old, err)
		}
	}
}
