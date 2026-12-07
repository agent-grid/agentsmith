package server

import (
	"io"
	"strings"

	"github.com/agent-grid/agentsmith/internal/api"
)

func (s *Server) windowsInstallState() string {
	b, err := s.readDistInstaller("install.ps1")
	if err != nil {
		return api.WindowsInstallerMissing
	}
	if installerLevelOf(b) < joinScriptMinLevel {
		return api.WindowsInstallerOutdated
	}
	names := []string{"install.ps1", binaryName("windows", "amd64"), binaryName("windows", "arm64")}
	f, _, err := s.openDist("checksums.txt")
	if err != nil {
		return api.WindowsBinariesMissing
	}
	defer f.Close()
	sums := parseChecksums(io.LimitReader(f, maxChecksumsBytes), names)
	if want, listed := sums["install.ps1"]; listed {
		got, _, _ := hashReader(strings.NewReader(string(b)))
		if got != want {
			return api.WindowsInstallerOutdated
		}
	}
	for _, name := range names[1:] {
		got, _, ok := s.hashDist(name)
		if !ok || sums[name] == "" || got != sums[name] {
			return api.WindowsBinariesMissing
		}
	}
	return api.WindowsInstallOK
}

// Fetch to completion before evaluating. A failed request emits only a fixed
// message: network exceptions can contain the short code in their URL.
func powerShellCommand(publicURL, token string, short bool) string {
	if !psLineSafe(publicURL) || !psLineSafe(token) {
		return ""
	}
	u := publicURL + "/install.ps1"
	if short {
		u = publicURL + "/join/" + strings.TrimPrefix(token, shortCodePrefix) + ".ps1"
		if strings.HasPrefix(publicURL, "https://") {
			return "& { try { irm '" + u + "' -MaximumRedirection 0 -TimeoutSec 10 -ErrorAction Stop | iex } catch { [Console]::Error.WriteLine('Agent Smith installation failed'); $global:LASTEXITCODE=1 } }"
		}
	}
	cmd := "& { $ErrorActionPreference='Stop'; try { $r=[Net.HttpWebRequest][Net.WebRequest]::Create('" + u + "'); $r.AllowAutoRedirect=$false; $r.Timeout=10000; $r.ReadWriteTimeout=30000; "
	if strings.HasPrefix(publicURL, "http://") {
		cmd += "$r.Proxy=$null; "
	}
	cmd += "$p=$r.GetResponse(); try { if ([int]$p.StatusCode -ne 200) { throw 'HTTP status' }; $m=[IO.MemoryStream]::new(); try { $p.GetResponseStream().CopyTo($m); if ($p.ContentLength -ge 0 -and $m.Length -ne $p.ContentLength) { throw 'Incomplete download' }; $body=[Text.Encoding]::UTF8.GetString($m.ToArray()) } finally { $m.Dispose() } } finally { $p.Dispose() }; "
	if short {
		cmd += "Invoke-Expression $body"
	} else {
		cmd += "$old=$env:AGENTSMITH_JOIN_TOKEN; try { $env:AGENTSMITH_JOIN_TOKEN='" + token + "'; & ([scriptblock]::Create($body))"
		if strings.HasPrefix(publicURL, "http://") {
			cmd += " -AllowHttp"
		}
		cmd += " } finally { $env:AGENTSMITH_JOIN_TOKEN=$old }"
	}
	return cmd + " } catch { Write-Error 'Agent Smith installation failed' } }"
}
