package upgrade

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/platform"
	"github.com/agent-grid/agentsmith/internal/service"
)

// Env holds every effect `upgrade` has on the machine, so tests can replace
// the service manager, the network, the clock and process checks.
type Env struct {
	Euid         int
	GOOS, GOARCH string
	Executable   string // the running upgrade binary
	SudoUser     string
	LookupUser   func(name string) (*user.User, error)
	CurrentUser  func() (*user.User, error)
	Find         func(caller *user.User) (*service.AgentUnit, error)
	NewManager   func(u *service.AgentUnit) Manager
	// RunBinary runs `<bin> args…` and returns its output: as the service
	// account with only its own group when root, with a clean environment, no
	// inherited descriptors, working directory / and a 10 s timeout.
	RunBinary func(ctx context.Context, bin string, args []string, account *service.AgentUnit) (string, error)
	HTTP      func(allowHTTP bool) *http.Client
	// Trust is the owner, mode and ACL rule for the binary's directory
	// ancestry and for the binary and .prev (the agent's config.Trust).
	Trust config.Trust
	// Owner is the uid the binary and agentsmith.prev must belong to.
	Owner        uint32
	PackageOwned func(path string) bool
	Alive        func(pid int) bool
	// ProcExe is the executable path of pid where the OS exposes it.
	ProcExe        func(pid int) (string, bool)
	Hook           func(step string) error // crash injection in tests
	Now            func() time.Time
	Sleep          func(time.Duration)
	ConfirmTimeout time.Duration
	Out, Err       io.Writer
}

// DefaultEnv is this machine.
func DefaultEnv(stdout, stderr io.Writer) *Env {
	euid := os.Geteuid()
	exe, _ := os.Executable()
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	e := &Env{
		Euid: euid, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Executable: exe,
		SudoUser: os.Getenv("SUDO_USER"), LookupUser: user.Lookup, CurrentUser: user.Current,
		RunBinary: runBinary, HTTP: httpClient, PackageOwned: packageOwned,
		Alive: processAlive, ProcExe: procExe, Now: time.Now, Sleep: time.Sleep,
		ConfirmTimeout: 60 * time.Second, Out: stdout, Err: stderr,
	}
	e.Find = func(caller *user.User) (*service.AgentUnit, error) {
		return service.FindAgent(service.FindOptions{Caller: caller})
	}
	e.NewManager = func(u *service.AgentUnit) Manager {
		if u.Manager == "systemd" {
			return newSystemd(u, euid)
		}
		return newLaunchd(u, e.Alive)
	}
	// As root only root-owned entries pass; otherwise this account's or root's.
	e.Owner = uint32(euid)
	e.Trust = config.SystemTrust()
	return e
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := platform.Signal(pid, 0)
	// Where a process cannot be probed (Windows, for now), it counts as alive.
	return err == nil || errors.Is(err, syscall.EPERM) || errors.Is(err, platform.ErrNotOnWindows)
}

func procExe(pid int) (string, bool) {
	switch runtime.GOOS {
	case "linux":
		p, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
		if err != nil {
			return "", false
		}
		return strings.TrimSuffix(p, " (deleted)"), true
	case "darwin":
		out, err := exec.Command("/bin/ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
		p := strings.TrimSpace(string(out))
		if err != nil || !filepath.IsAbs(p) {
			return "", false
		}
		return p, true
	}
	return "", false
}

// runBinary runs a binary the way the design requires for a staged or
// installed file.
var runTimeout = 10 * time.Second

func runBinary(ctx context.Context, bin string, args []string, account *service.AgentUnit) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	cmd.Dir = "/"
	// Its own process group, killed whole on timeout, and a bounded wait for
	// stdout: a child left in the background holding the pipe cannot keep
	// the upgrade (and its directory lock) waiting.
	if err := platform.NewProcessGroup(cmd); err != nil {
		return "", err
	}
	cmd.Cancel = func() error { return platform.SignalGroup(cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	if os.Geteuid() == 0 {
		uid, gid := uint32(65534), uint32(65534)
		if account != nil {
			uid, gid = account.AccountUID, account.AccountGID
		} else if nobody, err := user.Lookup("nobody"); err == nil {
			u, _ := strconv.ParseUint(nobody.Uid, 10, 32)
			g, _ := strconv.ParseUint(nobody.Gid, 10, 32)
			uid, gid = uint32(u), uint32(g)
		}
		if err := platform.RunAs(cmd, uid, gid); err != nil {
			return "", err
		}
	}
	var out bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &out, n: 4096}
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s did not run", filepath.Base(bin))
	}
	return out.String(), nil
}

