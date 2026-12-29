package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/agent-grid/agentsmith/internal/runnername"
	"github.com/agent-grid/agentsmith/internal/store"
)

type testCLI struct {
	*cli
	out, errOut *bytes.Buffer
}

func newTestCLI(stdin string) *testCLI {
	out, errOut := &bytes.Buffer{}, &bytes.Buffer{}
	return &testCLI{
		cli: &cli{
			stdin: strings.NewReader(stdin), stdout: out, stderr: errOut,
			stdinTTY:    func() bool { return false },
			tailscaleIP: func() (string, error) { return "", errors.New("no tailscale in tests") },
			writeConfig: saveConfig,
		},
		out: out, errOut: errOut,
	}
}

var passwordLineRE = regexp.MustCompile(`(?m)^  Password:  ([A-Za-z0-9]{24})$`)

func readConfigFile(t *testing.T, dir string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, configFileName))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func storedPasswordMatches(t *testing.T, dir, pw string) bool {
	t.Helper()
	st, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	h, found, err := st.AdminPasswordHash(context.Background())
	if err != nil || !found {
		t.Fatalf("no stored password: %v", err)
	}
	return bcrypt.CompareHashAndPassword([]byte(h), []byte(pw)) == nil
}

func TestInitDefaultsAndForce(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // a service account's home; the data dir comes from the flag
	dir := filepath.Join(t.TempDir(), "srv")
	c := newTestCLI("")
	if err := c.main([]string{"init", "--data-dir", dir}); err != nil {
		t.Fatal(err)
	}
	out := c.out.String()
	m := passwordLineRE.FindStringSubmatch(out)
	if m == nil || !strings.Contains(out, "  URL:       http://127.0.0.1:7878\n") {
		t.Fatalf("init output:\n%s", out)
	}
	if !storedPasswordMatches(t, dir, m[1]) {
		t.Fatal("printed password does not match the stored hash")
	}
	for path, want := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, configFileName): 0o600, filepath.Join(dir, dbFileName): 0o600} {
		fi, err := os.Stat(path)
		if err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != want) {
			t.Fatalf("%s: mode %v, want %v (%v)", filepath.Base(path), fi.Mode().Perm(), want, err)
		}
	}
	cfg := readConfigFile(t, dir)
	if cfg["listen"] != "127.0.0.1:7878" || cfg["public_url"] != "http://127.0.0.1:7878" || cfg["plain_http_ok"] != nil {
		t.Fatalf("server.json: %v", cfg)
	}
	if c.errOut.Len() != 0 {
		t.Fatalf("unexpected warning: %s", c.errOut)
	}

	if err := newTestCLI("").main([]string{"init", "--data-dir", dir}); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("second init: %v", err)
	}
	c2 := newTestCLI("")
	if err := c2.main([]string{"init", "--data-dir", dir, "--force", "--listen", "127.0.0.1:9999"}); err != nil {
		t.Fatal(err)
	}
	m2 := passwordLineRE.FindStringSubmatch(c2.out.String())
	if m2 == nil || m2[1] == m[1] || !storedPasswordMatches(t, dir, m2[1]) || storedPasswordMatches(t, dir, m[1]) {
		t.Fatal("--force did not reset the password")
	}
}

