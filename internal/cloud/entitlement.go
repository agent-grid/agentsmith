package cloud

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Fixed-size, direct-mapped display cache. A collision costs a lookup.
// A slot serializes lookups so a late response cannot replace a newer one.
type entitlementCache struct {
	slots           [1024]entitlementSlot
	clientError     atomic.Bool
	revocationError atomic.Bool
	mu              sync.Mutex
	pending         map[string]*planWindow
}

type entitlementSlot struct {
	once          sync.Once
	gate          chan struct{}
	uid, sessions string
	checked       int64
	pro           bool
}

func (s *Server) upgradeURL() string {
	if !s.Config.agentGridMode() {
		return ""
	}
	return s.Config.AgentGridIssuer + "/pricing"
}

func (s *Server) resolvePlan(ctx context.Context, uid string, force bool) (pro, verified, denied bool) {
	// Publish a restriction before releasing the lookup gate. An admission
	// may still be waiting on a different workspace after its own lookup.
	var gate chan struct{}
	defer func() {
		if denied || !verified || !pro {
			s.plans.restrict(uid, denied)
		}
		if gate != nil {
			<-gate
		}
	}()
	if s.planResolver != nil {
		return s.planResolver(ctx, uid, force)
	}
	if !s.Config.agentGridMode() {
		return false, true, false
	}
	if !s.Config.validLogin() || uid == "" {
		return false, false, true
	}

	key := sha256.Sum256([]byte(uid))
	slot := &s.plans.slots[int(key[0])*4+int(key[1]&3)]
	slot.once.Do(func() { slot.gate = make(chan struct{}, 1) })
	lookup, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	select {
	case slot.gate <- struct{}{}:
		gate = slot.gate
	case <-lookup.Done():
		return false, false, false
	}

	// Capture non-secret session handles before the external request. Sign-in
	// can replace the grant and issue a session within the same second, so
	// created_at alone cannot fence late denials or invalidate old cache hits.
	var subject, handles string
	prefix := s.Config.authPrefix()
	err := s.DB.QueryRowContext(lookup, `SELECT subject,
 (SELECT json_group_array(id ORDER BY id) FROM sessions
  WHERE user_id=i.user_id AND expires_at>? AND substr(token_hash,1,length(?))=?)
 FROM identities i WHERE user_id=? AND provider='agentgrid'`, s.Now().Unix(), prefix, prefix, uid).Scan(&subject, &handles)
	if err != nil {
		slot.uid = ""
		return false, false, errors.Is(err, sql.ErrNoRows)
	}
	sub, ok := strings.CutPrefix(subject, digest(s.Config.AgentGridIssuer)+":")
	if !ok || sub == "" || len(sub) > 255 {
		return false, false, true
	}
	for _, c := range sub {
		if c < '!' || c > '~' {
			return false, false, true
		}
	}
	now := s.Now().Unix()
	snapshot := digest(handles)
	if !force && slot.uid == uid && slot.sessions == snapshot && now >= slot.checked && now-slot.checked < 300 {
		return slot.pro, true, false
	}
	slot.uid = ""
	started := now
	pro, checked, revoked := s.lookupEntitlement(lookup, sub)
	if revoked {
		// A disconnected browser must not interrupt revocation. Preserve devices
		// and history. A new verified login can establish a fresh grant.
		cleanup, finish := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer finish()
		if _, err := s.DB.ExecContext(cleanup, "DELETE FROM sessions WHERE user_id=? AND id IN (SELECT value FROM json_each(?))", uid, handles); err != nil {
			s.plans.revocationError.Store(true)
		}
		return false, false, true
	}
	now = s.Now().Unix()
	// Bound the issuer timestamp to this lookup, allowing two seconds of clock skew.
	if checked <= 0 || checked > now+2 || checked < started-2 || lookup.Err() != nil {
		return false, false, false
	}
	slot.uid, slot.sessions, slot.checked, slot.pro = uid, snapshot, min(now, checked), pro
	return pro, true, false
}

func (s *Server) lookupEntitlement(ctx context.Context, sub string) (pro bool, checked int64, revoked bool) {
	c := s.Config
	body, _ := json.Marshal(map[string]string{"sub": sub})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.AgentGridIssuer+"/api/v1/agentsmith/plan", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.SetBasicAuth(c.AgentGridClientID, c.AgentGridClientSecret)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-store")
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if s.Client != nil {
		client.Transport = s.Client.Transport
	}
	res, err := client.Do(req)
	if err != nil {
		return
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case 400, 401:
		s.plans.clientError.Store(true)
		return
	case 200, 404:
	default:
		return
	}
	if len(res.Header.Values("Content-Type")) != 1 || len(res.Header.Values("Cache-Control")) != 1 ||
		!strings.EqualFold(strings.TrimSpace(res.Header.Get("Cache-Control")), "no-store") {
		return
	}
	typ, params, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || typ != "application/json" || len(params) != 0 && (len(params) != 1 || !strings.EqualFold(params["charset"], "utf-8")) {
		return
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 4097))
	var reply oidcObject
	if err != nil || len(data) > 4096 || !authObject(data, &reply) {
		return
	}
	if res.StatusCode == 404 {
		return false, 0, len(reply) == 2 && reply.str("error") == "not_found" && reply.str("code") == "agentsmith_grant_not_found"
	}
	plan := reply.str("plan")
	if len(reply) != 2 || (plan != "free" && plan != "pro") {
		return
	}
	return plan == "pro", reply.timestamp("checkedAt"), false
}
