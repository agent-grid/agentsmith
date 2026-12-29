package cloud

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"
)

const authSchema = `
CREATE TABLE IF NOT EXISTS users(
    id TEXT PRIMARY KEY,
    created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS identities(
    provider TEXT NOT NULL,
    subject TEXT NOT NULL,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    PRIMARY KEY(provider,subject),
    UNIQUE(user_id,provider)
);
CREATE TABLE IF NOT EXISTS sessions(
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash TEXT NOT NULL UNIQUE,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    authenticated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS sessions_user ON sessions(user_id);
CREATE INDEX IF NOT EXISTS sessions_expiry ON sessions(expires_at);
CREATE TABLE IF NOT EXISTS auth_challenges(
    state_hash TEXT PRIMARY KEY,
    browser_hash TEXT NOT NULL,
    provider TEXT NOT NULL,
    intent TEXT NOT NULL,
    consumed INTEGER NOT NULL DEFAULT 0,
    session_id TEXT REFERENCES sessions(id) ON DELETE CASCADE,
    expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS auth_challenges_session ON auth_challenges(session_id);
CREATE INDEX IF NOT EXISTS auth_challenges_expiry ON auth_challenges(expires_at);
CREATE TABLE IF NOT EXISTS recovery_codes(
    code_hash TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS recovery_user ON recovery_codes(user_id);
`

const (
	authCookie       = "__Host-cloud_session"
	authFlowCookie   = "__Host-cloud_auth"
	authLifetime     = 14 * 24 * time.Hour
	authFreshness    = 10 * time.Minute
	authFlowLifetime = 10 * time.Minute
)

func (s *Server) authRoutes(m *http.ServeMux) {
	login := &authRouter{Server: s}
	m.HandleFunc("GET /api/auth/providers", s.authProviders)
	m.HandleFunc("GET /auth/{provider}/start", login.authStart)
	m.HandleFunc("GET /auth/{provider}/callback", login.authCallback)
	m.HandleFunc("POST /api/logout", s.authLogout)
	m.HandleFunc("GET /api/account", s.authAccount)
	m.HandleFunc("DELETE /api/sessions/{id}", s.authRevoke)
	if !s.Config.agentGridMode() {
		m.HandleFunc("DELETE /api/identities/{provider}", s.authUnlink)
		m.HandleFunc("POST /api/recovery/codes", s.authCodes)
		m.HandleFunc("POST /api/recovery", s.authRecover)
	}
}

func (s *Server) authProviders(w http.ResponseWriter, r *http.Request) {
	if !s.Config.validLogin() {
		fail(w, 503, "auth_unavailable")
		return
	}
	providers := []string{"google", "github"}
	if s.Config.agentGridMode() {
		providers = []string{"agentgrid"}
	}
	send(w, 200, map[string][]string{"providers": providers})
}

// Lax lets the provider's top-level GET callback present the initiating
// session. Browser writes additionally require the configured Origin and JSON.
func setAuthCookie(w http.ResponseWriter, name, value string, lifetime time.Duration) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", HttpOnly: true, Secure: true,
		SameSite: http.SameSiteLaxMode, MaxAge: int(lifetime / time.Second)})
}

func clearAuthCookie(w http.ResponseWriter, name string) {
	setAuthCookie(w, name, "", -time.Second)
}

func authCookieValue(r *http.Request, name string) string {
	cookies := r.CookiesNamed(name)
	if len(cookies) != 1 {
		return ""
	}
	return cookies[0].Value
}

type authSession struct {
	ID              string `json:"id"`
	Current         bool   `json:"current"`
	CreatedAt       int64  `json:"created_at"`
	ExpiresAt       int64  `json:"expires_at"`
	userID          string
	authenticatedAt int64
}

func (a authSession) fresh(now int64) bool {
	return a.authenticatedAt > 0 && now >= a.authenticatedAt && now-a.authenticatedAt < int64(authFreshness/time.Second) && now < a.ExpiresAt
}

type authQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Bind both sessions and challenges to this deployment without changing
// the control schema. Direct-mode hashes retain their original format.
func (c Config) authPrefix() string {
	if !c.agentGridMode() {
		return ""
	}
	return "agentgrid:" + digest(c.Origin+"\x00"+c.AgentGridIssuer+"\x00"+c.AgentGridClientID) + ":"
}

func (c Config) authHash(value string) string {
	return c.authPrefix() + digest(value)
}

type authPrefixKey struct{}

// The GitHub App also reads the session in its own transactions.
func (s *Server) bindAuthRequest(r *http.Request) *http.Request {
	prefix := s.Config.authPrefix()
	if bound, _ := r.Context().Value(authPrefixKey{}).(string); bound == prefix {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), authPrefixKey{}, prefix))
}

func (s *Server) authLookup(q authQuerier, r *http.Request, now int64) (authSession, error) {
	return authLookup(q, s.bindAuthRequest(r), now)
}

func authLookup(q authQuerier, r *http.Request, now int64) (a authSession, err error) {
	prefix, _ := r.Context().Value(authPrefixKey{}).(string)
	token := authCookieValue(r, authCookie)
	if token == "" {
		return a, sql.ErrNoRows
	}
	err = q.QueryRowContext(r.Context(), `SELECT id,user_id,created_at,expires_at,authenticated_at FROM sessions
        WHERE token_hash=? AND expires_at>? AND created_at<=?`, prefix+digest(token), now, now).
		Scan(&a.ID, &a.userID, &a.CreatedAt, &a.ExpiresAt, &a.authenticatedAt)
	return a, err
}

func (s *Server) user(r *http.Request) (string, bool) {
	a, err := s.authLookup(s.DB, r, s.Now().Unix())
	return a.userID, err == nil
}

func (s *Server) fresh(r *http.Request) bool {
	now := s.Now().Unix()
	a, err := s.authLookup(s.DB, r, now)
	return err == nil && a.fresh(now)
}

// The public session ID is only a revocation handle. The independent bearer
// value goes to the browser after commit, and never into a JSON response.
func newAuthSession(ctx context.Context, tx *sql.Tx, userID string, now, expires, authenticated int64) (string, error) {
	return Config{}.newAuthSession(ctx, tx, userID, now, expires, authenticated)
}

func (c Config) newAuthSession(ctx context.Context, tx *sql.Tx, userID string, now, expires, authenticated int64) (string, error) {
	token := secret()
	_, err := tx.ExecContext(ctx, `INSERT INTO sessions(id,user_id,token_hash,created_at,expires_at,authenticated_at)
        VALUES(?,?,?,?,?,?)`, randomID(), userID, c.authHash(token), now, expires, authenticated)
	return token, err
}

// Authenticate and mutate in the same control transaction. A concurrent
// logout, recovery or unlink cannot leave an already revoked session usable.
func (s *Server) authTransaction(w http.ResponseWriter, r *http.Request, requireFresh bool, fn func(*sql.Tx, authSession) error) bool {
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		fail(w, 500, "internal")
		return false
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	a, err := s.authLookup(tx, r, now)
	if errors.Is(err, sql.ErrNoRows) {
		fail(w, 401, "unauthorized")
		return false
	}
	if err == nil && requireFresh && !a.fresh(now) {
		fail(w, 403, "reauth_required")
		return false
	}
	if err == nil {
		err = fn(tx, a)
	}
	if err == nil {
		err = tx.Commit()
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		fail(w, 404, "not_found")
	case errors.Is(err, errDeletionScope):
		fail(w, 409, "deletion_scope_changed")
	case errors.Is(err, errLastProvider):
		fail(w, 409, "last_provider")
	case err != nil:
		fail(w, 500, "internal")
	}
	return err == nil
}

