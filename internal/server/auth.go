package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"math/big"
	"net/http"
	"strconv"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/agent-grid/agentsmith/internal/api"
)

const (
	sessionCookie   = "as_session"
	sessionTTL      = 14 * 24 * time.Hour
	loginMaxFails   = 5
	loginFailWindow = 5 * time.Minute
	passwordLen     = 24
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

// dummyHash makes a login without a stored password take as long as one with.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("agentsmith-no-password"), bcrypt.MinCost)

// loginLimiter counts failed logins per client IP.
type loginLimiter struct {
	mu    sync.Mutex
	fails map[string][]time.Time
}

func newLoginLimiter() *loginLimiter { return &loginLimiter{fails: map[string][]time.Time{}} }

// blocked reports whether ip has used up its failures; retry is when the
// oldest counted failure leaves the window.
func (l *loginLimiter) blocked(ip string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.prune(ip, now)
	if len(f) >= loginMaxFails {
		return true, f[0].Add(loginFailWindow).Sub(now)
	}
	return false, 0
}

func (l *loginLimiter) fail(ip string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fails[ip] = append(l.prune(ip, now), now)
}

// prune drops failures outside the window; the caller holds mu.
func (l *loginLimiter) prune(ip string, now time.Time) []time.Time {
	f := l.fails[ip]
	i := 0
	for i < len(f) && now.Sub(f[i]) >= loginFailWindow {
		i++
	}
	f = f[i:]
	if len(f) == 0 {
		delete(l.fails, ip)
		return nil
	}
	l.fails[ip] = f
	return f
}

// sweep forgets every IP whose failures have all aged out.
func (l *loginLimiter) sweep(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for ip := range l.fails {
		l.prune(ip, now)
	}
}

// hasSession reports whether the request carries a valid session cookie.
func (s *Server) hasSession(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil || len(c.Value) < 32 || len(c.Value) > 128 {
		return false
	}
	ok, err := s.Store.SessionValid(r.Context(), hashToken(c.Value), s.Now())
	if err != nil {
		s.Log.Error("session lookup failed", "err", err)
		return false
	}
	return ok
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
	if blocked, retry := s.fleet.logins.blocked(ip, now); blocked {
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many failed logins; try again later")
		return
	}
	var req api.LoginRequest
	if !readJSON(w, r, &req, maxJSONBody) {
		return
	}
	hash, found, err := s.Store.AdminPasswordHash(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	ok := false
	if found && len(req.Password) <= 72 {
		ok = bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.Password)) == nil
	} else {
		_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(req.Password))
	}
	if !ok {
		s.fleet.logins.fail(ip, now)
		s.Log.Warn("login failed", "ip", ip)
		writeError(w, http.StatusUnauthorized, "unauthorized", "wrong password")
		return
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		s.internalError(w, r, err)
		return
	}
	id := base64.RawURLEncoding.EncodeToString(raw)
	if err := s.Store.CreateSession(r.Context(), hashToken(id), now, now.Add(sessionTTL)); err != nil {
		s.internalError(w, r, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: id, Path: "/", MaxAge: int(sessionTTL.Seconds()),
		HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode,
	})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, s.me())
}

// handleLogout: POST /api/ui/logout (behind requireSession).
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		if err := s.Store.DeleteSession(r.Context(), hashToken(c.Value)); err != nil {
			s.internalError(w, r, err)
			return
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode,
	})
	w.WriteHeader(http.StatusNoContent)
}

// handleMe: GET /api/ui/me (behind requireSession, so 401 when logged out).
func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.me())
}
