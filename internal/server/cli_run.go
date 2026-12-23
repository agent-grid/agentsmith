package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/redact"
	"github.com/agent-grid/agentsmith/internal/store"
)

// newLogger returns the server logger: text to w, tokens redacted.
func newLogger(w io.Writer, debug bool) *slog.Logger {
	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	}
	return slog.New(redact.NewHandler(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})))
}

func (c *cli) run(args []string) error {
	fs := c.flagSet("run")
	dataDir := fs.String("data-dir", "", "data directory (default ~/.agentsmith/server, /var/lib/agentsmith as root)")
	listen := fs.String("listen", "", "listen address host:port (overrides server.json)")
	tlsCert := fs.String("tls-cert", "", "TLS certificate file (PEM)")
	tlsKey := fs.String("tls-key", "", "TLS key file (PEM)")
	demo := fs.Bool("demo", false, "in-memory database with fake data, loopback only, password \"demo\"")
	insecure := fs.Bool("insecure-http", false, "allow plain HTTP across the network for this run (encrypted overlay only)")
	debug := fs.Bool("debug", false, "log every request")
	dev := fs.Bool("dev", false, "local development: loopback only, one-time sign-in link, no GitHub polling, live reload")
	devUIDir := fs.String("dev-ui", "", "with --dev: serve the UI from this checkout (or its web/static) and reload on change; also "+devUIEnv)
	devSignInFile := fs.String("dev-signin-file", "", "with --dev: also write the one-time sign-in link to this file (0600)")
	if err := c.parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return cliutil.Usagef("unexpected argument; run `agentsmith server run -h`")
	}
	if (*tlsCert == "") != (*tlsKey == "") {
		return cliutil.Usagef("--tls-cert and --tls-key go together")
	}
	if (*devUIDir != "" || *devSignInFile != "") && !*dev {
		return cliutil.Usagef("--dev-ui and --dev-signin-file need --dev")
	}

	var cfg Config
	var st *store.Store
	var err error
	if *demo {
		cfg = Config{Listen: defaultListen, Demo: true}
		if *dataDir != "" {
			cfg.DataDir = *dataDir
		}
		if *listen != "" {
			cfg.Listen = *listen
		}
		if err := validListen(cfg.Listen); err != nil {
			return err
		}
		if !isLoopbackListen(cfg.Listen) {
			return cliutil.Usagef("--demo only listens on a loopback address")
		}
		cfg.PublicURL = "http://" + cfg.Listen
	} else {
		dir, err := resolveDataDir(*dataDir)
		if err != nil {
			return err
		}
		if err := securePaths(dir); err != nil {
			return err
		}
		if cfg, err = loadConfig(dir); err != nil {
			return err
		}
		// plain_http_ok was given for the stored address only.
		if *listen != "" && *listen != cfg.Listen {
			cfg.Listen, cfg.PlainHTTPOK = *listen, false
		}
		if err := validListen(cfg.Listen); err != nil {
			return err
		}
	}
	if *tlsCert != "" {
		cfg.TLSCert, cfg.TLSKey = *tlsCert, *tlsKey
	}
	if *insecure {
		cfg.PlainHTTPOK = true
	}
	if *dev {
		if !devListenOK(cfg.Listen) {
			return cliutil.Usagef("--dev only listens on 127.0.0.1, ::1 or localhost; pass --listen 127.0.0.1:PORT")
		}
		if !devPublicURLOK(cfg.PublicURL) {
			return cliutil.Usagef("--dev refuses this data dir: its public_url is not 127.0.0.1, ::1 or localhost, so it may be a production config behind a proxy; use --demo or a data dir of its own")
		}
		cfg.Dev, cfg.DevUI, cfg.DevSignInFile = true, *devUIDir, *devSignInFile
		if cfg.DevUI == "" {
			cfg.DevUI = os.Getenv(devUIEnv)
		}
	}
	if cfg.TLSCert != "" && strings.HasPrefix(cfg.PublicURL, "http://") {
		cfg.PublicURL = httpsPublicURL(cfg.PublicURL)
		fmt.Fprintf(c.stderr, "note: TLS is on, so the public URL is %s\n", cfg.PublicURL)
	}
	if cfg.transportRefused() {
		return fmt.Errorf("refusing to start: %s and plain HTTP was not allowed. "+
			"Use it only over an encrypted overlay and say so (`server init --tailscale` or --insecure-http, or `server run --insecure-http`), "+
			"or serve HTTPS with --tls-cert/--tls-key", cfg.transportProblem())
	}
	if cfg.Demo {
		if st, err = store.Open(store.Memory); err != nil {
			return err
		}
	} else if st, err = openStore(cfg.DataDir); err != nil {
		return err
	}
	defer st.Close()

	log := newLogger(c.stderr, *debug)
	srv, err := New(cfg, st, log)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if cfg.Demo {
		if err := setAdminPassword(ctx, st, "demo"); err != nil {
			return err
		}
		if err := srv.seedDemo(ctx); err != nil {
			return fmt.Errorf("seeding demo data: %w", err)
		}
	}
	tls := cfg.TLSCert != ""
	if srv.dev != nil {
		if srv.dev.static != "" {
			log.Warn("dev UI from disk: --dev on (sign-in by one-time link, no GitHub polling, live reload); never in production", "dir", srv.dev.static)
		} else {
			log.Warn("dev mode: --dev on (sign-in by one-time link, no GitHub polling, live reload); never in production")
		}
	}
	if p := cfg.transportProblem(); p != "" {
		log.Warn("plain HTTP crosses the network: "+p+"; use it only over an encrypted overlay such as Tailscale or WireGuard", "listen", cfg.Listen)
	}

	// Bind exactly the stored address; on failure exit non-zero so the
	// service manager restarts us (e.g. Tailscale not up yet after boot).
	listenTCP := net.Listen
	if c.listen != nil {
		listenTCP = c.listen
	}
	ln, err := listenTCP("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("cannot listen on %s: %w (is another server running, or did this machine's address change? "+
			"fix the address with `agentsmith server init --force ...` or --listen)", cfg.Listen, err)
	}
	// Serve closes ln, but ServeTLS returns without doing so when the
	// certificate cannot be loaded.
	defer ln.Close()
	hs := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	bgCtx, stopBG := context.WithCancel(ctx)
	srv.Start(bgCtx)
	// On every way out, stop the background loops and wait for them before
	// the deferred st.Close, so none writes the database after it is closed.
	defer func() {
		stopBG()
		srv.Wait()
	}()
	errc := make(chan error, 1)
	go func() {
		if tls {
			errc <- hs.ServeTLS(ln, cfg.TLSCert, cfg.TLSKey)
		} else {
			errc <- hs.Serve(ln)
		}
	}()
	log.Info("agentsmith server listening", "listen", cfg.Listen, "public_url", cfg.PublicURL, "tls", tls, "demo", cfg.Demo)
	if cfg.Demo {
		fmt.Fprintf(c.stdout, "Demo server on %s (password: demo)\n", cfg.PublicURL)
	}
	if srv.dev != nil {
		link, err := srv.PublishDevSignIn()
		if err != nil {
			return fmt.Errorf("cannot write --dev-signin-file: %w", err)
		}
		if cfg.DevSignInFile != "" {
			defer os.Remove(cfg.DevSignInFile)
		}
		// stdout, never the log: the link is a credential for this run.
		fmt.Fprintf(c.stdout, "Dev sign-in link (one use; restart for a new one): %s\n", link)
	}

	var serveErr error
	served := false // errc has been read
	select {
	case serveErr = <-errc:
		served = true
		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
	case <-ctx.Done():
		log.Info("shutting down")
	}
	// Also after a serve error: let in-flight requests finish before the
	// store closes.
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := hs.Shutdown(sctx); err != nil {
		_ = hs.Close()
		if serveErr == nil {
			serveErr = err
		}
	}
	if !served {
		// Shutdown made Serve return; wait for its goroutine, but not
		// forever: ServeTLS may still be blocked reading the certificate,
		// and once it gets past that it finds the server shut down and
		// returns without serving or touching the store.
		select {
		case <-errc:
		case <-time.After(5 * time.Second):
			log.Warn("serve goroutine still starting at shutdown; exiting without it")
		}
	}
	return serveErr
}
