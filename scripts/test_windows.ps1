# Ordinary prebuilt Go tests on Windows PowerShell 5.1 or PowerShell 7.
# The caller holds the machine lock and supplies artifact provenance. No setup,
# elevation, service/account creation, or machine cleanup is performed here.
param(
    [string]$OptionsFile = '',
    [string[]]$TestBinary = @(),
    [string[]]$ExpectedSha256 = @(),
    [string]$SourceCommit = '',
    [string]$BinaryVersion = '',
    [string]$LockDirectory = '',
    [string]$LockOwner = '',
    [int]$TimeoutSec = 180,
    [string[]]$RequireTest = @(),
    [hashtable]$TestEnvironment = @{}
)
$ErrorActionPreference = 'Stop'

function Stop-OwnedTest($Process) {
    if ($Process.HasExited) { return }
    # Only the process started by this invocation and its descendants. Keep its
    # process handle open while addressing the tree; never select by image name.
    $stop = New-Object Diagnostics.Process
    $stop.StartInfo = New-Object Diagnostics.ProcessStartInfo
    $stop.StartInfo.FileName = Join-Path ([Environment]::GetFolderPath('System')) 'taskkill.exe'
    $stop.StartInfo.Arguments = '/PID ' + $Process.Id + ' /T /F'
    $stop.StartInfo.UseShellExecute = $false
    $stop.StartInfo.CreateNoWindow = $true
    $stop.StartInfo.RedirectStandardOutput = $true
    $stop.StartInfo.RedirectStandardError = $true
    try {
        $null = $stop.Start()
        $out = $stop.StandardOutput.ReadToEndAsync()
        $err = $stop.StandardError.ReadToEndAsync()
        if (-not $stop.WaitForExit(5000)) { $stop.Kill() }
        if (-not $Process.WaitForExit(5000)) { throw 'test_cleanup_failed' }
    } finally { $stop.Dispose() }
}

function Invoke-BoundedTest([string]$File, [string]$Arguments, [int]$Seconds, [hashtable]$Environment) {
    $p = New-Object Diagnostics.Process
    $p.StartInfo = New-Object Diagnostics.ProcessStartInfo
    $p.StartInfo.FileName = $File
    $p.StartInfo.Arguments = $Arguments
    $p.StartInfo.UseShellExecute = $false
    $p.StartInfo.CreateNoWindow = $true
    $p.StartInfo.RedirectStandardOutput = $true
    $p.StartInfo.RedirectStandardError = $true
    # Inherited probe switches must never opt an ordinary run into prerequisites.
    foreach ($key in @($p.StartInfo.EnvironmentVariables.Keys)) {
        if ($key -like 'AGENTSMITH_TEST_*') { $p.StartInfo.EnvironmentVariables.Remove($key) }
    }
    foreach ($key in $Environment.Keys) { $p.StartInfo.EnvironmentVariables[$key] = $Environment[$key] }
    $streams = @()
    $started = $false
    $stopAttempted = $false
    $clock = [Diagnostics.Stopwatch]::StartNew()
    try {
        $null = $p.Start()
        $started = $true
        foreach ($reader in @($p.StandardOutput, $p.StandardError)) {
            $buffer = New-Object char[] 4096
            $streams += @{ reader = $reader; buffer = $buffer; text = New-Object Text.StringBuilder
                task = $reader.ReadAsync($buffer, 0, $buffer.Length); done = $false }
        }
        while (-not $p.HasExited -or @($streams | Where-Object { -not $_.done }).Count) {
            if ($clock.Elapsed.TotalSeconds -ge $Seconds) {
                $stopAttempted = $true
                Stop-OwnedTest $p
                return @{ exit = 124; reason = 'timeout'; text = '' }
            }
            $progress = $false
            foreach ($stream in $streams) {
                if ($stream.done -or -not $stream.task.IsCompleted) { continue }
                $progress = $true
                $n = $stream.task.GetAwaiter().GetResult()
                if ($n -eq 0) { $stream.done = $true; continue }
                if ($stream.text.Length + $n -gt 1048576) {
                    $stopAttempted = $true
                    Stop-OwnedTest $p
                    return @{ exit = 1; reason = 'output_limit'; text = '' }
                }
                $null = $stream.text.Append($stream.buffer, 0, $n)
                $stream.task = $stream.reader.ReadAsync($stream.buffer, 0, $stream.buffer.Length)
            }
            if (-not $progress) { Start-Sleep -Milliseconds 10 }
        }
        $out = $streams[0].text.ToString()
        $alarm = ($out -match '(?m)^panic: test timed out after ' -or
            $streams[1].text.ToString() -match '(?m)^panic: test timed out after ')
        return @{ exit = $p.ExitCode; reason = $(if ($alarm) { 'timeout' } else { '' }); text = $out }
    } finally {
        try { if ($started -and -not $stopAttempted -and -not $p.HasExited) { Stop-OwnedTest $p } }
        finally { $p.Dispose() }
    }
}