func TestInitPlainHTTPRules(t *testing.T) {
	base := t.TempDir()
	dir := func(name string) string { return filepath.Join(base, name) }

	err := newTestCLI("").main([]string{"init", "--data-dir", dir("a"), "--listen", "192.0.2.10:7878"})
	if err == nil || !strings.Contains(err.Error(), "--insecure-http") {
		t.Fatalf("non-loopback http without the flag: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir("a"), configFileName)); err == nil {
		t.Fatal("refused init still wrote server.json")
	}

	c := newTestCLI("")
	if err := c.main([]string{"init", "--data-dir", dir("b"), "--listen", "192.0.2.10:7878", "--insecure-http"}); err != nil {
		t.Fatal(err)
	}
	if cfg := readConfigFile(t, dir("b")); cfg["plain_http_ok"] != true || cfg["public_url"] != "http://192.0.2.10:7878" {
		t.Fatalf("server.json: %v", cfg)
	}
	if !strings.Contains(c.errOut.String(), "warning") {
		t.Fatal("no plain-HTTP warning")
	}

	if err := newTestCLI("").main([]string{"init", "--data-dir", dir("c"), "--listen", "0.0.0.0:7878"}); err == nil || !strings.Contains(err.Error(), "--public-url") {
		t.Fatalf("all interfaces without public url: %v", err)
	}
	// An https URL does not make a plain-HTTP non-loopback listener safe.
	if err := newTestCLI("").main([]string{"init", "--data-dir", dir("d"), "--listen", "0.0.0.0:7878", "--public-url", "https://ci.example.com/"}); err == nil ||
		!strings.Contains(err.Error(), "without TLS") {
		t.Fatalf("plain listener behind an https URL: %v", err)
	}
	if err := newTestCLI("").main([]string{"init", "--data-dir", dir("d"), "--listen", "0.0.0.0:7878", "--public-url", "https://ci.example.com/", "--insecure-http"}); err != nil {
		t.Fatal(err)
	}
	if cfg := readConfigFile(t, dir("d")); cfg["public_url"] != "https://ci.example.com" || cfg["plain_http_ok"] != true {
		t.Fatalf("server.json: %v", cfg)
	}
	// TLS: the default public URL becomes https; an explicit http one is refused.
	cert := filepath.Join(base, "cert.pem")
	key := filepath.Join(base, "key.pem")
	_ = os.WriteFile(cert, []byte("x"), 0o600)
	_ = os.WriteFile(key, []byte("x"), 0o600)
	if err := newTestCLI("").main([]string{"init", "--data-dir", dir("t"), "--listen", "192.0.2.10:7878", "--tls-cert", cert, "--tls-key", key}); err != nil {
		t.Fatal(err)
	}
	if cfg := readConfigFile(t, dir("t")); cfg["public_url"] != "https://192.0.2.10:7878" || cfg["plain_http_ok"] != nil || cfg["tls_cert"] != cert {
		t.Fatalf("TLS server.json: %v", cfg)
	}
	if err := newTestCLI("").main([]string{"init", "--data-dir", dir("u"), "--listen", "192.0.2.10:7878", "--tls-cert", cert, "--tls-key", key,
		"--public-url", "http://192.0.2.10:7878"}); err == nil || !strings.Contains(err.Error(), "must be https") {
		t.Fatalf("TLS with an http public URL: %v", err)
	}
	for _, bad := range []string{"ftp://ci.example.com", "https://ci.example.com/x", "https://ci.example.com?a=$(id)", "http://ci example.com",
		"http://127.0.0.1:70000", "http://127.0.0.1:0", "http://[2001:db8::zz]:7878", "http://[127.0.0.1]:7878", "http://999.1.1.1:7878", "http://ci.example.com'"} {
		if err := newTestCLI("").main([]string{"init", "--data-dir", dir("e"), "--public-url", bad}); err == nil {
			t.Errorf("public url %q accepted", bad)
		}
	}
}

func TestInitTailscale(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "srv")
	c := newTestCLI("")
	c.tailscaleIP = func() (string, error) { return "192.0.2.7", nil }
	if err := c.main([]string{"init", "--tailscale", "--data-dir", dir}); err != nil {
		t.Fatal(err)
	}
	cfg := readConfigFile(t, dir)
	if cfg["listen"] != "192.0.2.7:7878" || cfg["public_url"] != "http://192.0.2.7:7878" || cfg["plain_http_ok"] != true {
		t.Fatalf("server.json: %v", cfg)
	}
	if err := newTestCLI("").main([]string{"init", "--tailscale", "--listen", "127.0.0.1:1", "--data-dir", dir}); err == nil {
		t.Fatal("--tailscale with --listen accepted")
	}
	bad := newTestCLI("")
	if err := bad.main([]string{"init", "--tailscale", "--data-dir", filepath.Join(t.TempDir(), "x")}); err == nil {
		t.Fatal("tailscale failure ignored")
	}
}

