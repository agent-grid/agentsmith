package server

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

// The pasted PowerShell line (SPEC.md §3.6): what it must contain, and what it
// does when run for real against a server that answers 200, an error, a
// redirect or half a body. install.sh has the same in bootstrap_test.go.

const (
	psTestCode  = "asc_abcdefghijklmnop"
	psTestToken = "asj_TESTTOKEN"
)

func TestPowerShellCommandText(t *testing.T) {
	for _, u := range []string{"https://example.com", "https://example.com:8443", "http://build-1.example.com:7878", "http://[fd00::1]:7878"} {
		plain := strings.HasPrefix(u, "http://")
		short, full := powerShellCommand(u, psTestCode, true), powerShellCommand(u, psTestToken, false)
		if !strings.Contains(short, "::Create('"+u+"/join/abcdefghijklmnop.ps1')") || !strings.Contains(full, "::Create('"+u+"/install.ps1')") {
			t.Fatalf("%s: fetched URL: %s", u, short)
		}
		// The short line carries the code in its URL only; the long one
		// hands the token over in the environment and restores it.
		if strings.Contains(short, "asc_") || strings.Contains(short, "AGENTSMITH_JOIN_TOKEN") {
			t.Fatalf("%s: the short command carries a token: %s", u, short)
		}
		if !strings.Contains(full, "$old=$env:AGENTSMITH_JOIN_TOKEN; try { $env:AGENTSMITH_JOIN_TOKEN='"+psTestToken+"'; & ([scriptblock]::Create($body))") ||
			!strings.Contains(full, " } finally { $env:AGENTSMITH_JOIN_TOKEN=$old }") {
			t.Fatalf("%s: token handover: %s", u, full)
		}
		for kind, cmd := range map[string]string{"short": short, "full": full} {
			for _, want := range []string{
				"& { $ErrorActionPreference='Stop'; if ($ExecutionContext.SessionState.LanguageMode -ne 'FullLanguage') { Write-Warning 'agentsmith: ",
				"[Net.HttpWebRequest][Net.WebRequest]::Create('", "$r.AllowAutoRedirect=$false",
				"$r.Timeout=10000", "$r.ReadWriteTimeout=30000", "$c=[int]$p.StatusCode; if ($c -ne 200) { throw",
				"$t=$s.ReadToEnd()", "GetByteCount($t) -ne $p.ContentLength", "& ([scriptblock]::Create($body))",
				"$e='agentsmith: Can''t reach the dashboard at " + u + ". ", "$e='agentsmith: this machine does not trust the TLS certificate of " + u + "'",
				"$Host.UI.WriteErrorLine($e); $global:LASTEXITCODE=1", "$Host.UI.WriteErrorLine('agentsmith: installation failed'); $global:LASTEXITCODE=1",
			} {
				if !strings.Contains(cmd, want) {
					t.Fatalf("%s %s: missing %q in %s", u, kind, want, cmd)
				}
			}
			// Write-Error and throw outside a try print the invoking line,
			// which is this command; [Console] is silent in ISE and remote
			// sessions; exit would close the user's shell; a double quote
			// would need escaping wherever the line is passed on.
			for _, never := range []string{"Write-Error", "Write-Host", "[Console]", "| iex", "Invoke-Expression", "exit", "\"", "\n", " -Join "} {
				if strings.Contains(cmd, never) {
					t.Fatalf("%s %s: must not contain %q: %s", u, kind, never, cmd)
				}
			}
			if strings.Contains(cmd, "$r.Proxy=$null; ") != plain {
				t.Fatalf("%s %s: the proxy is bypassed for plain http only: %s", u, kind, cmd)
			}
			if strings.Count(cmd, "{") != strings.Count(cmd, "}") || strings.Count(cmd, "(") != strings.Count(cmd, ")") || strings.Count(cmd, "'")%2 != 0 {
				t.Fatalf("%s %s: unbalanced: %s", u, kind, cmd)
			}
		}
		if strings.Contains(full, "& ([scriptblock]::Create($body)) -AllowHttp }") != plain || strings.Contains(short, "-AllowHttp") {
			t.Fatalf("%s: -AllowHttp goes to the full command for plain http only: %s", u, full)
		}
		// Only the short link's 404 means the code is gone.
		if !strings.Contains(short, "if ($c -eq 404) { $e+=': it may have expired, been used or been revoked' }") || strings.Contains(full, "revoked") {
			t.Fatalf("%s: the expired hint belongs to the short link's 404 only", u)
		}
	}
	// A public_url or token that cannot sit in single quotes gives no command.
	for _, u := range []string{"", "https://example.com/'", "https://example.com/`", "https://example.com/\"", "https://example.com/ x", "https://example.com/\\", "https://example.com/\u2019"} {
		if powerShellCommand(u, psTestToken, false) != "" || powerShellCommand(u, psTestCode, true) != "" {
			t.Fatalf("unsafe public_url %q gave a command", u)
		}
	}
	if powerShellCommand("https://example.com", "asj_TEST'TOKEN", false) != "" {
		t.Fatal("unsafe token gave a command")
	}
}

