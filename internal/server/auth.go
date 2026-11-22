package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"math/big"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

const (
	sessionCookie   = "as_session" // the name on the default port; see sessionCookieName
	sessionTTL      = 14 * 24 * time.Hour
	loginMaxFails   = 5
	loginFailWindow = 5 * time.Minute
	passwordLen     = 24
	inflightRetry   = 5 * time.Second // Retry-After while the budget is held by attempts in flight
)

// bcryptCost is a variable so tests can lower it; production uses 12.
var bcryptCost = 12

// hashToken is the stored form of every bearer secret (sessions, join
// tokens, agent credentials): SHA-256 hex.
func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// newToken returns prefix + 32 random bytes in lower-case base32.
func newToken(prefix string) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + toLower(b32.EncodeToString(b)), nil
}

func toLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// passwordAlphabet is a-z, A-Z and 2-9 without look-alikes (0/O, 1/l/I).
var passwordAlphabet = func() string {
	var b []byte
	add := func(from, to byte) {
		for c := from; c <= to; c++ {
			switch c {
			case 'l', 'I', 'O':
				continue
			}
			b = append(b, c)
		}
	}
	add('a', 'z')
	add('A', 'Z')
	add('2', '9')
	return string(b)
}()

// generatePassword returns a random password of passwordLen characters.
func generatePassword() (string, error) {
	out := make([]byte, passwordLen)
	n := big.NewInt(int64(len(passwordAlphabet)))
	for i := range out {
		k, err := rand.Int(rand.Reader, n)
		if err != nil {
			return "", err
		}
		out[i] = passwordAlphabet[k.Int64()]
	}
	return string(out), nil
}

// hashPassword returns the bcrypt hash of pw.
func hashPassword(pw string) (string, error) {
	if len(pw) > 72 {
		return "", errors.New("password longer than 72 bytes")
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcryptCost)
	return string(h), err
}

// dummyHash is compared against when no admin password is stored, at the
// same bcrypt cost as a real hash, so the response time does not reveal
// whether the server was initialised.
var (
	dummyOnce sync.Once
	dummyHash []byte
)

func noPasswordHash() []byte {
	dummyOnce.Do(func() {
		dummyHash, _ = bcrypt.GenerateFromPassword([]byte("agentsmith-no-password"), bcryptCost)
	})
	return dummyHash
}

// loginLimiter bounds login attempts per client IP: failures in the window
// plus attempts still being checked may not exceed loginMaxFails.
type loginLimiter struct {
	mu sync.Mutex
	by map[string]*loginState
}

type loginState struct {
	fails    []time.Time // oldest first
	inflight int
}

func newLoginLimiter() *loginLimiter { return &loginLimiter{by: map[string]*loginState{}} }

// admit reserves an attempt for ip before any body reading or bcrypt work.
// When the budget is used up it returns ok=false and when to retry;
// otherwise the caller must call done exactly once.
func (l *loginLimiter) admit(ip string, now time.Time) (ok bool, retry time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.state(ip, now)
	if len(st.fails)+st.inflight >= loginMaxFails {
		// Attempts in flight finish within seconds; failures age out of the window.
		retry = inflightRetry
		if st.inflight == 0 && len(st.fails) > 0 {
			retry = st.fails[0].Add(loginFailWindow).Sub(now)
		}
		return false, max(retry, time.Second)
	}
	st.inflight++
	return true, 0
}

// done releases an admitted attempt, recording a failure at `at` in order.
func (l *loginLimiter) done(ip string, failed bool, at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.by[ip]
	if st == nil {
		st = &loginState{}
		l.by[ip] = st
	}
	if st.inflight > 0 {
		st.inflight--
	}
	if failed {
		i, _ := slices.BinarySearchFunc(st.fails, at, func(a, b time.Time) int { return a.Compare(b) })
		st.fails = slices.Insert(st.fails, i, at)
	}
	if len(st.fails) == 0 && st.inflight == 0 {
		delete(l.by, ip)
	}
}

// state returns ip's state with failures outside the window dropped; the
// caller holds mu.
func (l *loginLimiter) state(ip string, now time.Time) *loginState {
	st := l.by[ip]
	if st == nil {
		st = &loginState{}
		l.by[ip] = st
	}
	i := 0
	for i < len(st.fails) && now.Sub(st.fails[i]) >= loginFailWindow {
		i++
	}
	st.fails = st.fails[i:]
	return st
}

// sweep forgets every IP with no recent failures and nothing in flight.
func (l *loginLimiter) sweep(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for ip := range l.by {
		if st := l.state(ip, now); len(st.fails) == 0 && st.inflight == 0 {
			delete(l.by, ip)
		}
	}
}