func initForTest(t *testing.T, args ...string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "srv")
	if err := newTestCLI("").main(append([]string{"init", "--data-dir", dir}, args...)); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestTokenCreateOutput(t *testing.T) {
	dir := initForTest(t)
	c := newTestCLI("")
	if err := c.main([]string{"token", "create", "--data-dir", dir, "--ttl", "2h", "--uses", "3"}); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(c.out.String(), "\n"), "\n")
	if len(lines) != 2 || !joinTokenRE.MatchString(lines[0]) {
		t.Fatalf("stdout:\n%s", c.out)
	}
	if lines[1] != joinCommand("http://127.0.0.1:7878", lines[0]) {
		t.Fatalf("command: %s", lines[1])
	}
	st, _ := openStore(dir)
	tok, err := st.UsableJoinToken(context.Background(), hashToken(lines[0]), time.Now())
	st.Close()
	if err != nil || tok.UsesLeft != 3 {
		t.Fatalf("stored token: %+v %v", tok, err)
	}

	if err := newTestCLI("").main([]string{"token", "create", "--data-dir", dir, "--runner-repo", "acme/web"}); err == nil {
		t.Fatal("runner repo off the watch list accepted")
	}
	if err := newTestCLI("").main([]string{"watch", "add", "acme/web", "--data-dir", dir}); err != nil {
		t.Fatal(err)
	}
	c = newTestCLI("")
	if err := c.main([]string{"token", "create", "--data-dir", dir, "--runner-repo", "acme/web", "--runner-labels", "as-gpu, overflow-ci", "--runner-count", "2"}); err != nil {
		t.Fatal(err)
	}
	// Capability runners (SPEC.md §3.2): defaults are always kept, labels are
	// rule labels plus at most one validated role label.
	for _, args := range [][]string{{"--no-default-labels", "--runner-labels", "as-gpu"}, {"--runner-labels", "fleet test"},
		{"--runner-labels", "overflow-ci,spare-ci"}, {"--runner-labels", "release-mac"}, {"--runner-labels", "self-hosted"}} {
		if err := newTestCLI("").main(append([]string{"token", "create", "--data-dir", dir, "--runner-repo", "acme/web"}, args...)); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	for _, args := range [][]string{{"--no-default-labels"}, {"--no-default-labels", "--runner-repo", "acme/web", "--runner-labels", "size-s"}} {
		err := newTestCLI("").main(append([]string{"token", "create", "--data-dir", dir}, args...))
		if err == nil || !strings.Contains(err.Error(), runnername.NoDefaultLabelsRefused) {
			t.Errorf("%v: %v", args, err)
		}
	}
	// Runner-spec tokens are single-use and last at most an hour (issue #12).
	for _, args := range [][]string{{"--uses", "2"}, {"--ttl", "61m"}, {"--ttl", "2h"}, {"--uses", "50", "--ttl", "15m"}} {
		c = newTestCLI("")
		err := c.main(append([]string{"token", "create", "--data-dir", dir, "--runner-repo", "acme/web"}, args...))
		// Report only the stdout size: on a regression it holds a live token.
		if err == nil || !strings.Contains(err.Error(), "a join token that creates a runner must") || c.out.Len() != 0 {
			t.Fatalf("%v: %v, stdout %d bytes", args, err, c.out.Len())
		}
	}
	for _, args := range [][]string{{"--uses", "1", "--ttl", "1h"}, {"--ttl", "15m"}} {
		if err := newTestCLI("").main(append([]string{"token", "create", "--data-dir", dir, "--runner-repo", "acme/web"}, args...)); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}

	// The CLI prints the https form for an https public URL.
	b, _ := json.Marshal(Config{Listen: "127.0.0.1:7878", PublicURL: "https://ci.example.com"})
	if err := os.WriteFile(filepath.Join(dir, configFileName), b, 0o600); err != nil {
		t.Fatal(err)
	}
	c = newTestCLI("")
	if err := c.main([]string{"token", "create", "--data-dir", dir}); err != nil {
		t.Fatal(err)
	}
	if l := strings.Split(c.out.String(), "\n"); len(l) < 2 || !strings.HasPrefix(l[1], "if as_sh=$(curl -fsS --connect-timeout 10 --proto '=https' -L --max-redirs 0 -w '%{http_code}' 'https://ci.example.com/install.sh'); then case $as_sh in *200) ") {
		t.Fatalf("https CLI command: %q", c.out.String())
	}

	// A non-loopback plain-HTTP config without plain_http_ok refuses.
	b, _ = json.Marshal(Config{Listen: "192.0.2.10:7878", PublicURL: "http://192.0.2.10:7878"})
	if err := os.WriteFile(filepath.Join(dir, configFileName), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := newTestCLI("").main([]string{"token", "create", "--data-dir", dir}); err == nil || !strings.Contains(err.Error(), "insecure-http") {
		t.Fatalf("unapproved plain http: %v", err)
	}
}

func TestGitHubSetTokenCLI(t *testing.T) {
	dir := initForTest(t)
	const tok = "ghp_TESTTOKENcli0000000000000000000000"
	c := newTestCLI(tok + "\n")
	if err := c.main([]string{"github", "set-token", "--provision", "--data-dir", dir}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c.out.String()+c.errOut.String(), "TESTTOKEN") {
		t.Fatal("token echoed")
	}
	st, _ := openStore(dir)
	defer st.Close()
	ctx := context.Background()
	if v, found, _ := st.GetSecret(ctx, store.SecretGitHubProvisionToken); !found || v != tok {
		t.Fatal("provision token not stored")
	}
	if _, found, _ := st.GetSecret(ctx, store.SecretGitHubToken); found {
		t.Fatal("poll token set by --provision")
	}
	if err := newTestCLI("").main([]string{"github", "set-token", "--data-dir", dir}); err == nil {
		t.Fatal("empty token accepted")
	}
}

func TestWatchCLI(t *testing.T) {
	dir := initForTest(t)
	for _, args := range [][]string{{"add", "acme/web"}, {"add", "acme/api"}, {"add", "acme/web"}, {"remove", "acme/api"}} {
		if err := newTestCLI("").main(append(append([]string{"watch"}, args...), "--data-dir", dir)); err != nil {
			t.Fatalf("watch %v: %v", args, err)
		}
	}
	c := newTestCLI("")
	if err := c.main([]string{"watch", "list", "--data-dir", dir}); err != nil {
		t.Fatal(err)
	}
	if c.out.String() != "acme/web\n" {
		t.Fatalf("list: %q", c.out)
	}
	if err := newTestCLI("").main([]string{"watch", "add", "not a repo", "--data-dir", dir}); err == nil {
		t.Fatal("bad repo accepted")
	}
	if err := newTestCLI("").main([]string{"watch", "remove", "acme/zzz", "--data-dir", dir}); err == nil {
		t.Fatal("removing an unwatched repo succeeded")
	}
}

func TestPasswdCLI(t *testing.T) {
	dir := initForTest(t)
	c := newTestCLI("a-new-password-1\n")
	if err := c.main([]string{"passwd", "--data-dir", dir}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c.out.String(), "a-new-password-1") || !storedPasswordMatches(t, dir, "a-new-password-1") {
		t.Fatal("stdin password not stored or echoed")
	}
	c = newTestCLI("")
	if err := c.main([]string{"passwd", "--data-dir", dir}); err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`New admin password: ([A-Za-z0-9]{24})`).FindStringSubmatch(c.out.String())
	if m == nil || !storedPasswordMatches(t, dir, m[1]) {
		t.Fatalf("generated password: %q", c.out)
	}
	if err := newTestCLI("short\n").main([]string{"passwd", "--data-dir", dir}); err == nil {
		t.Fatal("short password accepted")
	}
}

func TestDefaultDataDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this default-data-directory test asserts Unix shell home and path conventions")
	}
	home := t.TempDir()
	t.Setenv("AGENTSMITH_HOME", home)
	if d, _ := defaultDataDir(); d != filepath.Join(home, "server") {
		t.Fatalf("AGENTSMITH_HOME: %s", d)
	}
	t.Setenv("AGENTSMITH_HOME", "")
	t.Setenv("HOME", home)
	if os.Geteuid() != 0 {
		if d, _ := defaultDataDir(); d != filepath.Join(home, ".agentsmith", "server") {
			t.Fatalf("HOME: %s", d)
		}
	}
	if d, _ := resolveDataDir("/srv/agentsmith"); d != "/srv/agentsmith" {
		t.Fatalf("flag: %s", d)
	}
}

func TestRunRefusesBadConfig(t *testing.T) {
	if err := newTestCLI("").main([]string{"run", "--data-dir", filepath.Join(t.TempDir(), "none")}); err == nil || !strings.Contains(err.Error(), "server init") {
		t.Fatalf("missing config: %v", err)
	}
	if err := newTestCLI("").main([]string{"--demo", "--listen", "192.0.2.1:7878"}); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("demo on non-loopback: %v", err)
	}
	if err := newTestCLI("").main([]string{"run", "--tls-cert", "x"}); err == nil {
		t.Fatal("cert without key accepted")
	}
	// The stored address is bound as is; a bind failure is a clear error.
	dir := initForTest(t, "--listen", "192.0.2.123:7878", "--insecure-http")
	err := newTestCLI("").main([]string{"run", "--data-dir", dir})
	if err == nil || !strings.Contains(err.Error(), "cannot listen on 192.0.2.123:7878") {
		t.Fatalf("bind failure: %v", err)
	}
}

