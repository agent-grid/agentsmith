# Run with Windows PowerShell 5.1 and with PowerShell 7 (make install-test-windows).
# Extract functions without executing the installer. Needs no elevation; the only
# files it creates are in a directory of its own under the temp folder, removed again.
$ErrorActionPreference = 'Stop'
$source = [IO.File]::ReadAllText((Join-Path $PSScriptRoot 'install.ps1'))
$parseErrors = $null
$ast = [Management.Automation.Language.Parser]::ParseInput($source, [ref]$null, [ref]$parseErrors)
if ($parseErrors.Count) { throw 'installer syntax errors' }
if (($source -split '\r?\n')[2] -cne '# agentsmith-installer-level: 3') { throw 'missing level 3 marker' }
foreach ($name in @('Fail-Usage', 'Get-InstallerSettings', 'Test-TokenPromptAvailable', 'Read-JoinToken',
        'Assert-ProtectedInstallPath', 'New-ProtectedStage', 'Get-ExistingInstallPlan', 'Get-JoinCodeRefusal',
        'Remove-PlacedInstall')) {
    $node = $ast.Find({ param($n) $n -is [Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq $name }, $true)
    . ([scriptblock]::Create($node.Extent.Text))
}
$savedBase = $env:AGENTSMITH_BASE_URL
$savedToken = $env:AGENTSMITH_JOIN_TOKEN
$savedNonInteractive = $env:AGENTSMITH_NONINTERACTIVE
$script:checks = 0
function Assert($condition, $message) {
    if (-not $condition) { throw $message }
    $script:checks++
}
function Settings([string]$line) { Get-InstallerSettings ("#requires -Version 5.1`n$line`n") }
function Reject([string]$line) {
    $rejected = $false
    try { $null = Settings $line } catch {
        if ($_.FullyQualifiedErrorId -ne 'AgentSmithInstallerUsage') { throw }
        $rejected = $true
    }
    Assert $rejected 'unsafe preset accepted'
}
try {
    $env:AGENTSMITH_NONINTERACTIVE = $null
    $env:AGENTSMITH_BASE_URL = 'https://example.com/dl'
    $env:AGENTSMITH_JOIN_TOKEN = $null
    $JoinTokenFile = $null
    $AllowHttp = $false
    $full = "# AGENTSMITH_BASE_URL='https://example.com/dl'; as_preset_join='https://example.com'; as_preset_token='asc_testtesttesttest'"
    # Exercise the dashboard's in-memory invocation with the whole installer.
    # Replace only the execution tail: all source capture and function definitions
    # remain intact, but Install-Agent can never run in this regression.
    $normalized = $source.Replace("`r`n", "`n")
    $executionTail = '$result = Install-Agent' + "`n" +
        'if ($fromFile) { exit $result }' + "`n" +
        '$global:LASTEXITCODE = $result' + "`n"
    Assert ($normalized.EndsWith($executionTail)) 'installer execution tail changed; refusing full-source invocation'
    $assertionTail = @'
Assert ($scriptSource -ceq $body) 'in-memory invocation lost the full downloaded source'
Assert (($scriptSource -split '\r?\n')[1] -ceq $full) 'in-memory source lost the preset line'
Assert (-not $fromFile) 'scriptblock invocation classified as a file'
$capturedSettings = Get-InstallerSettings $scriptSource
Assert ($capturedSettings.Token -ceq 'asc_testtesttesttest') 'captured source presets did not parse'
'@
    $servedLines = $normalized.Substring(0, $normalized.Length - $executionTail.Length) -split "`n", 3
    $servedLines[1] = $full
    $instrumented = ($servedLines -join "`n") + $assertionTail.Replace("`r`n", "`n") + "`n"
    foreach ($newline in @("`n", "`r`n")) {
        $body = $instrumented.Replace("`n", $newline)
        & ([scriptblock]::Create($body))
    }
    # PowerShell writes a script that names certain APIs to its event log, with
    # everything in it. The served installer, whose line 2 holds the code, must
    # not be one of them. A code of this run's own tells its events from older ones.
    do {
        $logCode = 'asc_' + -join (1..16 | ForEach-Object { 'abcdefghijklmnopqrstuvwxyz234567'[(Get-Random -Maximum 32)] })
    } while ($logCode -match 'emit')
    $served = ($servedLines -join "`n").Replace('asc_testtesttesttest', $logCode)
    Assert ($served.Contains("as_preset_token='$logCode'")) 'the log check lost its code'
    & ([scriptblock]::Create($served))
    $logName = if ($PSVersionTable.PSEdition -eq 'Core') { 'PowerShellCore/Operational' } else { 'Microsoft-Windows-PowerShell/Operational' }
    $logged = $null
    try {
        Start-Sleep -Milliseconds 800
        $logged = @(Get-WinEvent -LogName $logName -FilterXPath '*[System[EventID=4104]]' -MaxEvents 300 -ErrorAction Stop |
            Where-Object { $_.Message.Contains($logCode) }).Count
    } catch {
        Write-Output "note: the $logName event log cannot be read here; the installer's event-log check was skipped"
    }
    if ($null -ne $logged) { Assert ($logged -eq 0) 'PowerShell wrote the served installer, with its join code, to the event log' }
    $settings = Settings $full
    Assert ($settings.Token -ceq 'asc_testtesttesttest' -and $settings.Origin -ceq 'https://example.com') 'HTTPS presets lost'
    $http = "# AGENTSMITH_BASE_URL='http://example.com/dl'; as_preset_join='http://example.com'; as_preset_allow_http=1; as_preset_token='asc_testtesttesttest'"
    Assert ((Settings $http).AllowHttp) 'HTTP approval lost'
    Assert ((Settings '# @@BASE_URL@@').Origin -ceq 'https://example.com') 'raw environment base lost'
    Assert ((Settings "# AGENTSMITH_BASE_URL='https://example.com/dl'").Origin -ceq 'https://example.com') 'base-only preset lost'
    foreach ($bad in @(
        ($full + '; Write-Output unsafe'),
        $full.Replace('asc_testtesttesttest', 'asc_TEST''TOKEN'),
        $full.Replace("join='https://example.com'", "join='https://other.example.com'"),
        $full.Replace("join='https://example.com'", "join='https://example.com/path'"),
        $full.Replace('/dl', '/other'),
        $full.Replace('/dl', '/dl?query'),
        $full.Replace('/dl', '/dl#fragment'),
        $full.Replace('https://example.com/dl', 'https://user@example.com/dl'),
        $full.Replace('asc_testtesttesttest', 'asj_TESTTOKEN'),
        $full.Replace('; as_preset_token', '; unknown=1; as_preset_token'),
        $http.Replace('; as_preset_allow_http=1', ''),
        $http.Replace('allow_http=1', 'allow_http=0'),
        '# malformed preset',
        "# AGENTSMITH_BASE_URL='https://example.com/./dl'",
        "# AGENTSMITH_BASE_URL='https://example.com//dl'",
        "# AGENTSMITH_BASE_URL='https://example.com/x/../dl'",
        "# AGENTSMITH_BASE_URL='https://example.com/DL'",
        $full.Replace("join='https://example.com'", "join='https://EXAMPLE.com'")
    )) { Reject $bad }
    # The origin is the dashboard's own spelling of public_url. [Uri] would
    # lower-case the first, drop the port of the second and third, and on .NET
    # Framework expand the IPv6 literals; each of these is a valid public_url.
    foreach ($public in @('https://Dash.Example.com', 'https://example.com:443', 'http://example.com:80',
            'http://[fd00:0:0:1::1]:7878', 'http://[2001:db8::1]:7878', 'https://[::1]:8443')) {
        $allow = if ($public.StartsWith('http://')) { '; as_preset_allow_http=1' } else { '' }
        $preset = "# AGENTSMITH_BASE_URL='$public/dl'; as_preset_join='$public'$allow; as_preset_token='asc_testtesttesttest'"
        $parsed = Settings $preset
        Assert ($parsed.Origin -ceq $public -and $parsed.Token -ceq 'asc_testtesttesttest') "join link refused for $public"
        # The full command's script carries the base URL alone; plain HTTP then needs -AllowHttp.
        $AllowHttp = [bool]$allow
        Assert ((Settings "# AGENTSMITH_BASE_URL='$public/dl'").Origin -ceq $public) "origin rewritten for $public"
        $AllowHttp = $false
    }
    $AllowHttp = $true
    Reject $full
    $AllowHttp = $false
    $JoinTokenFile = 'private-token-file'
    Reject $full
    $JoinTokenFile = $null
    $env:AGENTSMITH_JOIN_TOKEN = 'asj_TESTTOKEN'
    Reject $full
    $env:AGENTSMITH_JOIN_TOKEN = $null

    Assert (Test-TokenPromptAvailable -UserInteractive $true -InputRedirected $false -HostArguments @('powershell.exe')) 'interactive console refused'
    Assert (-not (Test-TokenPromptAvailable -UserInteractive $true -InputRedirected $true -HostArguments @())) 'redirected stdin accepted'
    Assert (-not (Test-TokenPromptAvailable -UserInteractive $false -InputRedirected $false -HostArguments @())) 'unattended environment accepted'
    foreach ($flag in @('-NonInteractive', '-noni')) {
        Assert (-not (Test-TokenPromptAvailable -UserInteractive $true -InputRedirected $false -HostArguments @('powershell.exe', $flag))) 'noninteractive host accepted'
    }
    # Model host availability without depending on the test runner's console.
    function Test-TokenPromptAvailable { return $script:promptAvailable }
    $script:promptAvailable = $true
    $NonInteractive = $false
    function Read-Host { param($Prompt, [switch]$AsSecureString)
        Assert ([bool]$AsSecureString) 'token prompt echoed input'
        $script:promptCount++
        if ($script:hostError) { throw [System.Management.Automation.PSInvalidOperationException]::new('test host cannot read input') }
        ConvertTo-SecureString $script:promptValue -AsPlainText -Force
    }
    $script:promptCount = 0
    $script:promptValue = 'asj_TESTTOKEN'
    foreach ($mode in @('switch', 'missing-terminal', 'console-error')) {
        $NonInteractive = $mode -eq 'switch'
        $script:promptAvailable = $false
        if ($mode -eq 'console-error') {
            function Test-TokenPromptAvailable { throw 'no console' }
        }
        $rejected = $false
        try { $null = Read-JoinToken } catch {
            if ($_.FullyQualifiedErrorId -ne 'AgentSmithInstallerUsage') { throw }
            $rejected = $true
        }
        Assert ($rejected -and $promptCount -eq 0) 'unattended token request called Read-Host'
    }
    function Test-TokenPromptAvailable { return $script:promptAvailable }
    $script:promptAvailable = $true
    $NonInteractive = $false
    foreach ($value in @('1', 'true', 'false', ' ', '00')) {
        $env:AGENTSMITH_NONINTERACTIVE = $value
        $rejected = $false
        try { $null = Read-JoinToken } catch {
            if ($_.FullyQualifiedErrorId -ne 'AgentSmithInstallerUsage') { throw }
            $rejected = $true
        }
        Assert ($rejected -and $promptCount -eq 0) 'environment noninteractive flag called Read-Host'
    }
    $env:AGENTSMITH_NONINTERACTIVE = '0'
    Assert ((Read-JoinToken) -ceq $promptValue) 'secure prompt token lost'
    $env:AGENTSMITH_NONINTERACTIVE = $null
    $script:promptValue = ' '
    $emptyRejected = $false
    try { $null = Read-JoinToken } catch { $emptyRejected = $true }
    Assert $emptyRejected 'blank prompt accepted'

    # The protected staging directory, for real, on this edition's .NET: PowerShell 7
    # has no Directory.CreateDirectory(path, security). The current user stands in for
    # Administrators, so this needs no elevation and touches only its own temp folder.
    $me = [Security.Principal.WindowsIdentity]::GetCurrent().User
    $admins = $me
    $system = [Security.Principal.SecurityIdentifier]::new('S-1-5-18')
    $authenticated = [Security.Principal.SecurityIdentifier]::new('S-1-5-11')
    $trustedOwners = @($me.Value, $system.Value)
    $stageTest = Join-Path ([IO.Path]::GetTempPath()) ('agentsmith-install-test-' + [Guid]::NewGuid().ToString('N'))
    try {
        New-ProtectedStage $stageTest
        Assert ([IO.Directory]::Exists($stageTest)) 'protected stage not created'
        $stageAcl = Get-Acl -LiteralPath $stageTest
        Assert ($stageAcl.AreAccessRulesProtected) 'protected stage inherits access rules'
        Assert ($stageAcl.GetOwner([Security.Principal.SecurityIdentifier]).Value -ceq $me.Value) 'protected stage owner changed'
        $inherited = @($stageAcl.GetAccessRules($true, $true, [Security.Principal.SecurityIdentifier]) | Where-Object { $_.IsInherited })
        Assert ($inherited.Count -eq 0) 'protected stage has inherited entries'
        # A staged file, with the owner step the installer performs on the executable.
        $stagedFile = Join-Path $stageTest 'agentsmith.exe'
        [IO.File]::WriteAllText($stagedFile, 'not an executable')
        $fileAcl = Get-Acl -LiteralPath $stagedFile
        $fileAcl.SetOwner($admins)
        Set-Acl -LiteralPath $stagedFile -AclObject $fileAcl
        Assert-ProtectedInstallPath $stagedFile
        $script:checks++
        # A directory another account can write is refused.
        $null = & icacls.exe $stageTest /grant '*S-1-5-32-545:(OI)(CI)M'
        if ($LASTEXITCODE -ne 0) { throw 'icacls could not loosen the test directory' }
        $refused = $false
        try { Assert-ProtectedInstallPath $stageTest } catch { $refused = $true }
        Assert $refused 'a stage writable by another account was accepted'
        # An owner outside the trusted set is refused as well.
        $trustedOwners = @($system.Value)
        $refused = $false
        try { Assert-ProtectedInstallPath $stagedFile } catch { $refused = $true }
        Assert $refused 'a file owned by an untrusted account was accepted'
        $trustedOwners = @($me.Value, $system.Value)
    } finally {
        if ([IO.Directory]::Exists($stageTest)) { [IO.Directory]::Delete($stageTest, $true) }
    }

    # Install-Agent with the platform checks cut out: the elevation check and the
    # well-known SIDs (the test's stand-ins above remain in scope), and Program
    # Files and the machine directory, which become $testProgramFiles and
    # $testMachine. Calls of the installed executable become Invoke-TestAgent.
    $node = $ast.Find({ param($n) $n -is [Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq 'Install-Agent' }, $true)
    $flow = $node.Extent.Text
    $start = $flow.IndexOf('        $admins =')
    $end = $flow.IndexOf('        $settings =')
    $flow = $flow.Remove($start, $end - $start)
    $start = $flow.IndexOf('        $programFiles =')
    $end = $flow.IndexOf('        $install =')
    $flow = $flow.Remove($start, $end - $start).Insert($start, "        `$programFiles = `$testProgramFiles`n        `$machine = `$testMachine`n")
    $flow = $flow.Replace('& $executable', 'Invoke-TestAgent')
    . ([scriptblock]::Create($flow))

    # A first install for real, short of the service: the installer's own download,
    # checksum, ACL and placement code against a loopback server, into a temp
    # folder. Only enrollment is replaced, so nothing is executed or registered.
    $node = $ast.Find({ param($n) $n -is [Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq 'Get-DistFile' }, $true)
    . ([scriptblock]::Create($node.Extent.Text))
    $arch = switch (@(Get-CimInstance -ClassName Win32_Processor)[0].Architecture) { 9 { 'amd64' } 12 { 'arm64' } }
    $asset = "agentsmith-windows-$arch.exe"
    $payload = [Text.Encoding]::ASCII.GetBytes('not an executable: install_test.ps1 payload')
    $sha = [BitConverter]::ToString([Security.Cryptography.SHA256]::Create().ComputeHash($payload)).Replace('-', '').ToLower()
    $files = [hashtable]::Synchronized(@{})
    $listener = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, 0)
    $listener.Start()
    $server = [powershell]::Create()
    $null = $server.AddScript({
        param($listener, $files)
        while ($true) {
            try { $client = $listener.AcceptTcpClient() } catch { break }
            try {
                $stream = $client.GetStream()
                $reader = [IO.StreamReader]::new($stream, [Text.Encoding]::ASCII)
                $request = $reader.ReadLine()
                while ($reader.ReadLine()) { }
                # An entry is the body, or @{ Status; Location; Declared; Body } for a
                # redirect or a Content-Length that differs from what is sent.
                $entry = $files[($request -split ' ')[1]]
                $status = '200 OK'
                $extra = ''
                $body = $entry
                $declared = $null
                if ($entry -is [hashtable]) {
                    $body = $entry.Body
                    if ($entry.Status) { $status = $entry.Status }
                    if ($entry.Location) { $extra = "Location: $($entry.Location)`r`n" }
                    $declared = $entry.Declared
                }
                if ($null -eq $body) { $status = '404 Not Found'; $body = [byte[]]@() }
                if ($null -eq $declared) { $declared = $body.Length }
                $head = [Text.Encoding]::ASCII.GetBytes("HTTP/1.1 $status`r`n${extra}Content-Length: $declared`r`nConnection: close`r`n`r`n")
                $stream.Write($head, 0, $head.Length)
                $stream.Write($body, 0, $body.Length)
                $stream.Flush()
            } catch { } finally { $client.Close() }
        }
    }).AddArgument($listener).AddArgument($files)
    $null = $server.BeginInvoke()
    $testProgramFiles = Join-Path ([IO.Path]::GetTempPath()) ('agentsmith-install-test-' + [Guid]::NewGuid().ToString('N'))
    $installed = Join-Path $testProgramFiles 'agentsmith'
    $testMachine = $testProgramFiles + '-machine'
    $public = "http://127.0.0.1:$($listener.LocalEndpoint.Port)"
    try {
        New-ProtectedStage $testProgramFiles
        function Get-Service { }
        function Invoke-Enrollment {
            param($Executable, $Action, $Origin, $Token)
            $script:enrolled = @{ Executable = $Executable; Action = $Action; Origin = $Origin; Token = $Token }
            return 0
        }
        $scriptSource = "#requires -Version 5.1`n# AGENTSMITH_BASE_URL='$public/dl'; as_preset_join='$public'; as_preset_allow_http=1; as_preset_token='asc_testtesttesttest'`n"
        $leftovers = { @(Get-ChildItem -LiteralPath $testProgramFiles -Force | Where-Object { $_.Name -ne 'agentsmith' }).Count }
        $good = @{ '/dl/checksums.txt' = [Text.Encoding]::ASCII.GetBytes("$sha  $asset`n"); "/dl/$asset" = $payload }

        # A join code the dashboard no longer accepts (expired, used or revoked: its
        # join link answers 404) stops a first install before anything is created,
        # with the line the short command prints (#366).
        $joinLink = '/join/testtesttesttest.ps1'
        $usable = [Text.Encoding]::ASCII.GetBytes('# install.ps1')
        $gone = 'agentsmith: the join link was not served as a complete HTTP 200 response (HTTP 404): it may have expired, been used or been revoked'
        $files.Clear()
        foreach ($key in $good.Keys) { $files[$key] = $good[$key] }
        $script:enrolled = $null
        Assert ((Get-JoinCodeRefusal $public 'asc_testtesttesttest') -ceq $gone) 'a dead join code did not get the short command''s line'
        Assert ((Install-Agent) -eq 1 -and -not $enrolled) 'a first install went on with a dead join code'
        Assert (-not (Test-Path -LiteralPath $installed) -and (& $leftovers) -eq 0) 'a dead join code left files behind'
        $files[$joinLink] = @{ Status = '429 Too Many Requests'; Body = [byte[]]@(35) }
        Assert ((Get-JoinCodeRefusal $public 'asc_testtesttesttest') -ceq 'agentsmith: the join link was not served as a complete HTTP 200 response (HTTP 429)') 'a refused check was not reported'
        Assert ((Install-Agent) -eq 1 -and -not $enrolled -and -not (Test-Path -LiteralPath $installed)) 'a first install went on after a refused check'
        $files[$joinLink] = $usable
        Assert ($null -eq (Get-JoinCodeRefusal $public 'asc_testtesttesttest')) 'a usable join code was refused'

        # The check gets no answer at all (nothing listens there): the install
        # stops before it creates anything, without saying the code is dead.
        # The port is the local end of an open connection, held until the checks
        # are done: connecting to it is refused, and no other process that asks
        # for a free port gets it.
        $closed = $null
        $held = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, 0)
        try {
            $held.Start()
            $closed = [Net.Sockets.TcpClient]::new('127.0.0.1', $held.LocalEndpoint.Port)
            $silent = "http://127.0.0.1:$($closed.Client.LocalEndPoint.Port)"
            $threw = $false
            try { $null = Get-JoinCodeRefusal $silent 'asc_testtesttesttest' } catch { $threw = $true }
            Assert $threw 'a check that got no answer was taken for an answer'
            $answered = $scriptSource
            $scriptSource = $scriptSource.Replace($public, $silent)
            $script:enrolled = $null
            Assert ((Install-Agent) -eq 1 -and -not $enrolled) 'a first install went on although the check of the join code got no answer'
            Assert (-not (Test-Path -LiteralPath $installed) -and (& $leftovers) -eq 0) 'a check that got no answer left files behind'
            $scriptSource = $answered
        } finally {
            if ($closed) { $closed.Close() }
            $held.Stop()
        }

        # An uninstall that could not finish (Windows still holds the removed
        # account's profile) keeps its record in the machine directory, and its
        # installation directory is gone. Everything a first install needs is
        # served here, yet nothing is placed: a new directory would not be the
        # recorded one, and the uninstall still due would refuse it.
        $null = [IO.Directory]::CreateDirectory($testMachine)
        $script:enrolled = $null
        Assert ((Install-Agent) -eq 1 -and -not $enrolled) 'an install went on beside an earlier installation that is not fully removed'
        Assert (-not (Test-Path -LiteralPath $installed) -and (& $leftovers) -eq 0) 'an install beside an unfinished uninstall placed files'
        [IO.Directory]::Delete($testMachine)

        # A first install whose enrollment fails all the same (a long token, or a
        # code that died after the check): service install agent undoes what it
        # created, and the installer removes the directory it placed.
        function Invoke-Enrollment {
            param($Executable, $Action, $Origin, $Token)
            # As service install agent: the version record beside the executable,
            # then no enrollment; a record stays only if its rollback was incomplete.
            [IO.File]::WriteAllText((Join-Path ([IO.Path]::GetDirectoryName($Executable)) '.agentsmith-versions.json'), '{}')
            if ($script:recordLeft) { $null = [IO.Directory]::CreateDirectory($testMachine) }
            return 5
        }
        $script:recordLeft = $false
        Assert ((Install-Agent) -eq 5) 'a refused enrollment lost its exit code'
        Assert (-not (Test-Path -LiteralPath $installed) -and (& $leftovers) -eq 0) 'a first install that did not enroll left its executable behind'
        $kept = Join-Path $installed 'agentsmith.exe'
        $script:recordLeft = $true
        Assert ((Install-Agent) -eq 5 -and (Test-Path -LiteralPath $kept)) 'the executable was removed while an installation record remains'
        [IO.Directory]::Delete($testMachine)
        $script:recordLeft = $false
        Assert ((Install-Agent) -eq 5 -and (Test-Path -LiteralPath $kept)) 'an executable placed by an earlier run was removed'
        [IO.Directory]::Delete($installed, $true)
        function Invoke-Enrollment {
            param($Executable, $Action, $Origin, $Token)
            $script:enrolled = @{ Executable = $Executable; Action = $Action; Origin = $Origin; Token = $Token }
            return 0
        }

        # Refused downloads leave nothing behind and never reach enrollment.
        $bad = [byte[]]($payload + 1)
        foreach ($case in @(
                @{ Name = 'a missing checksums.txt'; Files = @{ "/dl/$asset" = $payload } },
                @{ Name = 'a missing executable'; Files = @{ '/dl/checksums.txt' = "$sha  $asset`n" } },
                @{ Name = 'an executable that differs from its checksum'; Files = @{ '/dl/checksums.txt' = "$sha  $asset`n"; "/dl/$asset" = $bad } },
                @{ Name = 'a duplicated checksum entry'; Files = @{ '/dl/checksums.txt' = "$sha  $asset`n$sha  $asset`n"; "/dl/$asset" = $payload } },
                @{ Name = 'a checksum for another file only'; Files = @{ '/dl/checksums.txt' = "$sha  agentsmith-linux-amd64`n"; "/dl/$asset" = $payload } },
                @{ Name = 'an executable behind a redirect'; Files = @{ '/dl/checksums.txt' = "$sha  $asset`n"; '/dl/elsewhere.exe' = $payload
                        "/dl/$asset" = @{ Status = '302 Found'; Location = '/dl/elsewhere.exe'; Body = $payload } } },
                @{ Name = 'a checksums.txt behind a redirect'; Files = @{ '/dl/elsewhere.txt' = "$sha  $asset`n"; "/dl/$asset" = $payload
                        '/dl/checksums.txt' = @{ Status = '301 Moved Permanently'; Location = '/dl/elsewhere.txt'; Body = [Text.Encoding]::ASCII.GetBytes("$sha  $asset`n") } } },
                @{ Name = 'an executable cut before its Content-Length'; Files = @{ '/dl/checksums.txt' = "$sha  $asset`n"
                        "/dl/$asset" = @{ Declared = $payload.Length + 100; Body = $payload } } },
                @{ Name = 'a checksums.txt over the size limit'; Files = @{ "/dl/$asset" = $payload
                        '/dl/checksums.txt' = ("$sha  $asset`n" + ('#' * 1048576) + "`n") } })) {
            $files.Clear()
            foreach ($key in $case.Files.Keys) {
                $value = $case.Files[$key]
                if ($value -is [string]) { $value = [Text.Encoding]::ASCII.GetBytes($value) }
                if ($value -is [hashtable]) { $files[$key] = $value } else { $files[$key] = [byte[]]$value }
            }
            $files[$joinLink] = $usable
            $script:enrolled = $null
            Assert ((Install-Agent) -eq 1 -and -not $enrolled) "install continued after $($case.Name)"
            Assert (-not (Test-Path -LiteralPath $installed) -and (& $leftovers) -eq 0) "files left behind after $($case.Name)"
        }

        # The real thing: verified, owned, moved into place, then enrollment with the preset.
        $files.Clear()
        foreach ($key in $good.Keys) { $files[$key] = $good[$key] }
        $files[$joinLink] = $usable
        Assert ((Install-Agent) -eq 0) 'first install failed'
        $placed = Join-Path $installed 'agentsmith.exe'
        Assert ($enrolled.Action -eq 'install' -and $enrolled.Executable -ceq $placed -and $enrolled.Origin -ceq $public -and
            $enrolled.Token -ceq 'asc_testtesttesttest') 'enrollment inputs changed'
        Assert ((Get-FileHash -LiteralPath $placed -Algorithm SHA256).Hash -ieq $sha) 'placed executable differs from the download'
        Assert (@(Get-ChildItem -LiteralPath $installed -Force).Count -eq 1 -and (& $leftovers) -eq 0) 'staging files left behind'
        Assert-ProtectedInstallPath $installed
        Assert-ProtectedInstallPath $placed
        $script:checks++

        # Pasted again with the service present and a join code: the enrollment goes
        # to the agent itself (service enroll agent), which leaves an agent already
        # enrolled with this dashboard unchanged and restarts it. It is not an
        # upgrade: nothing is downloaded, and the elevated script runs neither
        # join --check nor upgrade. The code is not checked first either, since an
        # enrolled agent needs no usable code (the dashboard serves nothing here).
        function Get-Service { return 'test service' }
        function Invoke-TestAgent {
            $global:LASTEXITCODE = 0
            $script:agentCalls += , @($args)
        }
        $files.Clear()
        $script:agentCalls = @()
        $script:enrolled = $null
        Assert ((Install-Agent) -eq 0) 're-run on an installed machine failed'
        Assert ($enrolled.Action -eq 'enroll' -and $enrolled.Executable -ceq $placed -and $enrolled.Origin -ceq $public -and
            $enrolled.Token -ceq 'asc_testtesttesttest') 're-run with a join code did not go to service enroll agent'
        Assert ($agentCalls.Count -eq 0) 're-run with a join code ran join --check or upgrade from the elevated prompt'
        Assert (@(Get-ChildItem -LiteralPath $installed -Force).Count -eq 1 -and (& $leftovers) -eq 0) 're-run downloaded or left something'

        # Pasted again without a token: the binary is upgraded and nothing is enrolled.
        $scriptSource = "#requires -Version 5.1`n# AGENTSMITH_BASE_URL='$public/dl'`n"
        $AllowHttp = $true
        $script:enrolled = $null
        Assert ((Install-Agent) -eq 0 -and -not $enrolled) 're-run without a token enrolled'
        Assert ($agentCalls.Count -eq 1 -and ($agentCalls[0] -join ' ') -ceq "upgrade --server $public --allow-http") 're-run without a token did not upgrade only'
        $AllowHttp = $false
    } finally {
        $listener.Stop()
        $server.Stop()
        $server.Dispose()
        foreach ($dir in @($testProgramFiles, $testMachine)) {
            if ([IO.Directory]::Exists($dir)) { [IO.Directory]::Delete($dir, $true) }
        }
    }

    # The decision flow with every machine-facing operation replaced: no
    # downloads, process launches or service changes. The elevated script never
    # reads agent state, so what it does depends on the service and the token only.
    $testProgramFiles = 'TestDrive:'
    $testMachine = 'TestDrive:/machine'
    function Join-Path { param($Path, $ChildPath) "$Path/$ChildPath" }
    function Test-Path { return $true }
    function Assert-ProtectedInstallPath {}
    function Invoke-TestAgent {
        $global:LASTEXITCODE = 0
        if ($env:AGENTSMITH_JOIN_TOKEN) { $script:agentSawToken = $true }
        if ($args[0] -eq 'upgrade') { $script:upgraded = $true; return }
        throw 'unexpected agent operation'
    }
    function Invoke-Enrollment {
        param($Executable, $Action, $Origin, $Token)
        if ($env:AGENTSMITH_JOIN_TOKEN) { $script:agentSawToken = $true }
        Assert ($Token -ceq 'asj_TESTTOKEN') 'enrollment inputs changed'
        $script:enrollAction = $Action
        return 0
    }
    $scriptSource = "#requires -Version 5.1`n# AGENTSMITH_BASE_URL='https://example.com/dl'`n"
    $script:promptCount = 0
    $script:upgraded = $false
    $env:AGENTSMITH_NONINTERACTIVE = '1'
    $NonInteractive = $true
    $script:promptAvailable = $false
    # The service is there and no token is given: upgrade only, never a prompt.
    function Get-Service { return 'test service' }
    Assert ((Install-Agent) -eq 0 -and $upgraded -and $promptCount -eq 0) 'an installed machine without a token prompted instead of upgrading'
    # No service: a first install, which needs a token and asks only where it can.
    function Get-Service { }
    Assert ((Install-Agent) -eq 2 -and $promptCount -eq 0) 'noninteractive enrollment prompted'
    $NonInteractive = $false
    $env:AGENTSMITH_NONINTERACTIVE = $null
    Assert ((Install-Agent) -eq 2 -and $promptCount -eq 0) 'missing terminal enrollment prompted'
    $script:promptAvailable = $true
    $env:AGENTSMITH_NONINTERACTIVE = '1'
    Assert ((Install-Agent) -eq 2 -and $promptCount -eq 0) 'environment noninteractive enrollment prompted'
    $env:AGENTSMITH_NONINTERACTIVE = $null
    $script:hostError = $true
    Assert ((Install-Agent) -eq 2 -and $promptCount -eq 1) 'Read-Host host failure was not a usage error'
    $script:hostError = $false
    $script:promptCount = 0
    $script:promptValue = 'asj_TESTTOKEN'
    Assert ((Install-Agent) -eq 0 -and $promptCount -eq 1 -and $enrollAction -eq 'install') 'a first install without a token did not prompt for one'
    $env:AGENTSMITH_JOIN_TOKEN = 'asj_TESTTOKEN'
    $NonInteractive = $true
    $env:AGENTSMITH_NONINTERACTIVE = '1'
    $script:promptAvailable = $false
    $script:agentSawToken = $false
    Assert ((Install-Agent) -eq 0 -and $promptCount -eq 1 -and $enrollAction -eq 'install') 'existing token prompted'
    Assert (-not $agentSawToken) 'the agent commands inherited the join token from the environment'
    Assert ($env:AGENTSMITH_JOIN_TOKEN -ceq 'asj_TESTTOKEN') 'the caller lost its AGENTSMITH_JOIN_TOKEN'
    # The service is there and a token is given: service enroll agent, no upgrade.
    function Get-Service { return 'test service' }
    $script:upgraded = $false
    Assert ((Install-Agent) -eq 0 -and $enrollAction -eq 'enroll' -and -not $upgraded) 're-run with a token did not enroll through the agent service'
    Assert (-not $agentSawToken -and $env:AGENTSMITH_JOIN_TOKEN -ceq 'asj_TESTTOKEN') 're-run inherited or lost the join token'
    Write-Output "PASS: $checks installer checks on PowerShell $($PSVersionTable.PSVersion) (no installation performed)"
} finally {
    $env:AGENTSMITH_BASE_URL = $savedBase
    $env:AGENTSMITH_JOIN_TOKEN = $savedToken
    $env:AGENTSMITH_NONINTERACTIVE = $savedNonInteractive
}
