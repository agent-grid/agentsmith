package server

// Development mode (`server run --dev [--dev-ui DIR]`, SPEC.md §8
// "Development"), for a developer's own machine:
//
//   - it listens on loopback only (checked by `server run` and again here);
//   - GET / signs the single admin in, so no password is needed;
//   - GitHub polling is off and the session cookie has its own name;
//   - the page reloads itself when the server restarts and, with --dev-ui,
//     when a UI file under DIR changes; the UI is then read from disk.
//
// `service install` refuses the flags and `server doctor` warns while it is
// on.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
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
)

// devReloadTag is what dev mode adds to index.html: a same-origin script, so
// the CSP needs no inline exception.
const devReloadTag = `<script src="__dev/reload.js"></script>`

// devReloadJS reloads the page on a "reload" event, and when the server
// restarted (its "hello" changed). Without a session the stream is refused;
// it retries with backoff so it connects once the user logs in.
const devReloadJS = `// agentsmith server run --dev-ui: live reload. Never served in production.
(() => {
  let boot = null;
  let wait = 1000;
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
      setTimeout(connect, wait);
      wait = Math.min(wait * 2, 10000);
    };
  };
  connect();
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
}

// newDevUI resolves DIR: a checkout of this repository (DIR/web/static, plus
// DIR/docs/diagrams when present) or the static directory itself
// (DIR/index.html).
// An empty dir keeps the embedded UI.
func newDevUI(dir string) (*devUI, error) {
	d := &devUI{every: devPollEvery, subs: map[chan struct{}]struct{}{}, ctx: context.Background()}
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
	if i := bytes.Index(bytes.ToLower(page), []byte("</head>")); i >= 0 {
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

func (d *devUI) subscribe() (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	d.mu.Lock()
	d.subs[ch] = struct{}{}
	d.mu.Unlock()
	return ch, func() {
		d.mu.Lock()
		delete(d.subs, ch)
		d.mu.Unlock()
	}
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
	if !isLoopbackListen(s.Cfg.Listen) {
		return errors.New("--dev only listens on a loopback address (127.0.0.1, ::1 or localhost)")
	}
	d, err := newDevUI(s.Cfg.DevUI)
	if err != nil {
		return err
	}
	s.dev = d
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

// devAutoSignIn gives a request for the dashboard page a session for the
// single admin when it has none: --dev on a loopback listen address, from a
// loopback client, only. The Host check has already run. It reports
// whether it set a cookie.
func (s *Server) devAutoSignIn(w http.ResponseWriter, r *http.Request) bool {
	if s.dev == nil || !s.Cfg.Dev || !isLoopbackListen(s.Cfg.Listen) || !isLoopbackHost(clientIP(r)) || s.hasSession(r) {
		return false
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		s.Log.Error("dev sign-in failed", "err", err)
		return false
	}
	id := base64.RawURLEncoding.EncodeToString(raw)
	now := s.Now()
	if err := s.Store.CreateSession(r.Context(), hashToken(id), now, now.Add(sessionTTL)); err != nil {
		s.Log.Error("dev sign-in failed", "err", err)
		return false
	}
	http.SetCookie(w, &http.Cookie{
		Name: s.cookieName(), Value: id, Path: "/", MaxAge: int(sessionTTL.Seconds()),
		HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode,
	})
	s.Log.Info("dev: signed the admin in without a password", "ip", clientIP(r))
	return true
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
	rc := http.NewResponseController(w)
	// The server's WriteTimeout would cut the stream; it ends with the
	// request or the server instead.
	_ = rc.SetWriteDeadline(time.Time{})
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	ch, unsubscribe := s.dev.subscribe()
	defer unsubscribe()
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