type limitedWriter struct {
	w io.Writer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.n <= 0 {
		return len(p), nil
	}
	q := p
	if len(q) > l.n {
		q = q[:l.n]
	}
	l.n -= len(q)
	_, err := l.w.Write(q)
	return len(p), err
}

// httpClient follows no redirect, sends no credential, and reaches a plain
// HTTP server only directly, never through a proxy.
func httpClient(bool) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = func(r *http.Request) (*url.URL, error) {
		if r.URL.Scheme == "http" {
			return nil, nil // plain HTTP never goes through a proxy
		}
		return http.ProxyFromEnvironment(r)
	}
	return &http.Client{
		Transport: tr,
		Timeout:   10 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirects are not followed")
		},
	}
}

// packageOwned: a path a package manager owns is never replaced.
func packageOwned(path string) bool {
	if packagePath(path) {
		return true
	}
	for _, probe := range [][]string{{"/usr/bin/dpkg", "-S"}, {"/usr/bin/rpm", "-qf"}} {
		if _, err := os.Stat(probe[0]); err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := exec.CommandContext(ctx, probe[0], probe[1], path).Run()
		cancel()
		if err == nil {
			return true
		}
	}
	return false
}

func packagePath(path string) bool {
	clean := filepath.Clean(path)
	for _, part := range strings.Split(clean, "/") {
		if part == "Cellar" || part == "Caskroom" {
			return true
		}
	}
	for _, prefix := range []string{"/bin", "/sbin", "/usr/bin", "/usr/sbin", "/nix/store", "/snap", "/opt/homebrew", "/home/linuxbrew/.linuxbrew"} {
		if clean == prefix || strings.HasPrefix(clean, prefix+"/") {
			return true
		}
	}
	return false
}

// serverBase checks the transport rules of join and the heartbeat: HTTPS, or
// plain HTTP to loopback or with allow_http. No userinfo, query or fragment.
func serverBase(raw string, allowHTTP bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil, errors.New("invalid server URL")
	}
	switch u.Scheme {
	case "https":
	case "http":
		host := u.Hostname()
		ip := net.ParseIP(host)
		if !allowHTTP && host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return nil, errors.New("plain http needs --allow-http (an encrypted overlay only)")
		}
	default:
		return nil, errors.New("server URL must be http or https")
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	return u, nil
}

// sameServer compares scheme, host (case-insensitive), effective port and
// path (a trailing slash aside).
func sameServer(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if u.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	ha, hb := strings.ToLower(a.Hostname()), strings.ToLower(b.Hostname())
	if ia, ib := net.ParseIP(ha), net.ParseIP(hb); ia != nil && ib != nil {
		ha, hb = ia.String(), ib.String()
	}
	return a.Scheme == b.Scheme && ha == hb && port(a) == port(b) &&
		strings.TrimSuffix(a.Path, "/") == strings.TrimSuffix(b.Path, "/")
}

const maxManifest = 64 << 10

func fetchManifest(ctx context.Context, client *http.Client, base *url.URL) (*api.Manifest, error) {
	body, err := get(ctx, client, base, "/dl/manifest.json")
	if err != nil {
		return nil, err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, maxManifest+1))
	if err != nil {
		return nil, errors.New("could not read the manifest")
	}
	if len(data) > maxManifest {
		return nil, errors.New("the manifest is larger than 64 KiB")
	}
	var m api.Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, errors.New("the manifest is not valid JSON")
	}
	return &m, nil
}

func get(ctx context.Context, client *http.Client, base *url.URL, path string) (io.ReadCloser, error) {
	u := *base
	u.Path = base.Path + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach %s (%s)", u.Redacted(), redirectOrNetwork(err))
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("%s answered %d", u.Redacted(), resp.StatusCode)
	}
	return resp.Body, nil
}

func redirectOrNetwork(err error) string {
	if strings.Contains(err.Error(), "redirects are not followed") {
		return "a redirect, which is not followed"
	}
	return "network error"
}
