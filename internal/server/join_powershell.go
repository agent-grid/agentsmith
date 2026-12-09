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
//     a complete body: the script is read to its end first and then invoked as
//     one script block, never piped into evaluation.
//   - A failure prints one fixed line through $Host.UI.WriteErrorLine, which
//     every host shows (a console, ISE, a remote session). Write-Error and an
//     uncaught exception both print the invoking line, which is this command
//     with the code or token in it, so neither is used. The line says which
//     of four things happened: the dashboard cannot be reached, its
//     certificate is not trusted, it did not serve the script (with the HTTP
//     status when there is one), or the script could not be run. The
//     dashboard URL in the first is public_url, never the fetched URL.
//   - .NET Framework reports a refused connection or an untrusted certificate
//     in WebException.Status; .NET (PowerShell 7) reports UnknownError over a
//     SocketException or AuthenticationException, so the innermost exception
//     is looked at too.
//   - The line contains none of psLoggedWords, or PowerShell would write it,
//     code or token included, to its event log. That is why the body is read
//     with a StreamReader and not copied into a memory buffer.
//   - It never calls exit, so a pasted line cannot close the user's shell; a
//     failure sets $LASTEXITCODE to 1.
//   - psLanguageGuard comes first: a session an administrator has restricted
//     (constrained language mode) allows no .NET call at all, neither the
//     fetch nor $Host.UI, and would answer with a raw error that quotes part
//     of this line. Write-Warning is a cmdlet, works there, and prints only
//     its text.
const psLanguageGuard = "if ($ExecutionContext.SessionState.LanguageMode -ne 'FullLanguage') { Write-Warning 'agentsmith: this PowerShell session is restricted (constrained language mode); the installer needs an unrestricted elevated PowerShell'; $global:LASTEXITCODE=1; return }; "

func powerShellCommand(publicURL, token string, short bool) string {
	if !psLineSafe(publicURL) || !psLineSafe(token) {
		return ""
	}
	plain := strings.HasPrefix(publicURL, "http://")
	u := publicURL + "/install.ps1"
	notServed := "agentsmith: install.ps1 was not served as a complete HTTP 200 response"
	gone := ""
	if short {
		u = publicURL + "/join/" + strings.TrimPrefix(token, shortCodePrefix) + ".ps1"
		notServed = "agentsmith: the join link was not served as a complete HTTP 200 response"
		gone = "if ($c -eq 404) { $e+=': it may have expired, been used or been revoked' }; "
	}
	cmd := "& { $ErrorActionPreference='Stop'; " + psLanguageGuard + "$body=$null; $c=0; try { $r=[Net.HttpWebRequest][Net.WebRequest]::Create('" + u + "'); $r.AllowAutoRedirect=$false; $r.Timeout=10000; $r.ReadWriteTimeout=30000; "
	if plain {
		cmd += "$r.Proxy=$null; "
	}
	cmd += "$p=$r.GetResponse(); try { $c=[int]$p.StatusCode; if ($c -ne 200) { throw 'HTTP status' }; $s=[IO.StreamReader]::new($p.GetResponseStream(),[Text.UTF8Encoding]::new($false),$false); try { $t=$s.ReadToEnd() } finally { $s.Dispose() }; if ($p.ContentLength -ge 0 -and [Text.Encoding]::UTF8.GetByteCount($t) -ne $p.ContentLength) { throw 'Incomplete download' }; $body=$t } finally { $p.Dispose() } } " +
		"catch { $body=$null; $x=$_.Exception; while ($x -and $x -isnot [Net.WebException]) { $x=$x.InnerException }; $e='" + notServed + "'; " +
		"if ($x -and $x.Response) { $c=[int]$x.Response.StatusCode }; " +
		"if ($c -and $c -ne 200) { $e+=' (HTTP '+$c+')'; " + gone + "} " +
		"elseif ($x -and ([string]$x.Status -in 'TrustFailure','SecureChannelFailure' -or $x.GetBaseException() -is [Security.Authentication.AuthenticationException])) { $e='agentsmith: this machine does not trust the TLS certificate of " + publicURL + "' } " +
		"elseif ($x -and ([string]$x.Status -in 'ConnectFailure','NameResolutionFailure','Timeout' -or $x.GetBaseException() -is [Net.Sockets.SocketException])) { $e='agentsmith: Can''t reach the dashboard at " + publicURL + ". Is this machine on the same network (Tailscale)?' }; " +
		"$Host.UI.WriteErrorLine($e); $global:LASTEXITCODE=1 }; " +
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
	return cmd + " } catch { $Host.UI.WriteErrorLine('agentsmith: installation failed'); $global:LASTEXITCODE=1 } } }"
}
