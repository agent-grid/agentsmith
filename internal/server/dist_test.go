package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

const ownTestTarget = "agentsmith-linux-amd64"

// distEnv is a server whose dist/ the test writes, with linux/amd64 as the
// server's own target and a self executable the test controls.
type distEnv struct {
	*testEnv
	dir  string
	self string
}

func newDistEnv(t *testing.T) *distEnv {
	e := newTestEnv(t)
	d := &distEnv{testEnv: e, dir: filepath.Join(e.srv.Cfg.DataDir, "dist"), self: filepath.Join(t.TempDir(), "agentsmith")}
	e.srv.dist.ownTarget = ownTestTarget
	e.srv.dist.selfPath = func() (string, error) { return d.self, nil }
	if err := os.WriteFile(d.self, binBytes(ownTestTarget), 0755); err != nil {
		t.Fatal(err)
	}
	return d
}

func binBytes(name string) []byte { return []byte("binary " + name + " v0.4.0\n") }

func sum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

const goodInstaller = "#!/bin/sh\n# @@BASE_URL@@\n# agentsmith-installer-level: 2\necho hi\n"

func (d *distEnv) write(name string, b []byte) {
	d.t.Helper()
	if err := os.MkdirAll(d.dir, 0755); err != nil {
		d.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.dir, name), b, 0644); err != nil {
		d.t.Fatal(err)
	}
}

// makeDist writes what `make dist` writes: the binaries, checksums.txt over
// the binaries only, and install.sh.
func (d *distEnv) makeDist(targets ...string) {
	var cs strings.Builder
	for _, n := range targets {
		d.write(n, binBytes(n))
		fmt.Fprintf(&cs, "%s  %s\n", sum(binBytes(n)), n)
	}
	d.write("checksums.txt", []byte(cs.String()))
	d.write("install.sh", []byte(goodInstaller))
}

var allTargets = []string{
	"agentsmith-darwin-amd64", "agentsmith-darwin-arm64", "agentsmith-linux-amd64", "agentsmith-linux-arm64",
	"agentsmith-windows-amd64.exe", "agentsmith-windows-arm64.exe",
}

func (d *distEnv) get() api.Manifest {
	d.t.Helper()
	resp, out := d.do("GET", "/dl/manifest.json", nil, withoutHeader("Origin"))
	if resp.StatusCode != http.StatusOK || len(out) > 64<<10 {
		d.t.Fatalf("manifest: %d (%d bytes)", resp.StatusCode, len(out))
	}
	return decode[api.Manifest](d.t, out)
}

func (d *distEnv) recheck() { d.advance(distRecheckEvery + time.Second) }

func fileNames(m api.Manifest) []string {
	var out []string
	for _, f := range m.Files {
		out = append(out, f.Name)
	}
	return out
}

func TestManifestStates(t *testing.T) {
	d := newDistEnv(t)
	if m := d.get(); m.Dist != api.DistMissing || m.Installer != api.InstallerMissing || len(m.Files) != 0 || m.Files == nil {
		t.Fatalf("no dist/: %+v", m)
	}
	d.write("install.sh", []byte(goodInstaller))
	d.recheck()
	if m := d.get(); m.Dist != api.DistMissing || m.Installer != api.InstallerOK {
		t.Fatalf("no checksums.txt: %+v", m)
	}

	d.makeDist(allTargets...)
	d.recheck()
	m := d.get()
	if m.Dist != api.DistCurrent || m.Installer != api.InstallerOK || len(m.Files) != len(allTargets) {
		t.Fatalf("make dist: %+v", m)
	}
	if m.Version != api.Version || m.ProtocolVersion != api.ProtocolVersion || m.ProtocolMin != api.ProtocolMin {
		t.Fatalf("manifest window: %+v", m)
	}
	for _, f := range m.Files {
		if f.SHA256 != sum(binBytes(f.Name)) || f.Size != int64(len(binBytes(f.Name))) {
			t.Fatalf("file %+v", f)
		}
	}

	wantTargets := "darwin/amd64,darwin/arm64,linux/amd64,linux/arm64,windows/amd64,windows/arm64"
	if got := strings.Join(d.srv.release().Targets, ","); got != wantTargets {
		t.Fatalf("release targets = %s, want %s", got, wantTargets)
	}

	// stale: the running server is not the dist/ entry for its own target.
	d.srv.dist = newDistState()
	d.srv.dist.ownTarget = ownTestTarget
	d.srv.dist.selfPath = func() (string, error) { return filepath.Join(d.dir, "agentsmith-linux-arm64"), nil }
	if m := d.get(); m.Dist != api.DistStale || len(m.Files) != 0 {
		t.Fatalf("stale: %+v", m)
	}
}

