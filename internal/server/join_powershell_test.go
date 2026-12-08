package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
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

// windowsDist puts a complete, verified Windows dist in place.
func windowsDist(t *testing.T, e *testEnv) {
	t.Helper()
	b, err := os.ReadFile("../../scripts/install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	amd, arm := "fake amd64 executable", "fake arm64 executable"
	manifest := sum(b) + "  install.ps1\n" + sum([]byte(amd)) + "  agentsmith-windows-amd64.exe\n" + sum([]byte(arm)) + "  agentsmith-windows-arm64.exe\n"
	writeDist(t, e.srv.Cfg.DataDir, map[string]string{"install.ps1": string(b), "agentsmith-windows-amd64.exe": amd, "agentsmith-windows-arm64.exe": arm, "checksums.txt": manifest})
}

// An invitation that creates a runner has no Windows command, in the API and
// on the route: the Windows installer would spend it and create no runner
// (SPEC.md §3.6).
func TestWindowsRunnerInvitation(t *testing.T) {
	e, _ := joinEnv(t)
	windowsDist(t, e)
	if err := e.st.PutSetting(t.Context(), store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	plain := e.shortCode(api.JoinTokenRequest{})
	if plain.Windows != api.WindowsInstallOK || plain.PowerShellShortCommand == "" {
		t.Fatalf("an invitation without a runner lost its Windows command: %q", plain.Windows)
	}
	for _, kind := range []string{api.JoinKindShort, api.JoinKindLong} {
		jt := e.joinToken(api.JoinTokenRequest{Kind: kind, TTLMinutes: 10, Runner: &api.RunnerSpec{Repo: "acme/web"}})
		if jt.Windows != api.WindowsRunnerUnsupported || jt.PowerShellCommand != "" || jt.PowerShellShortCommand != "" {
			t.Fatalf("%s runner invitation: windows=%q with a PowerShell command", kind, jt.Windows)
		}
		if jt.Command == "" {
			t.Fatalf("%s runner invitation lost its macOS/Linux command", kind)
		}
		if kind != api.JoinKindShort {
			continue
		}
		// The same code still serves install.sh, and never install.ps1.
		if r, _ := e.raw("GET", "/join/"+pathCode(jt.Token), nil); r.StatusCode != http.StatusOK {
			t.Fatalf("runner code as install.sh: %d", r.StatusCode)
		}
		r, body := e.raw("GET", "/join/"+pathCode(jt.Token)+".ps1", nil)
		if r.StatusCode != http.StatusNotFound || string(body) != joinNotFoundBody {
			t.Fatalf("runner code as install.ps1: %d %q", r.StatusCode, body)
		}
	}
	if r, _ := e.raw("GET", "/join/"+pathCode(plain.Token)+".ps1", nil); r.StatusCode != http.StatusOK {
		t.Fatalf("plain code as install.ps1: %d", r.StatusCode)
	}
}

// The Windows binaries are hashed once per file state, not once per
// invitation, and a changed file is noticed.
func TestWindowsBinaryHashIsCached(t *testing.T) {
	e, _ := joinEnv(t)
	windowsDist(t, e)
	name := "agentsmith-windows-amd64.exe"
	if e.srv.windowsInstallState() != api.WindowsInstallOK {
		t.Fatal("verified Windows dist not offered")
	}
	first, ok := e.srv.dist.hashes[name]
	if !ok || first.sum != sum([]byte("fake amd64 executable")) {
		t.Fatalf("the binary's hash was not remembered: %+v", first)
	}
	// Unchanged file: the remembered entry answers. A poisoned entry under
	// the same stamp proves the file is not read again.
	e.srv.dist.hashes[name] = stampedHash{stamp: first.stamp, sum: "poisoned"}
	if e.srv.windowsInstallState() != api.WindowsBinariesMissing {
		t.Fatal("the binary was hashed again although its stamp did not change")
	}
	e.srv.dist.hashes[name] = first
	// A different file (another size) is hashed again and refused.
	writeDist(t, e.srv.Cfg.DataDir, map[string]string{name: "another executable, not the one in checksums.txt"})
	if e.srv.windowsInstallState() != api.WindowsBinariesMissing {
		t.Fatal("a changed Windows binary is still offered")
	}
	// Removed: not offered, and nothing stale answers for it.
	if err := os.Remove(filepath.Join(e.srv.Cfg.DataDir, "dist", name)); err != nil {
		t.Fatal(err)
	}
	if e.srv.windowsInstallState() != api.WindowsBinariesMissing {
		t.Fatal("a missing Windows binary is still offered")
	}
	windowsDist(t, e)
	if e.srv.windowsInstallState() != api.WindowsInstallOK {
		t.Fatal("a restored Windows dist is not offered")
	}
}
