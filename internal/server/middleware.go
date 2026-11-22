package server

import (
	"bytes"
	"encoding/json"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// csp is the Content-Security-Policy from SPEC.md §4.
// The one outside image host is GitHub's avatars, for the account to confirm.
const csp = "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https://avatars.githubusercontent.com"

// statusRecorder captures the status code for the request log.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// wrap applies security headers, panic recovery and request logging. It logs
// method, path, status, duration and client IP only: never bodies, query
// strings or headers.
func (s *Server) wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		hd := w.Header()
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Referrer-Policy", "no-referrer")
		hd.Set("Content-Security-Policy", csp)
		rec := &statusRecorder{ResponseWriter: w}
		if !s.hostAllowed(r) {
			writeError(rec, http.StatusMisdirectedRequest, "forbidden", "unknown Host; use this dashboard's own address")
			s.Log.Info("http", "method", r.Method, "path", logPath(r.URL.Path), "status", http.StatusMisdirectedRequest, "ip", clientIP(r), "host_rejected", true)
			return
		}
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				// The panic value may hold request data: log a fixed line only.
				s.Log.Error("panic serving request", "method", r.Method, "path", logPath(r.URL.Path))
				if rec.status == 0 {
					writeError(rec, http.StatusInternalServerError, "internal", "internal error")
				}
			}
			status := rec.status
			if status == 0 {
				status = http.StatusOK
			}
			level := s.Log.Info
			if status < 400 && (r.URL.Path == "/api/agent/v1/heartbeat" || r.Method == http.MethodGet) {
				level = s.Log.Debug
			}
			level("http", "method", r.Method, "path", logPath(r.URL.Path), "status", status,
				"dur_ms", time.Since(start).Milliseconds(), "ip", clientIP(r))
		}()
		// The join route is served before the ServeMux, whose path cleaning
		// would answer an unclean /join path with a 301 (SPEC.md §5.3).
		if isJoinPath(r.URL.Path) {
			s.handleJoin(rec, r)
			return
		}
		h.ServeHTTP(rec, r)
	})
}

// readObject is readJSON for struct requests: the body must be a JSON object,
// so `null` (which would decode into a zero value) is a 400.
func readObject(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	var raw json.RawMessage
	if !readJSON(w, r, &raw, limit) {
		return false
	}
	if t := bytes.TrimLeft(raw, " \t\r\n"); len(t) == 0 || t[0] != '{' {
		badRequest(w, "request body must be a JSON object")
		return false
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		badRequest(w, "invalid JSON body")
		return false
	}
	return true
}

// clientIP is the host part of r.RemoteAddr. Forwarded headers are ignored
// on purpose: they are attacker-controlled.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// isStateChanging reports whether the method can change server state.
func isStateChanging(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// checkBrowserWrite enforces the browser boundary on a state-changing
// request: Content-Type application/json and an Origin equal to public_url's
// origin or to scheme://Host of the request. On failure it writes a 403.
func (s *Server) checkBrowserWrite(w http.ResponseWriter, r *http.Request) bool {
	if !isStateChanging(r.Method) {
		return true
	}
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		writeError(w, http.StatusForbidden, "forbidden", "state-changing requests need Content-Type: application/json")
		return false
	}
	if !s.originAllowed(r) {
		writeError(w, http.StatusForbidden, "forbidden", "cross-origin request refused")
		return false
	}
	return true
}

func (s *Server) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" || origin == "null" {
		return false
	}
	if o := originOf(s.Cfg.PublicURL); o != "" && strings.EqualFold(origin, o) {
		return true
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return r.Host != "" && strings.EqualFold(origin, scheme+"://"+r.Host)
}

// originOf returns scheme://host[:port] of a URL, or "" when it has none.
func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

// requireSession answers 401 without a valid session and enforces the
// browser boundary (Origin, Content-Type) on state-changing methods.
func (s *Server) requireSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.hasSession(r) {
			writeError(w, http.StatusUnauthorized, "unauthorized", "log in first")
			return
		}
		if !s.checkBrowserWrite(w, r) {
			return
		}
		next(w, r)
	}
}

// hostAllowed is the Host check (SPEC.md §4.1, issue #13): the Host header
// must be public_url's host and port, the listen address and port, or the
// literal loopback names localhost, 127.0.0.1 and [::1] with the listen port.
// Names are compared as strings and never looked up in DNS, so a rebinding
// domain cannot reach the dashboard. Forwarded headers are ignored.
func (s *Server) hostAllowed(r *http.Request) bool {
	host := strings.ToLower(r.Host)
	if host == "" || strings.ContainsAny(host, "/@ ") {
		return false
	}
	name, portText, err := net.SplitHostPort(host)
	port := 0
	if err != nil {
		// No port: the scheme's default, which a proxy terminating TLS may
		// have changed, so either default port matches.
		name = strings.Trim(host, "[]")
	} else if port = numericPort(portText); port == 0 {
		return false
	}
	if name = canonicalHostName(name); name == "" {
		return false
	}
	for _, a := range s.allowedHosts() {
		if a.name == name && (a.port == port || (port == 0 && (a.port == 80 || a.port == 443))) {
			return true
		}
	}
	return false
}

// canonicalHostName is how Host check names compare. An IP literal becomes
// its canonical text (net/netip): an expanded IPv6 address matches the
// compressed form browsers send, and an IPv4-mapped IPv6 address
// (::ffff:127.0.0.1) is the IPv4 address it maps. A zone (fe80::1%eth0) is
// refused: "" never matches. Anything else is a host name, compared exactly
// in lower case and never looked up in DNS.
func canonicalHostName(name string) string {
	name = strings.ToLower(strings.Trim(name, "[]"))
	if addr, err := netip.ParseAddr(name); err == nil {
		if addr.Zone() != "" {
			return ""
		}
		return addr.Unmap().String()
	}
	if strings.Contains(name, "%") {
		return ""
	}
	return name
}

// numericPort parses a port as a number, so ":08960" and ":8960" are the same
// port (browsers send the canonical form). 0 means invalid.
func numericPort(s string) int {
	if s == "" || len(s) > 16 || strings.Trim(s, "0123456789") != "" {
		return 0
	}
	if s = strings.TrimLeft(s, "0"); s == "" || len(s) > 5 {
		return 0
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 0
	}
	return n
}

type hostPort struct {
	name string
	port int
}

func (s *Server) allowedHosts() []hostPort {
	var out []hostPort
	if u, err := url.Parse(s.Cfg.PublicURL); err == nil && u.Hostname() != "" {
		port := numericPort(u.Port())
		if u.Port() == "" {
			port = 80
			if u.Scheme == "https" {
				port = 443
			}
		}
		if port != 0 {
			if name := canonicalHostName(u.Hostname()); name != "" {
				out = append(out, hostPort{name, port})
			}
		}
	}
	if h, ps, err := net.SplitHostPort(s.Cfg.Listen); err == nil {
		if p := numericPort(ps); p != 0 {
			if ip := net.ParseIP(h); h != "" && (ip == nil || !ip.IsUnspecified()) {
				if name := canonicalHostName(h); name != "" {
					out = append(out, hostPort{name, p})
				}
			}
			for _, lb := range []string{"localhost", "127.0.0.1", "::1"} {
				out = append(out, hostPort{lb, p})
			}
		}
	}
	return out
}
