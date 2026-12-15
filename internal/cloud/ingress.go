package cloud

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Railway mode requires an edge-only listener. The operator must verify that
// the edge replaces the headers below. A client-controlled forwarding chain
// is never a source of identity, authority, callback URLs or rate-limit keys.
func requestSource(r *http.Request, railway bool) (string, bool) {
	if !railway {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		if addr, err := netip.ParseAddr(host); err == nil {
			return sourceKey(addr), true
		}
		return host, true
	}
	single := func(name string) string {
		values := r.Header.Values(name)
		if len(values) != 1 {
			return ""
		}
		return values[0]
	}
	if single("X-Forwarded-Proto") != "https" || !strings.EqualFold(single("X-Forwarded-Host"), r.Host) {
		return "", false
	}
	source, err := netip.ParseAddr(single("X-Real-IP"))
	if err != nil || source.Zone() != "" {
		return "", false
	}
	source = source.Unmap()
	if !source.IsGlobalUnicast() || source.IsPrivate() {
		return "", false
	}
	return sourceKey(source), true
}

// Use the same network boundary for request rate and metered bytes.
func sourceKey(source netip.Addr) string {
	source = source.Unmap()
	// Rotating IPv6 interface identifiers share a single source budget.
	if source.Is6() {
		return netip.PrefixFrom(source, 64).Masked().String()
	}
	return source.String()
}

// All counters are in memory. Never record request URLs, client addresses or
// rejected payloads in logs. Bound both the number of keys and their lifetime.
type limiter struct {
	mu             sync.Mutex
	second, minute counterWindow
}

type counterWindow struct {
	until  time.Time
	counts map[string]int
	totals map[string]int
}

func (w *counterWindow) take(now time.Time, span time.Duration, category, source string, perSource, total int) bool {
	if !now.Before(w.until) || w.counts == nil {
		w.until = now.Add(span)
		w.counts = make(map[string]int)
		w.totals = make(map[string]int)
	}
	key := category + "/" + source
	if w.totals[category] >= total || w.counts[key] >= perSource || len(w.counts) >= 16384 && w.counts[key] == 0 {
		return false
	}
	w.counts[key]++
	w.totals[category]++
	return true
}

// Reserve part of the fixed request and concurrency budgets for removing
// access. This selects capacity only. It never authorizes the operation.
func removalRequest(r *http.Request) bool {
	return strings.HasPrefix(r.URL.Path, "/api/") && (r.Method == http.MethodDelete ||
		r.Method == http.MethodPost && (r.URL.Path == "/api/logout" || strings.HasSuffix(r.URL.Path, "/pair/deny")))
}

func (l *limiter) admit(source, path string, now time.Time, removal bool) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if removal {
		if !l.second.take(now, time.Second, "removal", source, 8, 32) {
			return time.Second
		}
		return 0
	}
	if !l.second.take(now, time.Second, "general", source, 120, 480) {
		return time.Second
	}
	var category string
	var perSource, total int
	switch {
	case path == "/api/plan/refresh" || path == "/report/v1/confirm":
		category, perSource, total = "plan", 120, 2400
	case path == "/api/recovery":
		category, perSource, total = "recover", 30, 600
	case strings.HasPrefix(path, "/auth/") || path == "/connect/github/callback" || path == "/connect/github/setup":
		category, perSource, total = "login", 120, 2400
	case path == "/report/v1/start":
		category, perSource, total = "start", 120, 1200
	case strings.Contains(path, "/pair/") || path == "/api/invites/accept":
		category, perSource, total = "pair", 300, 6000
	default:
		return 0
	}
	if !l.minute.take(now, time.Minute, category, source, perSource, total) {
		return time.Minute
	}
	return 0
}
