package server

// Development mode (`server run --dev [--dev-ui DIR]`, SPEC.md §8
// "Development"), for a developer's own machine:
//
//   - it listens on loopback only and refuses a non-loopback public_url
//     (checked by `server run` and again here);
//   - a one-time link printed at startup signs the admin in, so no password
//     is needed (devauth.go); dev sessions live in memory only;
//   - GitHub polling is off and the session cookie has its own name;
//   - the page reloads itself when the server restarts and, with --dev-ui,
//     when a UI file under DIR changes; the UI is then read from disk.
//
// `service install` refuses the flags and `server doctor` warns while it is
// on.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// devUIEnv is the environment fallback for --dev-ui (with --dev only).
	devUIEnv = "AGENTSMITH_DEV_UI"
	// devUIHeader on /healthz tells `server doctor` that --dev is on.
	devUIHeader = "X-Agentsmith-Dev"
	// devPollEvery is how often the watcher compares file mtimes.
	devPollEvery = 500 * time.Millisecond
	// devPingEvery keeps an idle reload stream open through proxies.
	devPingEvery = 20 * time.Second
	// devMaxFile caps one UI file read from disk.
	devMaxFile = 32 << 20
	// devMaxStreams caps concurrent reload streams.
	devMaxStreams = 8
)

// devReloadTag is what dev mode adds to index.html: a same-origin script, so
// the CSP needs no inline exception.
const devReloadTag = `<script src="__dev/reload.js"></script>`

// devReloadJS reloads the page on a "reload" event, and when the server
// restarted (its "hello" changed). When the stream fails it asks
// api/ui/me: a 401 after a working stream means the session ended (dev
// sessions die with the process), so it loads the page again; a page that
// never had a session shows a note pointing at the sign-in link. Otherwise
// it retries with backoff.
const devReloadJS = `// agentsmith server run --dev: live reload. Never served in production.
(() => {
  let boot = null;
  let wait = 1000;
  let note = null;
  const showSignIn = () => {
    if (note) return;
    note = document.createElement("div");
    note.textContent = "Dev server: sign in with the one-time link it printed at startup (or wrote to --dev-signin-file).";
    note.style.cssText = "position:fixed;left:0;right:0;bottom:0;z-index:2147483647;padding:8px 12px;" +
      "font:13px system-ui,sans-serif;text-align:center;background:#fde68a;color:#111";
    document.body.appendChild(note);
  };
  const retry = () => {
    setTimeout(connect, wait);
    wait = Math.min(wait * 2, 10000);
  };
  const connect = () => {
    const es = new EventSource("__dev/reload");
    es.onopen = () => { wait = 1000; };
    es.addEventListener("hello", (e) => {
      if (boot !== null && boot !== e.data) location.reload();
      boot = e.data;
    });
    es.addEventListener("reload", () => location.reload());
    es.onerror = () => {
      es.close();
      fetch("api/ui/me", { cache: "no-store", credentials: "same-origin" }).then((r) => {
        if (r.status === 401) {
          if (boot !== null) {
            location.reload();
            return;
          }
          showSignIn();
        }
        retry();
      }, retry);
    };
  };
  if (document.body) connect();
  else document.addEventListener("DOMContentLoaded", connect);
})();
`

// devUI is the state of development mode.
type devUI struct {
	static   string // directory served as the UI root; "" for the embedded copy
	diagrams string // directory served under /docs/diagrams/; "" for the embedded copy
	every    time.Duration

	mu   sync.Mutex
	subs map[chan struct{}]struct{}
	ctx  context.Context // ends the reload streams when the server stops

	// Sign-in (devauth.go), guarded by mu.
	token      string               // the current one-time sign-in token
	signInBase string               // http(s)://<listen host>:<port>
	signInFile string               // --dev-signin-file; "" for none
	fileErr    error                // last failure to rewrite signInFile
	sessions   map[string]time.Time // session hash → expiry; memory only
}

