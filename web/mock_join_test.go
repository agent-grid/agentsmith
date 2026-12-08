package web

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// In the empty-fleet mock, a machine joined through Add machine is listed
// and its "View machine" page opens: list and detail share one fixture.
func TestMockJoinedMachineOpensInEmptyFleet(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "js"), os.DirFS("static/js")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"type": "module"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "check.mjs")
	body := `const store = new Map();
globalThis.sessionStorage = { getItem: k => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: k => store.delete(k) };
globalThis.location = new URL("http://127.0.0.1/?mock=empty#/machines");
const { handle } = await import("./js/mock.js");
const created = await handle("POST", "/api/ui/join-tokens", { kind: "short" }, "empty");
if (created.windows !== "ok" || !created.powershell_command.includes(created.token) || !created.powershell_short_command.includes("/join/" + created.token.slice(4) + ".ps1")) throw new Error("Windows commands must share the invitation");
for (const command of [created.powershell_command, created.powershell_short_command]) {
  for (const required of ["HttpWebRequest", "AllowAutoRedirect=$false", "$c -ne 200", "ReadToEnd()", "ContentLength", "& ([scriptblock]::Create($body))", "$Host.UI.WriteErrorLine(", "LanguageMode -ne 'FullLanguage'"]) {
    if (!command.includes(required)) throw new Error("Windows checked fetch missing: " + required);
  }
  if (command.includes(" -Join ") || command.includes("| iex")) throw new Error("Unsupported Windows invocation");
  if (command.includes("Write-Error")) throw new Error("Write-Error prints the pasted command, with its code or token");
  if (command.includes("MemoryStream")) throw new Error("PowerShell logs a line that names MemoryStream, with its code or token");
}
const withRunner = await handle("POST", "/api/ui/join-tokens", { kind: "short", ttl_minutes: 10, runner: { repo: "acme/web", count: 1, labels: ["ci"] } }, "fleet");
if (withRunner.windows !== "runner_unsupported" || withRunner.powershell_command || withRunner.powershell_short_command || !withRunner.short_command) throw new Error("A runner invitation must have no Windows command");
for (const status of ["binaries_missing", "installer_missing", "installer_outdated"]) {
  location.search = "?mock=empty&windows=" + status;
  const unavailable = await handle("POST", "/api/ui/join-tokens", { kind: "short" }, "empty");
  if (unavailable.windows !== status || unavailable.powershell_command || unavailable.powershell_short_command) throw new Error("Unavailable Windows commands exposed");
}
const realNow = Date.now;
Date.now = () => realNow() + 20000;
const code = await handle("GET", "/api/ui/join-tokens/" + created.id, null, "empty");
const list = await handle("GET", "/api/ui/machines", null, "empty");
const m = await handle("GET", "/api/ui/machines/" + code.machine_id + "?window=24h", null, "empty");
console.log([code.state, code.machine_id, list.items.map(x => x.id).join("+"), m.id, m.status, m.recent_jobs.length, m.job_stats.started, m.job_stats.timed, m.job_stats.duration_mean_s === null].join(","));`
	if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, script).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	if got, want := strings.TrimSpace(string(out)), "used,build-5,build-5,build-5,online,0,0,0,true"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