func TestGitHubSetTokenRefusesTerminal(t *testing.T) {
	dir := initForTest(t)
	c := newTestCLI("ghp_TESTTOKENtty00000000\n")
	c.stdinTTY = func() bool { return true }
	err := c.main([]string{"github", "set-token", "--data-dir", dir})
	if err == nil || !strings.Contains(err.Error(), "pbpaste | agentsmith server github set-token") {
		t.Fatalf("terminal input: %v", err)
	}
	st, _ := openStore(dir)
	defer st.Close()
	if _, found, _ := st.GetSecret(context.Background(), store.SecretGitHubToken); found {
		t.Fatal("token stored from a terminal")
	}
}

func TestRunTransportPolicy(t *testing.T) {
	// Approved at init for the stored address: the policy passes and run
	// gets as far as binding (which fails: the address is not local).
	dir := initForTest(t, "--listen", "192.0.2.123:7878", "--insecure-http")
	if err := newTestCLI("").main([]string{"run", "--data-dir", dir}); err == nil || !strings.Contains(err.Error(), "cannot listen on 192.0.2.123:7878") {
		t.Fatalf("approved listener: %v", err)
	}
	// A different non-loopback --listen loses the stored approval...
	err := newTestCLI("").main([]string{"run", "--data-dir", dir, "--listen", "192.0.2.124:7878"})
	if err == nil || !strings.Contains(err.Error(), "refusing to start") {
		t.Fatalf("override without approval: %v", err)
	}
	// ...unless --insecure-http is given to run.
	err = newTestCLI("").main([]string{"run", "--data-dir", dir, "--listen", "192.0.2.124:7878", "--insecure-http"})
	if err == nil || !strings.Contains(err.Error(), "cannot listen on 192.0.2.124:7878") {
		t.Fatalf("override with --insecure-http: %v", err)
	}
	// A hand-written config with a plain non-loopback listener and no approval refuses.
	b, _ := json.Marshal(Config{Listen: "192.0.2.10:7878", PublicURL: "https://ci.example.com"})
	if err := os.WriteFile(filepath.Join(dir, configFileName), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := newTestCLI("").main([]string{"run", "--data-dir", dir}); err == nil || !strings.Contains(err.Error(), "without TLS") {
		t.Fatalf("unapproved plain listener: %v", err)
	}
	if err := newTestCLI("").main([]string{"token", "create", "--data-dir", dir}); err == nil || !strings.Contains(err.Error(), "insecure-http") {
		t.Fatalf("CLI token on unapproved plain listener: %v", err)
	}
}

// goroutinesIn returns the stacks of goroutines with a frame whose function
// name contains one of frames. "created by" lines are skipped, so a
// goroutine that is only unwinding after its work does not count.
func goroutinesIn(frames ...string) []string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	var out []string
	for _, g := range strings.Split(string(buf), "\n\n") {
	lines:
		for _, line := range strings.Split(g, "\n") {
			if strings.HasPrefix(line, "created by ") {
				continue
			}
			for _, f := range frames {
				if strings.Contains(line, f) {
					out = append(out, g)
					break lines
				}
			}
		}
	}
	return out
}

