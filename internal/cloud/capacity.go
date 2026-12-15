package cloud

import (
	"context"
	"database/sql"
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
// create space. Keep disk scans away from the per-request SQLite path.
type capacity struct {
	storageFull atomic.Bool
	txMu        sync.Mutex
	tx          [txClasses]txPool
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

// Keep independent reserves for verified reports and the reads needed for
// removal. Anonymous traffic, including forged sessions, gets only the public
// pool. These are operational weights, independent of the account's plan.
type txClass int

const (
	txPublic txClass = iota
	txDashboard
	txRemoval
	txHeartbeat
	txClasses
	txKeys    = 16384
	txHeaders = 512
)

var txPercent = [txClasses]int{txPublic: 15, txDashboard: 40, txRemoval: 20, txHeartbeat: 25}

type txBucket struct {
	updated   time.Time
	available float64
	inFlight  int
}

func (b *txBucket) refill(now time.Time, burst float64) {
	if b.updated.IsZero() {
		b.available = burst
		b.updated = now
	} else if now.After(b.updated) {
		b.available = min(burst, b.available+float64(now.Sub(b.updated))/float64(time.Hour)*burst)
		b.updated = now
	}
}

type txPool struct {
	shared txBucket
	actors map[string]*txBucket
	sweep  time.Time
}

func (p *txPool) prune(now time.Time, actorBurst float64) {
	if p.actors == nil {
		p.actors = make(map[string]*txBucket)
	}
	if now.Before(p.sweep) {
		return
	}
	p.sweep = now.Add(time.Minute)
	// Reclaim one-off sources as soon as their burst has replenished.
	// A bucket at maximum debt needs at most two idle hours.
	for key, b := range p.actors {
		if b.inFlight == 0 && b.available+now.Sub(b.updated).Hours()*actorBurst >= actorBurst {
			delete(p.actors, key)
		}
	}
}

// A transfer holds the original buckets through completion. No lock is
// held during session lookup, handler execution or response writes.
type transfer struct {
	pool            *txPool
	source, account *txBucket
	burst           float64
}

func (s *Server) txBurst(class txClass) float64 {
	return float64(s.Config.TXBudgetBytes) / float64(budgetPeriod/time.Hour) * float64(txPercent[class]) / 100
}

// The background repository poller checks dashboard pressure only.
func (s *Server) accountTX(now time.Time, cost int64) bool {
	if s.Config.TXBudgetBytes <= 0 {
		return true
	}
	c := &s.pressure
	c.txMu.Lock()
	defer c.txMu.Unlock()
	t := transfer{pool: &c.tx[txDashboard], burst: s.txBurst(txDashboard)}
	t.charge(now, cost)
	return t.pool.shared.available > 0
}

func (s *Server) beginTX(now time.Time, class txClass, source, uid string) (transfer, bool) {
	c := &s.pressure
	c.txMu.Lock()
	defer c.txMu.Unlock()
	p := &c.tx[class]
	burst := s.txBurst(class)
	p.shared.refill(now, burst)
	if p.shared.available <= 0 {
		return transfer{}, false
	}
	p.prune(now, burst/4)
	srcKey, userKey := "s:"+source, "u:"+uid
	t := transfer{pool: p, burst: burst, source: p.actors[srcKey]}
	if uid != "" {
		t.account = p.actors[userKey]
	}
	// Reject before allocating either key. Rotating addresses on an empty
	// account (or sessions behind one empty source) cannot fill the table.
	missing := 0
	if t.source == nil {
		missing++
	}
	if uid != "" && t.account == nil {
		missing++
	}
	if len(p.actors)+missing > txKeys {
		return transfer{}, false
	}
	for _, b := range []*txBucket{t.source, t.account} {
		if b != nil {
			b.refill(now, burst/4)
			if b.available <= 0 {
				return transfer{}, false
			}
		}
	}
	if t.source == nil {
		t.source = &txBucket{}
		p.actors[srcKey] = t.source
	}
	if uid != "" && t.account == nil {
		t.account = &txBucket{}
		p.actors[userKey] = t.account
	}
	t.source.inFlight++
	if t.account != nil {
		t.account.inFlight++
	}
	// Reserve the header estimate before dispatch, including for concurrent
	// requests whose response sizes are not yet known.
	t.charge(now, txHeaders)
	return t, true
}

// Charge the full response to both actors, up to an hour of debt. Only
// their remaining allowance can be spent from the pool. Even concurrent
// oversized exports cannot debit another tenant's share. Never truncate
// a response after a mutation has committed.
func (t transfer) charge(now time.Time, cost int64) {
	shared := &t.pool.shared
	shared.refill(now, t.burst)
	debit := float64(cost)
	for _, b := range []*txBucket{t.source, t.account} {
		if b != nil {
			b.refill(now, t.burst/4)
			debit = min(debit, max(0, b.available))
			b.available = max(-t.burst/4, b.available-float64(cost))
		}
	}
	shared.available = max(-t.burst/60, shared.available-debit)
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

func (s *Server) finishTX(t transfer, cost int64) {
	now := s.Now()
	s.pressure.txMu.Lock()
	defer s.pressure.txMu.Unlock()
	t.charge(now, cost)
	t.source.inFlight--
	if t.account != nil {
		t.account.inFlight--
	}
}

// Essential, small control responses never incur debt against ordinary
// traffic. Ingress limits and all handler authorization checks still apply.
func protectedTX(r *http.Request) bool {
	path := r.URL.Path
	switch r.Method {
	case http.MethodDelete:
		return true
	case http.MethodPost:
		return path == "/api/logout" || path == "/api/recovery" || path == "/connect/github/webhook" || strings.HasSuffix(path, "/pair/deny")
	case http.MethodGet:
		return strings.HasPrefix(path, "/auth/") || path == "/api/auth/providers"
	}
	return false
}

func (s *Server) storageBlocked(r *http.Request) bool {
	path := r.URL.Path
	return s.pressure.storageFull.Load() && (r.Method == http.MethodPost || path == ghCallback || path == "/connect/github/setup") &&
		!protectedTX(r) && removalReadWorkspace(r) == ""
}

func removalReadWorkspace(r *http.Request) string {
	path, ok := strings.CutPrefix(r.URL.Path, "/api/workspaces/")
	wid, route, found := strings.Cut(path, "/")
	if !ok || !found || !workspacePattern.MatchString(wid) {
		return ""
	}
	if r.Method == http.MethodGet && route == "github" || r.Method == http.MethodPost && route == "pair/lookup" {
		return wid
	}
	return ""
}

func removalUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "30")
	fail(w, 503, "capacity")
}

// Only after dashboard admission fails. Reserve the response just like
// other removal reads. Never dispatch the ordinary dashboard handler on
// that allowance, even if pressure clears before the request runs.
func (s *Server) beginRemovalTX(r *http.Request, source, uid string) (http.HandlerFunc, transfer, bool) {
	wid := removalReadWorkspace(r)
	if wid == "" || uid == "" || deviceOwner(r.Context(), s.DB, uid, wid) != nil {
		return nil, transfer{}, false
	}
	t, ok := s.beginTX(s.Now(), txRemoval, source, uid)
	if !ok {
		return nil, transfer{}, false
	}
	return func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("wid", wid)
		if r.Method == http.MethodPost {
			s.lookupDevice(w, r, true)
			return
		}
		s.ghRemovalView(w, r)
	}, t, true
}

