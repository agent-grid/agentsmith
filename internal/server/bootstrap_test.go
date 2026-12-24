package server

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// The join and the upgrade command share the fetch prefix and the quoting.
func TestJoinAndUpgradeCommandShareFetch(t *testing.T) {
	for _, u := range []string{"https://ci.example.com", "http://[2001:db8::1]:7878", "http://ci.example.com:7878/base"} {
		join, up := joinCommand(u, "asj_TESTTOKEN"), upgradeCommand(u)
		jp, _, _ := strings.Cut(join, " | ")
		upp, _, _ := strings.Cut(up, " | ")
		if jp != upp {
			t.Fatalf("%s: prefixes differ:\n%s\n%s", u, jp, upp)
		}
		if !strings.Contains(jp, "'"+u+"/install.sh'") || !strings.Contains(up, "--upgrade '"+u+"'") {
			t.Fatalf("%s: quoting: %s", u, up)
		}
		if !strings.Contains(jp, "-L --max-redirs 0") || strings.Contains(jp, "-fsSL") {
			t.Fatalf("%s: the first hop must refuse every redirect: %s", u, jp)
		}
		plain := strings.HasPrefix(u, "http://")
		if strings.Contains(up, "' --allow-http;; ") != plain || strings.Contains(join, "' --allow-http;; ") != plain {
			t.Fatalf("%s: --allow-http only for http: %s", u, up)
		}
		if strings.Contains(jp, "--noproxy") != plain || strings.Contains(jp, "--proto '=https'") == plain {
			t.Fatalf("%s: transport pin: %s", u, jp)
		}
		if strings.Contains(up, "asj_") || strings.Contains(up, "AGENTSMITH_JOIN_TOKEN") {
			t.Fatalf("upgrade command carries a token: %s", up)
		}
	}
}

const markerScript = "#!/bin/sh\n: > \"$AS_MARKER\"\n"

// pasteShells are the shells a user pastes the line into; each one present
// on this machine runs every command.
var pasteShells = []string{"/bin/sh", "/bin/dash", "/bin/bash", "/bin/zsh"}

// runBootstrap runs cmd in every available paste shell, in a clean
// environment, and reports whether the fetched script ran (it creates the
// marker file). ran is true only when it ran in every shell; err is the
// first non-nil exit error. A shell that disagrees with the first fails the
// test, so the line means the same in sh, bash and zsh.
func runBootstrap(t *testing.T, cmd string, extraEnv ...string) (ran bool, err error, out string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the Linux and macOS installer command needs a POSIX shell")
	}
	first := true
	for _, shell := range pasteShells {
		if _, statErr := os.Stat(shell); statErr != nil {
			continue
		}
		marker := filepath.Join(t.TempDir(), "ran")
		c := exec.Command(shell, "-c", cmd)
		c.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "AS_MARKER=" + marker}, extraEnv...)
		b, runErr := c.CombinedOutput()
		_, statErr := os.Stat(marker)
		r := statErr == nil
		if first {
			ran, err, out, first = r, runErr, string(b), false
			continue
		}
		if r != ran || (runErr == nil) != (err == nil) {
			t.Fatalf("%s disagrees with %s: ran=%v err=%v vs ran=%v err=%v\n%s", shell, pasteShells[0], r, runErr, ran, err, b)
		}
	}
	return ran, err, out
}

func needCurl(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not installed")
	}
}

func scriptServer(t *testing.T, tls bool, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	var s *httptest.Server
	if tls {
		s = httptest.NewTLSServer(h)
	} else {
		s = testutil.NewServer(t, h)
	}
	t.Cleanup(s.Close)
	return s
}

func serveScript(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/install.sh" {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write([]byte(markerScript))
}

func redirectTo(target string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", target+"/install.sh")
		w.WriteHeader(http.StatusFound)
		_, _ = w.Write([]byte(markerScript)) // a 3xx body must never run either
	}
}

