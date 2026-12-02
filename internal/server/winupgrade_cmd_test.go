package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

// The Windows upgrade line (SPEC.md §3.6): the agent's own upgrade in an
// elevated PowerShell, the URL single-quoted, --allow-http only for http.
func TestUpgradeCommandWindows(t *testing.T) {
	for u, want := range map[string]string{
		"https://ci.example.com":      `& "$env:ProgramFiles\agentsmith\agentsmith.exe" upgrade --server 'https://ci.example.com'`,
		"http://ci.example.com:7878":  `& "$env:ProgramFiles\agentsmith\agentsmith.exe" upgrade --server 'http://ci.example.com:7878' --allow-http`,
		"http://[2001:db8::1]:7878":   `& "$env:ProgramFiles\agentsmith\agentsmith.exe" upgrade --server 'http://[2001:db8::1]:7878' --allow-http`,
		"https://ci.example.com/it's": "",
		"https://ci.example.com/a b":  "",
		"https://ci.example.com/’x":   "", // PowerShell reads a typographic quote as a quote
		"https://ci.example.com/`x":   "",
		"":                            "",
	} {
		if got := upgradeCommandWindows(u); got != want {
			t.Errorf("upgradeCommandWindows(%q) = %q, want %q", u, got, want)
		}
	}
	u := "https://ci.example.com"
	if upgradeCommandFor(u, "windows") != upgradeCommandWindows(u) || upgradeCommandFor(u, "Windows") != upgradeCommandWindows(u) {
		t.Fatal("a Windows machine does not get the Windows line")
	}
	for _, goos := range []string{"linux", "darwin", ""} {
		if upgradeCommandFor(u, goos) != upgradeCommand(u) {
			t.Fatalf("%q does not get the installer line", goos)
		}
	}
}

func TestReleaseCarriesWindowsCommand(t *testing.T) {
	d := newDistEnv(t)
	d.login()
	d.makeDist("agentsmith-darwin-arm64", "agentsmith-linux-amd64", "agentsmith-linux-arm64")
	rel := decode[api.Release](t, d.mustStatus(http.StatusOK, "GET", "/api/ui/release", nil))
	if rel.UpgradeCommandWindows != upgradeCommandWindows(d.srv.Cfg.PublicURL) || !strings.Contains(rel.UpgradeCommandWindows, "agentsmith.exe\" upgrade --server") {
		t.Fatalf("release: %+v", rel)
	}
}
