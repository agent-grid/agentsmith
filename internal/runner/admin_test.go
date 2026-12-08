package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
)

type adminFixture struct {
	home, root string
	logs       []string
}

func newAdminFixture(t *testing.T) *adminFixture {
	t.Helper()
	base := trustedTempDir(t)
	f := &adminFixture{home: filepath.Join(base, "agent"), root: filepath.Join(base, "runners", "build-1-release")}
	if err := os.MkdirAll(f.root, 0755); err != nil {
		t.Fatal(err)
	}
	if err := config.Update(f.home, func(cfg *config.Config) error {
		cfg.Observe = []config.Observed{{Root: filepath.Join(base, "runners"), Name: "seed"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *adminFixture) agentJSON(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.home, "agent.json"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// serve runs one request through serveAdmin and returns the reply.
func (f *adminFixture) serve(t *testing.T, request string, admin bool) adminReply {
	t.Helper()
	var out bytes.Buffer
	conn := struct {
		io.Reader
		io.Writer
	}{strings.NewReader(request), &out}
	list := func(context.Context) ([]api.LocalRunner, error) {
		return []api.LocalRunner{{Root: f.root, State: api.LocalOnline}}, nil
	}
	logf := func(format string, args ...any) { f.logs = append(f.logs, fmt.Sprintf(format, args...)) }
	serveAdmin(conn, f.home, func() bool { return admin }, list, logf)
	var reply adminReply
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &reply); err != nil {
		t.Fatalf("reply %q: %v", out.String(), err)
	}
	return reply
}

func observeRequest(entry config.Observed) string {
	data, _ := json.Marshal(adminRequest{Op: adminObserve, Observe: &entry})
	return string(data) + "\n"
}

// State: valid request → config.Update writes as the agent account; reply ok.
func TestAdminObserveWritesAgentState(t *testing.T) {
	f := newAdminFixture(t)
	before, _ := os.Stat(filepath.Join(f.home, "agent.json"))
	for _, id := range []int64{1234, 1235} { // the same root replaces
		reply := f.serve(t, observeRequest(config.Observed{Root: f.root, Name: "build-1-release", Repo: "acme/web", ID: id}), true)
		if !reply.OK {
			t.Fatalf("valid request refused: %s", reply.Error)
		}
	}
	cfg, err := config.Load(f.home)
	if err != nil || len(cfg.Observe) != 2 || cfg.Observe[1] != (config.Observed{Root: f.root, Name: "build-1-release", Repo: "acme/web", ID: 1235}) {
		t.Fatalf("observe entries = %+v, %v", cfg.Observe, err)
	}
	after, err := os.Stat(filepath.Join(f.home, "agent.json"))
	if err != nil || after.Mode().Perm() != 0600 || !sameOwner(before, after) {
		t.Fatal("agent.json lost its private mode or owner")
	}
	if len(f.logs) != 2 || f.logs[1] != `observe entry added via admin request: name "build-1-release" id 1235` {
		t.Fatalf("logs = %q", f.logs)
	}
	for _, line := range f.logs {
		if strings.Contains(line, f.root) || strings.Contains(line, "acme") {
			t.Fatalf("log line leaks a path or scope: %q", line)
		}
	}
}

// States: non-admin client, invalid request, oversized and incomplete
// requests → error reply and agent.json untouched.
func TestAdminRefusalsLeaveStateUnchanged(t *testing.T) {
	f := newAdminFixture(t)
	valid := config.Observed{Root: f.root, Name: "build-1-release", ID: 1234}
	with := func(change func(*config.Observed)) string {
		entry := valid
		change(&entry)
		return observeRequest(entry)
	}
	cases := []struct {
		name, request string
		admin         bool
		want          string
	}{
		{"non-admin client", observeRequest(valid), false, "elevated administrator or SYSTEM"},
		{"relative root", with(func(e *config.Observed) { e.Root = "runners/build-1" }), true, "absolute"},
		{"unclean root", with(func(e *config.Observed) { e.Root = f.root + "/../build-1-release" }), true, "absolute, clean"},
		{"root is the state dir", with(func(e *config.Observed) { e.Root = f.home }), true, "state directory"},
		{"root inside state dir, absent", with(func(e *config.Observed) { e.Root = filepath.Join(f.home, "runners", "x") }), true, "state directory"},
		{"empty name", with(func(e *config.Observed) { e.Name = " " }), true, "--name"},
		{"long name", with(func(e *config.Observed) { e.Name = strings.Repeat("n", 257) }), true, "--name"},
		{"negative id", with(func(e *config.Observed) { e.ID = -1 }), true, "--id"},
		{"bad scope", with(func(e *config.Observed) { e.Repo = "acme/web/extra" }), true, "--repo"},
		{"unknown op", `{"op":"remove"}` + "\n", true, "invalid request"},
		{"observe without entry", `{"op":"observe"}` + "\n", true, "invalid request"},
		{"unknown field", `{"op":"list","user":"x"}` + "\n", true, "invalid request"},
		{"oversized", `{"op":"observe","pad":"` + strings.Repeat("x", maxAdminRequest) + `"}` + "\n", true, "oversized"},
		{"client disconnected mid-request", observeRequest(valid)[:20], true, "incomplete"},
	}
	before := f.agentJSON(t)
	for _, c := range cases {
		reply := f.serve(t, c.request, c.admin)
		if reply.OK || !strings.Contains(reply.Error, c.want) {
			t.Errorf("%s: reply = %+v, want error containing %q", c.name, reply, c.want)
		}
		if !bytes.Equal(f.agentJSON(t), before) {
			t.Fatalf("%s: agent.json changed", c.name)
		}
	}
	for _, line := range f.logs {
		if strings.Contains(line, f.root) || strings.Contains(line, f.home) {
			t.Fatalf("log line leaks a path: %q", line)
		}
	}
}

// Observe exists for runners the agent cannot read: a root it cannot even
// stat (EACCES under a 0700 home of another user) or that is not there yet
// is accepted; only the state-dir check refuses.
func TestObserveAcceptsUnreadableRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can stat through a mode 000 directory")
	}
	f := newAdminFixture(t)
	locked := filepath.Join(filepath.Dir(f.root), "locked")
	root := filepath.Join(locked, "runner")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0700) })
	if _, err := os.Stat(root); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("fixture: stat = %v, want a permission error", err)
	}
	absent := filepath.Join(f.root, "not-yet")
	for _, r := range []string{root, absent} {
		if reply := f.serve(t, observeRequest(config.Observed{Root: r, Name: "build-1"}), true); !reply.OK {
			t.Fatalf("%s refused: %s", filepath.Base(r), reply.Error)
		}
	}
	if cfg, err := config.Load(f.home); err != nil || len(cfg.Observe) != 3 {
		t.Fatalf("entries = %+v, %v", cfg.Observe, err)
	}
}

