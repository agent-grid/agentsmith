package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
		"agentsmith-linux-amd64":   "BINARY-linux-amd64",
		"agentsmith-darwin-arm64":  "BINARY-darwin-arm64",
		"checksums.txt":            "abc  agentsmith-linux-amd64\n",
		"secret.txt":               "do not serve",
		"agentsmith-windows-amd64": "nope",
	})
	if err := os.WriteFile(filepath.Join(e.srv.Cfg.DataDir, "server.json"), []byte(`{"listen":"127.0.0.1:7878"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"/dl/agentsmith-linux-amd64":  "BINARY-linux-amd64",
		"/dl/agentsmith-darwin-arm64": "BINARY-darwin-arm64",
		"/dl/checksums.txt":           "abc  agentsmith-linux-amd64\n",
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
	if _, out := e.do("GET", "/healthz", nil); string(out) != "ok\n" {
		t.Errorf("healthz: %q", out)
	}
}

type apiErr struct {
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
}
