package cloud

import (
	"database/sql"
	"encoding/json"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type Server struct {
	Config Config
	DB     *sql.DB
	Now    func() time.Time
	Client *http.Client
	locks  [256]sync.Mutex
	limits limiter
}

func send(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func fail(w http.ResponseWriter, status int, code string) {
	send(w, status, map[string]string{"error": code})
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	d.DisallowUnknownFields()
	if d.Decode(dst) != nil || d.Decode(new(any)) != io.EOF {
		fail(w, 400, "invalid_request")
		return false
	}
	return true
}

func (s *Server) access(r *http.Request, ownerOnly bool) (string, string, bool) {
	wid := r.PathValue("wid")
	if !workspacePattern.MatchString(wid) {
		return "", "", false
	}
	uid, ok := s.user(r)
	if !ok {
		return "", "", false
	}
	var role string
	err := s.DB.QueryRowContext(r.Context(), `SELECT m.role FROM members m
 JOIN workspaces w ON w.id=m.workspace_id
 WHERE w.id=? AND m.user_id=? AND w.deleted_at IS NULL`, wid, uid).Scan(&role)
	if err != nil || !(role == "owner" || !ownerOnly && role == "viewer") {
		return "", "", false
	}
	return uid, wid, true
}

// Source addresses are never persisted. Ignore forwarding headers: the
// ingress must also rate limit the original peer before forwarding traffic.
type limiter struct {
	mu     sync.Mutex
	until  time.Time
	counts map[string]int
}

func (l *limiter) allow(r *http.Request, now time.Time) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	route := r.URL.Path
	var category string
	var max int
	switch {
	case route == "/api/recovery":
		category, max = "recover", 30
	case strings.HasPrefix(route, "/auth/"):
		category, max = "login", 600
	case route == "/report/v1/start":
		category, max = "start", 120
	case strings.Contains(route, "/pair/") || route == "/api/invites/accept":
		category, max = "pair", 300
	default:
		return true
	}
	key := category + "/" + host
	l.mu.Lock()
	defer l.mu.Unlock()
	if !now.Before(l.until) {
		l.counts = make(map[string]int)
		l.until = now.Add(time.Minute)
	}
	if l.counts[key] >= max || len(l.counts) >= 16384 && l.counts[key] == 0 {
		return false
	}
	l.counts[key]++
	return true
}

func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	s.authRoutes(m)
	s.teamRoutes(m)
	s.deviceRoutes(m)
	s.githubRoutes(m)
	m.HandleFunc("GET /api/workspaces/{wid}/export", s.export)
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	m.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if s.DB.PingContext(r.Context()) != nil {
			fail(w, 503, "unavailable")
			return
		}
		w.WriteHeader(204)
	})
	mountDashboard(m)
	origin, _ := url.Parse(s.Config.Origin)
	slots := make(chan struct{}, 256)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; object-src 'none'; frame-ancestors 'none'; form-action 'self'; connect-src 'self'; img-src 'self' data:")
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Strict-Transport-Security", "max-age=31536000")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		path := r.URL.Path
		if path == "/healthz" || path == "/readyz" {
			m.ServeHTTP(w, r)
			return
		}
		if origin == nil || !strings.EqualFold(r.Host, origin.Host) || r.URL.RawPath != "" || strings.Contains(path, "//") || strings.Contains(path, "/../") || strings.Contains(path, "/./") {
			fail(w, 400, "invalid_request")
			return
		}
		if r.Method == http.MethodHead && !strings.HasPrefix(path, "/assets/") {
			fail(w, 405, "method_not_allowed")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if path != "/connect/github/webhook" && !strings.HasPrefix(path, "/report/v1/") {
				if len(r.Header.Values("Origin")) != 1 || r.Header.Get("Origin") != s.Config.Origin {
					fail(w, 403, "origin")
					return
				}
			}
			typ, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || typ != "application/json" {
				fail(w, 415, "json_required")
				return
			}
		}
		if !s.limits.allow(r, s.Now()) {
			h.Set("Retry-After", "60")
			fail(w, 429, "rate_limited")
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			fail(w, 503, "busy")
			return
		}
		limit := int64(2 << 20)
		if path == "/connect/github/webhook" {
			limit = 25 << 20
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		m.ServeHTTP(w, r)
	})
}
