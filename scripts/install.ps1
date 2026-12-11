#requires -Version 5.1
# @@BASE_URL@@
# agentsmith-installer-level: 3
# Agent Smith installer for Windows. Run from an elevated 64-bit PowerShell.
# It downloads this machine's executable and checksums.txt from the dashboard,
# verifies SHA-256, installs under Program Files, and enrolls as the service user.
#
#   powershell.exe -File .\install.ps1 -JoinTokenFile <private-file>
#
# A script saved to disk runs under the current execution policy. The setup
# docs show how to fetch the entire script with a final HTTP 200 and run it
# in memory when the policy disallows saved scripts.
#
# Options:
#   -JoinTokenFile FILE   use a private file owned by the current user
#   -AllowHttp            permit plain HTTP on an approved encrypted overlay
#   -NonInteractive       fail rather than prompt for a missing join token
#
# Environment:
#   AGENTSMITH_BASE_URL   dashboard download URL ending in /dl for a raw script
#   AGENTSMITH_JOIN_TOKEN join token if -JoinTokenFile is omitted
#   AGENTSMITH_NONINTERACTIVE nonempty and not 0 disables token prompting
#   When neither token source is supplied, prompt without echo after checking
#   whether the machine is already enrolled.
#
# Exit status: 0 done, 1 failed, 2 bad arguments. Enrollment exit codes
# 3 (not configured), 4 (unreachable) and 5 (refused) pass through.
#
# GET /install.ps1 and /join/<code>.ps1 replace line 2 only. This remains a comment so
# param() is the first executable statement for both -File and an in-memory script.
#
# PowerShell writes a script to its event log, whole, when its text contains one
# of a fixed list of API names, even in a comment; other accounts can read that
# log, and line 2 can hold a join code. This file must contain none of those
# names. TestPowerShellAvoidsLoggedWords (internal/server) holds the list.
#
# Messages go through $Host.UI so that ISE and remote sessions show them too.

[CmdletBinding(PositionalBinding = $false)]
param(
    [string]$JoinTokenFile,
    [switch]$AllowHttp,
    [switch]$NonInteractive
)

$ErrorActionPreference = 'Stop'
$scriptSource = $MyInvocation.MyCommand.ScriptBlock.Ast.Extent.Text
$fromFile = $MyInvocation.MyCommand.CommandType -eq 'ExternalScript'


function Fail-Usage([string]$Message) {
    $Host.UI.WriteErrorLine("agentsmith: $Message")
    throw [System.Management.Automation.ErrorRecord]::new(
        [ArgumentException]::new('invalid installer input'), 'AgentSmithInstallerUsage',
        [System.Management.Automation.ErrorCategory]::InvalidArgument, $null)
}

