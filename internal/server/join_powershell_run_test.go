package server

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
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
				"$ErrorActionPreference='Stop'", "[Net.HttpWebRequest][Net.WebRequest]::Create('", "$r.AllowAutoRedirect=$false",
				"$r.Timeout=10000", "$r.ReadWriteTimeout=30000", "if ([int]$p.StatusCode -ne 200) { throw",
				"$p.GetResponseStream().CopyTo($m)", "$m.Length -ne $p.ContentLength", "& ([scriptblock]::Create($body))",
				"[Console]::Error.WriteLine('agentsmith: Can''t reach the dashboard at " + u + ". ", "$global:LASTEXITCODE=1",
			} {
				if !strings.Contains(cmd, want) {
					t.Fatalf("%s %s: missing %q in %s", u, kind, want, cmd)
				}
			}
			// Write-Error and throw outside a try print the invoking line,
			// which is this command; exit would close the user's shell; a
			// double quote would need escaping wherever the line is passed on.
			for _, never := range []string{"Write-Error", "Write-Host", "| iex", "Invoke-Expression", "exit", "\"", "\n", " -Join "} {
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
	}
	// A public_url or token that cannot sit in single quotes gives no command.
	for _, u := range []string{"", "https://example.com/'", "https://example.com/`", "https://example.com/\"", "https://example.com/ x", "https://example.com/\u2019"} {
		if powerShellCommand(u, psTestToken, false) != "" || powerShellCommand(u, psTestCode, true) != "" {
			t.Fatalf("unsafe public_url %q gave a command", u)
		}
	}
	if powerShellCommand("https://example.com", "asj_TEST'TOKEN", false) != "" {
		t.Fatal("unsafe token gave a command")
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
	after := "; [Console]::Out.WriteLine('after exit=' + $LASTEXITCODE + ' token=' + $env:AGENTSMITH_JOIN_TOKEN)"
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
func psForms(u string) map[string]string {
	return map[string]string{"short": powerShellCommand(u, psTestCode, true), "full": powerShellCommand(u, psTestToken, false)}
}

func servePSScript(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/install.ps1" && r.URL.Path != "/join/"+pathCode(psTestCode)+".ps1" {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write([]byte(psMarkerScript))
}

// A failure must print exactly one fixed line and nothing of the command.
func wantPSFailure(t *testing.T, what string, r psRun, line string) {
	t.Helper()
	if r.ran {
		t.Fatalf("%s: the fetched script ran", what)
	}
	if r.stderr != line {
		t.Fatalf("%s: stderr is %q, want exactly %q", what, r.stderr, line)
	}
	for _, secret := range []string{pathCode(psTestCode), psTestToken, "HttpWebRequest", "scriptblock", "At line:"} {
		if strings.Contains(r.stderr, secret) || strings.Contains(r.stdout, secret) {
			t.Fatalf("%s: the failure output repeats the command (%q):\n%s\n%s", what, secret, r.stdout, r.stderr)
		}
	}
	if r.exit != "1" || r.token != "asj_PREVIOUS" {
		t.Fatalf("%s: after the line $LASTEXITCODE=%q AGENTSMITH_JOIN_TOKEN=%q", what, r.exit, r.token)
	}
}

func TestPowerShellCommandRuns(t *testing.T) {
	hosts := psHosts(t)
	const (
		notServedShort = "agentsmith: the join link was not served with HTTP 200; it may have expired, been used or been revoked"
		notServedFull  = "agentsmith: install.ps1 was not served with HTTP 200"
		failed         = "agentsmith: installation failed"
	)
	notServed := map[string]string{"short": notServedShort, "full": notServedFull}

	good := scriptServer(t, false, servePSScript)
	other := scriptServer(t, false, servePSScript)
	refused := map[string]http.HandlerFunc{}
	add := func(name string, h http.HandlerFunc) { refused[name] = h }
	add("a 404", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(psMarkerScript))
	})
	add("a cross-origin redirect", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", other.URL+r.URL.Path)
		w.WriteHeader(http.StatusFound)
		_, _ = w.Write([]byte(psMarkerScript)) // a 3xx body must never run either
	})
	add("a same-origin redirect", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/elsewhere") {
			_, _ = w.Write([]byte(psMarkerScript))
			return
		}
		http.Redirect(w, r, "/elsewhere"+r.URL.Path, http.StatusMovedPermanently)
	})
	add("a 302 without Location", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusFound)
		_, _ = w.Write([]byte(psMarkerScript))
	})
	add("a 201", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(psMarkerScript))
	})
	add("a body cut before Content-Length", func(w http.ResponseWriter, r *http.Request) {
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
	})

	// A port nothing listens on: the dashboard cannot be reached.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + l.Addr().String()
	l.Close()
	// An https dashboard whose certificate this machine does not trust.
	untrusted := scriptServer(t, true, servePSScript)
	// A 200 whose script fails: a parse error (which would print the script,
	// presets and all) and a thrown error.
	broken := map[string]string{"an unparsable script": "param(\n'asc_abcdefghijklmnop' {{{\n", "a script that throws": "throw 'asc_abcdefghijklmnop " + psTestToken + "'\n"}

	for _, host := range hosts {
		name := filepath.Base(host)
		for kind, cmd := range psForms(good.URL) {
			r := runPowerShell(t, host, cmd)
			want := "allow=False token=asj_PREVIOUS"
			if kind == "full" {
				want = "allow=True token=" + psTestToken // plain http: -AllowHttp
			}
			if !r.ran || r.marker != want || r.stderr != "" {
				t.Fatalf("%s %s from the chosen origin: ran=%v marker=%q stderr=%q", name, kind, r.ran, r.marker, r.stderr)
			}
			if r.token != "asj_PREVIOUS" || r.exit != "0" {
				t.Fatalf("%s %s: after the line $LASTEXITCODE=%q AGENTSMITH_JOIN_TOKEN=%q", name, kind, r.exit, r.token)
			}
		}
		for what, h := range refused {
			s := scriptServer(t, false, h)
			for kind, cmd := range psForms(s.URL) {
				wantPSFailure(t, name+" "+kind+" "+what, runPowerShell(t, host, cmd), notServed[kind])
			}
		}
		for kind, cmd := range psForms(closed) {
			wantPSFailure(t, name+" "+kind+" unreachable", runPowerShell(t, host, cmd),
				"agentsmith: Can't reach the dashboard at "+closed+". Is this machine on the same network (Tailscale)?")
		}
		for kind, cmd := range psForms(untrusted.URL) {
			wantPSFailure(t, name+" "+kind+" untrusted certificate", runPowerShell(t, host, cmd), notServed[kind])
		}
		for what, script := range broken {
			s := scriptServer(t, false, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(script)) })
			for kind, cmd := range psForms(s.URL) {
				wantPSFailure(t, name+" "+kind+" "+what, runPowerShell(t, host, cmd), failed)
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
