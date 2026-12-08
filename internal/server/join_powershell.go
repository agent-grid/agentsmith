package server

import (
	"bytes"
	"io"
	"os"
	"strings"

	"github.com/agent-grid/agentsmith/internal/api"
)

// powerShellInstaller reads dist/install.ps1 and checks it the way both the
// Add machine dialog and /join/<code>.ps1 need: it carries the join-preset
// level marker and is exactly the file checksums.txt lists. state is "" when
// it may be served, else a WindowsInstall value. sums holds the checksums.txt
// entries for the installer and the two Windows executables.
func (s *Server) powerShellInstaller() (b []byte, sums map[string]string, state string) {
	b, err := s.readDistInstaller("install.ps1")
	if err != nil {
		return nil, nil, api.WindowsInstallerMissing
	}
	if installerLevelOf(b) < joinScriptMinLevel {
		return nil, nil, api.WindowsInstallerOutdated
	}
	f, _, err := s.openDist("checksums.txt")
	if err != nil {
		return nil, nil, api.WindowsBinariesMissing
	}
	defer f.Close()
	sums = parseChecksums(io.LimitReader(f, maxChecksumsBytes), windowsDistNames)
	got, _, err := hashReader(bytes.NewReader(b))
	if err != nil || sums["install.ps1"] == "" || got != sums["install.ps1"] {
		return nil, nil, api.WindowsInstallerOutdated
	}
	return b, sums, ""
}

// windowsDistNames are the dist files a Windows install needs.
var windowsDistNames = []string{"install.ps1", binaryName("windows", "amd64"), binaryName("windows", "arm64")}

// windowsInstallState says whether this dashboard can install a Windows
// machine: a verified current install.ps1 that can carry the presets, and
// both Windows executables matching checksums.txt.
func (s *Server) windowsInstallState() string {
	b, sums, state := s.powerShellInstaller()
	if state != "" {
		return state
	}
	if _, err := renderJoinPowerShell(b, s.Cfg.PublicURL, "asc_aaaaaaaaaaaaaaaa"); err != nil {
		return api.WindowsInstallerOutdated
	}
	for _, name := range windowsDistNames[1:] {
		got, ok := s.hashDistCached(name)
		if !ok || sums[name] == "" || got != sums[name] {
			return api.WindowsBinariesMissing
		}
	}
	return api.WindowsInstallOK
}

// stampedHash is a dist file's SHA-256 with the stamp it was computed at.
type stampedHash struct {
	stamp fileStamp
	sum   string
}

// hashDistCached is hashDist for the large binaries: every invitation asks
// for the Windows state, so a file is hashed again only when its size, mtime
// or inode changed (the manifest's rule). The installer and checksums.txt
// are small and always read.
func (s *Server) hashDistCached(name string) (string, bool) {
	stamp := s.distStamp(name)
	if !stamp.ok {
		return "", false
	}
	d := s.dist
	d.hashMu.Lock()
	defer d.hashMu.Unlock()
	if c, ok := d.hashes[name]; ok && c.stamp == stamp {
		return c.sum, true
	}
	sum, _, ok := s.hashDist(name)
	if !ok {
		delete(d.hashes, name)
		return "", false
	}
	if d.hashes == nil {
		d.hashes = map[string]stampedHash{}
	}
	d.hashes[name] = stampedHash{stamp: stamp, sum: sum}
	return sum, true
}

// distStamp lstat()s one dist file.
func (s *Server) distStamp(name string) fileStamp {
	fi, err := os.Lstat(s.distDir() + "/" + name)
	if err != nil {
		return fileStamp{}
	}
	return stampOf(fi)
}

// powerShellCommand is the line pasted into an elevated PowerShell (SPEC.md
// §3.6, §5.3). short fetches /join/<code>.ps1, which carries the code as a
// preset; the long form fetches /install.ps1 and hands it the token in
// AGENTSMITH_JOIN_TOKEN, restored afterwards.
//
//   - The fetch follows no redirect and, for plain http (an approved
//     overlay), uses no proxy. Nothing runs unless the answer is HTTP 200 with
//     a complete body: the script is read into memory first and then invoked
//     as one script block, never piped into evaluation.
//   - A failure prints one fixed line with [Console]::Error.WriteLine. The
//     dashboard counts as unreachable for a refused connection, an unknown
//     host or a timeout: .NET Framework says so in WebException.Status, .NET
//     (PowerShell 7) reports a refused connection as UnknownError over a
//     SocketException, so the innermost exception is looked at too.
//     Write-Error and an uncaught exception both print the invoking line,
//     which is this command with the code or token in it, so neither is used.
//     The dashboard URL in the unreachable message is public_url, not the
//     fetched URL.
//   - It never calls exit, so a pasted line cannot close the user's shell; a
//     failure sets $LASTEXITCODE to 1.
func powerShellCommand(publicURL, token string, short bool) string {
	if !psLineSafe(publicURL) || !psLineSafe(token) {
		return ""
	}
	plain := strings.HasPrefix(publicURL, "http://")
	u := publicURL + "/install.ps1"
	notServed := "agentsmith: install.ps1 was not served with HTTP 200"
	if short {
		u = publicURL + "/join/" + strings.TrimPrefix(token, shortCodePrefix) + ".ps1"
		notServed = "agentsmith: the join link was not served with HTTP 200; it may have expired, been used or been revoked"
	}
	cmd := "& { $ErrorActionPreference='Stop'; $body=$null; try { $r=[Net.HttpWebRequest][Net.WebRequest]::Create('" + u + "'); $r.AllowAutoRedirect=$false; $r.Timeout=10000; $r.ReadWriteTimeout=30000; "
	if plain {
		cmd += "$r.Proxy=$null; "
	}
	cmd += "$p=$r.GetResponse(); try { if ([int]$p.StatusCode -ne 200) { throw 'HTTP status' }; $m=[IO.MemoryStream]::new(); try { $p.GetResponseStream().CopyTo($m); if ($p.ContentLength -ge 0 -and $m.Length -ne $p.ContentLength) { throw 'Incomplete download' }; $body=[Text.Encoding]::UTF8.GetString($m.ToArray()) } finally { $m.Dispose() } } finally { $p.Dispose() } } " +
		"catch { $body=$null; $x=$_.Exception; while ($x -and $x -isnot [Net.WebException]) { $x=$x.InnerException }; " +
		"if ($x -and -not $x.Response -and ([string]$x.Status -in 'ConnectFailure','NameResolutionFailure','Timeout' -or $x.GetBaseException() -is [Net.Sockets.SocketException])) { [Console]::Error.WriteLine('agentsmith: Can''t reach the dashboard at " + publicURL + ". Is this machine on the same network (Tailscale)?') } " +
		"else { [Console]::Error.WriteLine('" + notServed + "') }; $global:LASTEXITCODE=1 }; " +
		"if ($null -ne $body) { try { "
	if short {
		cmd += "& ([scriptblock]::Create($body))"
	} else {
		cmd += "$old=$env:AGENTSMITH_JOIN_TOKEN; try { $env:AGENTSMITH_JOIN_TOKEN='" + token + "'; & ([scriptblock]::Create($body))"
		if plain {
			cmd += " -AllowHttp"
		}
		cmd += " } finally { $env:AGENTSMITH_JOIN_TOKEN=$old }"
	}
	return cmd + " } catch { [Console]::Error.WriteLine('agentsmith: installation failed'); $global:LASTEXITCODE=1 } } }"
}
