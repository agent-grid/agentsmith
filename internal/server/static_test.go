package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

func writeDist(t *testing.T, dataDir string, files map[string]string) {
	t.Helper()
	dist := filepath.Join(dataDir, "dist")
	if err := os.MkdirAll(dist, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dist, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDownloadAllowlist(t *testing.T) {
	e := newTestEnv(t)
	writeDist(t, e.srv.Cfg.DataDir, map[string]string{
		"agentsmith-linux-amd64":       "BINARY-linux-amd64",
		"agentsmith-darwin-arm64":      "BINARY-darwin-arm64",
		"checksums.txt":                "abc  agentsmith-linux-amd64\n",
		"secret.txt":                   "do not serve",
		"agentsmith-windows-amd64":     "nope",
		"agentsmith-windows-amd64.exe": "BINARY-windows-amd64",
		"agentsmith-windows-arm64.exe": "BINARY-windows-arm64",
	})
	if err := os.WriteFile(filepath.Join(e.srv.Cfg.DataDir, "server.json"), []byte(`{"listen":"127.0.0.1:7878"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"/dl/agentsmith-linux-amd64":       "BINARY-linux-amd64",
		"/dl/agentsmith-darwin-arm64":      "BINARY-darwin-arm64",
		"/dl/agentsmith-windows-amd64.exe": "BINARY-windows-amd64",
		"/dl/agentsmith-windows-arm64.exe": "BINARY-windows-arm64",
		"/dl/checksums.txt":                "abc  agentsmith-linux-amd64\n",
	} {
		resp, out := e.do("GET", path, nil)
		if resp.StatusCode != http.StatusOK || string(out) != want {
			t.Errorf("%s: %d %q", path, resp.StatusCode, out)
		}
	}
	for _, path := range []string{
		"/dl/secret.txt", "/dl/agentsmith-windows-amd64", "/dl/agentsmith-linux-amd64.exe", "/dl/agentsmith-darwin-amd64",
		"/dl/", "/dl/..%2Fserver.json", "/dl/..%2F..%2Fetc%2Fpasswd", "/dl/%2e%2e/server.json", "/dl/../server.json",
		"/dl/agentsmith-linux-amd64%00", "/dl/./checksums.txt/..",
	} {
		resp, out := e.do("GET", path, nil)
		if resp.StatusCode == http.StatusOK && (strings.Contains(string(out), "listen") || strings.Contains(string(out), "do not serve")) {
			t.Errorf("%s leaked a file: %q", path, out)
		}
		if resp.StatusCode == http.StatusOK && !strings.Contains(string(out), "<") {
			t.Errorf("%s: unexpected 200 %q", path, out)
		}
	}
}

func TestInstallScript(t *testing.T) {
	e := newTestEnv(t)
	resp, out := e.do("GET", "/install.sh", nil)
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(out), "make dist") {
		t.Fatalf("missing installer: %d %q", resp.StatusCode, out)
	}
	writeDist(t, e.srv.Cfg.DataDir, map[string]string{"install.sh": "#!/bin/sh\nset -eu\n  AGENTSMITH_BASE_URL=\"${AGENTSMITH_BASE_URL:-@@BASE_URL@@}\" # marker\necho done\n"})
	resp, out = e.do("GET", "/install.sh", nil)
	want := "#!/bin/sh\nset -eu\nAGENTSMITH_BASE_URL='http://127.0.0.1:7878/dl'\necho done\n"
	if resp.StatusCode != http.StatusOK || string(out) != want {
		t.Fatalf("installer: %d\n%s\nwant\n%s", resp.StatusCode, out, want)
	}
	// /dl serves the raw file exactly as make dist wrote it.
	if _, raw := e.do("GET", "/dl/install.sh", nil); !strings.Contains(string(raw), "@@BASE_URL@@") {
		t.Fatalf("/dl/install.sh was altered: %q", raw)
	}
	// A public_url that cannot sit inside single quotes is refused.
	for _, bad := range []string{"http://a'b", `http://a\b`, "http://a\nb"} {
		if _, err := renderInstallScript([]byte("@@BASE_URL@@\n"), bad); err == nil {
			t.Errorf("unsafe public url %q accepted", bad)
		}
	}
	e.srv.Cfg.PublicURL = "http://x'; rm -rf ~; '"
	if resp, out := e.do("GET", "/install.sh", nil); resp.StatusCode != http.StatusInternalServerError || strings.Contains(string(out), "rm -rf") {
		t.Fatalf("unsafe public url served: %d %q", resp.StatusCode, out)
	}
}

func TestPowerShellInstaller(t *testing.T) {
	e := newTestEnv(t)
	if resp, _ := e.do("GET", "/install.ps1", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing installer: %d", resp.StatusCode)
	}
	const raw = "#requires -Version 5.1\n# @@BASE_URL@@\nparam()\n# @@BASE_URL@@\n"
	writeDist(t, e.srv.Cfg.DataDir, map[string]string{"install.ps1": raw})
	e.srv.Cfg.PublicURL = "https://dash.example.com"
	resp, out := e.do("GET", "/install.ps1", nil)
	want := strings.Replace(raw, "# @@BASE_URL@@", "# AGENTSMITH_BASE_URL='https://dash.example.com/dl'", 1)
	if resp.StatusCode != http.StatusOK || string(out) != want {
		t.Fatalf("installer: %d %q, want %q", resp.StatusCode, out, want)
	}
	if resp, out := e.do("GET", "/dl/install.ps1", nil); resp.StatusCode != http.StatusOK || string(out) != raw {
		t.Fatalf("raw installer: %d %q", resp.StatusCode, out)
	}
	if _, err := renderPowerShellInstaller([]byte("\n# not the marker\nparam()"), e.srv.Cfg.PublicURL); err == nil {
		t.Fatal("served installer without a line-2 marker")
	}
	if _, err := renderPowerShellInstaller([]byte(raw), "https://example.com/'"); err == nil {
		t.Fatal("served installer with an unsafe public URL")
	}
}

func TestEmbeddedUI(t *testing.T) {
	e := newTestEnv(t)
	resp, out := e.do("GET", "/", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/html") ||
		resp.Header.Get("Cache-Control") != "no-cache" || len(out) == 0 {
		t.Fatalf("index: %d %v", resp.StatusCode, resp.Header)
	}
	if resp, _ := e.do("GET", "/index.html", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("/index.html: %d", resp.StatusCode)
	}
	for _, p := range []string{"/no-such-page", "/static/index.html", "/../go.mod"} {
		if resp, _ := e.do("GET", p, nil); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", p, resp.StatusCode)
		}
	}
	if resp, _ := e.do("POST", "/", "{}"); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /: %d", resp.StatusCode)
	}
	for _, p := range []string{"/api/nope", "/api/ui/nope", "/api/agent/v2/enroll"} {
		resp, out := e.do("GET", p, nil)
		if resp.StatusCode != http.StatusNotFound || decode[apiErr](t, out).Error.Code != "not_found" {
			t.Errorf("%s: %d %s", p, resp.StatusCode, out)
		}
	}
	resp, out = e.do("GET", "/docs/diagrams/01-architecture.dark.svg", nil)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/svg+xml" ||
		resp.Header.Get("Content-Security-Policy") == "" || !strings.HasPrefix(string(out), "<svg ") {
		t.Fatalf("diagram: %d %v", resp.StatusCode, resp.Header)
	}
	for _, p := range []string{"/docs/diagrams/nope.svg", "/docs/how-it-works.md", "/docs/embed.go", "/diagrams/01-architecture.dark.svg"} {
		if resp, _ := e.do("GET", p, nil); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", p, resp.StatusCode)
		}
	}
	if _, out := e.do("GET", "/healthz", nil); string(out) != "ok\n" {
		t.Errorf("healthz: %q", out)
	}
}

type apiErr struct {
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
}

func TestDistRefusesSymlinks(t *testing.T) {
	e := newTestEnv(t)
	outside := filepath.Join(t.TempDir(), "private.txt")
	if err := os.WriteFile(outside, []byte("PRIVATE"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeDist(t, e.srv.Cfg.DataDir, map[string]string{"checksums.txt": "sums\n"})
	dist := filepath.Join(e.srv.Cfg.DataDir, "dist")
	for _, name := range []string{"agentsmith-linux-amd64", "install.sh"} {
		testutil.Symlink(t, outside, filepath.Join(dist, name))
	}
	if err := os.Mkdir(filepath.Join(dist, "agentsmith-linux-arm64"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/dl/agentsmith-linux-amd64", "/dl/install.sh", "/install.sh", "/dl/agentsmith-linux-arm64"} {
		resp, out := e.do("GET", p, nil)
		if resp.StatusCode != http.StatusNotFound || strings.Contains(string(out), "PRIVATE") {
			t.Errorf("%s: %d %q", p, resp.StatusCode, out)
		}
	}
	e.mustStatus(http.StatusOK, "GET", "/dl/checksums.txt", nil)

	// A symlinked dist dir is refused as a whole.
	real := filepath.Join(t.TempDir(), "real-dist")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(real, "checksums.txt"), []byte("sums\n"), 0o644)
	if err := os.RemoveAll(dist); err != nil {
		t.Fatal(err)
	}
	testutil.Symlink(t, real, dist)
	if resp, _ := e.do("GET", "/dl/checksums.txt", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("symlinked dist dir served: %d", resp.StatusCode)
	}
}

// The diagrams behind the How it works page go through the Host check like
// every other UI file: served on an allowed Host, refused on any other.
func TestDiagramsHostCheck(t *testing.T) {
	e := newTestEnv(t)
	_, port, _ := splitHostPort(e.ts.Listener.Addr().String())
	e.srv.Cfg.PublicURL = "http://ci.example.com:" + port
	for _, tc := range []struct {
		host string
		want int
	}{
		{"127.0.0.1:" + port, http.StatusOK},
		{"localhost:" + port, http.StatusOK},
		{"ci.example.com:" + port, http.StatusOK},
		{"evil.example.com:" + port, http.StatusMisdirectedRequest},
	} {
		req, _ := http.NewRequest("GET", e.ts.URL+"/docs/diagrams/10-security.light.svg", nil)
		req.Host = tc.host
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("Host %q: %d, want %d", tc.host, resp.StatusCode, tc.want)
		}
		if tc.want == http.StatusOK && resp.Header.Get("Content-Type") != "image/svg+xml" {
			t.Errorf("Host %q: Content-Type %q", tc.host, resp.Header.Get("Content-Type"))
		}
	}
}

// index.html says which build served it: an open tab compares that with the
// version in /api/ui/me to notice a deploy.
func TestIndexSaysItsBuild(t *testing.T) {
	old := api.Version
	api.Version = `v0.4.0-12-g5563f2e"><b>`
	t.Cleanup(func() { api.Version = old })
	e := newTestEnv(t)
	want := `<meta name="agentsmith-build" content="v0.4.0-12-g5563f2e&#34;&gt;&lt;b&gt;">`
	for _, p := range []string{"/", "/index.html"} {
		if _, out := e.do("GET", p, nil); strings.Count(string(out), want) != 1 {
			t.Errorf("%s does not say its build:\n%s", p, out)
		}
	}
	if out := stampBuild([]byte("<head></head>"), "v1"); string(out) != "<head></head>" {
		t.Errorf("a page without the tag changed: %s", out)
	}
}
