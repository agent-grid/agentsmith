package server

import (
	"bytes"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/web"
)

const baseURLMarker = "@@BASE_URL@@"

var distNameRE = regexp.MustCompile(`^(agentsmith-(darwin|linux)-(amd64|arm64)|checksums\.txt)$`)

// uiFS is the embedded UI rooted at web/static.
var uiFS = func() fs.FS {
	sub, err := fs.Sub(web.Static, "static")
	if err != nil {
		panic(err)
	}
	return sub
}()

func (s *Server) distDir() string { return filepath.Join(s.Cfg.DataDir, "dist") }

// handleHealthz: GET /healthz.
func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok\n"))
}

// renderInstallScript replaces the line holding the marker with the preset
// base URL.
func renderInstallScript(script []byte, publicURL string) []byte {
	lines := bytes.Split(script, []byte("\n"))
	for i, l := range lines {
		if bytes.Contains(l, []byte(baseURLMarker)) {
			lines[i] = []byte(`AGENTSMITH_BASE_URL="${AGENTSMITH_BASE_URL:-` + publicURL + `/dl}"`)
		}
	}
	return bytes.Join(lines, []byte("\n"))
}

// handleInstallScript: GET /install.sh.
func (s *Server) handleInstallScript(w http.ResponseWriter, r *http.Request) {
	b, err := os.ReadFile(filepath.Join(s.distDir(), "install.sh"))
	if err != nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("install.sh is not available on this server yet.\n" +
			"On the server: run `make dist` (or unpack a release) and copy dist/ into the server's data dir as dist/.\n"))
		return
	}
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, "install.sh", time.Time{}, bytes.NewReader(renderInstallScript(b, s.Cfg.PublicURL)))
}

// handleDownload: GET /dl/{name}. Only the four binaries and checksums.txt.
func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !distNameRE.MatchString(name) {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(filepath.Join(s.distDir(), name))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	ct := "application/octet-stream"
	if name == "checksums.txt" {
		ct = "text/plain; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, name, fi.ModTime(), f)
}

// handleUI serves the embedded UI for every path not under /api/, and the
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
	b, err := fs.ReadFile(uiFS, name)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.Log.Debug("ui read failed", "path", p, "err", err)
		}
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(b))
}
