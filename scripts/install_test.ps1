# Run with Windows PowerShell 5.1. Extract functions without executing the installer.
$ErrorActionPreference = 'Stop'
$source = [IO.File]::ReadAllText((Join-Path $PSScriptRoot 'install.ps1'))
$parseErrors = $null
$ast = [Management.Automation.Language.Parser]::ParseInput($source, [ref]$null, [ref]$parseErrors)
if ($parseErrors.Count) { throw 'installer syntax errors' }
if (($source -split '\r?\n')[2] -cne '# agentsmith-installer-level: 3') { throw 'missing level 3 marker' }
foreach ($name in @('Fail-Usage', 'Get-InstallerSettings', 'Test-TokenPromptAvailable', 'Read-JoinToken')) {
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
        '# malformed preset'
    )) { Reject $bad }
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

    # Exercise the real enrollment decision flow, replacing platform checks and
    # every machine-facing operation. No downloads, process launches or service changes.
    $node = $ast.Find({ param($n) $n -is [Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq 'Install-Agent' }, $true)
    $flow = $node.Extent.Text
    $start = $flow.IndexOf('        $admins =')
    $end = $flow.IndexOf('        $settings =')
    $flow = $flow.Remove($start, $end - $start)
    $start = $flow.IndexOf('        $programFiles =')
    $end = $flow.IndexOf('        $install =')
    $flow = $flow.Remove($start, $end - $start).Insert($start, "        `$programFiles = 'TestDrive:'`n")
    $flow = $flow.Replace('& $executable', 'Invoke-TestAgent')
    . ([scriptblock]::Create($flow))
    function Join-Path { param($Path, $ChildPath) "$Path/$ChildPath" }
    function Test-Path { return $true }
    function Assert-ProtectedInstallPath {}
    function Get-Service { return 'test service' }
    function Invoke-TestAgent {
        $global:LASTEXITCODE = 0
        if ($args[0] -eq 'join') { return $script:testState }
        if ($args[0] -eq 'upgrade') { $script:upgraded = $true; return }
        throw 'unexpected agent operation'
    }
    function Invoke-Enrollment {
        param($Executable, $Action, $Origin, $Token)
        Assert ($Action -eq 'enroll' -and $Token -ceq 'asj_TESTTOKEN') 'enrollment inputs changed'
        return 0
    }
    $scriptSource = "#requires -Version 5.1`n# AGENTSMITH_BASE_URL='https://example.com/dl'`n"
    $script:promptCount = 0
    $script:upgraded = $false
    $script:testState = 'enrolled'
    $env:AGENTSMITH_NONINTERACTIVE = '1'
    $NonInteractive = $true
    $script:promptAvailable = $false
    Assert ((Install-Agent) -eq 0 -and $upgraded -and $promptCount -eq 0) 'enrolled machine prompted instead of upgrading'
    $script:testState = 'none'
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
    Assert ((Install-Agent) -eq 0 -and $promptCount -eq 1) 'missing token did not prompt after check'
    $env:AGENTSMITH_JOIN_TOKEN = 'asj_TESTTOKEN'
    $NonInteractive = $true
    $env:AGENTSMITH_NONINTERACTIVE = '1'
    $script:promptAvailable = $false
    Assert ((Install-Agent) -eq 0 -and $promptCount -eq 1) 'existing token prompted'
    Write-Output "PASS: $checks installer checks (no installation performed)"
} finally {
    $env:AGENTSMITH_BASE_URL = $savedBase
    $env:AGENTSMITH_JOIN_TOKEN = $savedToken
    $env:AGENTSMITH_NONINTERACTIVE = $savedNonInteractive
}