func commands(u string) map[string]string {
	return map[string]string{"join": joinCommand(u, "asj_TESTTOKEN"), "upgrade": upgradeCommand(u)}
}

func TestBootstrapFirstHopHTTP(t *testing.T) {
	needCurl(t)
	good := scriptServer(t, false, serveScript)
	for kind, cmd := range commands(good.URL) {
		if ran, err, out := runBootstrap(t, cmd); !ran || err != nil {
			t.Fatalf("%s from the chosen origin did not run: %v %s", kind, err, out)
		}
	}

	// (a) The first hop redirects to another origin: nothing runs, non-zero.
	other := scriptServer(t, false, serveScript)
	redir := scriptServer(t, false, redirectTo(other.URL))
	for kind, cmd := range commands(redir.URL) {
		if ran, err, out := runBootstrap(t, cmd); ran || err == nil {
			t.Fatalf("%s followed a cross-origin redirect: ran=%v err=%v %s", kind, ran, err, out)
		}
	}
	// A same-origin redirect is refused too: the command follows none.
	self := scriptServer(t, false, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/install.sh" {
			http.Redirect(w, r, testutil.FakeURL(r)+"/elsewhere/install.sh", http.StatusMovedPermanently)
			return
		}
		_, _ = w.Write([]byte(markerScript))
	})
	if ran, err, _ := runBootstrap(t, upgradeCommand(self.URL)); ran || err == nil {
		t.Fatalf("same-origin redirect followed: ran=%v err=%v", ran, err)
	}

	// An HTTP error runs nothing.
	missing := scriptServer(t, false, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(markerScript))
	})
	if ran, err, _ := runBootstrap(t, upgradeCommand(missing.URL)); ran || err == nil {
		t.Fatalf("404 body ran: ran=%v err=%v", ran, err)
	}

	// (c) A truncated body (the connection closes before Content-Length):
	// curl fails, so the part that arrived never runs.
	cut := scriptServer(t, false, func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("no hijacker")
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 4096\r\nContent-Type: text/plain\r\n\r\n" + markerScript)
		_ = buf.Flush()
		_ = conn.Close()
	})
	for kind, cmd := range commands(cut.URL) {
		if ran, err, out := runBootstrap(t, cmd); ran || err == nil {
			t.Fatalf("%s ran a truncated script: ran=%v err=%v %s", kind, ran, err, out)
		}
	}
}

// (d) HTTPS: the generated command, unchanged, against a TLS server whose
// certificate is trusted through CURL_CA_BUNDLE.
func TestBootstrapFirstHopHTTPS(t *testing.T) {
	needCurl(t)
	good := scriptServer(t, true, serveScript)
	bundle := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: good.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	env := "CURL_CA_BUNDLE=" + bundle
	if ran, err, out := runBootstrap(t, upgradeCommand(good.URL), env); !ran || err != nil {
		t.Skipf("local curl does not trust CURL_CA_BUNDLE (%v): %s", err, out)
	}
	if ran, err, out := runBootstrap(t, joinCommand(good.URL, "asj_TESTTOKEN"), env); !ran || err != nil {
		t.Fatalf("https join did not run: %v %s", err, out)
	}
	// Every httptest TLS server shares one certificate, so the redirect
	// target is trusted too: only the redirect rule stops it.
	other := scriptServer(t, true, serveScript)
	redir := scriptServer(t, true, redirectTo(other.URL))
	for kind, cmd := range commands(redir.URL) {
		if ran, err, out := runBootstrap(t, cmd, env); ran || err == nil {
			t.Fatalf("https %s followed a cross-origin redirect: ran=%v err=%v %s", kind, ran, err, out)
		}
	}
	// A redirect to plain http is refused as well.
	plain := scriptServer(t, false, serveScript)
	down := scriptServer(t, true, redirectTo(plain.URL))
	if ran, err, _ := runBootstrap(t, upgradeCommand(down.URL), env); ran || err == nil {
		t.Fatalf("https command followed a redirect to http: ran=%v err=%v", ran, err)
	}
}
