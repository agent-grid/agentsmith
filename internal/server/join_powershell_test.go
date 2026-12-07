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
	manifest := sum(b) + "  install.ps1\n"
	writeDist(t, e.srv.Cfg.DataDir, map[string]string{"checksums.txt": manifest})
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
	for _, checksums := range []string{"", manifest + manifest, "invalid  install.ps1\n", strings.Repeat("0", 64) + "  install.ps1\n"} {
		writeDist(t, e.srv.Cfg.DataDir, map[string]string{"checksums.txt": checksums})
		e.resetJoinLimits()
		r, _ := e.raw("GET", p, nil)
		if r.StatusCode != http.StatusNotFound {
			t.Fatal("unverified installer served")
		}
		if e.srv.windowsInstallState() == api.WindowsInstallOK {
			t.Fatal("unverified installer advertised")
		}
	}
	writeDist(t, e.srv.Cfg.DataDir, map[string]string{"checksums.txt": manifest, "install.ps1": string(b) + "# changed\n"})
	e.resetJoinLimits()
	r, _ := e.raw("GET", p, nil)
	if r.StatusCode != http.StatusNotFound {
		t.Fatal("installer changed after invitation was served")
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

func TestWindowsJoinAvailability(t *testing.T) {
	e, _ := joinEnv(t)
	b, err := os.ReadFile("../../scripts/install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	amd, arm := "fake amd64 executable", "fake arm64 executable"
	manifest := sum(b) + "  install.ps1\n" + sum([]byte(amd)) + "  agentsmith-windows-amd64.exe\n" + sum([]byte(arm)) + "  agentsmith-windows-arm64.exe\n"
	writeDist(t, e.srv.Cfg.DataDir, map[string]string{"install.ps1": string(b), "agentsmith-windows-amd64.exe": amd, "agentsmith-windows-arm64.exe": arm, "checksums.txt": manifest})
	jt := e.shortCode(api.JoinTokenRequest{})
	if jt.Windows != api.WindowsInstallOK || jt.PowerShellCommand == "" || jt.PowerShellShortCommand == "" {
		t.Fatal("verified Windows dist not offered")
	}
	for _, installerSum := range []string{"", sum(b) + "  install.ps1\n" + sum(b) + "  install.ps1\n", "invalid  install.ps1\n", strings.Repeat("0", 64) + "  install.ps1\n"} {
		checksums := installerSum + sum([]byte(amd)) + "  agentsmith-windows-amd64.exe\n" + sum([]byte(arm)) + "  agentsmith-windows-arm64.exe\n"
		writeDist(t, e.srv.Cfg.DataDir, map[string]string{"checksums.txt": checksums})
		if e.srv.windowsInstallState() != api.WindowsInstallerOutdated {
			t.Fatal("unverified installer accepted with valid binaries")
		}
	}
}