function Get-TestCounts([string]$Text, [string[]]$Required) {
    $passed = 0; $failed = 0; $skipped = 0; $subtestsSkipped = 0
    $requiredPassed = @(); $requiredSkipped = @()
    foreach ($line in ($Text -split '\r?\n')) {
        if ($line -match '^--- (PASS|FAIL|SKIP): (Test[A-Za-z0-9_]+) \(') {
            switch ($Matches[1]) {
                'PASS' { $passed++; $requiredPassed += $Matches[2] }
                'FAIL' { $failed++ }
                'SKIP' { $skipped++ }
            }
        }
        # A passing parent with a skipped subtest is not requested coverage.
        if ($line -match '^\s*--- SKIP: (Test[A-Za-z0-9_]+)(?:/| \()') {
            $requiredSkipped += $Matches[1]
            if ($line -match '^\s*--- SKIP: Test[A-Za-z0-9_]+/') { $subtestsSkipped++ }
        }
    }
    $missing = @($Required | Where-Object { $_ -cnotin $requiredPassed -or $_ -cin $requiredSkipped })
    return @{ executed = $passed + $failed; passed = $passed; failed = $failed; skipped = $skipped
        subtests_skipped = $subtestsSkipped; coverage_failed = $missing.Count; complete = ($Text -match '(?m)^PASS\r?$') }
}