// PowerShell writes a script block that contains one of psLoggedWords to its
// event log, which other accounts can read. Neither the pasted line nor the
// installer (whose line 2 holds the code) may contain one, anywhere.
func TestPowerShellAvoidsLoggedWords(t *testing.T) {
	for in, want := range map[string]string{
		"$m=[IO.MemoryStream]::new()": "MemoryStream", "[runtime.interopservices.marshal]": "InteropServices",
		"asc_abcdemitfghijklm": "Emit", "# console properties": "Properties", "asc_abcdefghijklmnop": "", "$s.ReadToEnd()": "",
	} {
		if got := psLoggedWord(in); got != want {
			t.Fatalf("psLoggedWord(%q) = %q, want %q", in, got, want)
		}
	}
	if len(psLoggedWords) < 100 {
		t.Fatalf("the list of logged names was cut: %d", len(psLoggedWords))
	}
	for _, u := range []string{"https://example.com", "http://build-1.example.com:7878", "http://[fd00::1]:7878"} {
		for kind, cmd := range psForms(u, psTestCode, psTestToken) {
			if w := psLoggedWord(cmd); w != "" {
				t.Fatalf("the %s command for %s contains %q: PowerShell would log it, code or token included", kind, u, w)
			}
		}
	}
	installer, err := os.ReadFile("../../scripts/install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	if w := psLoggedWord(string(installer)); w != "" {
		t.Fatalf("scripts/install.ps1 contains %q: PowerShell 7 would log the whole served script, with the join code on line 2", w)
	}
	// Tokens are drawn again until they hold none: "emit" is four letters.
	e := newTestEnv(t)
	for i := 0; i < 20; i++ {
		if w := psLoggedWord(e.joinToken(api.JoinTokenRequest{}).Token); w != "" {
			t.Fatalf("a join token contains %q", w)
		}
	}
}

// psHosts are the PowerShell hosts a user pastes the line into; each one
// present on this machine runs every command. Windows PowerShell 5.1 exists on
// Windows only; pwsh is PowerShell 7, on any OS.
func psHosts(t *testing.T) []string {
	t.Helper()
	var hosts []string
	names := []string{"pwsh"}
	if runtime.GOOS == "windows" {
		names = []string{"powershell.exe", "pwsh.exe"}
	}
	for _, name := range names {
		if p, err := exec.LookPath(name); err == nil {
			hosts = append(hosts, p)
		}
	}
	if len(hosts) == 0 {
		t.Skip("no PowerShell on this machine (powershell.exe or pwsh)")
	}
	return hosts
}

// psMarkerScript stands in for install.ps1: it records that it ran, with what
// it was given, and installs nothing.
const psMarkerScript = "param([switch]$AllowHttp)\n" +
	"[IO.File]::WriteAllText($env:AS_MARKER, \"allow=$([bool]$AllowHttp) token=$env:AGENTSMITH_JOIN_TOKEN\")\n"

type psRun struct {
	ran    bool   // the fetched script ran
	marker string // what it recorded
	stdout string
	stderr string
	exit   string // $LASTEXITCODE after the pasted line
	token  string // AGENTSMITH_JOIN_TOKEN after the pasted line
}

// runPowerShell pastes cmd into one host with AGENTSMITH_JOIN_TOKEN already
// set to a previous value, and reports what happened.
func runPowerShell(t *testing.T, host, cmd string) psRun {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "ran")
	after := "; Write-Output ('after exit=' + $LASTEXITCODE + ' token=' + $env:AGENTSMITH_JOIN_TOKEN)" // a cmdlet: a restricted session allows no .NET call
	c := exec.Command(host, "-NoProfile", "-NonInteractive", "-Command", "$global:LASTEXITCODE=0; "+cmd+after)
	c.Env = append(os.Environ(), "AS_MARKER="+marker, "AGENTSMITH_JOIN_TOKEN=asj_PREVIOUS", "NO_COLOR=1")
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	if err := c.Run(); err != nil {
		t.Fatalf("%s: %v\n%s%s", host, err, stdout.String(), stderr.String())
	}
	r := psRun{stdout: stdout.String(), stderr: strings.TrimSpace(strings.ReplaceAll(stderr.String(), "\r\n", "\n"))}
	if b, err := os.ReadFile(marker); err == nil {
		r.ran, r.marker = true, string(b)
	}
	for _, line := range strings.Split(strings.ReplaceAll(r.stdout, "\r\n", "\n"), "\n") {
		if rest, ok := strings.CutPrefix(line, "after exit="); ok {
			r.exit, r.token, _ = strings.Cut(rest, " token=")
		}
	}
	return r
}

