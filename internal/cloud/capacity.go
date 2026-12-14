package cloud

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Pressure is shared across workspaces. The server never deletes data to
// create space. Keep capacity checks away from the per-request SQLite path.
type capacity struct {
	storageFull atomic.Bool
	txMu        sync.Mutex
	updated     time.Time
	available   float64
}

var errCloudFull = errors.New("cloud capacity reached")

const budgetPeriod = 31 * 24 * time.Hour

func dataBytes(ctx context.Context, dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// WAL and journal files can disappear while a measurement runs.
		if path != dir && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if path == dir && !entry.IsDir() {
			return fs.ErrInvalid
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() > 1<<62-total {
			return fs.ErrInvalid
		}
		total += info.Size()
		return nil
	})
	return total, err
}

func (s *Server) measureStorage(ctx context.Context) bool {
	budget := s.Config.StorageBudgetBytes
	if budget <= 0 {
		return false
	}
	used, err := dataBytes(ctx, s.Config.DataDir)
	full := err != nil || used >= budget-budget/10
	s.pressure.storageFull.Store(full)
	return full
}

// Reserve time for an orderly shutdown, without coupling disk sampling to
// upstream network requests or to dashboard refresh frequency.
func (s *Server) monitorStorage(ctx context.Context, done chan<- struct{}) {
	defer close(done)
	if s.Config.StorageBudgetBytes <= 0 {
		return
	}
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.measureStorage(ctx)
		}
	}
}

// A 31-day rate with a one-hour burst, not a billing counter. Account for
// writes already in flight as debt instead of truncating a response after
// state has changed. Restarting the process replenishes one burst only.
func (s *Server) accountTX(now time.Time, cost int64) bool {
	budget := s.Config.TXBudgetBytes
	if budget <= 0 {
		return true
	}
	c := &s.pressure
	c.txMu.Lock()
	defer c.txMu.Unlock()
	burst := float64(budget) / float64(budgetPeriod/time.Hour)
	if c.updated.IsZero() {
		c.available = burst
		c.updated = now
	} else if now.After(c.updated) {
		c.available = min(burst, c.available+float64(now.Sub(c.updated))*float64(budget)/float64(budgetPeriod))
		c.updated = now
	}
	c.available -= float64(cost)
	return c.available > 0
}

type countedResponse struct {
	http.ResponseWriter
	bytes int64
}

func (w *countedResponse) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (s *Server) overloaded(r *http.Request) bool {
	path := r.URL.Path
	// These routes must remain usable for sign-out, revocation and deletion,
	// even when reporting, enrollment and sync are paused.
	if r.Method == http.MethodDelete || path == "/api/logout" || path == "/connect/github/webhook" ||
		strings.HasSuffix(path, "/pair/deny") || strings.HasPrefix(path, "/auth/") ||
		path == "/api/account" || path == "/api/auth/providers" || path == "/api/workspaces" && r.Method == http.MethodGet {
		return false
	}
	if s.pressure.storageFull.Load() && (r.Method == http.MethodPost || path == ghCallback || path == "/connect/github/setup") {
		return true
	}
	if s.accountTX(s.Now(), 0) {
		return false
	}
	// A signed-in owner must still be able to open the removal controls.
	// Do not exempt anonymous asset traffic, history exports or job polling.
	if r.Method == http.MethodGet && (path == "/" || strings.HasSuffix(path, ".js") || strings.HasSuffix(path, ".css") ||
		strings.HasPrefix(path, "/brand/") || strings.HasPrefix(path, "/api/workspaces/") &&
		(strings.HasSuffix(path, "/members") || strings.HasSuffix(path, "/devices") || strings.Contains(path, "/devices/"))) {
		_, ok := s.user(r)
		return !ok
	}
	return true
}
