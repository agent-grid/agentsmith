package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// devToken is the dev server's current one-time sign-in token.
func devToken(e *testEnv) string {
	e.srv.dev.mu.Lock()
	defer e.srv.dev.mu.Unlock()
	return e.srv.dev.token
}

// devSignIn opens the current sign-in link with the env's client.
func devSignIn(t *testing.T, e *testEnv) {
	t.Helper()
	e.mustStatus(http.StatusOK, "GET", devSignInPath+"?t="+devToken(e), nil)
	e.mustStatus(http.StatusOK, "GET", "/api/ui/me", nil)
}

// rawGet sends one GET without a cookie jar or redirects.
func rawGet(t *testing.T, e *testEnv, path string, edit func(*http.Request)) *http.Response {
	t.Helper()
	req, err := http.NewRequest("GET", e.ts.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(req)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

func devCookie(resp *http.Response) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == devSessionCookie {
			return c
		}
	}
	return nil
}

// Round 1, Medium 1 and 2 (fail-first on the previous head): a page load
// never signs in, not even in --dev from loopback or through a proxy.
func TestDevPageLoadNeverSignsIn(t *testing.T) {
	e := newDevEnv(t, "")
	for _, opts := range [][]reqOpt{nil, {withHeader("X-Forwarded-For", "203.0.113.9")}} {
		resp, _ := e.do("GET", "/", nil, opts...)
		if len(resp.Cookies()) != 0 {
			t.Fatalf("GET / set %v", resp.Cookies())
		}
		e.mustStatus(http.StatusUnauthorized, "GET", "/api/ui/me", nil)
	}
}

// Round 1, Medium 1 (fail-first on the previous head): --dev refuses a data
// dir whose public_url is not loopback, as a proxied production config has.
func TestRunDevRefusesNonLoopbackPublicURL(t *testing.T) {
	// Hold the port, so a run that wrongly gets past the check fails to
	// bind instead of serving.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	dir := initForTest(t, "--listen", ln.Addr().String(), "--public-url", "https://fleet.example.com")
	err = newTestCLI("").main([]string{"run", "--data-dir", dir, "--dev"})
	if err == nil || !strings.Contains(err.Error(), "public_url") {
		t.Fatalf("--dev on a proxied config: %v", err)
	}
	// New refuses it too.
	e := newTestEnv(t)
	cfg := Config{Listen: "127.0.0.1:7878", PublicURL: "https://fleet.example.com", Dev: true}
	if _, err := New(cfg, e.st, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil {
		t.Fatal("New accepted --dev with a proxied public_url")
	}
}

func TestDevSignInLinkIsOneTime(t *testing.T) {
	e := newDevEnv(t, "")
	if resp := rawGet(t, e, devSignInPath+"?t=0123456789abcdef0123456789abcdef", nil); resp.StatusCode != http.StatusForbidden || devCookie(resp) != nil {
		t.Fatalf("wrong token: %d", resp.StatusCode)
	}
	if resp := rawGet(t, e, devSignInPath, nil); resp.StatusCode != http.StatusForbidden || devCookie(resp) != nil {
		t.Fatalf("no token: %d", resp.StatusCode)
	}
	tok := devToken(e)
	if len(tok) != 32 {
		t.Fatalf("token is not 128 bits of hex: %d chars", len(tok))
	}
	resp := rawGet(t, e, devSignInPath+"?t="+tok, nil)
	c := devCookie(resp)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" || c == nil || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode {
		t.Fatalf("sign-in: %d %v", resp.StatusCode, resp.Header)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Error("sign-in response is cacheable")
	}
	me := rawGet(t, e, "/api/ui/me", func(r *http.Request) { r.AddCookie(c) })
	if me.StatusCode != http.StatusOK {
		t.Fatalf("me with the dev cookie: %d", me.StatusCode)
	}
	// Single use: the link is spent and the token has rotated.
	if resp := rawGet(t, e, devSignInPath+"?t="+tok, nil); resp.StatusCode != http.StatusForbidden || devCookie(resp) != nil {
		t.Fatalf("reused link: %d", resp.StatusCode)
	}
	if devToken(e) == tok {
		t.Fatal("token did not rotate")
	}
	// Logout ends the dev session.
	e.client.Jar.SetCookies(mustURL(t, e.ts.URL), []*http.Cookie{{Name: devSessionCookie, Value: c.Value, Path: "/"}})
	e.mustStatus(http.StatusNoContent, "POST", "/api/ui/logout", nil)
	e.mustStatus(http.StatusUnauthorized, "GET", "/api/ui/me", nil)
	// A fresh server (a restart) has a fresh token: the old link is dead.
	e2 := newDevEnv(t, "")
	if devToken(e2) == devToken(e) {
		t.Fatal("restart kept the token")
	}
	// The route does not exist outside dev.
	p := newTestEnv(t)
	if resp := rawGet(t, p, devSignInPath+"?t="+tok, nil); resp.StatusCode != http.StatusNotFound || devCookie(resp) != nil {
		t.Fatalf("production sign-in route: %d", resp.StatusCode)
	}
}