func TestManifestInconsistent(t *testing.T) {
	d := newDistEnv(t)
	d.makeDist(allTargets...)
	d.write("agentsmith-darwin-arm64", []byte("tampered"))
	if m := d.get(); m.Dist != api.DistInconsistent || len(m.Files) != 0 {
		t.Fatalf("mismatch: %+v", m)
	}
	// The server's own target has no entry.
	d.makeDist("agentsmith-darwin-amd64", "agentsmith-darwin-arm64")
	d.write(ownTestTarget, binBytes(ownTestTarget))
	d.recheck()
	if m := d.get(); m.Dist != api.DistInconsistent {
		t.Fatalf("own target unlisted: %+v", m)
	}
	// Two entries for one name are no entry (the installer's rule).
	d.makeDist(allTargets...)
	cs, _ := os.ReadFile(filepath.Join(d.dir, "checksums.txt"))
	d.write("checksums.txt", append(cs, []byte(sum([]byte("x"))+"  "+ownTestTarget+"\n")...))
	d.recheck()
	if m := d.get(); m.Dist != api.DistInconsistent {
		t.Fatalf("duplicate entry: %+v", m)
	}
	// A binary that is a symlink is not servable under the /dl rules.
	d.makeDist(allTargets...)
	_ = os.Remove(filepath.Join(d.dir, "agentsmith-linux-arm64"))
	testutil.Symlink(t, d.self, filepath.Join(d.dir, "agentsmith-linux-arm64"))
	d.recheck()
	if m := d.get(); m.Dist != api.DistInconsistent {
		t.Fatalf("symlinked binary: %+v", m)
	}
}