// newDevUI resolves DIR: a checkout of this repository (DIR/web/static, plus
// DIR/docs/diagrams when present) or the static directory itself
// (DIR/index.html).
// An empty dir keeps the embedded UI.
func newDevUI(dir string) (*devUI, error) {
	d := &devUI{every: devPollEvery, subs: map[chan struct{}]struct{}{}, ctx: context.Background(), sessions: map[string]time.Time{}}
	if dir == "" {
		return d, nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	switch {
	case isRegular(filepath.Join(abs, "web", "static", "index.html")):
		d.static = filepath.Join(abs, "web", "static")
		if fi, err := os.Stat(filepath.Join(abs, "docs", "diagrams")); err == nil && fi.IsDir() {
			d.diagrams = filepath.Join(abs, "docs", "diagrams")
		}
	case isRegular(filepath.Join(abs, "index.html")):
		d.static = abs
	default:
		return nil, fmt.Errorf("--dev-ui %s: no web/static/index.html or index.html there; "+
			"point it at a checkout of agentsmith or at its web/static directory", dir)
	}
	return d, nil
}

func isRegular(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// read reads a UI file: from disk with --dev-ui, else the embedded copy,
// with the reload script added to index.html.
func (d *devUI) read(name string) ([]byte, error) {
	var b []byte
	var err error
	if d.static == "" {
		b, err = readEmbeddedUI(name)
	} else {
		b, err = d.readDisk(name)
	}
	if err != nil {
		return nil, err
	}
	if name == "index.html" {
		b = injectReload(b)
	}
	return b, nil
}

// readDisk reads a UI file from disk. Names come from path.Clean, and os.Root
// refuses any that would leave the directory, symlinks included. Only
// regular files are served; O_NONBLOCK keeps a FIFO from blocking the open.
func (d *devUI) readDisk(name string) ([]byte, error) {
	dir := d.static
	if rest, ok := strings.CutPrefix(name, "docs/diagrams/"); ok {
		if d.diagrams == "" {
			return readEmbeddedUI(name)
		}
		// The embedded set is diagrams/*.svg: the same files, no deeper.
		if strings.Contains(rest, "/") || !strings.HasSuffix(rest, ".svg") {
			return nil, fs.ErrNotExist
		}
		dir, name = d.diagrams, rest
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fs.ErrNotExist
	}
	b, err := io.ReadAll(io.LimitReader(f, devMaxFile+1))
	if err != nil {
		return nil, err
	}
	if len(b) > devMaxFile {
		return nil, errors.New("file too large")
	}
	return b, nil
}

// injectReload puts the reload script tag before </head>, or at the end.
func injectReload(page []byte) []byte {
	// An ASCII-only lower case keeps every byte offset where it was.
	lower := make([]byte, len(page))
	for i, c := range page {
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		lower[i] = c
	}
	if i := bytes.Index(lower, []byte("</head>")); i >= 0 {
		out := make([]byte, 0, len(page)+len(devReloadTag)+1)
		out = append(out, page[:i]...)
		out = append(out, devReloadTag+"\n"...)
		return append(out, page[i:]...)
	}
	return append(append([]byte(nil), page...), "\n"+devReloadTag+"\n"...)
}

// fingerprint hashes the path, size, mode and mtime of every entry under the
// served directories, so any edit, addition or removal changes it.
func (d *devUI) fingerprint() uint64 {
	h := fnv.New64a()
	for _, dir := range []string{d.static, d.diagrams} {
		if dir == "" {
			continue
		}
		err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				fmt.Fprintf(h, "%s\x00err\x00", p)
				return nil
			}
			fi, err := e.Info()
			if err != nil {
				return nil
			}
			fmt.Fprintf(h, "%s\x00%d\x00%d\x00%d\x00", p, fi.Size(), fi.Mode(), fi.ModTime().UnixNano())
			return nil
		})
		if err != nil {
			fmt.Fprintf(h, "%s\x00walk\x00", dir)
		}
	}
	return h.Sum64()
}

// watch polls the fingerprint until ctx ends and notifies the reload
// streams when it changes.
func (d *devUI) watch(ctx context.Context) {
	last := d.fingerprint()
	t := time.NewTicker(d.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if fp := d.fingerprint(); fp != last {
			last = fp
			d.broadcast()
		}
	}
}