// The nil options tag is the same disconnect-only proof used during a
// provider outage. No remote verification, token refresh or job reads.
func (s *Server) ghRemovalView(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uid, wid, ok := s.access(r, true)
	if !ok {
		fail(w, 403, "forbidden")
		return
	}
	a, err := s.ghLink(ctx, wid, uid)
	if err != nil || a.owner != uid {
		removalUnavailable(w)
		return
	}
	v := ghEmpty()
	v.Stale, v.Error = true, "capacity"
	err = s.fleet(ctx, wid, func(db *sql.DB) error {
		current, err := s.ghLink(ctx, wid, uid)
		if err != nil || !a.sameLink(current) {
			return ghDenied
		}
		_, history, err := ghReadRepos(ctx, db, nil)
		if err != nil {
			return err
		}
		v.SelectionVersion = a.selectionVersion(history, a.selectionTag(nil))
		return nil
	})
	if err != nil {
		removalUnavailable(w)
		return
	}
	if current, id, ok := s.access(r, true); !ok || current != uid || id != wid {
		fail(w, 403, "forbidden")
		return
	}
	send(w, 200, v)
}

// Use server-verified identity only. A session cookie must never select a
// reporting budget. This lookup grants no access: handlers reauthenticate
// and recheck authorization, including after waiting for a fleet lock.
func (s *Server) txIdentity(r *http.Request) (txClass, string) {
	path := r.URL.Path
	if strings.HasPrefix(path, "/report/v1/") {
		if r.Method == http.MethodPost && path == "/report/v1/heartbeat" {
			value, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if ok && len(r.Header.Values("Authorization")) == 1 && validDeviceSecret(value) {
				var uid string
				err := s.DB.QueryRowContext(r.Context(), `SELECT m.user_id FROM device_credentials c
 JOIN workspaces w ON w.id=c.workspace_id AND w.deleted_at IS NULL
 JOIN members m ON m.workspace_id=c.workspace_id AND m.role='owner'
 WHERE c.token_hash=?`, digest(value)).Scan(&uid)
				if err == nil {
					return txHeartbeat, uid
				}
			}
		}
		return txPublic, ""
	}
	uid, ok := s.user(r)
	if !ok {
		return txPublic, ""
	}
	if r.Method == http.MethodGet && (path == "/api/account" || path == "/api/workspaces" ||
		path == "/" || strings.HasSuffix(path, ".js") || strings.HasSuffix(path, ".css") ||
		strings.HasPrefix(path, "/brand/") || strings.HasPrefix(path, "/api/workspaces/") &&
		(strings.HasSuffix(path, "/members") || strings.HasSuffix(path, "/devices") || strings.Contains(path, "/devices/"))) {
		return txRemoval, uid
	}
	return txDashboard, uid
}