func TestDevSignInRefusesProxiedRequests(t *testing.T) {
	e := newDevEnv(t, "")
	_, port, _ := net.SplitHostPort(e.srv.Cfg.Listen)
	for name, edit := range map[string]func(*http.Request){
		"X-Forwarded-For":           func(r *http.Request) { r.Header.Set("X-Forwarded-For", "203.0.113.9") },
		"X-Forwarded-Host":          func(r *http.Request) { r.Header.Set("X-Forwarded-Host", "fleet.example.com") },
		"X-Forwarded-Proto":         func(r *http.Request) { r.Header.Set("X-Forwarded-Proto", "https") },
		"Forwarded":                 func(r *http.Request) { r.Header.Set("Forwarded", "for=203.0.113.9") },
		"Via":                       func(r *http.Request) { r.Header.Set("Via", "1.1 caddy") },
		"X-Real-IP":                 func(r *http.Request) { r.Header.Set("X-Real-IP", "203.0.113.9") },
		"IPv4-mapped Host":          func(r *http.Request) { r.Host = "[::ffff:127.0.0.1]:" + port },
		"public_url Host, old port": func(r *http.Request) { r.Host = "127.0.0.1:7878" },
	} {
		resp := rawGet(t, e, devSignInPath+"?t="+devToken(e), edit)
		if resp.StatusCode == http.StatusSeeOther || devCookie(resp) != nil {
			t.Errorf("%s: signed in (%d)", name, resp.StatusCode)
		}
	}
	// The refusals did not spend the token; each literal Host works.
	for _, host := range []string{"127.0.0.1", "localhost", "LOCALHOST"} {
		resp := rawGet(t, e, devSignInPath+"?t="+devToken(e), func(r *http.Request) { r.Host = host + ":" + port })
		if resp.StatusCode != http.StatusSeeOther || devCookie(resp) == nil {
			t.Errorf("Host %s: %d", host, resp.StatusCode)
		}
	}
	// A non-loopback peer is refused even with the right Host.
	req := httptest.NewRequest("GET", devSignInPath, nil)
	req.RemoteAddr = "192.0.2.7:4321"
	req.Host = "127.0.0.1:" + port
	if e.srv.devSignInDirect(req) {
		t.Fatal("a non-loopback peer passed")
	}
}

// Codex round 1, Medium: a dev session is never valid in production, even
// on the same data dir, and never survives the dev process.
func TestDevSessionsAreMemoryOnly(t *testing.T) {
	e := newDevEnv(t, "")
	resp := rawGet(t, e, devSignInPath+"?t="+devToken(e), nil)
	c := devCookie(resp)
	if c == nil {
		t.Fatal("no dev session")
	}
	serve := func(cfg Config) *httptest.Server {
		srv, err := New(cfg, e.st, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(ts.Close)
		srv.Cfg.Listen = ts.Listener.Addr().String()
		return ts
	}
	base := Config{DataDir: e.srv.Cfg.DataDir, Listen: "127.0.0.1:7878", PublicURL: "http://127.0.0.1:7878"}
	prod := serve(base)
	devCfg := base
	devCfg.Dev = true
	restarted := serve(devCfg)
	for name, ts := range map[string]*httptest.Server{"production": prod, "restarted dev": restarted} {
		for _, cookie := range []string{sessionCookie, devSessionCookie} {
			req, _ := http.NewRequest("GET", ts.URL+"/api/ui/me", nil)
			req.AddCookie(&http.Cookie{Name: cookie, Value: c.Value})
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s accepted the dev session as %s: %d", name, cookie, resp.StatusCode)
			}
		}
	}
}

