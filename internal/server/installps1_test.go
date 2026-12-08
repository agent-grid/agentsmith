package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The Windows installer runs elevated. Since #232 an elevated `join` (and
// `join --check`) is refused: the agent home belongs to the service account.
// So install.ps1 must never run join itself; enrollment goes through
// `service enroll agent`, which runs the join as the agent account.
func TestPowerShellInstallerNeverRunsJoinElevated(t *testing.T) {
	raw, err := os.ReadFile("../../scripts/install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	invocation := regexp.MustCompile(`(?m)^[^#\n]*&\s*\$\w+\s+join\b`)
	if m := invocation.Find(raw); m != nil {
		t.Fatalf("install.ps1 runs join from the elevated prompt: %q", m)
	}
	if !strings.Contains(string(raw), `"service $Action agent --join "`) {
		t.Fatal("install.ps1 no longer enrolls through service install/enroll agent")
	}
}

// Get-ExistingInstallPlan decides, without reading agent state, what a rerun
// does when the agent service already exists. Runs only where pwsh is
// installed; the static test above guards the rest.
func TestPowerShellInstallerExistingServicePlan(t *testing.T) {
	pwsh, err := exec.LookPath("pwsh")
	if err != nil {
		t.Skip("pwsh not installed")
	}
	script := `param([string]$Path)
$ast = [Management.Automation.Language.Parser]::ParseFile($Path, [ref]$null, [ref]$null)
$fn = $ast.Find({ param($n) $n -is [Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq 'Get-ExistingInstallPlan' }, $true)
if (-not $fn) { throw 'Get-ExistingInstallPlan not found' }
Invoke-Expression $fn.Extent.Text
foreach ($c in @(@($false, $false), @($false, $true), @($true, $false), @($true, $true))) {
    [Console]::WriteLine("$($c[0]) $($c[1]) " + (Get-ExistingInstallPlan $c[0] $c[1]))
}`
	file := filepath.Join(t.TempDir(), "plan.ps1")
	if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	installer, err := filepath.Abs("../../scripts/install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(pwsh, "-NoProfile", "-NonInteractive", "-File", file, "-Path", installer).CombinedOutput()
	if err != nil {
		t.Fatalf("pwsh: %v: %s", err, out)
	}
	want := "False False install\nFalse True install\nTrue False upgrade\nTrue True enroll\n"
	if got := strings.ReplaceAll(string(out), "\r\n", "\n"); got != want {
		t.Fatalf("plans:\n%s\nwant:\n%s", got, want)
	}
}