// psForms are the two pasted lines for one dashboard URL.
func psForms(u, code, token string) map[string]string {
	return map[string]string{"short": powerShellCommand(u, code, true), "full": powerShellCommand(u, token, false)}
}

// psRandom is n random characters of the short code's alphabet that spell no
// logged name, so one run's secrets can be told from another's in the event log.
func psRandom(t *testing.T, n int) string {
	t.Helper()
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	for {
		b := make([]byte, n)
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
		for i := range b {
			b[i] = alphabet[int(b[i])%len(alphabet)]
		}
		if psLoggedWord(string(b)) == "" {
			return string(b)
		}
	}
}

func TestPowerShellCommandRuns(t *testing.T) {
	hosts := psHosts(t)
	t.Logf("PowerShell hosts: %v", hosts)
	code, token := "asc_"+psRandom(t, 16), "asj_test"+psRandom(t, 24)
	const failed = "agentsmith: installation failed"
	notServed := map[string]string{
		"short": "agentsmith: the join link was not served as a complete HTTP 200 response",
		"full":  "agentsmith: install.ps1 was not served as a complete HTTP 200 response",
	}
	serve := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/install.ps1" && r.URL.Path != "/join/"+pathCode(code)+".ps1" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(psMarkerScript))
	}
	// A failure must print exactly one fixed line and nothing of the command.
	wantFailure := func(what string, r psRun, line string) {
		t.Helper()
		if r.ran {
			t.Fatalf("%s: the fetched script ran", what)
		}
		if r.stderr != line {
			t.Fatalf("%s: stderr is %q, want exactly %q", what, r.stderr, line)
		}
		for _, secret := range []string{pathCode(code), token, "HttpWebRequest", "scriptblock", "At line:"} {
			if strings.Contains(r.stderr, secret) || strings.Contains(r.stdout, secret) {
				t.Fatalf("%s: the failure output repeats the command (%q):\n%s\n%s", what, secret, r.stdout, r.stderr)
			}
		}
		if r.exit != "1" || r.token != "asj_PREVIOUS" {
			t.Fatalf("%s: after the line $LASTEXITCODE=%q AGENTSMITH_JOIN_TOKEN=%q", what, r.exit, r.token)
		}
	}

	good := scriptServer(t, false, serve)
	other := scriptServer(t, false, serve)
	type refusal struct {
		what   string
		suffix map[string]string // appended to the not-served line, per form
		h      http.HandlerFunc
	}
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(psMarkerScript)) // an error or 3xx body must never run
		}
	}
	both := func(s string) map[string]string { return map[string]string{"short": s, "full": s} }
	refused := []refusal{
		{"a 404", map[string]string{"short": " (HTTP 404): it may have expired, been used or been revoked", "full": " (HTTP 404)"}, status(http.StatusNotFound)},
		{"a 429", both(" (HTTP 429)"), status(http.StatusTooManyRequests)},
		{"a 500", both(" (HTTP 500)"), status(http.StatusInternalServerError)},
		{"a 201", both(" (HTTP 201)"), status(http.StatusCreated)},
		{"a 302 without Location", both(" (HTTP 302)"), status(http.StatusFound)},
		{"a cross-origin redirect", both(" (HTTP 302)"), func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", other.URL+r.URL.Path)
			status(http.StatusFound)(w, r)
		}},
		{"a same-origin redirect", both(" (HTTP 301)"), func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/elsewhere") {
				_, _ = w.Write([]byte(psMarkerScript))
				return
			}
			http.Redirect(w, r, "/elsewhere"+r.URL.Path, http.StatusMovedPermanently)
		}},
		{"a body cut before Content-Length", both(""), func(w http.ResponseWriter, r *http.Request) {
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
			_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 4096\r\nContent-Type: text/plain\r\n\r\n" + psMarkerScript)
			_ = buf.Flush()
			_ = conn.Close()
		}},
	}

	// A port nothing listens on: the dashboard cannot be reached.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + l.Addr().String()
	l.Close()
	// An https dashboard whose certificate this machine does not trust.
	untrusted := scriptServer(t, true, serve)
	// A 200 whose script fails: a parse error (which would print the script,
	// presets and all) and a thrown error.
	broken := map[string]string{"an unparsable script": "param(\n'" + code + "' {{{\n", "a script that throws": "throw '" + code + " " + token + "'\n"}

	for _, host := range hosts {
		name := filepath.Base(host)
		for kind, cmd := range psForms(good.URL, code, token) {
			r := runPowerShell(t, host, cmd)
			want := "allow=False token=asj_PREVIOUS"
			if kind == "full" {
				want = "allow=True token=" + token // plain http: -AllowHttp
			}
			if !r.ran || r.marker != want || r.stderr != "" {
				t.Fatalf("%s %s from the chosen origin: ran=%v marker=%q stderr=%q", name, kind, r.ran, r.marker, r.stderr)
			}
			if r.token != "asj_PREVIOUS" || r.exit != "0" {
				t.Fatalf("%s %s: after the line $LASTEXITCODE=%q AGENTSMITH_JOIN_TOKEN=%q", name, kind, r.exit, r.token)
			}
		}
		for _, c := range refused {
			s := scriptServer(t, false, c.h)
			for kind, cmd := range psForms(s.URL, code, token) {
				wantFailure(name+" "+kind+" "+c.what, runPowerShell(t, host, cmd), notServed[kind]+c.suffix[kind])
			}
		}
		for kind, cmd := range psForms(closed, code, token) {
			wantFailure(name+" "+kind+" unreachable", runPowerShell(t, host, cmd),
				"agentsmith: Can't reach the dashboard at "+closed+". Is this machine on the same network (Tailscale)?")
		}
		for kind, cmd := range psForms(untrusted.URL, code, token) {
			wantFailure(name+" "+kind+" untrusted certificate", runPowerShell(t, host, cmd),
				"agentsmith: this machine does not trust the TLS certificate of "+untrusted.URL)
		}
		for what, script := range broken {
			s := scriptServer(t, false, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(script)) })
			for kind, cmd := range psForms(s.URL, code, token) {
				wantFailure(name+" "+kind+" "+what, runPowerShell(t, host, cmd), failed)
			}
		}
		// A restricted session (constrained language mode) allows no .NET
		// call: one warning line, nothing fetched, nothing of the command.
		fetched := false
		restricted := scriptServer(t, false, func(w http.ResponseWriter, r *http.Request) { fetched = true; serve(w, r) })
		for kind, cmd := range psForms(restricted.URL, code, token) {
			r := runPowerShell(t, host, "$ExecutionContext.SessionState.LanguageMode='ConstrainedLanguage'; "+cmd)
			const warning = "WARNING: agentsmith: this PowerShell session is restricted (constrained language mode); the installer needs an unrestricted elevated PowerShell"
			// Windows PowerShell wraps a warning at the console width.
			if r.ran || fetched || r.stderr != "" || !strings.Contains(strings.Join(strings.Fields(r.stdout), " "), warning) {
				t.Fatalf("%s %s in a restricted session: ran=%v fetched=%v stderr=%q stdout=%q", name, kind, r.ran, fetched, r.stderr, r.stdout)
			}
			if r.exit != "1" || r.token != "asj_PREVIOUS" {
				t.Fatalf("%s %s in a restricted session: $LASTEXITCODE=%q AGENTSMITH_JOIN_TOKEN=%q", name, kind, r.exit, r.token)
			}
			for _, secret := range []string{pathCode(code), token, "HttpWebRequest", "At line:"} {
				if strings.Contains(r.stdout, secret) {
					t.Fatalf("%s %s in a restricted session repeats the command (%q): %s", name, kind, secret, r.stdout)
				}
			}
		}
	}

	// Windows PowerShell wrote none of this run's lines to its event log.
	// (PowerShell 7 logs through a provider a portable copy does not have;
	// TestPowerShellAvoidsLoggedWords covers its rule.)
	if runtime.GOOS != "windows" {
		return
	}
	ps, err := exec.LookPath("powershell.exe")
	if err != nil {
		return
	}
	query := "$e = @(Get-WinEvent -LogName 'Microsoft-Windows-PowerShell/Operational' -FilterXPath '*[System[EventID=4104]]' -MaxEvents 500 -ErrorAction Stop); " +
		"[Console]::Out.WriteLine('logged=' + @($e | Where-Object { $_.Message.Contains('" + pathCode(code) + "') -or $_.Message.Contains('" + token + "') }).Count)"
	out, err := exec.Command(ps, "-NoProfile", "-NonInteractive", "-Command", query).Output()
	if err != nil || !strings.Contains(string(out), "logged=") {
		t.Logf("the PowerShell event log cannot be read here; skipping that check (%v)", err)
		return
	}
	if !strings.Contains(string(out), "logged=0") {
		t.Fatalf("Windows PowerShell wrote the pasted command to its event log: %s", strings.TrimSpace(string(out)))
	}
	t.Log("the Windows PowerShell event log holds none of this run's commands")
}