function Get-InstallerSettings([string]$Source) {
    $lines = $Source -split '\r?\n', 3
    $base = $env:AGENTSMITH_BASE_URL
    $token = $env:AGENTSMITH_JOIN_TOKEN
    $http = [bool]$AllowHttp
    $join = $null
    if ($lines.Length -lt 2) { Fail-Usage 'missing installer preset line' }
    $line = $lines[1]
    if ($line -cne '# @@BASE_URL@@') {
        $pattern = "\A# AGENTSMITH_BASE_URL='([^'\r\n]+)'(?:; as_preset_join='([^'\r\n]+)'(; as_preset_allow_http=1)?; as_preset_token='(asc_[a-z2-7]{16})')?\z"
        if ($line -cnotmatch $pattern) { Fail-Usage 'invalid installer preset line' }
        $base = $Matches[1]
        if ($Matches[2]) {
            $join = $Matches[2]
            $http = [bool]$Matches[3]
            $presetToken = $Matches[4]
            if ($JoinTokenFile -or $env:AGENTSMITH_JOIN_TOKEN -or $AllowHttp) {
                Fail-Usage 'join-link presets cannot be combined with token or transport options'
            }
            $token = $presetToken
        }
    }
    $uri = $null
    if ($base -notmatch '\Ahttps?://[^/]+/dl\z' -or
        -not [Uri]::TryCreate($base, [UriKind]::Absolute, [ref]$uri) -or
        $uri.Scheme -notin @('https', 'http') -or -not $uri.Host -or $uri.UserInfo -or
        $uri.Query -or $uri.Fragment -or $uri.AbsolutePath -cne '/dl' -or $base -match '[\x00-\x20"\\?#]') {
        Fail-Usage 'use an HTTPS dashboard download URL ending in /dl'
    }
    # The origin is the text before /dl exactly as the dashboard wrote it.
    # [Uri] lower-cases the host, drops a default port and (on .NET Framework)
    # expands an IPv6 literal, so its rendering is not compared or passed on.
    $origin = $base.Substring(0, $base.Length - 3)
    if ($join -and $join -cne $origin) { Fail-Usage 'join preset must match the download origin' }
    if ($uri.Scheme -eq 'http' -and -not $http) {
        Fail-Usage 'plain HTTP requires -AllowHttp on an approved encrypted overlay'
    }
    if ($JoinTokenFile -and $token) {
        Fail-Usage 'supply the join token once, in -JoinTokenFile or AGENTSMITH_JOIN_TOKEN'
    }
    return @{ Uri = $uri; Origin = $origin; Token = $token; AllowHttp = $http }
}

function Test-TokenPromptAvailable(
    [bool]$UserInteractive = [Environment]::UserInteractive,
    [bool]$InputRedirected = [Console]::IsInputRedirected,
    [string[]]$HostArguments = [Environment]::GetCommandLineArgs()
) {
    return $UserInteractive -and -not $InputRedirected -and
        -not @($HostArguments | Where-Object { $_ -match '^-(noni|noninteractive)$' }).Count
}

function Read-JoinToken {
    $canPrompt = $false
    $environmentNonInteractive = $env:AGENTSMITH_NONINTERACTIVE -and $env:AGENTSMITH_NONINTERACTIVE -cne '0'
    if (-not $NonInteractive -and -not $environmentNonInteractive) {
        # Reading the console state can throw when the host has no console. Refuse
        # prompting in that case as well as in redirected or unattended hosts.
        try { $canPrompt = Test-TokenPromptAvailable } catch { $canPrompt = $false }
    }
    if (-not $canPrompt) {
        Fail-Usage 'a join token is required; use -JoinTokenFile or AGENTSMITH_JOIN_TOKEN when prompting is unavailable'
    }
    try {
        $secret = Read-Host -Prompt 'Join token' -AsSecureString
    } catch [System.Management.Automation.PSInvalidOperationException] {
        Fail-Usage 'the host cannot prompt for a join token; use -JoinTokenFile or AGENTSMITH_JOIN_TOKEN'
    }
    try {
        # NetworkCredential reads the text back without the interop calls whose
        # names PowerShell logs (see the note at the top of this file).
        $value = [Net.NetworkCredential]::new('', $secret).Password
        if ([string]::IsNullOrWhiteSpace($value)) { Fail-Usage 'a join token is required' }
        return $value
    } finally {
        if ($secret) { $secret.Dispose() }
    }
}

