package cloud

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"sync"
)

const (
	freeDeviceLimit = 3
	proDeviceLimit  = 25
)

type accountPlan struct {
	Plan       string `json:"plan"`
	Used       int    `json:"used"`
	Limit      int    `json:"limit"`
	Verified   bool   `json:"verified"`
	UpgradeURL string `json:"upgrade_url"`
}

var (
	errPlanDenied  = errors.New("account denied")
	errDeviceLimit = errors.New("device limit")
)

func (s *Server) planRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/plan", s.accountPlan)
	m.HandleFunc("POST /api/plan/refresh", s.accountPlan)
}

// Never hold a control transaction or fleet lock over an entitlement lookup.
// An unverified result cannot carry forward Pro. An explicitly invalid
// account must not get Free access either.
func (s *Server) currentPlan(ctx context.Context, uid string, force bool) (accountPlan, error) {
	pro, verified, denied := s.resolvePlan(ctx, uid, force)
	if denied {
		return accountPlan{}, errPlanDenied
	}
	p := accountPlan{Plan: "free", Limit: freeDeviceLimit, Verified: verified}
	if verified && pro {
		p.Plan, p.Limit = "pro", proDeviceLimit
	}
	return p, nil
}

// Keep a fence only while this owner has outstanding admissions. Unlike a
// display cache slot, it cannot be evicted by an unrelated account. A later
// Pro lookup never upgrades an earlier Free or unverified decision.
type planWindow struct {
	refs         int // guarded by entitlementCache.mu
	mu           sync.Mutex
	free, denied uint64
}

type deviceAdmission struct {
	window       *planWindow
	free, denied uint64
	limit        int
}

func (c *entitlementCache) watch(uid string) (deviceAdmission, func()) {
	c.mu.Lock()
	if c.pending == nil {
		c.pending = make(map[string]*planWindow)
	}
	p := c.pending[uid]
	if p == nil {
		p = &planWindow{}
		c.pending[uid] = p
	}
	p.refs++
	c.mu.Unlock()

	p.mu.Lock()
	a := deviceAdmission{window: p, free: p.free, denied: p.denied}
	p.mu.Unlock()
	return a, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		p.refs--
		if p.refs == 0 {
			delete(c.pending, uid)
		}
	}
}

func (c *entitlementCache) restrict(uid string, denied bool) {
	c.mu.Lock()
	p := c.pending[uid]
	c.mu.Unlock()
	if p != nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.free++
		if denied {
			p.denied++
		}
	}
}

// Order the final control write against restrictions, never against a
// network request, a fleet lock acquisition or a different account.
func (a deviceAdmission) commit(write func(limit int) error) error {
	p := a.window
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.denied != a.denied {
		return errPlanDenied
	}
	if p.free != a.free {
		a.limit = freeDeviceLimit
	}
	return write(a.limit)
}

// Count active credentials, not heartbeats. The unique owner index makes
// each device chargeable to exactly one account, regardless of viewers.
// Restore retains history with disabled credentials that cannot report.
func planUsage(ctx context.Context, tx *sql.Tx, uid string) (int, error) {
	var used int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM members m
 JOIN workspaces w ON w.id=m.workspace_id
 JOIN device_credentials c ON c.workspace_id=w.id
 WHERE m.user_id=? AND m.role='owner' AND w.deleted_at IS NULL
 AND c.token_hash NOT GLOB 'disabled:*'`, uid).Scan(&used)
	return used, err
}

func (s *Server) accountPlan(w http.ResponseWriter, r *http.Request) {
	force := r.Method == http.MethodPost
	if force && !decode(w, r, &struct{}{}) {
		return
	}
	before, err := s.authLookup(s.DB, r, s.Now().Unix())
	if errors.Is(err, sql.ErrNoRows) {
		fail(w, 401, "unauthorized")
		return
	}
	if err != nil {
		fail(w, 500, "internal")
		return
	}
	p, err := s.currentPlan(r.Context(), before.userID, force)
	if err != nil {
		deviceError(w, err)
		return
	}
	ok := s.authTransaction(w, r, false, func(tx *sql.Tx, a authSession) error {
		if a.ID != before.ID || a.userID != before.userID {
			return sql.ErrNoRows
		}
		var err error
		p.Used, err = planUsage(r.Context(), tx, a.userID)
		return err
	})
	if ok {
		p.UpgradeURL = s.upgradeURL()
		if p.Plan == "pro" && s.Config.agentGridMode() {
			p.UpgradeURL = s.Config.AgentGridIssuer + "/account/billing"
		}
		send(w, 200, p)
	}
}