// A Windows binary that cannot be verified is withheld on its own: the Unix
// binaries stay current and servable, so Unix upgrades keep working.
func TestManifestWindowsBinaryIsolated(t *testing.T) {
	unix := allTargets[:4]
	for _, tt := range []struct {
		name  string
		setup func(d *distEnv)
	}{
		{name: "tampered", setup: func(d *distEnv) {
			d.write("agentsmith-windows-arm64.exe", []byte("tampered"))
		}},
		{name: "unlisted", setup: func(d *distEnv) {
			d.makeDist(append(append([]string{}, unix...), "agentsmith-windows-amd64.exe")...)
			d.write("agentsmith-windows-arm64.exe", binBytes("agentsmith-windows-arm64.exe"))
		}},
		{name: "symlink", setup: func(d *distEnv) {
			_ = os.Remove(filepath.Join(d.dir, "agentsmith-windows-arm64.exe"))
			if err := os.Symlink(d.self, filepath.Join(d.dir, "agentsmith-windows-arm64.exe")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := newDistEnv(t)
			d.makeDist(allTargets...)
			tt.setup(d)
			m := d.get()
			want := append(append([]string{}, unix...), "agentsmith-windows-amd64.exe")
			if m.Dist != api.DistCurrent || strings.Join(fileNames(m), ",") != strings.Join(want, ",") {
				t.Fatalf("manifest = %s %v, want current %v", m.Dist, fileNames(m), want)
			}
			if got := strings.Join(d.srv.release().Targets, ","); got != "darwin/amd64,darwin/arm64,linux/amd64,linux/arm64,windows/amd64" {
				t.Fatalf("release targets = %s", got)
			}
		})
	}
	// A bad Unix binary still makes the whole manifest inconsistent.
	d := newDistEnv(t)
	d.makeDist(allTargets...)
	d.write("agentsmith-windows-arm64.exe", []byte("tampered"))
	d.write("agentsmith-linux-amd64", []byte("tampered"))
	if m := d.get(); m.Dist != api.DistInconsistent || len(m.Files) != 0 {
		t.Fatalf("bad Unix binary: %+v", m)
	}
}

func TestManifestRehash(t *testing.T) {
	d := newDistEnv(t)
	d.makeDist(allTargets...)
	if m := d.get(); m.Dist != api.DistCurrent {
		t.Fatalf("start: %+v", m)
	}
	// A binary changes: within the recheck interval the cache stands, after
	// it the change is seen.
	d.write("agentsmith-darwin-amd64", []byte("a different build of darwin-amd64"))
	if m := d.get(); m.Dist != api.DistCurrent {
		t.Fatalf("cached: %+v", m)
	}
	d.recheck()
	if m := d.get(); m.Dist != api.DistInconsistent {
		t.Fatalf("after a binary change: %+v", m)
	}
	// Only checksums.txt changes (to match the new binary): current again.
	var cs strings.Builder
	for _, n := range allTargets {
		b, _ := os.ReadFile(filepath.Join(d.dir, n))
		fmt.Fprintf(&cs, "%s *%s\n", sum(b), n)
	}
	d.write("checksums.txt", []byte(cs.String()))
	d.recheck()
	m := d.get()
	if m.Dist != api.DistCurrent || len(m.Files) != len(allTargets) {
		t.Fatalf("after only checksums.txt changed: %+v", m)
	}
	for _, f := range m.Files {
		if f.Name == "agentsmith-darwin-amd64" && f.SHA256 != sum([]byte("a different build of darwin-amd64")) {
			t.Fatalf("stale digest served: %+v", f)
		}
	}
}

func TestManifestReleaseLayout(t *testing.T) {
	d := newDistEnv(t)
	installer := []byte(goodInstaller)
	var cs strings.Builder
	for _, n := range allTargets {
		d.write(n, binBytes(n))
		fmt.Fprintf(&cs, "%s  %s\n", sum(binBytes(n)), n)
	}
	for _, extra := range []string{"agentsmith_0.4.0_linux_amd64.tar.gz", "agentsmith_0.4.0_amd64.deb", "agentsmith-0.4.0.x86_64.rpm", "agentsmith_0.4.0_darwin_arm64.tar.gz"} {
		d.write(extra, []byte(extra))
		fmt.Fprintf(&cs, "%s  %s\n", sum([]byte(extra)), extra)
	}
	fmt.Fprintf(&cs, "%s  install.sh\n", sum(installer))
	d.write("checksums.txt", []byte(cs.String()))
	d.write("install.sh", installer)
	m := d.get()
	if m.Dist != api.DistCurrent || m.Installer != api.InstallerOK {
		t.Fatalf("release layout: %+v", m)
	}
	if got := strings.Join(fileNames(m), ","); got != strings.Join(allTargets, ",") {
		t.Fatalf("advertised %s", got)
	}
	// install.sh listed but changed: stale.
	d.write("install.sh", []byte(goodInstaller+"# edited\n"))
	d.recheck()
	if m := d.get(); m.Installer != api.InstallerStale || m.Dist != api.DistCurrent {
		t.Fatalf("edited listed installer: %+v", m)
	}
}

func TestManifestMissingTargetAndInstaller(t *testing.T) {
	d := newDistEnv(t)
	d.login()
	d.makeDist("agentsmith-darwin-arm64", "agentsmith-linux-amd64", "agentsmith-linux-arm64")
	m := d.get()
	if m.Dist != api.DistCurrent || len(m.Files) != 3 {
		t.Fatalf("missing target: %+v", m)
	}
	rel := decode[api.Release](t, d.mustStatus(http.StatusOK, "GET", "/api/ui/release", nil))
	if strings.Join(rel.Targets, ",") != "darwin/arm64,linux/amd64,linux/arm64" || rel.UpgradeCommand != upgradeCommand(d.srv.Cfg.PublicURL) {
		t.Fatalf("release: %+v", rel)
	}

	for name, script := range map[string]string{
		"no marker":         "#!/bin/sh\n# @@BASE_URL@@\necho old\n",
		"level 1":           "#!/bin/sh\n# agentsmith-installer-level: 1\n",
		"marker too late":   "#!/bin/sh\n" + strings.Repeat("#\n", 25) + "# agentsmith-installer-level: 2\n",
		"marker not a line": "#!/bin/sh\necho '# agentsmith-installer-level: 2'\n",
	} {
		d.write("install.sh", []byte(script))
		d.recheck()
		if m := d.get(); m.Installer != api.InstallerStale {
			t.Errorf("%s: installer %s", name, m.Installer)
		}
		if rel := decode[api.Release](t, d.mustStatus(http.StatusOK, "GET", "/api/ui/release", nil)); rel.UpgradeCommand != "" {
			t.Errorf("%s: command shown with a stale installer", name)
		}
	}
	_ = os.Remove(filepath.Join(d.dir, "install.sh"))
	d.recheck()
	if m := d.get(); m.Installer != api.InstallerMissing {
		t.Fatalf("missing installer: %+v", m)
	}
	// Not current: no command, no targets.
	d.makeDist(allTargets...)
	d.write("agentsmith-darwin-amd64", []byte("tampered"))
	d.recheck()
	rel = decode[api.Release](t, d.mustStatus(http.StatusOK, "GET", "/api/ui/release", nil))
	if rel.UpgradeCommand != "" || len(rel.Targets) != 0 || rel.Dist != api.DistInconsistent {
		t.Fatalf("inconsistent release: %+v", rel)
	}
}

func TestReleaseNeedsSession(t *testing.T) {
	e := newTestEnv(t)
	if resp, _ := e.do("GET", "/api/ui/release", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("release without session: %d", resp.StatusCode)
	}
	// The manifest and info need none.
	if resp, _ := e.do("GET", "/dl/manifest.json", nil, withoutHeader("Origin")); resp.StatusCode != http.StatusOK {
		t.Fatalf("manifest: %d", resp.StatusCode)
	}
}
