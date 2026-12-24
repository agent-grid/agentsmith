package server

import (
	"bytes"
	"errors"
	"html"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/docs"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/platform"
	"github.com/agent-grid/agentsmith/web"
)

const baseURLMarker = "@@BASE_URL@@"

// distNameRE is what /dl serves from <data-dir>/dist, exactly as `make dist`
// writes it: the six binaries, checksums.txt and the raw installers.
var distNameRE = regexp.MustCompile(`^(agentsmith-(darwin|linux)-(amd64|arm64)|agentsmith-windows-(amd64|arm64)\.exe|checksums\.txt|install\.(sh|ps1))$`)

// uiFS is the embedded UI rooted at web/static.
var uiFS = func() fs.FS {
	sub, err := fs.Sub(web.Static, "static")
	if err != nil {
		panic(err)
	}
	return sub
}()

func (s *Server) distDir() string { return filepath.Join(s.Cfg.DataDir, "dist") }

// errNotDist means a requested distribution file is missing, a symlink, or
// not a regular file, or the dist dir itself is a symlink.
var errNotDist = errors.New("not a distribution file")

// openDist opens <data-dir>/dist/<name> without following symlinks: the dist
// dir must be a real directory and the file a regular file.
func (s *Server) openDist(name string) (*os.File, fs.FileInfo, error) {
	dir := s.distDir()
	if di, err := os.Lstat(dir); err != nil || !di.IsDir() {
		return nil, nil, errNotDist
	}
	path := filepath.Join(dir, name)
	// Lstat first so FIFOs, devices and symlinks are refused without being
	// opened (opening a FIFO would block). O_NOFOLLOW|O_NONBLOCK and the
	// fstat below cover a swap between the two calls.
	if li, err := os.Lstat(path); err != nil || !li.Mode().IsRegular() {
		return nil, nil, errNotDist
	}
	f, err := platform.OpenNoFollow(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, errNotDist
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, nil, errNotDist
	}
	return f, fi, nil
}

// handleHealthz: GET /healthz.
func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if s.dev != nil {
		w.Header().Set(devUIHeader, "on")
	}
	_, _ = w.Write([]byte("ok\n"))
}

// errUnsafePublicURL means public_url cannot be put in single quotes safely.
var errUnsafePublicURL = errors.New("public_url contains a quote, backslash or newline")

// renderInstallScript replaces the line holding the marker with
// AGENTSMITH_BASE_URL='<public_url>/dl'.
func renderInstallScript(script []byte, publicURL string) ([]byte, error) {
	if strings.ContainsAny(publicURL, "'\\\n\r") {
		return nil, errUnsafePublicURL
	}
	lines := bytes.Split(script, []byte("\n"))
	for i, l := range lines {
		if bytes.Contains(l, []byte(baseURLMarker)) {
			lines[i] = []byte("AGENTSMITH_BASE_URL='" + publicURL + "/dl'")
		}
	}
	return bytes.Join(lines, []byte("\n")), nil
}

// renderPowerShellInstaller keeps line 2 a comment so the param block
// remains the first executable statement when PowerShell runs the file.
func renderPowerShellInstaller(script []byte, publicURL string) ([]byte, error) {
	if strings.ContainsAny(publicURL, "'\\\n\r") {
		return nil, errUnsafePublicURL
	}
	lines := bytes.SplitN(script, []byte("\n"), 3)
	if len(lines) != 3 || strings.TrimSuffix(string(lines[1]), "\r") != "# "+baseURLMarker {
		return nil, errors.New("missing line 2 installer marker")
	}
	lines[1] = []byte("# AGENTSMITH_BASE_URL='" + publicURL + "/dl'")
	return bytes.Join(lines, []byte("\n")), nil
}

// handleInstallScript: GET /install.sh or /install.ps1.
func (s *Server) handleInstallScript(w http.ResponseWriter, r *http.Request) {
	name, contentType, render := "install.sh", "text/x-shellscript; charset=utf-8", renderInstallScript
	if r.URL.Path == "/install.ps1" {
		if s.Cfg.plainHTTPPublic() && !s.Cfg.PlainHTTPOK {
			http.Error(w, "install.ps1 requires HTTPS or an approved encrypted overlay", http.StatusForbidden)
			return
		}
		name, contentType, render = "install.ps1", "text/plain; charset=utf-8", renderPowerShellInstaller
	}
	b, err := s.readDistInstaller(name)
	if err != nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(name + " is not available on this server yet.\n" +
			"On the server: run `make dist` (or unpack a release) and copy dist/ into the server's data dir as dist/.\n"))
		return
	}
	script, err := render(b, s.Cfg.PublicURL)
	if err != nil {
		s.Log.Error("refusing to serve installer", "name", name, "err", err)
		http.Error(w, name+" is not served: check the installer and the server's public_url", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(script))
}

// handleDownload: GET /dl/{name}. Binaries, checksums and raw installers.
func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !distNameRE.MatchString(name) {
		http.NotFound(w, r)
		return
	}
	f, fi, err := s.openDist(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	ct := "application/octet-stream"
	switch name {
	case "checksums.txt", "install.ps1":
		ct = "text/plain; charset=utf-8"
	case "install.sh":
		ct = "text/x-shellscript; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, name, fi.ModTime(), f)
}

// readEmbeddedUI reads a UI file: the embedded web/static tree, plus the
// pre-rendered diagrams of docs/how-it-works.md under docs/diagrams/.
func readEmbeddedUI(name string) ([]byte, error) {
	if rest, ok := strings.CutPrefix(name, "docs/"); ok && strings.HasPrefix(rest, "diagrams/") {
		return fs.ReadFile(docs.Diagrams, rest)
	}
	return fs.ReadFile(uiFS, name)
}

// buildMeta is where index.html says which build served it.
const buildMeta = `<meta name="agentsmith-build" content="">`

// stampBuild writes the build into index.html. An open tab compares it with
// the version in /api/ui/me and so notices a deploy (SPEC.md §7). A page
// without the tag stays as it is, and its tab then checks nothing.
func stampBuild(page []byte, version string) []byte {
	stamped := strings.Replace(buildMeta, `""`, `"`+html.EscapeString(version)+`"`, 1)
	return bytes.Replace(page, []byte(buildMeta), []byte(stamped), 1)
}

// handleUI serves the UI (embedded, or from disk in dev mode) for every path not under /api/, and the
// JSON 404 envelope for unknown /api/ paths.
func (s *Server) handleUI(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if p == "/api" || strings.HasPrefix(p, "/api/") {
		notFound(w)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(path.Clean("/"+p), "/")
	if name == "" {
		name = "index.html"
	}
	b, err := s.readUI(name)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.Log.Debug("ui read failed", "path", p, "err", err)
		}
		http.NotFound(w, r)
		return
	}
	if name == "index.html" {
		b = stampBuild(b, api.Version)
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(b))
}