// State: concurrent requests are serialized by the config lock.
func TestAdminObserveConcurrentRequests(t *testing.T) {
	f := newAdminFixture(t)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		root := filepath.Join(f.root, fmt.Sprint(i))
		if err := os.Mkdir(root, 0755); err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- applyObserve(f.home, config.Observed{Root: root, Name: fmt.Sprintf("build-%d", i), ID: int64(i)})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if cfg, err := config.Load(f.home); err != nil || len(cfg.Observe) != 9 {
		t.Fatalf("got %d entries, want 9 (a lost update): %v", len(cfg.Observe), err)
	}
}

// State: CLI elevated, service running → request, reply, result. A fake
// pipe server (net.Pipe) stands in for the Windows named pipe.
func TestAdminExchangeWithFakePipeServer(t *testing.T) {
	f := newAdminFixture(t)
	call := func(req adminRequest) (adminReply, error) {
		client, server := net.Pipe()
		defer client.Close()
		go func() {
			defer server.Close()
			serveAdmin(server, f.home, func() bool { return true }, func(context.Context) ([]api.LocalRunner, error) {
				return []api.LocalRunner{{Root: f.root, State: api.LocalOnline}}, nil
			}, func(string, ...any) {})
		}()
		return exchangeAdmin(client, req)
	}
	if _, err := call(adminRequest{Op: adminObserve, Observe: &config.Observed{Root: f.root, Name: "build-1-release", ID: 1234}}); err != nil {
		t.Fatal(err)
	}
	reply, err := call(adminRequest{Op: adminList})
	if err != nil || len(reply.Runners) != 1 || fromAPI(reply.Runners)[0].Root != f.root {
		t.Fatalf("list = %+v, %v", reply, err)
	}
	_, err = call(adminRequest{Op: adminObserve, Observe: &config.Observed{Root: "relative", Name: "x"}})
	if cliutil.Code(err) != cliutil.Usage || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("validation error not relayed: %v", err)
	}

	// A server that hangs up without replying.
	client, server := net.Pipe()
	go func() { _, _ = readLine(server, maxAdminRequest); server.Close() }()
	if _, err := exchangeAdmin(client, adminRequest{Op: adminList}); err == nil || !strings.Contains(err.Error(), "did not reply") {
		t.Fatalf("missing reply: %v", err)
	}
}

// States: service not running / pipe absent, and a pipe whose server is
// not the agent service (squatter).
func TestCheckAdminServer(t *testing.T) {
	const agent = "S-1-5-21-1-2-3-1001"
	if err := checkAdminServer(0, 0, false, "", agent); !errors.Is(err, errAdminServiceDown) ||
		!strings.Contains(err.Error(), "start the agentsmith-agent service, or run as the agent account") {
		t.Fatalf("not running: %v", err)
	}
	for _, c := range []struct {
		server, service uint32
		user            string
	}{
		{4242, 1000, agent},                // another process holds the name
		{0, 0, agent},                      // no server PID
		{1000, 1000, "S-1-5-21-1-2-3-500"}, // right PID, wrong account
		{1000, 1000, ""},                   // token unreadable
	} {
		if err := checkAdminServer(c.server, c.service, true, c.user, agent); !errors.Is(err, errAdminServerIdent) {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	if err := checkAdminServer(1000, 1000, true, agent, agent); err != nil {
		t.Fatal(err)
	}
}

func TestWithin(t *testing.T) {
	parent := filepath.Join(string(filepath.Separator), "state")
	for child, want := range map[string]bool{
		parent:                           true,
		filepath.Join(parent, "runners"): true,
		filepath.Join(string(filepath.Separator), "state-other"): false,
		filepath.Join(string(filepath.Separator), "runners"):     false,
		string(filepath.Separator):                               false,
	} {
		if got := within(parent, child); got != want {
			t.Errorf("within(%q) = %v, want %v", child, got, want)
		}
	}
}
