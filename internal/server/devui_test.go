package server

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// devCheckout writes a minimal checkout layout: web/static and docs/diagrams.
func devCheckout(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{
		"web/static/index.html":       "<!doctype html><html><head><title>t</title></head><body>FROM-DISK</body></html>",
		"web/static/js/app.js":        "console.log('v1');",
		"docs/diagrams/01-x.dark.svg": "<svg xmlns=\"http://www.w3.org/2000/svg\">DISK-SVG</svg>",
		"docs/how-it-works.md":        "not served",
		"secret.txt":                  "SECRET-OUTSIDE",
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func newDevEnv(t *testing.T, uiDir string) *testEnv {
	t.Helper()
	return newTestEnvWith(t, func(c *Config) { c.Dev, c.DevUI = true, uiDir })
}

// startDev runs the dev watcher with a short poll until the test ends.
func startDev(t *testing.T, e *testEnv) {
	t.Helper()
	e.srv.dev.every = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	e.srv.startDevUI(ctx)
	t.Cleanup(func() { cancel(); e.srv.Wait() })
}

func TestDevUIServesFromDisk(t *testing.T) {
	dir := devCheckout(t)
	e := newDevEnv(t, dir)
	resp, out := e.do("GET", "/", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(out), "FROM-DISK") ||
		!strings.Contains(string(out), devReloadTag+"\n</head>") {
		t.Fatalf("index: %d %s", resp.StatusCode, out)
	}
	// Same security headers and the same strict CSP: no inline script.
	if resp.Header.Get("Content-Security-Policy") != csp || resp.Header.Get("X-Frame-Options") != "DENY" ||
		resp.Header.Get("X-Content-Type-Options") != "nosniff" || strings.Contains(csp, "unsafe-inline'; script") {
		t.Fatalf("headers: %v", resp.Header)
	}
	if _, out := e.do("GET", "/js/app.js", nil); string(out) != "console.log('v1');" {
		t.Fatalf("app.js: %q", out)
	}
	// An edit shows on the next request, no rebuild.
	if err := os.WriteFile(filepath.Join(dir, "web/static/js/app.js"), []byte("console.log('v2');"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, out := e.do("GET", "/js/app.js", nil); string(out) != "console.log('v2');" {
		t.Fatalf("edited app.js: %q", out)
	}
	resp, out = e.do("GET", "/docs/diagrams/01-x.dark.svg", nil)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/svg+xml" || !strings.Contains(string(out), "DISK-SVG") {
		t.Fatalf("diagram: %d %q", resp.StatusCode, out)
	}
	resp, out = e.do("GET", "/__dev/reload.js", nil)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/javascript") ||
		!strings.Contains(string(out), "EventSource") {
		t.Fatalf("reload.js: %d %v", resp.StatusCode, resp.Header)
	}
	if resp, _ := e.do("GET", "/healthz", nil); resp.Header.Get(devUIHeader) == "" {
		t.Fatal("healthz does not say dev mode is on")
	}
	// The Host check still applies.
	if resp, _ := e.do("GET", "/", nil, func(r *http.Request) { r.Host = "evil.example.com" }); resp.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("foreign Host: %d", resp.StatusCode)
	}
	// Pointing --dev-ui at web/static itself works too; diagrams are then
	// the embedded ones.
	e2 := newDevEnv(t, filepath.Join(dir, "web", "static"))
	if _, out := e2.do("GET", "/", nil); !strings.Contains(string(out), "FROM-DISK") {
		t.Fatalf("static dir index: %q", out)
	}
	if resp, out := e2.do("GET", "/docs/diagrams/01-architecture.dark.svg", nil); resp.StatusCode != http.StatusOK || !strings.HasPrefix(string(out), "<svg ") {
		t.Fatalf("embedded diagram: %d", resp.StatusCode)
	}
	// --dev without --dev-ui keeps the embedded UI and still reloads.
	e3 := newDevEnv(t, "")
	if _, out := e3.do("GET", "/", nil); !strings.Contains(string(out), "js/app.js") || !strings.Contains(string(out), devReloadTag) {
		t.Fatalf("embedded dev index: %q", out)
	}
}

func TestDevUIRefusesTraversal(t *testing.T) {
	dir := devCheckout(t)
	static := filepath.Join(dir, "web", "static")
	if err := os.Symlink(filepath.Join(dir, "secret.txt"), filepath.Join(static, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(static, "up")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(static, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	e := newDevEnv(t, dir)
	for _, p := range []string{
		"/../secret.txt", "/../../secret.txt", "/%2e%2e/%2e%2e/secret.txt", "/..%2F..%2Fsecret.txt",
		"/link.txt", "/up/secret.txt", "/docs/diagrams/../../secret.txt", "/docs/diagrams/..%2F..%2Fsecret.txt",
		"/docs/how-it-works.md", "/docs/diagrams/../how-it-works.md", "/fifo", "/js", "/__dev/../secret.txt",
	} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			resp, out := e.do("GET", p, nil)
			if strings.Contains(string(out), "SECRET-OUTSIDE") || strings.Contains(string(out), "not served") {
				t.Errorf("%s leaked a file: %d %q", p, resp.StatusCode, out)
			}
			if resp.StatusCode == http.StatusOK && !strings.Contains(string(out), "FROM-DISK") {
				t.Errorf("%s: unexpected 200 %q", p, out)
			}
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s blocked", p)
		}
	}
}

// readEvent reads one server-sent event's name from the stream.
func readEvent(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	name := ""
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("stream ended: %v", err)
		}
		line = strings.TrimRight(line, "\n")
		if line == "" && name != "" {
			return name
		}
		if v, ok := strings.CutPrefix(line, "event: "); ok {
			name = v
		}
	}
}

func TestDevUIReloadEventOnChange(t *testing.T) {
	dir := devCheckout(t)
	e := newDevEnv(t, dir)
	startDev(t, e)

	// Without a session: 401, like any UI API.
	resp, err := http.Get(e.ts.URL + "/__dev/reload")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no session: %d", resp.StatusCode)
	}

	e.mustStatus(http.StatusOK, "GET", "/", nil) // automatic sign-in
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", e.ts.URL+"/__dev/reload", nil)
	resp, err = e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream: %d %v", resp.StatusCode, resp.Header)
	}
	br := bufio.NewReader(resp.Body)
	if ev := readEvent(t, br); ev != "hello" {
		t.Fatalf("first event %q", ev)
	}
	if err := os.WriteFile(filepath.Join(dir, "web/static/css-new.css"), []byte("body{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ev := readEvent(t, br); ev != "reload" {
		t.Fatalf("event %q, want reload", ev)
	}
	// A diagram change reloads too.
	if err := os.WriteFile(filepath.Join(dir, "docs/diagrams/01-x.dark.svg"), []byte("<svg>changed, longer</svg>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ev := readEvent(t, br); ev != "reload" {
		t.Fatalf("event %q, want reload", ev)
	}
}

func TestDevEndpointsAbsentWithoutDev(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	for _, p := range []string{"/__dev/reload", "/__dev/reload.js"} {
		if resp, _ := e.do("GET", p, nil); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", p, resp.StatusCode)
		}
	}
	resp, out := e.do("GET", "/", nil)
	if strings.Contains(string(out), "__dev") {
		t.Fatal("production index loads the reload script")
	}
	for _, c := range resp.Cookies() {
		t.Errorf("production GET / set cookie %s", c.Name)
	}
	if resp, _ := e.do("GET", "/healthz", nil); resp.Header.Get(devUIHeader) != "" {
		t.Fatal("healthz says dev mode is on")
	}
	// --dev-ui alone does not turn dev mode on.
	st, err := store.Open(store.Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := New(Config{Listen: "127.0.0.1:7878", DevUI: devCheckout(t)}, st, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil {
		t.Fatal("--dev-ui without --dev was accepted")
	}
}

func TestDevAutoSignInOnlyInDevOnLoopback(t *testing.T) {
	e := newDevEnv(t, "")
	resp, _ := e.do("GET", "/", nil)
	var got *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == devSessionCookie {
			got = c
		}
		if c.Name == sessionCookie {
			t.Fatal("dev uses the production cookie name")
		}
	}
	if got == nil || !got.HttpOnly || got.SameSite != http.SameSiteStrictMode {
		t.Fatalf("no dev session cookie: %v", resp.Cookies())
	}
	if out := e.mustStatus(http.StatusOK, "GET", "/api/ui/me", nil); !decode[api.Me](t, out).Authenticated {
		t.Fatal("not signed in")
	}
	// Signed in already: no second session.
	if resp, _ := e.do("GET", "/", nil); len(resp.Cookies()) != 0 {
		t.Fatalf("second cookie: %v", resp.Cookies())
	}
	// Only the page signs in, not other files or APIs.
	jar, _ := cookiejar.New(nil)
	e.client = &http.Client{Jar: jar}
	if resp, _ := e.do("GET", "/js/app.js", nil); len(resp.Cookies()) != 0 {
		t.Fatal("a script request signed in")
	}
	e.mustStatus(http.StatusUnauthorized, "GET", "/api/ui/me", nil)
	// A password login in dev also uses the dev cookie.
	resp, _ = e.do("POST", "/api/ui/login", api.LoginRequest{Password: testPassword})
	if len(resp.Cookies()) != 1 || resp.Cookies()[0].Name != devSessionCookie {
		t.Fatalf("login cookie: %v", resp.Cookies())
	}

	// Not from a loopback client: no session, even in dev.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "192.0.2.7:4321"
	if e.srv.devAutoSignIn(rec, req) || len(rec.Result().Cookies()) != 0 {
		t.Fatal("signed in a non-loopback client")
	}
	// A non-loopback listen address: dev mode refuses to start, so there is
	// never a dev server to sign in to.
	st, err := store.Open(store.Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, listen := range []string{"0.0.0.0:7878", "192.0.2.1:7878", "[::]:7878"} {
		if _, err := New(Config{Listen: listen, Dev: true}, st, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil {
			t.Errorf("dev on %s started", listen)
		}
	}
	// Production on loopback: no automatic sign-in.
	p := newTestEnv(t)
	resp, _ = p.do("GET", "/", nil)
	if len(resp.Cookies()) != 0 {
		t.Fatal("production signed in")
	}
	p.mustStatus(http.StatusUnauthorized, "GET", "/api/ui/me", nil)
}

func TestDevTurnsGitHubPollingOff(t *testing.T) {
	// The poll loop drains the wake channel after its first cycle; in dev
	// there is no loop, so a wake stays queued.
	run := func(dev bool) *testEnv {
		e := newTestEnvWith(t, func(c *Config) { c.Dev = dev })
		ctx, cancel := context.WithCancel(context.Background())
		e.srv.Start(ctx)
		t.Cleanup(func() { cancel(); e.srv.Wait() })
		e.srv.onSettingsChanged(ctx)
		return e
	}
	prod := run(false)
	deadline := time.Now().Add(5 * time.Second)
	for len(prod.srv.jobs.wake) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("control: the production poll loop never ran")
		}
		time.Sleep(10 * time.Millisecond)
	}
	dev := run(true)
	time.Sleep(200 * time.Millisecond)
	if len(dev.srv.jobs.wake) != 1 {
		t.Fatal("dev mode ran the GitHub poll loop")
	}
}

func TestRunDevRefusesNonLoopback(t *testing.T) {
	dir := initForTest(t, "--listen", "192.0.2.123:7878", "--insecure-http")
	for _, args := range [][]string{
		{"run", "--data-dir", dir, "--dev"},
		{"run", "--data-dir", dir, "--dev", "--listen", "0.0.0.0:7878"},
		{"run", "--data-dir", dir, "--dev", "--listen", "[::]:7878"},
	} {
		err := newTestCLI("").main(args)
		if err == nil || !strings.Contains(err.Error(), "loopback") {
			t.Errorf("%v: %v", args, err)
		}
	}
	if err := newTestCLI("").main([]string{"run", "--data-dir", dir, "--dev-ui", t.TempDir()}); err == nil || !strings.Contains(err.Error(), "--dev-ui needs --dev") {
		t.Errorf("--dev-ui without --dev: %v", err)
	}
	if err := newTestCLI("").main([]string{"run", "--demo", "--dev", "--dev-ui", t.TempDir()}); err == nil || !strings.Contains(err.Error(), "index.html") {
		t.Errorf("--dev-ui at an empty dir: %v", err)
	}
}

func TestDoctorWarnsInDevMode(t *testing.T) {
	var out serverChecks
	checkDevUI(&out, false, false)
	if len(out) != 0 {
		t.Fatalf("dev check reported when off: %v", out)
	}
	checkDevUI(&out, true, false)
	if len(out) != 1 || out[0].Name != "server.dev" || out[0].Status != api.CheckWarn || !strings.Contains(out[0].Message, "--dev") {
		t.Fatalf("dev check: %+v", out)
	}
	// The real health check reads the header a dev server sets.
	e := newDevEnv(t, "")
	info, err := (&cli{}).healthCheck(context.Background(), e.ts.URL)
	if err != nil || !info.Dev {
		t.Fatalf("health: %+v %v", info, err)
	}
	info, err = (&cli{}).healthCheck(context.Background(), newTestEnv(t).ts.URL)
	if err != nil || info.Dev {
		t.Fatalf("production health: %+v %v", info, err)
	}
}