// subscribe registers a reload stream; ok is false at devMaxStreams.
func (d *devUI) subscribe() (ch chan struct{}, unsubscribe func(), ok bool) {
	ch = make(chan struct{}, 1)
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.subs) >= devMaxStreams {
		return nil, nil, false
	}
	d.subs[ch] = struct{}{}
	return ch, func() {
		d.mu.Lock()
		delete(d.subs, ch)
		d.mu.Unlock()
	}, true
}

func (d *devUI) broadcast() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for ch := range d.subs {
		select {
		case ch <- struct{}{}:
		default: // a reload is already pending for this stream
		}
	}
}

// initDevUI turns development mode on when Cfg.Dev is set: it registers the
// reload routes, which do not exist otherwise.
func (s *Server) initDevUI() error {
	if !s.Cfg.Dev {
		if s.Cfg.DevUI != "" {
			return errors.New("--dev-ui needs --dev")
		}
		return nil
	}
	if !devListenOK(s.Cfg.Listen) {
		return errors.New("--dev only listens on 127.0.0.1, ::1 or localhost")
	}
	if !devPublicURLOK(s.Cfg.PublicURL) {
		return errors.New("--dev refuses a public_url that is not 127.0.0.1, ::1 or localhost: use --demo or a data dir of its own, never a production one")
	}
	d, err := newDevUI(s.Cfg.DevUI)
	if err != nil {
		return err
	}
	if d.token, err = newDevSignInToken(); err != nil {
		return err
	}
	host, port, _ := net.SplitHostPort(s.Cfg.Listen)
	// The scheme follows the listener, as public_url does in `server run`:
	// https when the server serves TLS.
	scheme := "http"
	if s.Cfg.TLSCert != "" {
		scheme = "https"
	}
	d.signInBase = scheme + "://" + net.JoinHostPort(strings.ToLower(host), port)
	d.signInFile = s.Cfg.DevSignInFile
	s.dev = d
	s.mux.HandleFunc("GET "+devSignInPath, s.handleDevSignIn)
	s.mux.HandleFunc("GET /__dev/reload.js", s.handleDevReloadJS)
	s.mux.HandleFunc("GET /__dev/reload", s.requireSession(s.handleDevReload))
	return nil
}

// startDevUI launches the file watcher; the reload streams end with ctx.
func (s *Server) startDevUI(ctx context.Context) {
	if s.dev == nil {
		return
	}
	s.dev.mu.Lock()
	s.dev.ctx = ctx
	s.dev.mu.Unlock()
	if s.dev.static != "" {
		s.goBackground(func() { s.dev.watch(ctx) })
	}
}

// handleDevReloadJS: GET /__dev/reload.js (dev mode only).
func (s *Server) handleDevReloadJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, "reload.js", time.Time{}, strings.NewReader(devReloadJS))
}

// handleDevReload: GET /__dev/reload (dev mode only, session required). A
// server-sent-events stream: "hello" with this process's start time on
// connect, then "reload" whenever a UI file changes.
func (s *Server) handleDevReload(w http.ResponseWriter, r *http.Request) {
	ch, unsubscribe, ok := s.dev.subscribe()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "too many reload streams; close some dashboard tabs")
		return
	}
	defer unsubscribe()
	rc := http.NewResponseController(w)
	// The server's WriteTimeout would cut the stream; it ends with the
	// request or the server instead.
	_ = rc.SetWriteDeadline(time.Time{})
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	s.dev.mu.Lock()
	stop := s.dev.ctx
	s.dev.mu.Unlock()

	send := func(event string) bool {
		if _, err := io.WriteString(w, event); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	if !send("retry: 1000\nevent: hello\ndata: " + strconv.FormatInt(s.started.UnixNano(), 10) + "\n\n") {
		return
	}
	ping := time.NewTicker(devPingEvery)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-stop.Done():
			return
		case <-ping.C:
			if !send(": ping\n\n") {
				return
			}
		case <-ch:
			if !send("event: reload\ndata: changed\n\n") {
				return
			}
		}
	}
}

// readUI reads a UI file: from disk in development mode, else the embedded
// copy.
func (s *Server) readUI(name string) ([]byte, error) {
	if s.dev != nil {
		return s.dev.read(name)
	}
	return readEmbeddedUI(name)
}