func (s *Server) authAccount(w http.ResponseWriter, r *http.Request) {
	providers := []string{}
	sessions := []authSession{}
	var id string
	var fresh bool
	ok := s.authTransaction(w, r, false, func(tx *sql.Tx, a authSession) error {
		now := s.Now().Unix()
		id, fresh = a.userID, a.fresh(now)
		rows, err := tx.QueryContext(r.Context(), `SELECT provider FROM identities WHERE user_id=? ORDER BY provider`, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				return err
			}
			providers = append(providers, p)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows, err = tx.QueryContext(r.Context(), `SELECT id,created_at,expires_at FROM sessions
            WHERE user_id=? AND expires_at>? ORDER BY created_at DESC,id`, id, now)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var session authSession
			if err := rows.Scan(&session.ID, &session.CreatedAt, &session.ExpiresAt); err != nil {
				return err
			}
			session.Current = session.ID == a.ID
			sessions = append(sessions, session)
		}
		return rows.Err()
	})
	if ok {
		send(w, 200, map[string]any{"id": id, "providers": providers, "fresh": fresh, "sessions": sessions})
	}
}

func (s *Server) authLogout(w http.ResponseWriter, r *http.Request) {
	if !decode(w, r, &struct{}{}) {
		return
	}
	s.authDeleteSession(w, r, "")
}

func (s *Server) authRevoke(w http.ResponseWriter, r *http.Request) {
	s.authDeleteSession(w, r, r.PathValue("id"))
}

func (s *Server) authDeleteSession(w http.ResponseWriter, r *http.Request, id string) {
	current := false
	ok := s.authTransaction(w, r, false, func(tx *sql.Tx, a authSession) error {
		if id == "" {
			id = a.ID
		}
		current = id == a.ID
		return tx.QueryRowContext(r.Context(), `DELETE FROM sessions WHERE user_id=? AND id=? RETURNING id`, a.userID, id).Scan(&id)
	})
	if ok {
		if current {
			clearAuthCookie(w, authCookie)
			clearAuthCookie(w, authFlowCookie)
		}
		send(w, 200, struct{}{})
	}
}

var errLastProvider = errors.New("cannot remove last identity")

func (s *Server) authUnlink(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ok := s.authTransaction(w, r, true, func(tx *sql.Tx, a authSession) error {
		var provider string
		if err := tx.QueryRowContext(ctx, `DELETE FROM identities WHERE user_id=? AND provider=? RETURNING provider`,
			a.userID, r.PathValue("provider")).Scan(&provider); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM identities WHERE user_id=?`, a.userID).Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			return errLastProvider
		}
		// Drop other logins and pending link/reauth attempts, including this
		// session's. Removing an identity must also end its existing access.
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id=? AND id<>?`, a.userID, a.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE session_id=?`, a.ID)
		return err
	})
	if ok {
		send(w, 200, struct{}{})
	}
}

func (s *Server) authCodes(w http.ResponseWriter, r *http.Request) {
	if !decode(w, r, &struct{}{}) {
		return
	}
	ctx := r.Context()
	codes := make([]string, 10)
	ok := s.authTransaction(w, r, true, func(tx *sql.Tx, a authSession) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM recovery_codes WHERE user_id=?`, a.userID); err != nil {
			return err
		}
		for i := range codes {
			codes[i] = secret()
			if _, err := tx.ExecContext(ctx, `INSERT INTO recovery_codes(code_hash,user_id) VALUES(?,?)`, digest(codes[i]), a.userID); err != nil {
				return err
			}
		}
		return nil
	})
	if ok {
		send(w, 200, map[string]any{"codes": codes})
	}
}

func (s *Server) authRecover(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Code string `json:"code"`
	}
	if !decode(w, r, &input) {
		return
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		fail(w, 500, "internal")
		return
	}
	defer tx.Rollback()
	var userID string
	err = tx.QueryRowContext(ctx, `DELETE FROM recovery_codes WHERE code_hash=? RETURNING user_id`,
		digest(strings.TrimSpace(input.Code))).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		fail(w, 401, "invalid_code")
		return
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id=?`, userID)
	}
	var token string
	if err == nil {
		now := s.Now()
		token, err = newAuthSession(ctx, tx, userID, now.Unix(), now.Add(authLifetime).Unix(), now.Unix())
	}
	if err != nil || tx.Commit() != nil {
		fail(w, 500, "internal")
		return
	}
	clearAuthCookie(w, authFlowCookie)
	setAuthCookie(w, authCookie, token, authLifetime)
	send(w, 200, struct{}{})
}
