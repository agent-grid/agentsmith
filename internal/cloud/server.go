package cloud

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Server struct {
	Config       Config
	DB           *sql.DB
	Now          func() time.Time
	Client       *http.Client
	locks        [256]sync.Mutex
	limits       limiter
	pressure     capacity
	plans        entitlementCache
	planResolver func(context.Context, string, bool) (bool, bool, bool)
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
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
	// encoding/json silently accepts repeated keys, which makes an
	// overwrite or deletion request ambiguous. Require one browser object.
	sensitive := r.Method == http.MethodDelete && (r.URL.Path == "/api/account" || strings.HasSuffix(r.URL.Path, "/github")) || strings.HasSuffix(r.URL.Path, "/github/repos")
	if err != nil || strings.HasPrefix(r.URL.Path, "/api/") && !uniqueMembers(data, sensitive) {
		fail(w, 400, "invalid_request")
		return false
	}
	d := json.NewDecoder(bytes.NewReader(data))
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

func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	s.authRoutes(m)
	s.teamRoutes(m)
	s.deviceRoutes(m)
	s.planRoutes(m)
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
	general := make(chan struct{}, 46)
	removals := make(chan struct{}, 2)
	exports := make(chan struct{}, 1)
	webhooks := make(chan struct{}, 1)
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
		source, valid := requestSource(r, s.Config.RailwayIngress)
		if !valid {
			fail(w, 400, "invalid_ingress")
			return
		}
		removal := removalRequest(r)
		if retry := s.limits.admit(source, path, s.Now(), removal); retry > 0 {
			h.Set("Retry-After", strconv.Itoa(int(retry/time.Second)))
			fail(w, 429, "rate_limited")
			return
		}
		if s.storageBlocked(r) {
			h.Set("Retry-After", "30")
			fail(w, 503, "capacity")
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
		slots := general
		if removal {
			slots = removals
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			fail(w, 503, "busy")
			return
		}
		if strings.HasSuffix(path, "/export") {
			select {
			case exports <- struct{}{}:
				defer func() { <-exports }()
			default:
				fail(w, 503, "busy")
				return
			}
		}
		limit := int64(2 << 20)
		if path == "/connect/github/webhook" {
			select {
			case webhooks <- struct{}{}:
				defer func() { <-webhooks }()
			default:
				fail(w, 503, "busy")
				return
			}
			limit = 25 << 20
		}
		if r.ContentLength > limit {
			fail(w, 413, "payload_too_large")
			return
		}
		serve := m.ServeHTTP
		if s.Config.TXBudgetBytes > 0 && !protectedTX(r) {
			class, uid := s.txIdentity(r)
			transfer, ok := s.beginTX(s.Now(), class, source, uid)
			if !ok && class == txDashboard {
				serve, transfer, ok = s.beginRemovalTX(r, source, uid)
			}
			if !ok {
				h.Set("Retry-After", "30")
				fail(w, 503, "capacity")
				return
			}
			metered := &countedResponse{ResponseWriter: w}
			defer func() { s.finishTX(transfer, metered.bytes) }()
			w = metered
		}
		r = s.bindAuthRequest(r)
		// Another tab can replace the browser's session after this tab
		// renders a confirmation. The header can only veto a request.
		if accounts, present := r.Header["X-Cloud-Account"]; present && strings.HasPrefix(path, "/api/") {
			account, err := authLookup(s.DB, r, s.Now().Unix())
			if err != nil && err != sql.ErrNoRows {
				fail(w, 503, "unavailable")
				return
			}
			if err != nil {
				fail(w, 401, "unauthorized")
				return
			}
			if len(accounts) != 1 || accounts[0] == "" || accounts[0] != account.userID {
				fail(w, 403, "account_changed")
				return
			}
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		serve(w, r)
	})
}