function Get-DistFile([Uri]$Uri, [string]$Destination, [long]$Limit) {
    $request = [Net.HttpWebRequest][Net.WebRequest]::Create($Uri)
    $request.AllowAutoRedirect = $false
    $request.Timeout = 10000
    $request.ReadWriteTimeout = 30000
    if ($Uri.Scheme -eq 'http') {
        $request.Proxy = $null
    }
    $response = $request.GetResponse()
    try {
        if ([int]$response.StatusCode -ne 200 -or $response.ContentLength -gt $Limit) {
            throw 'the dashboard did not serve a complete HTTP 200 download'
        }
        $source = $response.GetResponseStream()
        $target = [IO.File]::Open($Destination, 'CreateNew', 'Write', 'None')
        try {
            $buffer = New-Object byte[] 65536
            $total = 0L
            while (($count = $source.Read($buffer, 0, $buffer.Length)) -ne 0) {
                $total += $count
                if ($total -gt $Limit) { throw 'a download exceeded the size limit' }
                $target.Write($buffer, 0, $count)
            }
            if ($total -eq 0 -or ($response.ContentLength -ge 0 -and $total -ne $response.ContentLength)) {
                throw 'the dashboard download was incomplete'
            }
        } finally {
            $target.Dispose()
        }
    } finally {
        $response.Dispose()
    }
}

function Assert-ProtectedInstallPath([string]$Path) {
    if ([IO.File]::GetAttributes($Path) -band [IO.FileAttributes]::ReparsePoint) {
        throw 'the installation path contains a reparse point'
    }
    $acl = Get-Acl -LiteralPath $Path
    $descriptor = [Security.AccessControl.RawSecurityDescriptor]::new($acl.GetSecurityDescriptorBinaryForm(), 0)
    if ($trustedOwners -notcontains $descriptor.Owner.Value -or $null -eq $descriptor.DiscretionaryAcl) {
        throw 'the installation path requires an Administrators-owned ACL'
    }
    foreach ($ace in $descriptor.DiscretionaryAcl) {
        # As integers: Windows PowerShell 5.1 cannot -band a byte-backed enum
        # ("Specified cast is not valid").
        if ([int]$ace.AceFlags -band [int][Security.AccessControl.AceFlags]::InheritOnly) { continue }
        if ($ace.AceType -eq [Security.AccessControl.AceType]::AccessDenied) { continue }
        if ($ace.AceType -ne [Security.AccessControl.AceType]::AccessAllowed) {
            throw 'the installation path has an unsupported ACL entry'
        }
        # Include write attributes, delete-child, generic write and generic all.
        if (($ace.AccessMask -band 0x530D0156) -and $trustedOwners -notcontains $ace.SecurityIdentifier.Value) {
            throw 'the installation path is writable by another account'
        }
    }
}

function New-ProtectedStage([string]$Path) {
    $acl = [Security.AccessControl.DirectorySecurity]::new()
    $acl.SetOwner($admins)
    $acl.SetAccessRuleProtection($true, $false)
    foreach ($sid in @($admins, $system, $authenticated)) {
        $rights = if ($sid -eq $authenticated) { 'ReadAndExecute' } else { 'FullControl' }
        $rule = [Security.AccessControl.FileSystemAccessRule]::new($sid, $rights, 'ContainerInherit,ObjectInherit', 'None', 'Allow')
        $acl.AddAccessRule($rule)
    }
    if ($PSVersionTable.PSEdition -eq 'Core') {
        # PowerShell 7 (.NET) has no CreateDirectory(path, security) overload.
        $null = [IO.FileSystemAclExtensions]::Create([IO.DirectoryInfo]::new($Path), $acl)
    } else {
        $null = [IO.Directory]::CreateDirectory($Path, $acl)
    }
    Assert-ProtectedInstallPath $Path
}

# An elevated prompt does not read the agent's state: the agent home belongs
# to the service account, and an elevated `join --check` is refused (an
# elevated `join URL` runs `service enroll agent` instead). So an existing
# service is never classified here. With a join token
# the enrollment goes to the agent itself (`service enroll agent`), whose own
# join leaves an agent already enrolled with this dashboard unchanged (it does
# not upgrade the binary) and refuses one enrolled elsewhere. Without a token
# only the binary is upgraded (elevated `agentsmith upgrade --server`).
function Get-ExistingInstallPlan([bool]$ServiceExists, [bool]$HasToken) {
    if (-not $ServiceExists) { return 'install' }
    if ($HasToken) { return 'enroll' }
    return 'upgrade'
}