func TestDevSessionCap(t *testing.T) {
	e := newDevEnv(t, "")
	for i := 0; i < devMaxSessions; i++ {
		if resp := rawGet(t, e, devSignInPath+"?t="+devToken(e), nil); resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("sign-in %d: %d", i, resp.StatusCode)
		}
	}
	tok := devToken(e)
	if resp := rawGet(t, e, devSignInPath+"?t="+tok, nil); resp.StatusCode != http.StatusTooManyRequests || devCookie(resp) != nil {
		t.Fatalf("over the cap: %d", resp.StatusCode)
	}
	if devToken(e) != tok {
		t.Fatal("a refused sign-in spent the token")
	}
	// Expired sessions free their place.
	e.advance(sessionTTL + time.Minute)
	if resp := rawGet(t, e, devSignInPath+"?t="+devToken(e), nil); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("after expiry: %d", resp.StatusCode)
	}
}

func TestDevReloadStreamCap(t *testing.T) {
	e := newDevEnv(t, "")
	devSignIn(t, e)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	open := func(ctx context.Context) *http.Response {
		req, _ := http.NewRequestWithContext(ctx, "GET", e.ts.URL+"/__dev/reload", nil)
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	for i := 0; i < devMaxStreams; i++ {
		if resp := open(ctx); resp.StatusCode != http.StatusOK {
			t.Fatalf("stream %d: %d", i, resp.StatusCode)
		}
	}
	resp := open(context.Background())
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("stream over the cap: %d", resp.StatusCode)
	}
	cancel()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp := open(t.Context())
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("closed streams never freed their places")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestDevSignInFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "signin")
	e := newTestEnvWith(t, func(c *Config) { c.Dev, c.DevSignInFile = true, path })
	link, err := e.srv.PublishDevSignIn()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(link, "http://127.0.0.1:7878/__dev/signin?t=") || !strings.HasSuffix(link, devToken(e)) {
		t.Fatalf("link %q", link)
	}
	check := func(want string) {
		t.Helper()
		fi, err := os.Lstat(path)
		if err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) || !fi.Mode().IsRegular() {
			t.Fatalf("sign-in file: %v %v", fi, err)
		}
		if b, _ := os.ReadFile(path); string(b) != want+"\n" {
			t.Fatalf("sign-in file holds %q, want %q", b, want)
		}
	}
	check(link)
	// Spending the link writes the next one.
	if resp := rawGet(t, e, devSignInPath+"?t="+devToken(e), nil); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("sign-in: %d", resp.StatusCode)
	}
	check("http://127.0.0.1:7878" + devSignInPath + "?t=" + devToken(e))
	// A symlink planted at the path is replaced, not followed.
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(path)
	testutil.Symlink(t, target, path)
	if _, err := e.srv.PublishDevSignIn(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(target); string(b) != "keep" {
		t.Fatal("followed a symlink")
	}
	check("http://127.0.0.1:7878" + devSignInPath + "?t=" + devToken(e))
	if err := newTestCLI("").main([]string{"run", "--demo", "--dev-signin-file", path}); err == nil || !strings.Contains(err.Error(), "need --dev") {
		t.Fatalf("--dev-signin-file without --dev: %v", err)
	}
}

func TestDevHostsAreLiteral(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:8960": true, "[::1]:8960": true, "localhost:8960": true, "LOCALHOST:8960": true,
		"127.0.0.2:8960": false, "[::ffff:127.0.0.1]:8960": false, "[::ffff:7f00:1]:8960": false,
		"0.0.0.0:8960": false, "[::]:8960": false, ":8960": false, "192.0.2.1:8960": false,
	} {
		if devListenOK(addr) != want {
			t.Errorf("devListenOK(%s) = %v", addr, !want)
		}
	}
	for raw, want := range map[string]bool{
		"http://127.0.0.1:8960": true, "http://[::1]:8960": true, "http://localhost:8960": true,
		"https://fleet.example.com": false, "http://[::ffff:127.0.0.1]:8960": false, "": false,
	} {
		if devPublicURLOK(raw) != want {
			t.Errorf("devPublicURLOK(%s) = %v", raw, !want)
		}
	}
}

