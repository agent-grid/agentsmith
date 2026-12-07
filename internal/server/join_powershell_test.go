package server

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestPowerShellJoin(t *testing.T) {
	e, _ := joinEnv(t)
	b, err := os.ReadFile("../../scripts/install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	writeDist(t, e.srv.Cfg.DataDir, map[string]string{"install.ps1": string(b)})
	jt := e.shortCode(api.JoinTokenRequest{})
	p := "/join/" + pathCode(jt.Token) + ".ps1"
	for _, method := range []string{"GET", "HEAD", "GET"} {
		r, body := e.raw(method, p, nil)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d", method, r.StatusCode)
		}
		if method == "GET" {
			wantScriptHeaders(t, r, body)
			if !strings.Contains(string(body), "as_preset_token='"+jt.Token+"'") {
				t.Fatal("missing preset")
			}
		}
	}
	for _, suffix := range []string{"?x", "/", ".ps1"} {
		r, _ := e.raw("GET", p+suffix, nil)
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("invalid suffix %q: %d", suffix, r.StatusCode)
		}
	}
}

func TestPowerShellPresetSafety(t *testing.T) {
	b, err := os.ReadFile("../../scripts/install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"https://example.com/'", "https://example.com/`", "https://example.com/\n", "https://example.com/\u2019"} {
		if _, err := renderJoinPowerShell(b, u, "asc_abcdefghijklmnop"); err == nil {
			t.Fatal("unsafe URL accepted")
		}
		if powerShellCommand(u, "asj_TESTTOKEN", false) != "" {
			t.Fatal("unsafe command")
		}
	}
	for _, ending := range []string{"\n", "\r\n"} {
		script := strings.ReplaceAll(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n", ending)
		if _, err := renderJoinPowerShell([]byte(script), "https://example.com", "asc_abcdefghijklmnop"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := renderJoinPowerShell(b[:len(b)/2], "https://example.com", "asc_abcdefghijklmnop"); err == nil {
		t.Fatal("truncated script accepted")
	}
}
