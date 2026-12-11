# No installation, accounts, services, elevated fixtures or test-machine access.
$ErrorActionPreference = 'Stop'
$errors = $null
$ast = [Management.Automation.Language.Parser]::ParseFile((Join-Path $PSScriptRoot 'test_windows.ps1'), [ref]$null, [ref]$errors)
if ($errors.Count) { throw 'runner syntax errors' }
foreach ($node in $ast.FindAll({ param($n) $n -is [Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    . ([scriptblock]::Create($node.Extent.Text))
}
$native = ${function:Invoke-BoundedTest}
$script:checks = 0
function Assert($condition, $message) {
    if (-not $condition) { throw $message }
    $script:checks++
}
$temp = Join-Path ([IO.Path]::GetTempPath()) ('windows-runner-' + [Guid]::NewGuid().ToString('N'))
$null = New-Item -ItemType Directory -Path $temp
try {
    $exe = Join-Path $temp 'ordinary.test.exe'
    [IO.File]::WriteAllText($exe, 'not executable: process invocation is replaced below')
    [IO.File]::WriteAllText((Join-Path $temp 'who.txt'), 'PR 399 UTC')
    $config = @{ OptionsFile = ''; TestBinary = @($exe); ExpectedSha256 = @((Get-FileHash -LiteralPath $exe -Algorithm SHA256).Hash)
        SourceCommit = ('a' * 40); BinaryVersion = 'v0.0.0-test'; LockDirectory = $temp
        LockOwner = 'PR 399'; TimeoutSec = 5; RequireTest = @(); TestEnvironment = @{} }
    $script:names = "TestOrdinary`nTestWindowsJobToken`n"
    $script:output = "=== RUN   TestOrdinary`n--- PASS: TestOrdinary (0.01s)`nPASS`n"
    $script:nativeExit = 0; $script:inventoryExit = 0; $script:nativeReason = ''; $script:commands = @()
    function Invoke-BoundedTest($File, $Arguments, $Seconds, $Environment) {
        $script:commands += @{ args = $Arguments; environment = $Environment }
        if ($Arguments -like '-test.list=*') { return @{ exit = $script:inventoryExit; reason = ''; text = $script:names } }
        return @{ exit = $script:nativeExit; reason = $script:nativeReason; text = $script:output }
    }
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -eq 0 -and $r.status -eq 'PASS_WITH_SKIPS' -and $r.executed -eq 1 -and $r.passed -eq 1 -and $r.skipped -eq 1) 'default prerequisite was counted as executed'
    Assert ($commands[1].args -match '-test.skip=\^\(TestWindowsJobToken\)\$') 'default run enabled a prerequisite test'

    $config.RequireTest = @('TestWindowsJobToken')
    $config.TestEnvironment = @{ AGENTSMITH_TEST_WINDOWS_JOB_TOKEN = '1' }
    $script:output = "=== RUN   TestWindowsJobToken`n--- SKIP: TestWindowsJobToken (0.00s)`nPASS`n"
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -ne 0 -and $r.coverage_failed -eq 1 -and $r.skipped -eq 1 -and $r.executed -eq 0) 'requested skip passed or counted as executed'
    Assert ($commands[-1].environment.AGENTSMITH_TEST_WINDOWS_JOB_TOKEN -eq '1' -and $commands[-1].args -notmatch 'test.skip') 'explicit test options did not reach the requested test'

    $script:output = "--- SKIP: TestWindowsJobToken/child (0.00s)`n--- PASS: TestWindowsJobToken (0.01s)`nPASS`n"
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -ne 0 -and $r.coverage_failed -eq 1 -and $r.subtests_skipped -eq 1) 'skipped child satisfied requested coverage'
    $config.RequireTest = @('TestMissing')
    $config.TestEnvironment = @{}
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -ne 0 -and $r.coverage_failed -eq 1) 'missing requested test passed'
    $config.RequireTest = @('Testordinary')
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -ne 0) 'test identity comparison ignored case'

    $config.RequireTest = @()
    $script:output = "--- FAIL: TestOrdinary (0.01s)`nFAIL`n"
    $script:nativeExit = 7
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -eq 7 -and $r.failed -eq 1) 'native failure was lost'
    $script:nativeExit = 124; $script:nativeReason = 'timeout'; $script:output = ''
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -eq 124 -and $r.artifacts[0].reason -eq 'timeout') 'timeout passed or lost its status'
    $script:nativeExit = 2
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -eq 124 -and $r.artifacts[0].native_exit -eq 2) 'Go alarm was not recorded as a timeout with its native exit'
    $script:nativeExit = 1; $script:nativeReason = 'output_limit'
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -eq 1 -and $r.artifacts[0].reason -eq 'output_limit') 'output limit passed'
    $script:inventoryExit = 124
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -eq 124 -and $r.artifacts[0].native_exit -eq 124) 'inventory timeout passed'
    $script:inventoryExit = 0
    $script:nativeExit = 0; $script:nativeReason = ''
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -ne 0) 'empty native result passed'
    $script:output = "PASS`n"
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -ne 0 -and $r.executed -eq 0 -and $r.runner_failed -gt 0) 'missing ordinary outcomes passed'

    $script:names = "TestWindowsJobToken`n"; $script:output = "PASS`n"
    $r = Invoke-WindowsTests $config
    Assert ($r.status -eq 'SKIP' -and $r.executed -eq 0 -and $r.skipped -eq 1) 'all-skipped run claimed executed proof'
    $script:names = "TestOrdinary`n"; $script:output = "C:\private\output asa_TESTTOKEN`n--- PASS: TestOrdinary (0.01s)`nPASS`n"
    $r = Invoke-WindowsTests $config
    $json = $r | ConvertTo-Json -Depth 5
    Assert ($r.exit -eq 0 -and -not $json.Contains($temp) -and -not $json.Contains('asa_TESTTOKEN') -and -not $json.Contains('C:\private')) 'native output or artifact path reached the result'
    $config.SourceCommit = 'C:\private\source'
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -ne 0 -and -not (($r | ConvertTo-Json).Contains('C:\private'))) 'invalid provenance leaked'
    $config.SourceCommit = 'a' * 40
    $config.ExpectedSha256 = @('0' * 64); $script:commands = @()
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -ne 0 -and $commands.Count -eq 0) 'mismatched artifact ran'
    $config.ExpectedSha256 = @((Get-FileHash -LiteralPath $exe -Algorithm SHA256).Hash)
    $config.LockOwner = 'another run'; $script:commands = @()
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -ne 0 -and $commands.Count -eq 0) 'wrong lock owner ran tests'
    $config.LockOwner = 'PR 399'
    $options = Join-Path $temp 'options.json'
    $serialized = $config.Clone()
    $serialized.Remove('OptionsFile')
    [IO.File]::WriteAllText($options, ($serialized | ConvertTo-Json -Depth 4))
    $config.OptionsFile = $options
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -eq 0 -and $r.executed -eq 1) 'JSON options did not run the ordinary test'
    [IO.File]::WriteAllText($options, '{"unexpected":"C:\\private\\input"}')
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -ne 0 -and -not (($r | ConvertTo-Json).Contains('C:\private'))) 'unknown options leaked or ran'
    [IO.File]::WriteAllText($options, '{"TimeoutSec":"1000"}')
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -ne 0) 'JSON string bypassed the timeout ceiling'
    [IO.File]::WriteAllText($options, ('{"SourceCommit":["' + ('a' * 40) + '","' + ('b' * 40) + '"]}'))
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -ne 0) 'JSON array bypassed bounded provenance validation'
    $config.OptionsFile = ''

    # Exercise the real bounded transport with this PC's PowerShell, not a new
    # probe binary. These children create no objects or privileged fixture.
    $shell = Join-Path $PSHOME 'powershell.exe'
    if (-not (Test-Path -LiteralPath $shell)) { $shell = Join-Path $PSHOME 'pwsh.exe' }
    $r = & $native $shell '-NoProfile -NonInteractive -Command "Write-Output ready; exit 7"' 5 @{}
    Assert ($r.exit -eq 7 -and $r.text.Trim() -eq 'ready') 'native output/exit transport failed'
    $r = & $native $shell '-NoProfile -NonInteractive -Command "[Console]::Error.WriteLine(''panic: test timed out after 1s''); exit 2"' 5 @{}
    Assert ($r.exit -eq 2 -and $r.reason -eq 'timeout' -and $r.text.Length -eq 0) 'native stderr alarm classification failed'
    $clock = [Diagnostics.Stopwatch]::StartNew()
    $r = & $native $shell '-NoProfile -NonInteractive -Command "Start-Sleep -Seconds 30"' 1 @{}
    Assert ($r.exit -eq 124 -and $clock.Elapsed.TotalSeconds -lt 15) 'native timeout did not end its own child'
    $r = & $native $shell '-NoProfile -NonInteractive -Command "Write-Output (''x'' * 1048577)"' 5 @{}
    Assert ($r.exit -eq 1 -and $r.reason -eq 'output_limit') ('native output cap: exit=' + $r.exit + ' reason=' + $r.reason + ' length=' + $r.text.Length)
    $key = 'AGENTSMITH_TEST_RUNNER_SELFTEST'
    if (Test-Path ('Env:' + $key)) { throw 'self-test environment name already in use' }
    try {
        [Environment]::SetEnvironmentVariable($key, 'test', 'Process')
        $r = & $native $shell '-NoProfile -NonInteractive -Command "if (Test-Path Env:AGENTSMITH_TEST_RUNNER_SELFTEST) { exit 9 }; exit 0"' 5 @{}
        Assert ($r.exit -eq 0 -and (Test-Path ('Env:' + $key))) 'inherited test option reached child or caller environment changed'
    } finally { [Environment]::SetEnvironmentVariable($key, $null, 'Process') }
    $entry = Join-Path $PSScriptRoot 'test_windows.ps1'
    $r = & $native $shell ('-NoProfile -NonInteractive -ExecutionPolicy Bypass -File "' + $entry + '"') 5 @{}
    Assert ($r.exit -eq 1 -and $r.text -match '(?s)\ABEGIN WINDOWS TEST RESULT[^\r\n]*\r?\n(\{.*\})\r?\nEND WINDOWS TEST RESULT\s*\z') 'entry point did not emit exactly one bounded failure block'
    $block = $Matches[1] | ConvertFrom-Json
    Assert ($block.status -eq 'FAIL' -and $block.runner_sha256 -match '\A[0-9a-f]{64}\z' -and $block.executed -eq 0) 'entry point exit/hash/count mismatch'
    Write-Output "PASS: $checks Windows runner checks (no installation performed)"
} finally {
    Remove-Item -LiteralPath $exe -Force -ErrorAction SilentlyContinue
    Remove-Item -LiteralPath (Join-Path $temp 'who.txt') -Force -ErrorAction SilentlyContinue
    Remove-Item -LiteralPath (Join-Path $temp 'options.json') -Force -ErrorAction SilentlyContinue
    Remove-Item -LiteralPath $temp -Force
}
