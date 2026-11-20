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
	"syscall"
	"time"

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
	debug := fs.Bool("debug", false, "log every request")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if (*tlsCert == "") != (*tlsKey == "") {
		return errors.New("--tls-cert and --tls-key go together")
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
			return errors.New("--demo only listens on a loopback address")
		}
		cfg.PublicURL = "http://" + cfg.Listen
		if st, err = store.Open(store.Memory); err != nil {
			return err
		}
	} else {
		dir, err := resolveDataDir(*dataDir)
		if err != nil {
			return err
		}
		if cfg, err = loadConfig(dir); err != nil {
			return err
		}
		if *listen != "" {
			cfg.Listen = *listen
		}
		if err := validListen(cfg.Listen); err != nil {
			return err
		}
		if st, err = openStore(dir); err != nil {
			return err
		}
	}
	defer st.Close()
	if *tlsCert != "" {
		cfg.TLSCert, cfg.TLSKey = *tlsCert, *tlsKey
	}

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
	if !tls && !isLoopbackListen(cfg.Listen) {
		if cfg.PlainHTTPOK {
			log.Warn("serving plain HTTP on a non-loopback address; use it only over an encrypted overlay such as Tailscale or WireGuard", "listen", cfg.Listen)
		} else {
			log.Warn("serving plain HTTP on a non-loopback address without plain_http_ok; join tokens are disabled until you re-run `server init` with --tailscale or --insecure-http, or serve TLS", "listen", cfg.Listen)
		}
	} else if cfg.plainHTTPRefused() {
		log.Warn("public_url is plain HTTP on a non-loopback address without plain_http_ok; join tokens are disabled", "public_url", cfg.PublicURL)
	}

	// Bind exactly the stored address; on failure exit non-zero so the
	// service manager restarts us (e.g. Tailscale not up yet after boot).
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("cannot listen on %s: %w (is another server running, or did this machine's address change? "+
			"fix the address with `agentsmith server init --force ...` or --listen)", cfg.Listen, err)
	}
	hs := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	srv.Start(ctx)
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

	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return hs.Shutdown(sctx)
}
