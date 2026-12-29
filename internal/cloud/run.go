package cloud

import (
	"context"
	"errors"
	"flag"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/redact"
)

func (s *Server) export(w http.ResponseWriter, r *http.Request) {
	uid, wid, ok := s.access(r, true)
	if !ok {
		fail(w, 403, "forbidden")
		return
	}
	now := s.Now().Unix()
	session, err := s.authLookup(s.DB, r, now)
	if err != nil || session.userID != uid || !session.fresh(now) {
		fail(w, 403, "reauth_required")
		return
	}
	body, err := s.prepareExport(r, session, wid)
	if errors.Is(err, errWorkspace) || errors.Is(err, errExportDenied) {
		fail(w, 403, "access_denied")
		return
	}
	if err != nil {
		fail(w, 503, "export_unavailable")
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="agentsmith-history.json"`)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(body)
}

const serveUsage = "agentsmith cloud serve --config FILE"
const cloudUsage = serveUsage + "\n" + backupUsage + "\n" + restoreUsage + "\n" + historyUsage

func Main(args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "history":
			return history(args[1:])
		case "backup", "restore":
			return operations(args)
		case "serve":
			return serveCommand(args[1:])
		}
	}
	return cliutil.HelpOrUsage(args, os.Stdout, os.Stderr, cloudUsage)
}

func serveCommand(args []string) error {
	fs := flag.NewFlagSet("cloud serve", flag.ContinueOnError)
	path := fs.String("config", "", "service configuration")
	if err := cliutil.ParseOptions(fs, args, os.Stdout, os.Stderr, serveUsage); err != nil {
		return err
	}
	if *path == "" {
		return cliutil.Usagef("usage: %s", serveUsage)
	}
	if runtime.GOOS == "windows" {
		return cliutil.Usagef("run the hosted service on Linux or macOS")
	}
	c, err := loadConfig(*path)
	if err != nil {
		return errConfig
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serve(ctx, c)
}

func serve(ctx context.Context, c Config) error {
	if c.RailwayIngress {
		// Leave room for native resources and the OS in the small service tier.
		previous := debug.SetMemoryLimit(320 << 20)
		defer debug.SetMemoryLimit(previous)
	}
	if err := privateDir(c.DataDir); err != nil {
		return errConfig
	}
	unlock, err := lockData(c.DataDir)
	if err != nil {
		return errors.New("cannot obtain exclusive cloud storage lock")
	}
	defer unlock()
	db, err := openControl(ctx, c.DataDir)
	if err != nil {
		return errors.New("cloud storage initialization failed")
	}
	defer db.Close()
	s := &Server{Config: c, DB: db, Now: time.Now, Client: &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	if err := s.sweep(ctx); err != nil {
		return errors.New("cloud storage cleanup failed")
	}
	if err := s.reconcileDevices(ctx); err != nil {
		return errors.New("cloud device recovery failed")
	}
	if err := s.reconcileGitHub(ctx); err != nil {
		return errors.New("cloud repository recovery failed")
	}
	s.measureStorage(ctx)
	srv := &http.Server{Addr: c.Listen, Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 90 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10, ErrorLog: log.New(io.Discard, "", 0)}
	lifecycle, cancel := context.WithCancel(ctx)
	defer cancel()
	sampled := make(chan struct{})
	go s.monitorStorage(lifecycle, sampled)
	done := make(chan struct{})
	go func() { defer close(done); s.background(lifecycle) }()
	serverErr := make(chan error, 1)
	go func() { serverErr <- srv.ListenAndServe() }()
	var result error
	select {
	case <-ctx.Done():
		shutdown, finish := context.WithTimeout(context.Background(), 20*time.Second)
		defer finish()
		if err := srv.Shutdown(shutdown); err != nil {
			_ = srv.Close()
			result = errors.New("cloud shutdown timed out")
		}
		<-serverErr
	case <-serverErr:
		result = errors.New("cloud server stopped unexpectedly")
	}
	cancel()
	<-done
	<-sampled
	return result
}

func (s *Server) background(ctx context.Context) {
	logger := slog.New(redact.NewHandler(slog.NewJSONHandler(os.Stderr, nil)))
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	var next time.Time
	for {
		if !s.Now().Before(next) {
			if err := s.maintenance(ctx); err != nil {
				logger.Warn("cloud maintenance incomplete")
				next = s.Now().Add(time.Minute)
			} else {
				next = s.Now().Add(time.Hour)
			}
		}
		if s.plans.revocationError.Swap(false) {
			logger.Warn("cloud session revocation incomplete")
		}
		if s.plans.clientError.Swap(false) {
			logger.Warn("cloud plan client rejected by issuer")
		}
		if s.pressure.storageFull.Load() || !s.accountTX(s.Now(), 0) {
			logger.Warn("cloud capacity limited")
		} else if err := s.pollGitHub(ctx); err != nil && ctx.Err() == nil {
			logger.Warn("cloud repository refresh incomplete")
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *Server) maintenance(ctx context.Context) error {
	now := s.Now().Unix()
	for _, stmt := range []string{
		"DELETE FROM auth_challenges WHERE expires_at <= ?",
		"DELETE FROM sessions WHERE expires_at <= ?",
		"DELETE FROM team_audit WHERE at <= ? - 2592000",
	} {
		if _, err := s.DB.ExecContext(ctx, stmt, now); err != nil {
			return err
		}
	}
	return errors.Join(s.sweep(ctx), s.purgeDevices(ctx), s.reconcileGitHub(ctx), s.purgeTeams(ctx))
}
