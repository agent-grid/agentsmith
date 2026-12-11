# Ordinary prebuilt Go tests on Windows PowerShell 5.1 or PowerShell 7.
# The caller holds the machine lock and supplies artifact provenance. No setup,
# elevation, service/account creation, or machine cleanup is performed here.
param(
    [string]$OptionsFile = '',
    [string[]]$TestBinary = @(),
    [string[]]$WorkingDirectory = @(),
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

function Initialize-TestNative {
    if ('AgentSmith.TestNative' -as [type]) { return }
    # Runtime P/Invoke declarations only: no compiler, assembly file or probe.
    $name = New-Object Reflection.AssemblyName 'AgentSmith.TestNative'
    if ($PSVersionTable.PSEdition -eq 'Desktop') {
        $assembly = [AppDomain]::CurrentDomain.DefineDynamicAssembly($name, [Reflection.Emit.AssemblyBuilderAccess]::Run)
    } else {
        $assembly = [Reflection.Emit.AssemblyBuilder]::DefineDynamicAssembly($name, [Reflection.Emit.AssemblyBuilderAccess]::Run)
    }
    $module = $assembly.DefineDynamicModule('Native')
    $type = $module.DefineType('AgentSmith.TestNative', [Reflection.TypeAttributes]'Public, Abstract, Sealed')
    $signatures = @(
        @{ name = 'CreateJobObjectW'; result = [IntPtr]; args = @([IntPtr], [string]) },
        @{ name = 'SetInformationJobObject'; result = [bool]; args = @([IntPtr], [int], [IntPtr], [uint32]) },
        @{ name = 'QueryInformationJobObject'; result = [bool]; args = @([IntPtr], [int], [IntPtr], [uint32], [IntPtr]) },
        @{ name = 'TerminateJobObject'; result = [bool]; args = @([IntPtr], [uint32]) },
        @{ name = 'CloseHandle'; result = [bool]; args = @([IntPtr]) },
        @{ name = 'InitializeProcThreadAttributeList'; result = [bool]; args = @([IntPtr], [int], [int], [IntPtr].MakeByRefType()) },
        @{ name = 'UpdateProcThreadAttribute'; result = [bool]; args = @([IntPtr], [uint32], [UIntPtr], [IntPtr], [UIntPtr], [IntPtr], [IntPtr]) },
        @{ name = 'DeleteProcThreadAttributeList'; result = [void]; args = @([IntPtr]) },
        @{ name = 'CreateProcessW'; result = [bool]; args = @([string], [Text.StringBuilder], [IntPtr], [IntPtr], [bool], [uint32], [IntPtr], [string], [IntPtr], [IntPtr]) },
        @{ name = 'WaitForSingleObject'; result = [uint32]; args = @([IntPtr], [uint32]) },
        @{ name = 'GetExitCodeProcess'; result = [bool]; args = @([IntPtr], [uint32].MakeByRefType()) }
    )
    foreach ($signature in $signatures) {
        $method = $type.DefinePInvokeMethod($signature.name, 'kernel32.dll', $signature.name,
            [Reflection.MethodAttributes]'Public, Static, PinvokeImpl', [Reflection.CallingConventions]::Standard,
            $signature.result, [Type[]]$signature.args, [Runtime.InteropServices.CallingConvention]::Winapi,
            [Runtime.InteropServices.CharSet]::Unicode)
        $method.SetImplementationFlags($method.GetMethodImplementationFlags() -bor [Reflection.MethodImplAttributes]::PreserveSig)
    }
    $null = $type.CreateType()
}

function New-TestBuffer([int]$Size) {
    $pointer = [Runtime.InteropServices.Marshal]::AllocHGlobal($Size)
    [Runtime.InteropServices.Marshal]::Copy([byte[]](New-Object byte[] $Size), 0, $pointer, $Size)
    return $pointer
}

function Start-OwnedTest([Diagnostics.ProcessStartInfo]$Info) {
    Initialize-TestNative
    $job = [IntPtr]::Zero; $root = [IntPtr]::Zero; $attributes = [IntPtr]::Zero
    $buffers = @(); $pipes = @(); $environment = [IntPtr]::Zero
    $initialized = $false; $success = $false
    $ptr = [IntPtr]::Size
    try {
        $job = [AgentSmith.TestNative]::CreateJobObjectW([IntPtr]::Zero, $null)
        if ($job -eq [IntPtr]::Zero) { throw 'job_create_failed' }
        # JOBOBJECT_EXTENDED_LIMIT_INFORMATION: LimitFlags follows two int64s.
        $limitSize = $(if ($ptr -eq 8) { 144 } else { 112 })
        $limits = New-TestBuffer $limitSize; $buffers += $limits
        [Runtime.InteropServices.Marshal]::WriteInt32($limits, 16, 0x2000) # KILL_ON_JOB_CLOSE, no breakaway
        if (-not [AgentSmith.TestNative]::SetInformationJobObject($job, 9, $limits, $limitSize)) { throw 'job_limit_failed' }
        foreach ($direction in @([IO.Pipes.PipeDirection]::In, [IO.Pipes.PipeDirection]::In, [IO.Pipes.PipeDirection]::Out)) {
            $pipes += New-Object IO.Pipes.AnonymousPipeServerStream($direction, [IO.HandleInheritability]::Inheritable)
        }
        $handles = New-TestBuffer (3 * $ptr); $buffers += $handles
        foreach ($i in 0..2) { [Runtime.InteropServices.Marshal]::WriteIntPtr($handles, $i * $ptr, $pipes[$i].ClientSafePipeHandle.DangerousGetHandle()) }
        $jobs = New-TestBuffer $ptr; $buffers += $jobs
        [Runtime.InteropServices.Marshal]::WriteIntPtr($jobs, $job)
        $bytes = [IntPtr]::Zero
        $null = [AgentSmith.TestNative]::InitializeProcThreadAttributeList([IntPtr]::Zero, 2, 0, [ref]$bytes)
        if ($bytes.ToInt64() -le 0) { throw 'attribute_size_failed' }
        $attributes = New-TestBuffer ($bytes.ToInt32())
        if (-not [AgentSmith.TestNative]::InitializeProcThreadAttributeList($attributes, 2, 0, [ref]$bytes)) { throw 'attribute_init_failed' }
        $initialized = $true
        # Windows 10+ atomically assigns the new process to this job. It cannot
        # spawn a child before ownership is established, even if it exits fast.
        if (-not [AgentSmith.TestNative]::UpdateProcThreadAttribute($attributes, 0, ([UIntPtr]::new([uint32]0x2000d)), $jobs, ([UIntPtr]::new([uint32]$ptr)), [IntPtr]::Zero, [IntPtr]::Zero) -or
            -not [AgentSmith.TestNative]::UpdateProcThreadAttribute($attributes, 0, ([UIntPtr]::new([uint32]0x20002)), $handles, ([UIntPtr]::new([uint32](3 * $ptr))), [IntPtr]::Zero, [IntPtr]::Zero)) { throw 'attribute_update_failed' }
        $startupSize = $(if ($ptr -eq 8) { 104 } else { 68 })
        $startup = New-TestBuffer ($startupSize + $ptr); $buffers += $startup
        [Runtime.InteropServices.Marshal]::WriteInt32($startup, 0, $startupSize + $ptr)
        [Runtime.InteropServices.Marshal]::WriteInt32($startup, $(if ($ptr -eq 8) { 60 } else { 44 }), 0x100)
        $stdio = $(if ($ptr -eq 8) { 80 } else { 56 })
        foreach ($i in 0..2) {
            $pipeIndex = @(2, 0, 1)[$i]
            [Runtime.InteropServices.Marshal]::WriteIntPtr($startup, $stdio + $i * $ptr, $pipes[$pipeIndex].ClientSafePipeHandle.DangerousGetHandle())
        }
        [Runtime.InteropServices.Marshal]::WriteIntPtr($startup, $startupSize, $attributes)
        $processInfo = New-TestBuffer (2 * $ptr + 8); $buffers += $processInfo
        $entries = New-Object 'Collections.Generic.List[string]'
        foreach ($key in $Info.EnvironmentVariables.Keys) { $entries.Add($key + '=' + $Info.EnvironmentVariables[$key]) }
        $entries.Sort([StringComparer]::OrdinalIgnoreCase)
        $environment = [Runtime.InteropServices.Marshal]::StringToHGlobalUni(($entries -join [char]0) + [char]0 + [char]0)
        $command = New-Object Text.StringBuilder ('"' + $Info.FileName + '" ' + $Info.Arguments)
        # EXTENDED_STARTUPINFO_PRESENT | CREATE_UNICODE_ENVIRONMENT | CREATE_NO_WINDOW
        if (-not [AgentSmith.TestNative]::CreateProcessW($Info.FileName, $command, [IntPtr]::Zero, [IntPtr]::Zero,
                $true, 0x8080400, $environment, $Info.WorkingDirectory, $startup, $processInfo)) { throw 'process_start_failed' }
        $root = [Runtime.InteropServices.Marshal]::ReadIntPtr($processInfo)
        $null = [AgentSmith.TestNative]::CloseHandle([Runtime.InteropServices.Marshal]::ReadIntPtr($processInfo, $ptr))
        foreach ($pipe in $pipes) { $pipe.DisposeLocalCopyOfClientHandle() }
        $pipes[2].Dispose() # stdin EOF; only the three explicit stdio handles were inherited
        $child = @{ job = $job; root = $root; stopped = $false
            output = New-Object IO.StreamReader($pipes[0], [Text.Encoding]::UTF8)
            error = New-Object IO.StreamReader($pipes[1], [Text.Encoding]::UTF8) }
        $success = $true
        return $child
    } finally {
        if ($initialized) { [AgentSmith.TestNative]::DeleteProcThreadAttributeList($attributes) }
        if ($attributes -ne [IntPtr]::Zero) { [Runtime.InteropServices.Marshal]::FreeHGlobal($attributes) }
        foreach ($buffer in $buffers) { [Runtime.InteropServices.Marshal]::FreeHGlobal($buffer) }
        if ($environment -ne [IntPtr]::Zero) { [Runtime.InteropServices.Marshal]::FreeHGlobal($environment) }
        if (-not $success) {
            if ($job -ne [IntPtr]::Zero) { $null = [AgentSmith.TestNative]::TerminateJobObject($job, 1); $null = [AgentSmith.TestNative]::CloseHandle($job) }
            if ($root -ne [IntPtr]::Zero) { $null = [AgentSmith.TestNative]::CloseHandle($root) }
            foreach ($pipe in $pipes) { $pipe.DisposeLocalCopyOfClientHandle(); $pipe.Dispose() }
        }
    }
}

function Test-RootExited($Child) {
    $state = [AgentSmith.TestNative]::WaitForSingleObject($Child.root, 0)
    if ($state -eq 0) { return $true }
    if ($state -eq 258) { return $false }
    throw 'process_wait_failed'
}

function Get-RootExit($Child) {
    $code = [uint32]0
    if (-not [AgentSmith.TestNative]::GetExitCodeProcess($Child.root, [ref]$code)) { throw 'process_exit_failed' }
    return [BitConverter]::ToInt32([BitConverter]::GetBytes($code), 0)
}

function Stop-OwnedTest($Child) {
    if ($Child.stopped) { return }
    $Child.stopped = $true
    if (-not [AgentSmith.TestNative]::TerminateJobObject($Child.job, 124)) { throw 'test_cleanup_failed' }
    $accounting = New-TestBuffer 48
    $clock = [Diagnostics.Stopwatch]::StartNew()
    try {
        do {
            if (-not [AgentSmith.TestNative]::QueryInformationJobObject($Child.job, 1, $accounting, 48, [IntPtr]::Zero)) { throw 'job_query_failed' }
            if ([Runtime.InteropServices.Marshal]::ReadInt32($accounting, 40) -eq 0) { return }
            if ($clock.Elapsed.TotalSeconds -ge 5) { throw 'test_cleanup_failed' }
            Start-Sleep -Milliseconds 10
        } while ($true)
    } finally { [Runtime.InteropServices.Marshal]::FreeHGlobal($accounting) }
}

function Invoke-BoundedTest([string]$File, [string]$Arguments, [int]$Seconds, [hashtable]$Environment, [string]$Directory) {
    $info = New-Object Diagnostics.ProcessStartInfo
    $info.FileName = $File
    $info.Arguments = $Arguments
    $info.WorkingDirectory = $Directory
    # Inherited probe switches must never opt an ordinary run into prerequisites.
    foreach ($key in @($info.EnvironmentVariables.Keys)) {
        if ($key -like 'AGENTSMITH_TEST_*') { $info.EnvironmentVariables.Remove($key) }
    }
    foreach ($key in $Environment.Keys) { $info.EnvironmentVariables[$key] = $Environment[$key] }
    $streams = @()
    $child = $null
    $clock = [Diagnostics.Stopwatch]::StartNew()
    try {
        $child = Start-OwnedTest $info
        foreach ($reader in @($child.output, $child.error)) {
            $buffer = New-Object char[] 4096
            $streams += @{ reader = $reader; buffer = $buffer; text = New-Object Text.StringBuilder
                task = $reader.ReadAsync($buffer, 0, $buffer.Length); done = $false }
        }
        while (-not (Test-RootExited $child) -or @($streams | Where-Object { -not $_.done }).Count) {
            if ($clock.Elapsed.TotalSeconds -ge $Seconds) {
                Stop-OwnedTest $child
                return @{ exit = 124; native_exit = Get-RootExit $child; reason = 'timeout'; text = '' }
            }
            $progress = $false
            foreach ($stream in $streams) {
                if ($stream.done -or -not $stream.task.IsCompleted) { continue }
                $progress = $true
                $n = $stream.task.GetAwaiter().GetResult()
                if ($n -eq 0) { $stream.done = $true; continue }
                if ($stream.text.Length + $n -gt 1048576) {
                    Stop-OwnedTest $child
                    return @{ exit = 1; native_exit = Get-RootExit $child; reason = 'output_limit'; text = '' }
                }
                $null = $stream.text.Append($stream.buffer, 0, $n)
                $stream.task = $stream.reader.ReadAsync($stream.buffer, 0, $stream.buffer.Length)
            }
            if (-not $progress) { Start-Sleep -Milliseconds 10 }
        }
        $out = $streams[0].text.ToString()
        $alarm = ($out -match '(?m)^panic: test timed out after ' -or
            $streams[1].text.ToString() -match '(?m)^panic: test timed out after ')
        return @{ exit = Get-RootExit $child; native_exit = Get-RootExit $child; reason = $(if ($alarm) { 'timeout' } else { '' }); text = $out }
    } finally {
        if ($child) {
            try { Stop-OwnedTest $child }
            finally {
                $child.output.Dispose(); $child.error.Dispose()
                $null = [AgentSmith.TestNative]::CloseHandle($child.root)
                $null = [AgentSmith.TestNative]::CloseHandle($child.job)
            }
        }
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
        subtests_skipped = $subtestsSkipped; coverage_failed = $missing.Count; complete = ($Text -match '(?m)^(PASS|FAIL)\r?$') }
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
            $allowed = @('TestBinary', 'WorkingDirectory', 'ExpectedSha256', 'SourceCommit', 'BinaryVersion', 'LockDirectory',
                'LockOwner', 'TimeoutSec', 'RequireTest', 'TestEnvironment')
            foreach ($property in $json.PSObject.Properties) {
                if ($property.Name -cnotin $allowed) { throw 'invalid_options_field' }
                $Config[$property.Name] = $property.Value
            }
        }
        foreach ($key in @('TestBinary', 'WorkingDirectory', 'ExpectedSha256', 'RequireTest')) { $Config[$key] = @($Config[$key]) }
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
            $Config.WorkingDirectory.Count -ne $Config.TestBinary.Count -or
            $Config.TimeoutSec -lt 1 -or $Config.TimeoutSec -gt 600 -or $Config.RequireTest.Count -gt 32) { throw 'invalid_options' }
        foreach ($name in $Config.RequireTest) {
            if ($name -notmatch '\ATest[A-Za-z0-9_]{1,100}\z') { throw 'invalid_required_test' }
        }
        $result.requested_tests = $Config.RequireTest
        if ($Config.TestEnvironment.Count -gt 16) { throw 'invalid_test_environment' }
        foreach ($key in $Config.TestEnvironment.Keys) {
            if ($key.Length -gt 100 -or $key -notmatch '\AAGENTSMITH_TEST_[A-Z0-9_]+\z' -or -not $Config.RequireTest.Count -or
                $Config.TestEnvironment[$key] -isnot [string] -or $Config.TestEnvironment[$key].Contains([string][char]0)) { throw 'invalid_test_environment' }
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
            $entry = [ordered]@{ artifact = 'artifact-' + ($i + 1); working_directory = '[context-' + ($i + 1) + ']'; sha256 = ''; inventory_command = ''; command = ''; status = 'FAIL'; native_exit = $null; elapsed_ms = 0 }
            $result.artifacts += $entry
            $file = Get-Item -LiteralPath $Config.TestBinary[$i] -Force
            if ($file.PSIsContainer -or $file.Length -gt 268435456 -or
                ($file.Attributes -band [IO.FileAttributes]::ReparsePoint) -or $file.Extension -ine '.exe') { throw 'invalid_artifact' }
            $entry.sha256 = (Get-FileHash -LiteralPath $file.FullName -Algorithm SHA256).Hash.ToLowerInvariant()
            if ($Config.ExpectedSha256[$i] -notmatch '\A[0-9a-fA-F]{64}\z' -or $entry.sha256 -ine $Config.ExpectedSha256[$i]) { throw 'hash_mismatch' }
            $directory = Get-Item -LiteralPath $Config.WorkingDirectory[$i] -Force
            if (-not $directory.PSIsContainer -or ($directory.Attributes -band [IO.FileAttributes]::ReparsePoint)) { throw 'invalid_context' }
            $entry.inventory_command = '[' + $entry.artifact + '] -test.list=^Test'
            $list = Invoke-BoundedTest $file.FullName '-test.list=^Test' ([Math]::Min(30, $Config.TimeoutSec)) @{} $directory.FullName
            if ($list.exit -ne 0) {
                $entry.native_exit = $(if ($list.ContainsKey('native_exit')) { $list.native_exit } else { $list.exit })
                $result.exit = $list.exit
                throw 'inventory_failed'
            }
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
            $run = Invoke-BoundedTest $file.FullName $args ($Config.TimeoutSec + 5) $environment $directory.FullName
            $entry.elapsed_ms = [int]$clock.Elapsed.TotalMilliseconds
            $entry.native_exit = $(if ($run.ContainsKey('native_exit')) { $run.native_exit } else { $run.exit })
            $counts = Get-TestCounts $run.text $required
            foreach ($key in @('executed', 'passed', 'failed', 'skipped', 'subtests_skipped', 'coverage_failed')) { $result[$key] += $counts[$key] }
            $result.skipped += $skip.Count
            $complete = $counts.complete -and ($counts.executed + $counts.skipped -eq $names.Count - $skip.Count)
            if ($run.exit -ne 0 -or $counts.failed -or $counts.coverage_failed -or -not $complete) {
                if ($run.reason -eq 'timeout') { $result.exit = 124 }
                elseif ($run.exit -ne 0 -and $result.exit -ne 124) { $result.exit = $run.exit }
                $entry.reason = $(if ($run.reason) { $run.reason } else { 'tests_or_coverage_failed' })
                $result.runner_failed += [int](-not $complete -or ($run.exit -ne 0 -and $counts.failed -eq 0))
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
foreach ($name in @('OptionsFile', 'TestBinary', 'WorkingDirectory', 'ExpectedSha256', 'SourceCommit', 'BinaryVersion', 'LockDirectory', 'LockOwner',
        'TimeoutSec', 'RequireTest', 'TestEnvironment')) { $config[$name] = Get-Variable -Name $name -ValueOnly }
$result = Invoke-WindowsTests $config
try { $result.runner_sha256 = (Get-FileHash -LiteralPath $PSCommandPath -Algorithm SHA256).Hash.ToLowerInvariant() }
catch { $result.status = 'FAIL'; $result.exit = 1; $result.reason = 'runner_hash_failed' }
Write-Output 'BEGIN WINDOWS TEST RESULT (paths and native output omitted)'
$result | ConvertTo-Json -Depth 5
Write-Output 'END WINDOWS TEST RESULT'
exit $result.exit