# A join code (not a long token) can be checked without spending it: its join
# link answers 200 while the code is usable, and 404 once it has expired, been
# used or been revoked. Returns the line to print, or nothing for a usable code.
function Get-JoinCodeRefusal([string]$Origin, [string]$Code) {
    $request = [Net.HttpWebRequest][Net.WebRequest]::Create([Uri]"$Origin/join/$($Code.Substring(4)).ps1")
    $request.Method = 'HEAD'
    $request.AllowAutoRedirect = $false
    $request.Timeout = 10000
    if ($Origin -like 'http://*') { $request.Proxy = $null }
    $status = 0
    try {
        $response = $request.GetResponse()
        try { $status = [int]$response.StatusCode } finally { $response.Dispose() }
    } catch {
        $web = $_.Exception
        while ($web -and $web -isnot [Net.WebException]) { $web = $web.InnerException }
        if (-not $web -or -not $web.Response) { throw }
        try { $status = [int]$web.Response.StatusCode } finally { $web.Response.Dispose() }
    }
    if ($status -eq 200) { return }
    $line = "agentsmith: the join link was not served as a complete HTTP 200 response (HTTP $status)"
    if ($status -eq 404) { $line += ': it may have expired, been used or been revoked' }
    return $line
}

# After a first install that did not enroll, `service install agent` removes
# the account, the service and the state it created, and says the executable
# stays where it was placed. What is left is the directory this script
# placed: the executable and the version record that command wrote beside
# it. Anything else in there stops the removal. One line says how it ended.
function Remove-PlacedInstall([string]$Path) {
    try {
        Assert-ProtectedInstallPath $Path
        foreach ($name in @('agentsmith.exe', '.agentsmith-versions.json')) {
            [IO.File]::Delete((Join-Path $Path $name))
        }
        [IO.Directory]::Delete($Path)
        $Host.UI.WriteErrorLine('agentsmith: the executable this run placed was removed too; nothing of this install is left on this machine')
    } catch {
        $Host.UI.WriteErrorLine('agentsmith: could not remove the installation directory this run created')
    }
}

function Quote-Argument([string]$Value) {
    # Quote for Windows CommandLineToArgvW, including trailing backslashes.
    $Value = [regex]::Replace($Value, '(\\*)"', '$1$1\"')
    return '"' + [regex]::Replace($Value, '(\\+)$', '$1$1') + '"'
}

function Invoke-Enrollment([string]$Executable, [string]$Action, [string]$Origin, [string]$Token) {
    $start = [Diagnostics.ProcessStartInfo]::new()
    $start.FileName = $Executable
    $start.WorkingDirectory = [IO.Path]::GetDirectoryName($Executable)
    $start.Arguments = "service $Action agent --join " + (Quote-Argument $Origin)
    if ($AllowHttp) { $start.Arguments += ' --allow-http' }
    if ($JoinTokenFile) { $start.Arguments += ' --join-token-file ' + (Quote-Argument $JoinTokenFile) }
    $start.UseShellExecute = $false
    $start.RedirectStandardInput = $true
    $start.EnvironmentVariables.Remove('AGENTSMITH_JOIN_TOKEN')
    $process = [Diagnostics.Process]::Start($start)
    try {
        try {
            if (-not $JoinTokenFile) { $process.StandardInput.WriteLine($Token) }
        } finally {
            $process.StandardInput.Close()
        }
        $process.WaitForExit()
        return $process.ExitCode
    } finally {
        $process.Dispose()
    }
}