// The preset line the server writes must be the one the installer reads. Both
// sides are hand-written patterns, so the real Get-InstallerSettings parses
// the real renderJoinPowerShell output here. Only that function and Fail-Usage
// are taken from the script; the installer itself never runs.
func TestPowerShellInstallerReadsServerPresets(t *testing.T) {
	hosts := psHosts(t)
	installer, err := os.ReadFile("../../scripts/install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	harness := filepath.Join(dir, "read-presets.ps1")
	if err := os.WriteFile(harness, []byte(`param([string]$Path)
$ErrorActionPreference = 'Stop'
$source = [IO.File]::ReadAllText($Path)
$ast = [Management.Automation.Language.Parser]::ParseInput($source, [ref]$null, [ref]$null)
foreach ($name in @('Fail-Usage', 'Get-InstallerSettings')) {
    $node = $ast.Find({ param($n) $n -is [Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq $name }, $true)
    . ([scriptblock]::Create($node.Extent.Text))
}
$JoinTokenFile = $null
$AllowHttp = $false
$env:AGENTSMITH_JOIN_TOKEN = $null
$env:AGENTSMITH_BASE_URL = $null
$settings = Get-InstallerSettings $source
[Console]::Out.WriteLine('origin=' + $settings.Origin + ' token=' + $settings.Token + ' http=' + $settings.AllowHttp)
`), 0o600); err != nil {
		t.Fatal(err)
	}
	for i, u := range []string{"https://example.com", "https://Dash.Example.com:443", "http://build-1.example.com:7878", "http://[fd00::1]:7878", "https://[2001:db8::1]:8443"} {
		rendered, err := renderJoinPowerShell(installer, u, psTestCode)
		if err != nil {
			t.Fatal(err)
		}
		script := filepath.Join(dir, "served-"+string(rune('a'+i))+".ps1")
		if err := os.WriteFile(script, rendered, 0o600); err != nil {
			t.Fatal(err)
		}
		want := "origin=" + u + " token=" + psTestCode + " http=" + map[bool]string{true: "True", false: "False"}[strings.HasPrefix(u, "http://")]
		for _, host := range hosts {
			out, err := exec.Command(host, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", harness, "-Path", script).CombinedOutput()
			if got := strings.TrimSpace(string(out)); err != nil || got != want {
				t.Fatalf("%s reading the presets for %s: %v\n got %q\nwant %q", filepath.Base(host), u, err, got, want)
			}
		}
	}
}

// The dashboard's mock mode builds the same line in JavaScript
// (web/static/js/mock.js). The two must not drift: screenshots and the
// dialog's tests show the mock's.
func TestMockPowerShellCommandMatchesServer(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "js"), os.DirFS("../../web/static/js")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"type": "module"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	type call struct {
		URL   string `json:"url"`
		Token string `json:"token"`
		Short bool   `json:"short"`
	}
	var calls []call
	for _, u := range []string{"https://example.com", "http://build-1.example.com:7878", "http://[fd00::1]:7878"} {
		calls = append(calls, call{u, psTestCode, true}, call{u, psTestToken, false})
	}
	in, err := json.Marshal(calls)
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "check.mjs")
	body := `const store = new Map();
globalThis.sessionStorage = { getItem: k => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: k => store.delete(k) };
globalThis.location = new URL("http://127.0.0.1/?mock=empty#/machines");
const { mockPowerShellCommand } = await import("./js/mock.js");
console.log(JSON.stringify(` + string(in) + `.map(c => mockPowerShellCommand(c.url, c.token, c.short))));`
	if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, script).Output()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	var got []string
	if err := json.Unmarshal(out, &got); err != nil || len(got) != len(calls) {
		t.Fatalf("node output: %v\n%s", err, out)
	}
	for i, c := range calls {
		if want := powerShellCommand(c.URL, c.Token, c.Short); got[i] != want {
			t.Fatalf("mock.js and the server disagree for %+v:\n mock: %s\n  server: %s", c, got[i], want)
		}
	}
}