// Review nit: the tag lands before </head> even when a character before it
// changes length under Unicode lower-casing.
func TestInjectReloadOffsets(t *testing.T) {
	page := "<html><HEAD><title>İK</title></HEAD><body></body></html>"
	got := string(injectReload([]byte(page)))
	want := "<html><HEAD><title>İK</title>" + devReloadTag + "\n</HEAD><body></body></html>"
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	if got := string(injectReload([]byte("<p>no head</p>"))); got != "<p>no head</p>\n"+devReloadTag+"\n" {
		t.Fatalf("no head: %q", got)
	}
}

func TestDevReloadScriptRecovers(t *testing.T) {
	// The script asks api/ui/me when the stream fails, reloads after a
	// lost session and points a signed-out page at the sign-in link.
	for _, want := range []string{`fetch("api/ui/me"`, "r.status === 401", "location.reload()", "--dev-signin-file"} {
		if !strings.Contains(devReloadJS, want) {
			t.Errorf("reload.js lacks %q", want)
		}
	}
	e := newDevEnv(t, "")
	if resp := rawGet(t, e, "/__dev/reload", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("stream without a session: %d", resp.StatusCode)
	}
	e.mustStatus(http.StatusUnauthorized, "GET", "/api/ui/me", nil)
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// Codex round 2: with TLS the published link is https and works against the
// TLS listener; the cookie it sets is Secure.
func TestDevSignInLinkOverTLS(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	e := newTestEnv(t)
	path := filepath.Join(t.TempDir(), "signin")
	cfg := Config{DataDir: e.srv.Cfg.DataDir, Listen: addr, PublicURL: "https://" + addr,
		TLSCert: "cert.pem", TLSKey: "key.pem", Dev: true, DevSignInFile: path}
	srv, err := New(cfg, e.st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(srv.Handler())
	ts.Listener.Close()
	ts.Listener = ln
	ts.StartTLS()
	t.Cleanup(ts.Close)

	link, err := srv.PublishDevSignIn()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(link, "https://"+addr+devSignInPath+"?t=") {
		t.Fatalf("link %q", link)
	}
	if b, _ := os.ReadFile(path); string(b) != link+"\n" {
		t.Fatalf("sign-in file %q", b)
	}
	client := ts.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	c := devCookie(resp)
	if resp.StatusCode != http.StatusSeeOther || c == nil || !c.Secure {
		t.Fatalf("https sign-in: %d %v", resp.StatusCode, resp.Cookies())
	}
	// The rotated link in the file is https too.
	if b, _ := os.ReadFile(path); !strings.HasPrefix(string(b), "https://"+addr+devSignInPath+"?t=") || string(b) == link+"\n" {
		t.Fatalf("rotated sign-in file %q", b)
	}
}

// Codex slot 1, final: under --dev the session lives in memory, and the
// device flow's pending-owner check, polling and confirmation must accept
// it. One-time link sign-in, a pasted Client ID, the flow, then confirm.
func TestDevSessionConnectsGitHub(t *testing.T) {
	e := newDevEnv(t, "")
	f := newFakeGitHub(t)
	e.srv.gh.oauthBase = f.ts.URL
	e.srv.jobs.githubBase = f.ts.URL
	e.srv.gh.device.unit = time.Millisecond
	devSignIn(t, e)
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/github/app", api.GitHubAppSetup{ClientID: testUIClientID})
	f.answers("pending", "ok")
	e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device", struct{}{})
	// A second start from the same live dev session is the pending-flow 409,
	// not a takeover of a flow whose owner looked expired.
	e.mustStatus(http.StatusConflict, "POST", "/api/ui/github/device", struct{}{})
	st := e.waitState(api.DeviceAwaiting)
	conn := decode[api.GitHubConnection](t, e.mustStatus(http.StatusOK, "POST", "/api/ui/github/device/confirm", api.GitHubDeviceConfirm{FlowID: st.FlowID}))
	if conn.State != api.GitHubAppConnected || conn.ClientID != testUIClientID || conn.ClientIDSource != api.AppSourceDashboard {
		t.Fatalf("connection: %+v", conn)
	}
}
