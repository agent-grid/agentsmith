//go:build !windows

package upgrade

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/service"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// fakeBinary is a shell script standing in for an agentsmith build.
func fakeBinary(ver string, drain, modern bool) []byte {
	features := `echo "agentsmith ` + ver + `"`
	if modern {
		f := ""
		if drain {
			f = " drain"
		}
		features = `echo "features:` + f + `"`
	}
	return []byte(fmt.Sprintf("#!/bin/sh\n# build %s\ncase \"$1 $2\" in\n\"version --features\") %s ;;\n\"version \") echo \"agentsmith %s\" ;;\nesac\n", ver, features, ver))
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// fakeServer serves /dl/manifest.json and the binary.
type fakeServer struct {
	*httptest.Server
	mu       sync.Mutex
	manifest api.Manifest
	body     []byte
	raw      []byte // overrides the manifest JSON
	redirect bool
	authSeen bool
}

func newFakeServer(t *testing.T, ver string, body []byte) *fakeServer {
	fs := &fakeServer{body: body}
	name := "agentsmith-" + runtime.GOOS + "-" + runtime.GOARCH
	fs.manifest = api.Manifest{Version: ver, ProtocolVersion: 2, ProtocolMin: 1, Dist: api.DistCurrent, Installer: api.InstallerOK,
		Files: []api.ManifestFile{{Name: name, SHA256: sum(body), Size: int64(len(body))}}}
	fs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fs.mu.Lock()
		defer fs.mu.Unlock()
		if r.Header.Get("Authorization") != "" {
			fs.authSeen = true
		}
		if fs.redirect {
			http.Redirect(w, r, "http://example.com/elsewhere", http.StatusFound)
			return
		}
		switch r.URL.Path {
		case "/dl/manifest.json":
			if fs.raw != nil {
				w.Write(fs.raw)
				return
			}
			json.NewEncoder(w).Encode(fs.manifest)
		case "/dl/" + name:
			w.Write(fs.body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fs.Close)
	return fs
}

// fakeManager is a service manager whose agent "starts" as a new pid.
type fakeManager struct {
	mu         sync.Mutex
	pid        int
	restarts   int
	preflight  error
	failN      int    // the first failN restarts never come up
	stateWrong bool   // agent.state names another pid
	home       string // writes agent.state here on start
	binary     string
	forced     bool
	onRestart  func(n int) // called inside Restart with the restart count
	onMainPID  func()      // called inside MainPID
}

func (m *fakeManager) Preflight(context.Context) error { return m.preflight }
func (m *fakeManager) MainPID(context.Context) (int, error) {
	if m.onMainPID != nil {
		m.onMainPID()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pid, nil
}
func (m *fakeManager) Restart(ctx context.Context, old int) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.restarts++
	if m.onRestart != nil {
		m.onRestart(m.restarts)
	}
	if m.restarts <= m.failN {
		m.pid = 0
		return m.forced, nil
	}
	m.pid = 1000 + m.restarts
	out, _ := runBinary(ctx, m.binary, []string{"version"}, nil)
	ver := strings.TrimPrefix(strings.TrimSpace(out), "agentsmith ")
	pid := m.pid
	if m.stateWrong {
		pid++
	}
	data, _ := json.Marshal(map[string]any{"pid": pid, "version": ver})
	os.WriteFile(filepath.Join(m.home, "agent.state"), data, 0600)
	return m.forced, nil
}

var errPreflight = errors.New("the loaded agent service does not use KillMode=process")

type harness struct {
	t       *testing.T
	dir     string // binary directory
	binary  string
	home    string
	srv     *fakeServer
	mgr     *fakeManager
	env     *Env
	out     bytes.Buffer
	noUnit  bool
	uid     uint32
	steps   []string
	crashAt string
}

func newHarness(t *testing.T, installed []byte, serverVer string, served []byte) *harness {
	t.Helper()
	me, err := user.Current()
	if err != nil {
		t.Skip("no current user")
	}
	uid64, _ := strconv.ParseUint(me.Uid, 10, 32)
	h := &harness{t: t, uid: uint32(uid64)}
	base := trustedTempDir(t)
	h.dir = filepath.Join(base, "bin")
	h.home = filepath.Join(base, "home")
	os.MkdirAll(h.dir, 0755)
	os.Chmod(h.dir, 0755)
	os.MkdirAll(h.home, 0700)
	h.binary = filepath.Join(h.dir, "agentsmith")
	if resolved, err := filepath.EvalSymlinks(h.dir); err == nil {
		h.binary = filepath.Join(resolved, "agentsmith")
	}
	writeExec(t, h.binary, installed, 0755)
	h.srv = newFakeServer(t, serverVer, served)
	h.writeConfig(`{"server_url":"` + h.srv.URL + `","machine_id":"m_1","agent_token":"asa_TESTTOKEN","managed":[],"observe":[]}`)
	h.mgr = &fakeManager{pid: 500, home: h.home, binary: h.binary}
	unit := &service.AgentUnit{Manager: "systemd", Binary: h.binary, Account: me.Username, AccountUID: h.uid, AccountHome: me.HomeDir, Home: h.home}
	h.env = &Env{
		Euid: os.Geteuid(), GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Executable: filepath.Join(base, "no-such-exe"),
		LookupUser: user.Lookup, CurrentUser: func() (*user.User, error) { return me, nil },
		Find: func(*user.User) (*service.AgentUnit, error) {
			if h.noUnit {
				return nil, nil
			}
			return unit, nil
		},
		NewManager: func(*service.AgentUnit) Manager { return h.mgr },
		RunBinary: func(ctx context.Context, bin string, args []string, _ *service.AgentUnit) (string, error) {
			return runBinary(ctx, bin, args, nil)
		},
		HTTP:  httpClient,
		Trust: trustAs(int(h.uid)),
		Owner: h.uid, PackageOwned: packagePath,
		Alive:   func(pid int) bool { return pid == 500 && h.mgr.restarts == 0 },
		ProcExe: func(int) (string, bool) { return "", false },
		Hook: func(step string) error {
			h.steps = append(h.steps, step)
			if step == h.crashAt {
				return errors.New("injected crash at " + step)
			}
			return nil
		},
		Now: time.Now, Sleep: func(time.Duration) {}, ConfirmTimeout: 200 * time.Millisecond,
		Out: &h.out, Err: &h.out,
	}
	return h
}

func writeExec(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) writeConfig(s string) {
	if err := os.WriteFile(filepath.Join(h.home, "agent.json"), []byte(s), 0600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) run(args ...string) int {
	h.t.Helper()
	h.out.Reset()
	opts, err := parseFlags(args)
	if err != nil {
		return ExitUsage
	}
	code := Run(context.Background(), h.env, opts)
	h.t.Logf("upgrade %v → %d\n%s", args, code, h.out.String())
	return code
}

func (h *harness) digest(name string) string {
	data, err := os.ReadFile(filepath.Join(filepath.Dir(h.binary), name))
	if err != nil {
		return ""
	}
	return sum(data)
}

// leftovers lists journal and temp entries in the binary's directory.
func (h *harness) leftovers() []string {
	entries, _ := os.ReadDir(filepath.Dir(h.binary))
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".agentsmith-") {
			out = append(out, e.Name())
		}
	}
	return out
}

// trustAs is the real config.Trust (owner, mode and ACL) for an effective uid.
func trustAs(euid int) config.Trust {
	t := config.SystemTrust()
	t.EUID = euid
	return t
}

// trustedTempDir is a fixture directory whose whole path passes the agent's
// trust rule. Go's temp dir is the sticky, world-writable /tmp on Ubuntu,
// which the protected-path checks rightly refuse (testutil).
func trustedTempDir(t *testing.T) string {
	t.Helper()
	return testutil.TrustedTempDir(t, config.SystemTrust().CheckPath)
}
