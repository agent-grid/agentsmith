package server

// What /dl offers (SPEC.md §9.1): GET /dl/manifest.json, generated from
// <data-dir>/dist and the running executable, and GET /api/ui/release.

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/platform"
)

// distTargets are the six binaries a dist/ can hold, in manifest order.
var distTargets = []struct{ os, arch string }{
	{"darwin", "amd64"}, {"darwin", "arm64"}, {"linux", "amd64"}, {"linux", "arm64"},
	{"windows", "amd64"}, {"windows", "arm64"},
}

func binaryName(goos, goarch string) string {
	name := "agentsmith-" + goos + "-" + goarch
	if goos == "windows" {
		name += ".exe"
	}
	return name
}

// installerLevelRE is the installer-level marker line; level 2 adds
// --upgrade. It must appear in the first installerMarkerLines lines.
var installerLevelRE = regexp.MustCompile(`^# agentsmith-installer-level: ([0-9]{1,4})$`)

const (
	installerMarkerLines = 20
	installerMinLevel    = 2
	distRecheckEvery     = time.Minute
	maxChecksumsBytes    = 1 << 20
)

// fileStamp is what decides whether dist/ needs hashing again.
type fileStamp struct {
	ok    bool
	size  int64
	mtime int64
	ino   uint64
}

// distState caches the manifest. The running executable is hashed once;
// dist/ is hashed at the first request and again when the size, mtime or
// inode of a binary, checksums.txt or install.sh changes, checked at most
// once per recheck interval.
type distState struct {
	mu        sync.Mutex
	selfOnce  sync.Once
	selfPath  func() (string, error) // os.Executable; injectable for tests
	selfSHA   string                 // "" when the executable could not be hashed
	ownTarget string                 // binaryName(runtime.GOOS, runtime.GOARCH)
	every     time.Duration
	checked   time.Time
	stamps    map[string]fileStamp
	manifest  api.Manifest
	have      bool

	// hashes are the Windows binaries' digests for the Add machine dialog
	// (hashDistCached), under their own lock.
	hashMu sync.Mutex
	hashes map[string]stampedHash
}

func newDistState() *distState {
	return &distState{selfPath: os.Executable, ownTarget: binaryName(runtime.GOOS, runtime.GOARCH), every: distRecheckEvery}
}

// manifest returns the current manifest, rehashing dist/ when needed.
func (s *Server) manifest() api.Manifest {
	d := s.dist
	d.selfOnce.Do(func() {
		if p, err := d.selfPath(); err == nil {
			if sum, _, err := hashPath(p); err == nil {
				d.selfSHA = sum
			}
		}
	})
	d.mu.Lock()
	defer d.mu.Unlock()
	now := s.Now()
	if d.have && now.Sub(d.checked) < d.every && now.Sub(d.checked) >= 0 {
		return d.manifest
	}
	d.checked = now
	stamps := s.distStamps()
	if d.have && sameStamps(stamps, d.stamps) {
		return d.manifest
	}
	d.stamps = stamps
	d.manifest = s.buildManifest(d.selfSHA, d.ownTarget)
	d.have = true
	return d.manifest
}

func sameStamps(a, b map[string]fileStamp) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// distStamps lstat()s every file the manifest depends on.
func (s *Server) distStamps() map[string]fileStamp {
	names := []string{"", "checksums.txt", "install.sh"}
	for _, t := range distTargets {
		names = append(names, binaryName(t.os, t.arch))
	}
	out := make(map[string]fileStamp, len(names))
	for _, n := range names {
		var st fileStamp
		if fi, err := os.Lstat(s.distDir() + "/" + n); err == nil {
			st = stampOf(fi)
		}
		out[n] = st
	}
	return out
}

func stampOf(fi os.FileInfo) fileStamp {
	st := fileStamp{ok: true, size: fi.Size(), mtime: fi.ModTime().UnixNano()}
	if _, ino, ok := platform.FileID(fi); ok {
		st.ino = ino
	}
	return st
}

// hashPath hashes a regular file at an absolute path (the executable).
func hashPath(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	return hashReader(f)
}

