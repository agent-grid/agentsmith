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
    $config = @{ OptionsFile = ''; TestBinary = @($exe); WorkingDirectory = @($temp); ExpectedSha256 = @((Get-FileHash -LiteralPath $exe -Algorithm SHA256).Hash)
        SourceCommit = ('a' * 40); BinaryVersion = 'v0.0.0-test'; LockDirectory = $temp
        LockOwner = 'PR 399'; TimeoutSec = 5; RequireTest = @(); TestEnvironment = @{} }
    $script:names = "TestOrdinary`nTestWindowsJobToken`n"
    $script:output = "=== RUN   TestOrdinary`n--- PASS: TestOrdinary (0.01s)`nPASS`n"
    $script:nativeExit = 0; $script:inventoryExit = 0; $script:inventoryNativeExit = $null; $script:nativeReason = ''; $script:commands = @()
    function Invoke-BoundedTest($File, $Arguments, $Seconds, $Environment, $Directory) {
        $script:commands += @{ args = $Arguments; environment = $Environment; directory = $Directory }
        if ($Arguments -like '-test.list=*') {
            $r = @{ exit = $script:inventoryExit; reason = ''; text = $script:names }
            if ($null -ne $script:inventoryNativeExit) { $r.native_exit = $script:inventoryNativeExit }
            return $r
        }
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
    Assert ($r.exit -eq 7 -and $r.failed -eq 1 -and $r.runner_failed -eq 0) 'ordinary failure was lost or double-counted'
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
    $script:inventoryNativeExit = 0
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -eq 124 -and $r.artifacts[0].native_exit -eq 0) 'inventory lost exited root status on descendant timeout'
    $script:inventoryNativeExit = $null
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

    # Every artifact's inventory and suite receive its own package directory.
    $otherContext = Join-Path $PSScriptRoot '..'
    $config.TestBinary = @($exe, $exe)
    $config.ExpectedSha256 = @($config.ExpectedSha256[0], $config.ExpectedSha256[0])
    $config.WorkingDirectory = @($temp, $otherContext)
    $script:commands = @()
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -eq 0 -and $commands.Count -eq 4 -and $commands[0].directory -eq $temp -and
        $commands[1].directory -eq $temp -and $commands[2].directory -eq (Get-Item $otherContext).FullName -and
        $commands[3].directory -eq $commands[2].directory) 'per-artifact execution contexts were not forwarded'
    Assert (-not (($r | ConvertTo-Json -Depth 5).Contains($temp)) -and $r.artifacts[1].working_directory -eq '[context-2]') 'execution context leaked'
    $config.WorkingDirectory = @($temp); $script:commands = @()
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -ne 0 -and $commands.Count -eq 0) 'missing artifact context ran a suite'
    $config.TestBinary = @($exe); $config.ExpectedSha256 = @($config.ExpectedSha256[0])
    $config.WorkingDirectory = @($exe)
    $r = Invoke-WindowsTests $config
    Assert ($r.exit -ne 0 -and $commands.Count -eq 0 -and -not (($r | ConvertTo-Json -Depth 5).Contains($temp))) 'non-directory context ran or leaked'
    $config.WorkingDirectory = @($temp)

    # Exercise the real bounded transport with this PC's PowerShell, not a new
    # probe binary. These children create no objects or privileged fixture.
    $shell = Join-Path $PSHOME 'powershell.exe'
    if (-not (Test-Path -LiteralPath $shell)) { $shell = Join-Path $PSHOME 'pwsh.exe' }
    $r = & $native $shell '-NoProfile -NonInteractive -Command "Write-Output ready; exit 7"' 5 @{} $temp
    Assert ($r.exit -eq 7 -and $r.text.Trim() -eq 'ready') 'native output/exit transport failed'
    $r = & $native $shell '-NoProfile -NonInteractive -Command "[Console]::Error.WriteLine(''panic: test timed out after 1s''); exit 2"' 5 @{} $temp
    Assert ($r.exit -eq 2 -and $r.reason -eq 'timeout' -and $r.text.Length -eq 0) 'native stderr alarm classification failed'
    $clock = [Diagnostics.Stopwatch]::StartNew()
    $r = & $native $shell '-NoProfile -NonInteractive -Command "Start-Sleep -Seconds 30"' 1 @{} $temp
    Assert ($r.exit -eq 124 -and $clock.Elapsed.TotalSeconds -lt 15) 'native timeout did not end its own child'
    $r = & $native $shell '-NoProfile -NonInteractive -Command "Write-Output (''x'' * 1048577)"' 5 @{} $temp
    Assert ($r.exit -eq 1 -and $r.reason -eq 'output_limit') ('native output cap: exit=' + $r.exit + ' reason=' + $r.reason + ' length=' + $r.text.Length)

    # A real ordinary child inherits the pipes and job, while cmd exits first.
    # Receipt identities stay local; each child also has a 20-second hard life.
    foreach ($mode in @('timeout', 'output_limit')) {
        $receipt = Join-Path $temp ($mode + '.receipt')
        $childCode = '[IO.File]::WriteAllText(''' + $receipt.Replace("'", "''") + ''', [string]$PID + '':'' + [string](Get-Process -Id $PID).StartTime.ToUniversalTime().Ticks); Start-Sleep -Milliseconds 750; '
        if ($mode -eq 'output_limit') { $childCode += '[Console]::Out.Write((''x'' * 1048577)); [Console]::Out.Flush(); ' }
        $childCode += 'Start-Sleep -Seconds 20'
        $encoded = [Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes($childCode))
        $arguments = '/d /c start "" /b "' + $shell + '" -NoProfile -NonInteractive -EncodedCommand ' + $encoded
        try {
            $clock.Restart()
            $r = & $native $env:ComSpec $arguments 4 @{} $temp
            Assert ($r.native_exit -eq 0 -and $r.reason -eq $mode -and $r.exit -ne 0 -and $clock.Elapsed.TotalSeconds -lt 12) 'exited root lost descendant timeout/output ownership'
            Assert (Test-Path -LiteralPath $receipt) 'ordinary descendant did not start'
            $identity = [IO.File]::ReadAllText($receipt).Split(':')
            $survivor = Get-Process -Id ([int]$identity[0]) -ErrorAction SilentlyContinue
            Assert (-not $survivor -or $survivor.HasExited -or $survivor.StartTime.ToUniversalTime().Ticks -ne [long]$identity[1]) 'ordinary descendant survived cleanup'
        } finally {
            # Failure fallback is restricted to this exact receipt's identity.
            if (Test-Path -LiteralPath $receipt) {
                $identity = [IO.File]::ReadAllText($receipt).Split(':')
                $owned = Get-Process -Id ([int]$identity[0]) -ErrorAction SilentlyContinue
                if ($owned -and -not $owned.HasExited -and $owned.StartTime.ToUniversalTime().Ticks -eq [long]$identity[1]) { $owned.Kill(); $null = $owned.WaitForExit(5000) }
                Remove-Item -LiteralPath $receipt
            }
        }
    }

    # Mirror moduleSource's relative source access, using the approved checkout
    # read-only. A binary directory alone must not satisfy this coverage.
    $sourceCode = 'if (-not (Test-Path ../../go.mod) -or -not (Test-Path jobtoken_test.go)) { exit 9 }; if (([IO.File]::ReadAllText((Resolve-Path ../../go.mod))) -notmatch ''^module '') { exit 8 }; exit 0'
    $sourceArgs = '-NoProfile -NonInteractive -EncodedCommand ' + [Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes($sourceCode))
    $r = & $native $shell $sourceArgs 5 @{} $temp
    Assert ($r.exit -eq 9) 'binary-only context unexpectedly satisfied source coverage'
    $r = & $native $shell $sourceArgs 5 @{} (Join-Path $PSScriptRoot '../internal/runner')
    Assert ($r.exit -eq 0) 'package context did not expose module and source fixtures'
    $key = 'AGENTSMITH_TEST_RUNNER_SELFTEST'
    if (Test-Path ('Env:' + $key)) { throw 'self-test environment name already in use' }
    try {
        [Environment]::SetEnvironmentVariable($key, 'test', 'Process')
        $r = & $native $shell '-NoProfile -NonInteractive -Command "if (Test-Path Env:AGENTSMITH_TEST_RUNNER_SELFTEST) { exit 9 }; exit 0"' 5 @{} $temp
        Assert ($r.exit -eq 0 -and (Test-Path ('Env:' + $key))) 'inherited test option reached child or caller environment changed'
    } finally { [Environment]::SetEnvironmentVariable($key, $null, 'Process') }
    $entry = Join-Path $PSScriptRoot 'test_windows.ps1'
    $r = & $native $shell ('-NoProfile -NonInteractive -ExecutionPolicy Bypass -File "' + $entry + '"') 5 @{} $temp
    Assert ($r.exit -eq 1 -and $r.text -match '(?s)\ABEGIN WINDOWS TEST RESULT[^\r\n]*\r?\n(\{.*\})\r?\nEND WINDOWS TEST RESULT\s*\z') 'entry point did not emit exactly one bounded failure block'
    $block = $Matches[1] | ConvertFrom-Json
    Assert ($block.status -eq 'FAIL' -and $block.runner_sha256 -match '\A[0-9a-f]{64}\z' -and $block.executed -eq 0) 'entry point exit/hash/count mismatch'
    # A real native startup error still goes through the fixed redacted result.
    ${function:Invoke-BoundedTest} = $native
    $r = Invoke-WindowsTests $config
    $json = $r | ConvertTo-Json -Depth 5
    Assert ($r.exit -ne 0 -and $r.reason -eq 'runner_or_prerequisite_failed' -and
        -not $json.Contains($temp) -and -not $json.Contains('process_start_failed') -and
        -not $json.Contains('Exception')) 'native startup diagnostic leaked or passed'
    Write-Output "PASS: $checks Windows runner checks (no installation performed)"
} finally {
    Remove-Item -LiteralPath $exe -Force -ErrorAction SilentlyContinue
    Remove-Item -LiteralPath (Join-Path $temp 'who.txt') -Force -ErrorAction SilentlyContinue
    Remove-Item -LiteralPath (Join-Path $temp 'options.json') -Force -ErrorAction SilentlyContinue
    Remove-Item -LiteralPath $temp -Force
}