// devSessionCookie is the session cookie of a --dev server, so a local dev
// session never collides with a production one.
const devSessionCookie = "as_dev_session"

// sessionCookieName is the session cookie's name: "as_dev_session" in
// --dev; else "as_session" when the server listens on the default port 7878
// (or the port is unknown), and "as_session_<port>" on any other port.
// Browsers scope cookies by host, not port, so two dashboards on one host
// (production and a preview) would otherwise log each other out. Login,
// logout, the dev sign-in and every session check use this name.
func (s *Server) sessionCookieName() string {
	if s.Cfg.Dev {
		return devSessionCookie
	}
	return cookieNameFor(s.Cfg.Listen)
}

func cookieNameFor(listen string) string {
	_, port, err := net.SplitHostPort(listen)
	if err != nil || port == "" || port == strconv.Itoa(defaultPort) || strings.Trim(port, "0123456789") != "" || len(port) > 5 {
		return sessionCookie
	}
	return sessionCookie + "_" + port
}

// hasSession reports whether the request carries a valid session cookie.
func (s *Server) hasSession(r *http.Request) bool {
	c, err := r.Cookie(s.sessionCookieName())
	if err != nil || len(c.Value) < 32 || len(c.Value) > 128 {
		return false
	}
	ok, err := s.sessionValid(r.Context(), hashToken(c.Value), s.Now())
	if err != nil {
		s.Log.Error("session lookup failed", "err", err)
		return false
	}
	return ok
}

// sessionValid reports whether the session with this hash is valid at now.
// Every session check goes through it: the request's own session and the
// session a GitHub device flow belongs to. A dev session (devauth.go) lives
// in memory only: production, which has no s.dev, never accepts one, even
// on the same data dir.
func (s *Server) sessionValid(ctx context.Context, hash string, now time.Time) (bool, error) {
	if s.dev != nil && s.dev.sessionValid(hash, now) {
		return true, nil
	}
	return s.Store.SessionValid(ctx, hash, now)
}

func (s *Server) me() api.Me {
	return api.Me{Authenticated: true, Version: api.Version, PublicURL: s.Cfg.PublicURL, Demo: s.Cfg.Demo}
}

// handleLogin: POST /api/ui/login. Exempt from the session check, not from
// the browser boundary.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.checkBrowserWrite(w, r) {
		return
	}
	ip, now := clientIP(r), s.Now()
	ok, retry := s.fleet.logins.admit(ip, now)
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many failed logins; try again later")
		return
	}
	failed := true
	defer func() { s.fleet.logins.done(ip, failed, s.Now()) }()
	var req api.LoginRequest
	if !readObject(w, r, &req, maxJSONBody) {
		return
	}
	hash, found, err := s.Store.AdminPasswordHash(r.Context())
	if err != nil {
		failed = false
		s.internalError(w, r, err)
		return
	}
	match := false
	if found && len(req.Password) <= 72 {
		match = bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.Password)) == nil
	} else {
		_ = bcrypt.CompareHashAndPassword(noPasswordHash(), []byte(req.Password))
	}
	if !match {
		s.Log.Warn("login failed", "ip", ip)
		writeError(w, http.StatusUnauthorized, "unauthorized", "wrong password")
		return
	}
	failed = false
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		s.internalError(w, r, err)
		return
	}
	id := base64.RawURLEncoding.EncodeToString(raw)
	if s.loginVerified != nil {
		s.loginVerified()
	}
	// The session is stored only if the hash checked above is still the
	// stored one, so a login cannot outlive a concurrent password reset.
	err = s.Store.CreateLoginSession(r.Context(), hash, hashToken(id), now, now.Add(sessionTTL))
	if errors.Is(err, store.ErrPasswordChanged) {
		s.Log.Warn("login lost a race with a password reset", "ip", ip)
		writeError(w, http.StatusUnauthorized, "unauthorized", "the password was just changed; sign in again")
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: s.sessionCookieName(), Value: id, Path: "/", MaxAge: int(sessionTTL.Seconds()),
		HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode,
	})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, s.me())
}

// handleLogout: POST /api/ui/logout (behind requireSession).
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(s.sessionCookieName()); err == nil {
		if s.dev != nil {
			s.dev.endSession(hashToken(c.Value))
		}
		s.discardSessionFlow(hashToken(c.Value))
		if err := s.Store.DeleteSession(r.Context(), hashToken(c.Value)); err != nil {
			s.internalError(w, r, err)
			return
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name: s.sessionCookieName(), Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode,
	})
	w.WriteHeader(http.StatusNoContent)
}

// handleMe: GET /api/ui/me (behind requireSession, so 401 when logged out).
func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.me())
}