function Invoke-WindowsTests([hashtable]$Config) {
    $Config = $Config.Clone()
    $result = [ordered]@{ source_commit = 'invalid'; binary_version = 'invalid'; powershell_version = $PSVersionTable.PSVersion.ToString()
        provenance = 'caller supplied; hashes checked'; requested_tests = @(); artifacts = @(); executed = 0; passed = 0
        failed = 0; runner_failed = 0; skipped = 0; subtests_skipped = 0; count_scope = 'top-level tests'
        coverage_failed = 0; status = 'FAIL'; exit = 1 }
    try {
        if ([Environment]::OSVersion.Platform -ne [PlatformID]::Win32NT) { throw 'windows_required' }
        if ($Config.OptionsFile) {
            $options = Get-Item -LiteralPath $Config.OptionsFile -Force
            if ($options.PSIsContainer -or $options.Length -gt 32768 -or
                ($options.Attributes -band [IO.FileAttributes]::ReparsePoint)) { throw 'invalid_options_file' }
            $json = [IO.File]::ReadAllText($options.FullName) | ConvertFrom-Json
            if ($json -isnot [pscustomobject]) { throw 'invalid_options_file' }
            $allowed = @('TestBinary', 'ExpectedSha256', 'SourceCommit', 'BinaryVersion', 'LockDirectory',
                'LockOwner', 'TimeoutSec', 'RequireTest', 'TestEnvironment')
            foreach ($property in $json.PSObject.Properties) {
                if ($property.Name -cnotin $allowed) { throw 'invalid_options_field' }
                $Config[$property.Name] = $property.Value
            }
        }
        foreach ($key in @('TestBinary', 'ExpectedSha256', 'RequireTest')) { $Config[$key] = @($Config[$key]) }
        $Config.TimeoutSec = [int]$Config.TimeoutSec
        if ($Config.TestEnvironment -isnot [hashtable]) {
            $environment = @{}
            foreach ($property in $Config.TestEnvironment.PSObject.Properties) { $environment[$property.Name] = $property.Value }
            $Config.TestEnvironment = $environment
        }
        if ($Config.SourceCommit -isnot [string] -or $Config.BinaryVersion -isnot [string] -or
            $Config.SourceCommit -notmatch '\A[0-9a-f]{40}\z' -or
            $Config.BinaryVersion -notmatch '\A(?:v?[0-9][0-9A-Za-z.+_-]{0,79}|[0-9a-f]{7,40})\z') { throw 'invalid_provenance' }
        $result.source_commit = $Config.SourceCommit
        $result.binary_version = $Config.BinaryVersion
        if ($Config.TestBinary.Count -lt 1 -or $Config.TestBinary.Count -gt 16 -or
            $Config.ExpectedSha256.Count -ne $Config.TestBinary.Count -or
            $Config.TimeoutSec -lt 1 -or $Config.TimeoutSec -gt 600 -or $Config.RequireTest.Count -gt 32) { throw 'invalid_options' }
        foreach ($name in $Config.RequireTest) {
            if ($name -notmatch '\ATest[A-Za-z0-9_]{1,100}\z') { throw 'invalid_required_test' }
        }
        $result.requested_tests = $Config.RequireTest
        if ($Config.TestEnvironment.Count -gt 16) { throw 'invalid_test_environment' }
        foreach ($key in $Config.TestEnvironment.Keys) {
            if ($key.Length -gt 100 -or $key -notmatch '\AAGENTSMITH_TEST_[A-Z0-9_]+\z' -or -not $Config.RequireTest.Count) { throw 'invalid_test_environment' }
        }
        if (-not $Config.LockOwner -or $Config.LockOwner.Length -gt 64) { throw 'lock_required' }
        $lock = Get-Item -LiteralPath $Config.LockDirectory -Force
        $who = Get-Item -LiteralPath (Join-Path $lock.FullName 'who.txt') -Force
        if (-not $lock.PSIsContainer -or ($lock.Attributes -band [IO.FileAttributes]::ReparsePoint) -or
            ($who.Attributes -band [IO.FileAttributes]::ReparsePoint) -or $who.Length -gt 256 -or
            -not ([IO.File]::ReadAllText($who.FullName)).StartsWith($Config.LockOwner + ' ', [StringComparison]::Ordinal)) { throw 'lock_mismatch' }

        # Existing prerequisite-dependent tests. Leave these off even elevated.
        # RequireTest can request one, but supplies neither its fixture nor its
        # authority. Missing prerequisites or a skipped child then fail the run.
        $prerequisites = @('TestSCMBackupPrivilegesOnARealToken', 'TestSCMBackupOpenLeavesThePrivilegesDisabled',
            'TestSCMHomeRemovalLeavesAFileSealedByAdministrators', 'TestSCMHomeRemovalWithoutTheBackupPrivileges',
            'TestWindowsJobToken', 'TestWindowsJobObject')
        $found = @()
        for ($i = 0; $i -lt $Config.TestBinary.Count; $i++) {
            $entry = [ordered]@{ artifact = 'artifact-' + ($i + 1); sha256 = ''; inventory_command = ''; command = ''; status = 'FAIL'; native_exit = $null; elapsed_ms = 0 }
            $result.artifacts += $entry
            $file = Get-Item -LiteralPath $Config.TestBinary[$i] -Force
            if ($file.PSIsContainer -or $file.Length -gt 268435456 -or
                ($file.Attributes -band [IO.FileAttributes]::ReparsePoint) -or $file.Extension -ine '.exe') { throw 'invalid_artifact' }
            $entry.sha256 = (Get-FileHash -LiteralPath $file.FullName -Algorithm SHA256).Hash.ToLowerInvariant()
            if ($Config.ExpectedSha256[$i] -notmatch '\A[0-9a-fA-F]{64}\z' -or $entry.sha256 -ine $Config.ExpectedSha256[$i]) { throw 'hash_mismatch' }
            $entry.inventory_command = '[' + $entry.artifact + '] -test.list=^Test'
            $list = Invoke-BoundedTest $file.FullName '-test.list=^Test' ([Math]::Min(30, $Config.TimeoutSec)) @{}
            if ($list.exit -ne 0) { $entry.native_exit = $list.exit; $result.exit = $list.exit; throw 'inventory_failed' }
            $names = @($list.text -split '\r?\n' | Where-Object { $_ -match '\ATest[A-Za-z0-9_]+\z' })
            if (-not $names.Count) { throw 'no_tests' }
            $required = @($Config.RequireTest | Where-Object { $_ -cin $names })
            $found += $required
            $skip = @($prerequisites | Where-Object { $_ -cin $names -and $_ -cnotin $required })
            $args = '-test.run=^Test -test.v -test.timeout=' + $Config.TimeoutSec + 's'
            if ($skip.Count) { $args += ' -test.skip=^(' + ($skip -join '|') + ')$' }
            $entry.command = '[' + $entry.artifact + '] ' + $args
            $environment = @{}
            if ($required.Count) { $environment = $Config.TestEnvironment }
            $clock = [Diagnostics.Stopwatch]::StartNew()
            $run = Invoke-BoundedTest $file.FullName $args ($Config.TimeoutSec + 5) $environment
            $entry.elapsed_ms = [int]$clock.Elapsed.TotalMilliseconds
            $entry.native_exit = $run.exit
            $counts = Get-TestCounts $run.text $required
            foreach ($key in @('executed', 'passed', 'failed', 'skipped', 'subtests_skipped', 'coverage_failed')) { $result[$key] += $counts[$key] }
            $result.skipped += $skip.Count
            $complete = $counts.complete -and ($counts.executed + $counts.skipped -eq $names.Count - $skip.Count)
            if ($run.exit -ne 0 -or $counts.failed -or $counts.coverage_failed -or -not $complete) {
                if ($run.reason -eq 'timeout') { $result.exit = 124 }
                elseif ($run.exit -ne 0 -and $result.exit -ne 124) { $result.exit = $run.exit }
                $entry.reason = $(if ($run.reason) { $run.reason } else { 'tests_or_coverage_failed' })
                $result.runner_failed += [int]($run.exit -ne 0 -or -not $complete)
            } else { $entry.status = 'PASS' }
        }
        $result.coverage_failed += @($Config.RequireTest | Where-Object { $_ -cnotin $found }).Count
        if ($result.failed -eq 0 -and $result.runner_failed -eq 0 -and $result.coverage_failed -eq 0) {
            $result.exit = 0
            $result.status = $(if (-not $result.executed) { 'SKIP' } elseif ($result.skipped -or $result.subtests_skipped) { 'PASS_WITH_SKIPS' } else { 'PASS' })
        }
    } catch {
        # Never copy exception messages, native output, paths or skip reasons.
        $result.reason = 'runner_or_prerequisite_failed'
        $result.runner_failed++
    }
    if ($result.exit -ne 0) { $result.status = 'FAIL' }
    return $result
}

$config = @{}
foreach ($name in @('OptionsFile', 'TestBinary', 'ExpectedSha256', 'SourceCommit', 'BinaryVersion', 'LockDirectory', 'LockOwner',
        'TimeoutSec', 'RequireTest', 'TestEnvironment')) { $config[$name] = Get-Variable -Name $name -ValueOnly }
$result = Invoke-WindowsTests $config
try { $result.runner_sha256 = (Get-FileHash -LiteralPath $PSCommandPath -Algorithm SHA256).Hash.ToLowerInvariant() }
catch { $result.status = 'FAIL'; $result.exit = 1; $result.reason = 'runner_hash_failed' }
Write-Output 'BEGIN WINDOWS TEST RESULT (paths and native output omitted)'
$result | ConvertTo-Json -Depth 5
Write-Output 'END WINDOWS TEST RESULT'
exit $result.exit