// assertRunCleanedUp fails unless, at the moment it is called, no goroutine
// is running a Server loop (they can touch the store, so they must be gone
// before run returns), run's serve goroutine is gone too (it may take a
// moment to unwind after reporting), and the data dir can be removed.
func assertRunCleanedUp(t *testing.T, dir string) {
	t.Helper()
	if left := goroutinesIn("internal/server.(*Server)"); len(left) > 0 {
		t.Fatalf("%d background goroutine(s) outlived run:\n%s", len(left), strings.Join(left, "\n\n"))
	}
	deadline := time.Now().Add(2 * time.Second)
	for left := goroutinesIn("internal/server.(*cli)"); len(left) > 0; left = goroutinesIn("internal/server.(*cli)") {
		if time.Now().After(deadline) {
			t.Fatalf("%d run goroutine(s) outlived run:\n%s", len(left), strings.Join(left, "\n\n"))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if dir == "" {
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("data dir: %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("data dir came back after removal: %v", err)
	}
}

func TestRunTLSFixesHTTPPublicURL(t *testing.T) {
	dir := initForTest(t, "--listen", "127.0.0.1:65530")
	c := newTestCLI("")
	addr := c.holdListener(t)
	missing := filepath.Join(t.TempDir(), "missing.pem")
	err := c.main([]string{"run", "--data-dir", dir, "--listen", addr, "--tls-cert", missing, "--tls-key", missing})
	// The certificate does not exist, so serving fails after the policy.
	if err == nil || !strings.Contains(err.Error(), "missing.pem") {
		t.Fatalf("run with a missing certificate: %v, want a certificate load error", err)
	}
	if !strings.Contains(c.errOut.String(), "the public URL is https://127.0.0.1:65530") {
		t.Fatalf("public URL not switched to https:\n%s", c.errOut)
	}
	assertRunCleanedUp(t, "")
}

// Regression for #62: when serving fails, run must stop and wait for the
// janitor and poller before closing the store, or they write SQLite files
// into the data dir after run returns.
func TestRunServeErrorStopsBackgroundWork(t *testing.T) {
	dir := initForTest(t, "--listen", "127.0.0.1:65530")
	missing := filepath.Join(t.TempDir(), "missing.pem")
	c := newTestCLI("")
	addr := c.holdListener(t)
	err := c.main([]string{"run", "--data-dir", dir, "--listen", addr, "--tls-cert", missing, "--tls-key", missing})
	// The error must come from loading the certificate inside ServeTLS,
	// after the background loops started, not from an earlier bind failure.
	if err == nil || !strings.Contains(err.Error(), "missing.pem") {
		t.Fatalf("run with a missing certificate: %v, want a certificate load error", err)
	}
	assertRunCleanedUp(t, dir)
}

// On SIGINT, run shuts down gracefully and leaves no background loop behind.
func TestRunSignalStopsBackgroundWork(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Go does not implement sending os.Interrupt on Windows")
	}
	// Catch SIGINT in the test too, so a signal can never kill the test
	// binary even if run has already returned and dropped its handler.
	sigc := make(chan os.Signal, 1)
	signal.Notify(sigc, os.Interrupt)
	defer signal.Stop(sigc)
	c := newTestCLI("")
	addr := c.holdListener(t)
	dir := initForTest(t, "--listen", addr)
	p, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { defer close(done); done <- c.main([]string{"run", "--data-dir", dir}) }()
	// Also when a check stops the test. A signal sent before run registers its
	// handler is lost, so it is sent until run has returned.
	defer func() {
		for range 150 {
			select {
			case <-done:
				return
			default:
			}
			_ = p.Signal(os.Interrupt)
			time.Sleep(100 * time.Millisecond)
		}
		t.Error("run goes on after the test")
	}()

	// Signal only once the server answers: run has registered its signal
	// handler by then, so the signal cannot kill the test binary.
	// A request sent before run serves waits in the held listener's queue.
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := client.Get("http://" + addr + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		select {
		case err := <-done:
			t.Fatalf("run returned before serving: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("server never became healthy: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// run must still be serving when the signal is sent.
	select {
	case err := <-done:
		t.Fatalf("run returned before the signal: %v", err)
	default:
	}
	if err := p.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("graceful shutdown: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("run did not return after SIGINT")
	}
	assertRunCleanedUp(t, dir)
}

// Server.Wait returns once the context given to Start is cancelled, with
// every loop gone: janitor and poller, or janitor and demo refresh.
func TestServerWaitStopsBackgroundLoops(t *testing.T) {
	for _, demo := range []bool{false, true} {
		s := jobTestServer(t, demo)
		ctx, cancel := context.WithCancel(t.Context())
		s.Start(ctx)
		cancel()
		waited := make(chan struct{})
		go func() { s.Wait(); close(waited) }()
		select {
		case <-waited:
		case <-time.After(10 * time.Second):
			t.Fatalf("demo=%v: Wait did not return after cancel", demo)
		}
		assertRunCleanedUp(t, "")
	}
}

func TestAdminTightensDataDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Unix server tightens permission bits and checks Unix owners")
	}
	dir := initForTest(t)
	_ = os.Chmod(dir, 0o755)
	_ = os.Chmod(filepath.Join(dir, configFileName), 0o644)
	_ = os.Chmod(filepath.Join(dir, dbFileName), 0o644)
	if err := newTestCLI("").main([]string{"watch", "list", "--data-dir", dir}); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, configFileName): 0o600, filepath.Join(dir, dbFileName): 0o600} {
		if fi, _ := os.Stat(path); fi.Mode().Perm() != want {
			t.Errorf("%s: %v, want %v", filepath.Base(path), fi.Mode().Perm(), want)
		}
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := newTestCLI("").main([]string{"watch", "list", "--data-dir", link}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlinked data dir: %v", err)
	}
}

func TestWatchLowercases(t *testing.T) {
	dir := initForTest(t)
	for _, r := range []string{"Acme/Web", "acme/web", "ACME/WEB"} {
		if err := newTestCLI("").main([]string{"watch", "add", r, "--data-dir", dir}); err != nil {
			t.Fatal(err)
		}
	}
	c := newTestCLI("")
	_ = c.main([]string{"watch", "list", "--data-dir", dir})
	if c.out.String() != "acme/web\n" {
		t.Fatalf("list: %q", c.out)
	}
	if err := newTestCLI("").main([]string{"watch", "remove", "ACME/Web", "--data-dir", dir}); err != nil {
		t.Fatal(err)
	}
}

// seedSession stores one session and returns the admin hash and session hash.
func seedSession(t *testing.T, dir string) (adminHash, sessHash string) {
	t.Helper()
	st, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sessHash = hashToken("TESTSESSION-sentinel-00000000000000000000")
	if err := st.CreateSession(context.Background(), sessHash, time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	adminHash, _, _ = st.AdminPasswordHash(context.Background())
	return adminHash, sessHash
}

func assertPasswordAndSessionKept(t *testing.T, dir, adminHash, sessHash string) {
	t.Helper()
	st, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if h, _, _ := st.AdminPasswordHash(context.Background()); h != adminHash {
		t.Fatal("admin password changed by a failed init --force")
	}
	if ok, _ := st.SessionValid(context.Background(), sessHash, time.Now()); !ok {
		t.Fatal("sessions purged by a failed init --force")
	}
}

func TestInitForceConfigWriteFailureKeepsPassword(t *testing.T) {
	dir := initForTest(t)
	adminHash, sessHash := seedSession(t, dir)
	c := newTestCLI("")
	c.writeConfig = func(Config) error { return errors.New("injected rename failure") }
	err := c.main([]string{"init", "--force", "--data-dir", dir, "--listen", "127.0.0.1:9998"})
	if err == nil || !strings.Contains(err.Error(), "admin password was not changed") {
		t.Fatalf("config write failure: %v", err)
	}
	if strings.Contains(c.out.String(), "Password:") {
		t.Fatal("printed a password that was never set")
	}
	assertPasswordAndSessionKept(t, dir, adminHash, sessHash)
	if cfg := readConfigFile(t, dir); cfg["listen"] != "127.0.0.1:7878" {
		t.Fatalf("server.json changed: %v", cfg)
	}
}

func TestInitForcePasswordFailureAfterConfig(t *testing.T) {
	dir := initForTest(t)
	adminHash, sessHash := seedSession(t, dir)
	st, _ := openStore(dir)
	if _, err := st.DB.Exec(`CREATE TRIGGER block_purge BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'blocked'); END`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	c := newTestCLI("")
	err := c.main([]string{"init", "--force", "--data-dir", dir, "--listen", "127.0.0.1:9998"})
	if err == nil || !strings.Contains(err.Error(), "previous admin password still works") {
		t.Fatalf("password failure after config: %v", err)
	}
	if strings.Contains(c.out.String(), "Password:") {
		t.Fatal("printed a password that was never set")
	}
	assertPasswordAndSessionKept(t, dir, adminHash, sessHash)
	if cfg := readConfigFile(t, dir); cfg["listen"] != "127.0.0.1:9998" {
		t.Fatalf("server.json not written first: %v", cfg)
	}
}

// holdListener opens a loopback listener, has run serve on it and returns its
// address. The port is never released before run uses it, so no other process
// can take it.
func (c *testCLI) holdListener(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	addr := ln.Addr().String()
	c.listen = func(network, address string) (net.Listener, error) {
		if network != "tcp" || address != addr {
			return nil, fmt.Errorf("run listens on %s %s, want tcp %s", network, address, addr)
		}
		return ln, nil
	}
	return addr
}

func TestTokenCreateShort(t *testing.T) {
	dir := initForTest(t)
	// Without the level-3 installer in dist/ there is no short link.
	if err := newTestCLI("").main([]string{"token", "create", "--data-dir", dir, "--short"}); err == nil || !strings.Contains(err.Error(), "make dist") {
		t.Fatalf("--short without a current installer: %v", err)
	}
	inst, err := os.ReadFile("../../scripts/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	writeDist(t, dir, map[string]string{"install.sh": string(inst)})
	c := newTestCLI("")
	if err := c.main([]string{"token", "create", "--data-dir", dir, "--short"}); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(c.out.String(), "\n"), "\n")
	if len(lines) != 3 || !ascTokenRE.MatchString(lines[0]) {
		t.Fatalf("stdout:\n%s", c.out)
	}
	if lines[1] != shortJoinCommand("http://127.0.0.1:7878", lines[0]) || lines[2] != joinCommand("http://127.0.0.1:7878", lines[0]) {
		t.Fatalf("commands:\n%s", c.out)
	}
	st, _ := openStore(dir)
	tok, err := st.UsableJoinToken(context.Background(), hashToken(lines[0]), time.Now())
	st.Close()
	if err != nil || tok.Kind != "short" || tok.UsesLeft != 1 || tok.ExpiresAt.Sub(tok.CreatedAt) != 15*time.Minute {
		t.Fatalf("stored code: %+v %v", tok, err)
	}
	for _, args := range [][]string{{"--short", "--uses", "2"}, {"--short", "--ttl", "61m"}} {
		if err := newTestCLI("").main(append([]string{"token", "create", "--data-dir", dir}, args...)); err == nil {
			t.Fatalf("%v accepted", args)
		}
	}
}