func hashReader(r io.Reader) (string, int64, error) {
	h := sha256.New()
	n, err := io.Copy(h, r)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// hashDist hashes dist/<name> under the /dl rules (regular file, no
// symlinks). ok is false when the file is absent or not servable.
func (s *Server) hashDist(name string) (sum string, size int64, ok bool) {
	f, _, err := s.openDist(name)
	if err != nil {
		return "", 0, false
	}
	defer f.Close()
	sum, size, err = hashReader(f)
	return sum, size, err == nil
}

// parseChecksums applies the installer's rule to the names asked for: an
// entry counts only when it is the single entry for that name, with a
// 64-hex digest ("<hex>  <name>" or "<hex> *<name>"). Other names are never
// looked at.
func parseChecksums(r io.Reader, names []string) map[string]string {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	found := map[string][]string{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), 64<<10)
	for sc.Scan() {
		fields := strings.Fields(strings.TrimRight(sc.Text(), "\r"))
		if len(fields) != 2 {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		if want[name] {
			found[name] = append(found[name], strings.ToLower(fields[0]))
		}
	}
	out := map[string]string{}
	for name, sums := range found {
		if len(sums) == 1 && isHex64(sums[0]) {
			out[name] = sums[0]
		}
	}
	return out
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// buildManifest computes the manifest from scratch.
func (s *Server) buildManifest(selfSHA, ownTarget string) api.Manifest {
	info := s.serverInfo()
	m := api.Manifest{Version: info.Version, ProtocolVersion: info.ProtocolVersion, ProtocolMin: info.ProtocolMin,
		Dist: api.DistMissing, Installer: api.InstallerMissing, Files: []api.ManifestFile{}}
	names := []string{"install.sh"}
	for _, t := range distTargets {
		names = append(names, binaryName(t.os, t.arch))
	}
	var sums map[string]string
	if f, _, err := s.openDist("checksums.txt"); err == nil {
		sums = parseChecksums(io.LimitReader(f, maxChecksumsBytes), names)
		f.Close()
	}
	m.Installer = s.installerState(sums)
	if sums == nil {
		return m
	}

	consistent := sums[ownTarget] != ""
	var files []api.ManifestFile
	for _, t := range distTargets {
		name := binaryName(t.os, t.arch)
		// The Windows binaries were added after the Unix release format
		// was fixed, and the server never runs on Windows. A Windows binary
		// that cannot be verified is left out of the manifest, so Windows
		// installs and upgrades refuse it, but it does not withdraw the
		// verified Unix binaries that Unix upgrades depend on.
		isolated := t.os == "windows"
		sum, size, ok := s.hashDist(name)
		if !ok {
			// An absent target is left out; a present file that cannot be
			// read under the /dl rules is not servable either.
			if _, err := os.Lstat(s.distDir() + "/" + name); err == nil && !isolated {
				consistent = false
			}
			continue
		}
		if sums[name] == "" || sums[name] != sum {
			if !isolated {
				consistent = false
			}
			continue
		}
		files = append(files, api.ManifestFile{Name: name, SHA256: sum, Size: size})
	}
	switch {
	case !consistent:
		m.Dist = api.DistInconsistent
	case selfSHA == "" || sums[ownTarget] != selfSHA:
		m.Dist = api.DistStale
	default:
		m.Dist = api.DistCurrent
		m.Files = files
	}
	return m
}

// installerState: ok when dist/install.sh carries the level marker at level
// 2 or higher in its first lines and matches its checksums.txt entry when
// one is listed.
func (s *Server) installerState(sums map[string]string) string {
	f, _, err := s.openDist("install.sh")
	if err != nil {
		return api.InstallerMissing
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return api.InstallerStale
	}
	level := -1
	for i, line := range strings.SplitN(string(b), "\n", installerMarkerLines+1) {
		if i == installerMarkerLines {
			break
		}
		if m := installerLevelRE.FindStringSubmatch(line); m != nil {
			level, _ = strconv.Atoi(m[1])
			break
		}
	}
	if level < installerMinLevel {
		return api.InstallerStale
	}
	if want, listed := sums["install.sh"]; listed {
		got, _, _ := hashReader(strings.NewReader(string(b)))
		if got != want {
			return api.InstallerStale
		}
	}
	return api.InstallerOK
}

// handleManifest: GET /dl/manifest.json (no auth). Generated, never read
// from dist/.
func (s *Server) handleManifest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, http.StatusOK, s.manifest())
}

// release is api.Release for this server.
func (s *Server) release() api.Release {
	m := s.manifest()
	out := api.Release{Version: m.Version, ProtocolVersion: m.ProtocolVersion, ProtocolMin: m.ProtocolMin,
		Dist: m.Dist, Installer: m.Installer, Targets: []string{}}
	for _, f := range m.Files {
		rest := strings.TrimSuffix(strings.TrimPrefix(f.Name, "agentsmith-"), ".exe")
		goos, goarch, _ := strings.Cut(rest, "-")
		out.Targets = append(out.Targets, goos+"/"+strings.TrimSuffix(goarch, ".exe"))
	}
	if m.Dist == api.DistCurrent && m.Installer == api.InstallerOK && safeForQuotes(s.Cfg.PublicURL) {
		out.UpgradeCommand = upgradeCommand(s.Cfg.PublicURL)
	}
	// The Windows line needs no install.sh: the agent's own upgrade fetches
	// and verifies the binary.
	if m.Dist == api.DistCurrent {
		out.UpgradeCommandWindows = upgradeCommandWindows(s.Cfg.PublicURL)
	}
	return out
}

// handleRelease: GET /api/ui/release (session).
func (s *Server) handleRelease(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.release())
}