function Install-Agent {
    $stage = $null
    $environmentToken = $null
    $tokenTaken = $false
    $oldTLS = [Net.ServicePointManager]::SecurityProtocol
    $step = 'check the installation'
    try {
        $admins = [Security.Principal.SecurityIdentifier]::new('S-1-5-32-544')
        $system = [Security.Principal.SecurityIdentifier]::new('S-1-5-18')
        $authenticated = [Security.Principal.SecurityIdentifier]::new('S-1-5-11')
        $trustedOwners = @($admins.Value, $system.Value, 'S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464')

        $identity = [Security.Principal.WindowsIdentity]::GetCurrent()
        $principal = [Security.Principal.WindowsPrincipal]::new($identity)
        if (-not $principal.IsInRole($admins) -or -not [Environment]::Is64BitProcess) {
            Fail-Usage 'run the installer from an elevated 64-bit PowerShell'
        }

        $settings = Get-InstallerSettings $scriptSource
        # Read once, then out of the environment until the end: the agent
        # commands started below would inherit it. Enrollment gets it on stdin.
        $environmentToken = $env:AGENTSMITH_JOIN_TOKEN
        $env:AGENTSMITH_JOIN_TOKEN = $null
        $tokenTaken = $true
        $uri = $settings.Uri
        $origin = $settings.Origin
        $AllowHttp = $settings.AllowHttp
        $token = $settings.Token
        $transportFlags = @()
        if ($uri.Scheme -eq 'http') { $transportFlags += '--allow-http' }

        if ($uri.Scheme -eq 'https') {
            $tls = [Net.SecurityProtocolType]::Tls12
            if ([enum]::IsDefined([Net.SecurityProtocolType], 'Tls13')) {
                $tls = $tls -bor [Net.SecurityProtocolType]::Tls13
            }
            [Net.ServicePointManager]::SecurityProtocol = $tls
        }
        $programFiles = [Environment]::GetFolderPath([Environment+SpecialFolder]::ProgramFiles)
        if (-not $programFiles -or ([IO.File]::GetAttributes($programFiles) -band [IO.FileAttributes]::ReparsePoint)) {
            throw 'Program Files must be a real system directory'
        }
        $machine = Join-Path ([Environment]::GetFolderPath([Environment+SpecialFolder]::CommonApplicationData)) 'agentsmith'
        $install = Join-Path $programFiles 'agentsmith'
        $executable = Join-Path $install 'agentsmith.exe'
        $action = 'install'
        $placed = $false
        if (Test-Path -LiteralPath $install) {
            Assert-ProtectedInstallPath $install
            Assert-ProtectedInstallPath $executable
            $service = Get-Service -Name 'agentsmith-agent' -ErrorAction SilentlyContinue
            $hasToken = [bool]$JoinTokenFile -or -not [string]::IsNullOrWhiteSpace($token)
            switch (Get-ExistingInstallPlan ([bool]$service) $hasToken) {
                'upgrade' {
                    [Console]::WriteLine('No join token given: upgrading the installed agent only. To enroll it, run the installer again with a join token.')
                    $step = 'upgrade the installed agent'
                    & $executable upgrade --server $origin @transportFlags | Out-Host
                    return $LASTEXITCODE
                }
                'enroll' {
                    # service enroll agent stops a running agent itself and
                    # starts it again unchanged if enrollment fails.
                    $action = 'enroll'
                }
            }
        }

        if (-not (Test-Path -LiteralPath $install) -and (Test-Path -LiteralPath $machine)) {
            # An uninstall that could not finish keeps its installation record
            # (while Windows holds the removed account's profile, say), and
            # service install agent refuses until it is gone. So nothing is
            # placed: a new directory here would not be the recorded one, and
            # the uninstall that is still due would refuse it.
            $Host.UI.WriteErrorLine('agentsmith: an earlier Agent Smith installation is not fully removed. Run agentsmith service uninstall agent once more from a copy of agentsmith.exe (after a restart of Windows, if it reported the profile in use), then run this command again')
            return 1
        }
        if (-not $JoinTokenFile -and [string]::IsNullOrWhiteSpace($token)) {
            $token = Read-JoinToken
        }
        if ($action -eq 'install' -and $token -cmatch '\Aasc_[a-z2-7]{16}\z') {
            # Before anything is created: a dead code would otherwise be found
            # only at enrollment, once the account and the service exist.
            $step = 'check the join code with the dashboard'
            $refusal = Get-JoinCodeRefusal $origin $token
            if ($refusal) {
                $Host.UI.WriteErrorLine($refusal)
                return 1
            }
        }
        if (-not (Test-Path -LiteralPath $install)) {
            $step = 'download and verify Agent Smith'
            $cpu = @(Get-CimInstance -ClassName Win32_Processor)[0].Architecture
            $arch = switch ($cpu) {
                9 { 'amd64' }
                12 { 'arm64' }
                default { Fail-Usage 'Windows amd64 or arm64 is required' }
            }
            $asset = "agentsmith-windows-$arch.exe"
            $stage = Join-Path $programFiles ('.agentsmith-' + [Guid]::NewGuid().ToString('N'))
            New-ProtectedStage $stage
            $checksums = Join-Path $stage 'checksums.txt'
            $binary = Join-Path $stage 'agentsmith.exe'
            Get-DistFile ([Uri]"$origin/dl/checksums.txt") $checksums 1048576
            Get-DistFile ([Uri]"$origin/dl/$asset") $binary 134217728
            $entries = @(
                foreach ($line in [IO.File]::ReadLines($checksums)) {
                    $fields = $line.Trim() -split '\s+'
                    if ($fields.Length -eq 2 -and ($fields[1] -creplace '^\*', '') -ceq $asset) {
                        $fields[0]
                    }
                }
            )
            if ($entries.Count -ne 1 -or $entries[0] -notmatch '\A[0-9a-fA-F]{64}\z' -or
                (Get-FileHash -LiteralPath $binary -Algorithm SHA256).Hash -ine $entries[0]) {
                throw 'the executable does not match its unique SHA-256 checksum'
            }
            $acl = Get-Acl -LiteralPath $binary
            $acl.SetOwner($admins)
            Set-Acl -LiteralPath $binary -AclObject $acl
            [IO.File]::Delete($checksums)
            Assert-ProtectedInstallPath $binary
            [IO.Directory]::Move($stage, $install)
            $stage = $null
            $placed = $true
        }
        $step = 'enroll as the service account'
        $exitCode = Invoke-Enrollment $executable $action $origin $token
        if ($exitCode -eq 0) {
            $Host.UI.WriteLine('Agent Smith is enrolled and running.')
        } elseif ($placed -and -not (Test-Path -LiteralPath $machine) -and
            -not (Get-Service -Name 'agentsmith-agent' -ErrorAction SilentlyContinue)) {
            # The failed first install was undone and left no record: the
            # executable goes too. While a record remains, so does the
            # executable, which the next uninstall run needs.
            $step = 'remove the installation directory'
            Remove-PlacedInstall $install
        }
        return $exitCode
    } catch {
        # Exceptions from the network, process creation and token path can
        # contain user-supplied values. Report only the stage that failed.
        if ($_.FullyQualifiedErrorId -eq 'AgentSmithInstallerUsage') { return 2 }
        $Host.UI.WriteErrorLine("agentsmith: could not $step")
        return 1
    } finally {
        [Net.ServicePointManager]::SecurityProtocol = $oldTLS
        if ($tokenTaken) { $env:AGENTSMITH_JOIN_TOKEN = $environmentToken }
        if ($stage -and [IO.Directory]::Exists($stage)) {
            try {
                Assert-ProtectedInstallPath $stage
                [IO.File]::Delete((Join-Path $stage 'checksums.txt'))
                [IO.File]::Delete((Join-Path $stage 'agentsmith.exe'))
                [IO.Directory]::Delete($stage)
            } catch {
                $Host.UI.WriteErrorLine('agentsmith: could not remove the installer staging directory')
            }
        }
    }
}

$result = Install-Agent
if ($fromFile) { exit $result }
$global:LASTEXITCODE = $result
