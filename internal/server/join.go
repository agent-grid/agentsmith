package server

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/store"
)

// Short join links (SPEC.md §4, §5.3): `curl -fsS [--noproxy '*']
// <public_url>/join/<code> | sh`. The code IS the join token: asc_ plus 16
// lowercase base32 characters (80 bits), single use, 15 minutes by default
// and at most 60. GET and HEAD serve install.sh with the dashboard URL, the
// plain-HTTP setting and the code preset on line 2 and spend nothing; only
// the enroll transaction spends the code. Every invalid case is the same
// 404; no redirects, ranges or 304s. The code never reaches a log.

const (
	shortCodePrefix    = "asc_"
	shortCodeLen       = 16
	shortTTLDefault    = 15 // minutes
	shortTTLMax        = 60
	joinPathPrefix     = "/join"
	joinRedactedPath   = "/join/[redacted]"
	joinNotFoundBody   = "agentsmith: this join link is not valid or has expired\n"
	joinScriptMinLevel = 3 // installer level that understands the presets
	joinScriptCSP      = "default-src 'none'; sandbox"

	joinReqPerMinute   = 30
	joinMissesPerIP    = 5
	joinMissWindow     = 5 * time.Minute
	joinIPBlock        = 5 * time.Minute
	joinGlobalMisses   = 60
	joinGlobalWindow   = time.Minute
	joinGlobalBlock    = time.Minute
	joinLimiterMaxKeys = 4096
	joinSweepEvery     = 5 * time.Second
)

var (
	shortCodeRE = regexp.MustCompile(`^[a-z2-7]{16}$`)
	ascTokenRE  = regexp.MustCompile(`^asc_[a-z2-7]{16}$`)
)

// newShortCode returns asc_ + 16 lowercase base32 characters from 10 random
// bytes: exactly 80 bits.
func newShortCode() (string, error) {
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return shortCodePrefix + toLower(b32.EncodeToString(b)), nil
}

// isJoinPath reports whether a request path belongs to the join route in any
// shape (any letter case, extra slashes, dot segments, a trailing slash).
// Such requests never reach the ServeMux, whose path cleaning would answer
// 301, and are logged as /join/[redacted]. Only the exact lower-case
// /join/<code> can serve a script; every other shape gets the 404.
func isJoinPath(p string) bool {
	p = strings.ToLower(p)
	trimmed := strings.TrimLeft(p, "/")
	if trimmed == "join" || strings.HasPrefix(trimmed, "join/") {
		return true
	}
	c := path.Clean("/" + p)
	return c == joinPathPrefix || strings.HasPrefix(c, joinPathPrefix+"/")
}

// logPath is the request path as logs may show it.
func logPath(p string) string {
	if isJoinPath(p) {
		return joinRedactedPath
	}
	return p
}

// joinLimiter: per IP, 30 requests a minute and 5 misses in 5 minutes (then
// 5 minutes of 429); across all IPs, 60 misses a minute (then a minute of
// 429). Checked before any lookup, keyed by RemoteAddr only.
type joinLimiter struct {
	mu          sync.Mutex
	reqs        map[string][]time.Time
	misses      map[string][]time.Time
	blocked     map[string]time.Time
	global      []time.Time
	globalUntil time.Time
	lastSweep   time.Time
}

func newJoinLimiter() *joinLimiter {
	return &joinLimiter{reqs: map[string][]time.Time{}, misses: map[string][]time.Time{}, blocked: map[string]time.Time{}}
}

func keep(ts []time.Time, since time.Time) []time.Time {
	out := ts[:0]
	for _, t := range ts {
		if t.After(since) {
			out = append(out, t)
		}
	}
	return out
}

// check returns how long to wait, or 0 when the request may go on. request:
// count it against the per-minute request limit (the /join route does,
// enroll does not).
func (l *joinLimiter) check(ip string, now time.Time, request bool) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prune(now)
	if now.Before(l.globalUntil) {
		return l.globalUntil.Sub(now)
	}
	if until, ok := l.blocked[ip]; ok && now.Before(until) {
		return until.Sub(now)
	}
	if !request {
		return 0
	}
	r := keep(l.reqs[ip], now.Add(-time.Minute))
	if len(r) >= joinReqPerMinute {
		l.reqs[ip] = r
		return r[0].Add(time.Minute).Sub(now)
	}
	l.reqs[ip] = append(r, now)
	return 0
}

// miss records a 404 or a refused enroll.
func (l *joinLimiter) miss(ip string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	m := append(keep(l.misses[ip], now.Add(-joinMissWindow)), now)
	l.misses[ip] = m
	if len(m) >= joinMissesPerIP {
		l.blocked[ip] = now.Add(joinIPBlock)
	}
	l.global = append(keep(l.global, now.Add(-joinGlobalWindow)), now)
	if len(l.global) >= joinGlobalMisses {
		l.globalUntil = now.Add(joinGlobalBlock)
	}
}

// prune bounds memory: past a size, forget IPs with nothing recent. The
// sweep runs at most once every joinSweepEvery.
func (l *joinLimiter) prune(now time.Time) {
	if len(l.reqs)+len(l.misses)+len(l.blocked) < joinLimiterMaxKeys || now.Sub(l.lastSweep) < joinSweepEvery {
		return
	}
	l.lastSweep = now
	for ip, ts := range l.reqs {
		if len(keep(ts, now.Add(-time.Minute))) == 0 {
			delete(l.reqs, ip)
		}
	}
	for ip, ts := range l.misses {
		if len(keep(ts, now.Add(-joinMissWindow))) == 0 {
			delete(l.misses, ip)
		}
	}
	for ip, until := range l.blocked {
		if !now.Before(until) {
			delete(l.blocked, ip)
		}
	}
}

// joinHeaders are the same for the script and the 404.
func joinHeaders(w http.ResponseWriter, n int) {
	hd := w.Header()
	hd.Set("Content-Type", "text/plain; charset=utf-8")
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("Cache-Control", "no-store")
	hd.Set("Referrer-Policy", "no-referrer")
	hd.Set("Content-Security-Policy", joinScriptCSP)
	hd.Set("X-Robots-Tag", "noindex, nofollow")
	hd.Set("Content-Length", strconv.Itoa(n))
	hd.Del("ETag")
	hd.Del("Last-Modified")
}

func joinWrite(w http.ResponseWriter, r *http.Request, status int, body []byte) {
	joinHeaders(w, len(body))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// handleJoin serves GET and HEAD /join/<code>. It is called for every path
// isJoinPath accepts, before the ServeMux.
func (s *Server) handleJoin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		joinWrite(w, r, http.StatusMethodNotAllowed, []byte("method not allowed\n"))
		return
	}
	ip, now := clientIP(r), s.Now()
	if wait := s.joinLimit.check(ip, now, true); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		joinWrite(w, r, http.StatusTooManyRequests, []byte("agentsmith: too many requests; try again later\n"))
		return
	}
	script, ok := s.joinScript(r)
	if !ok {
		s.joinLimit.miss(ip, now)
		joinWrite(w, r, http.StatusNotFound, []byte(joinNotFoundBody))
		return
	}
	joinWrite(w, r, http.StatusOK, script)
}

// joinScript validates the request and the code and renders the script, or
// reports false for every invalid case alike.
func (s *Server) joinScript(r *http.Request) ([]byte, bool) {
	if s.Cfg.Demo || s.Cfg.transportRefused() {
		return nil, false
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery || strings.Contains(r.RequestURI, "?") {
		return nil, false
	}
	code, ok := strings.CutPrefix(r.URL.Path, joinPathPrefix+"/")
	if !ok || r.URL.RawPath != "" {
		return nil, false
	}
	code = strings.ToLower(code)
	if !shortCodeRE.MatchString(code) {
		return nil, false
	}
	token := shortCodePrefix + code
	jt, err := s.Store.UsableJoinToken(r.Context(), hashToken(token), s.Now())
	if err != nil {
		if !errors.Is(err, store.ErrJoinToken) {
			s.Log.Error("join script: lookup failed")
		}
		return nil, false
	}
	if jt.Kind != store.JoinKindShort || !shortRowOK(jt) {
		return nil, false
	}
	b, err := s.joinInstaller()
	if err != nil {
		return nil, false
	}
	out, err := renderJoinScript(b, s.Cfg.PublicURL, token)
	if err != nil {
		s.Log.Error("join script: public_url is not safe to embed")
		return nil, false
	}
	return out, true
}

// shortRowOK: a short code row must be single use and live at most 60
// minutes (C3, C4).
func shortRowOK(jt store.JoinToken) bool {
	return jt.UsesLeft == 1 && jt.ExpiresAt.Sub(jt.CreatedAt) <= shortTTLMax*time.Minute
}

// joinInstaller reads dist/install.sh and requires an installer that
// understands the presets.
func (s *Server) joinInstaller() ([]byte, error) {
	f, _, err := s.openDist("install.sh")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return nil, err
	}
	if installerLevelOf(b) < joinScriptMinLevel {
		return nil, errors.New("install.sh is older than the join link")
	}
	return b, nil
}

// installerLevelOf reads the installer-level marker from the first lines.
func installerLevelOf(b []byte) int {
	sc := bufio.NewScanner(bytes.NewReader(b))
	for i := 0; i < installerMarkerLines && sc.Scan(); i++ {
		if m := installerLevelRE.FindStringSubmatch(sc.Text()); m != nil {
			n, _ := strconv.Atoi(m[1])
			return n
		}
	}
	return 0
}

// renderJoinScript replaces line 2 (the base URL marker) with the
// single-quoted presets and changes nothing else. The script must end with
// `main "$@"` and one newline.
func renderJoinScript(script []byte, publicURL, token string) ([]byte, error) {
	if !safeForQuotes(publicURL) {
		return nil, errUnsafePublicURL
	}
	if !ascTokenRE.MatchString(token) {
		return nil, errors.New("bad code")
	}
	lines := bytes.Split(script, []byte("\n"))
	if len(lines) < 3 || !bytes.Contains(lines[1], []byte(baseURLMarker)) {
		return nil, errors.New("install.sh has no base URL marker on line 2")
	}
	if !bytes.HasSuffix(script, []byte("\nmain \"$@\"\n")) {
		return nil, errors.New("install.sh does not end with main \"$@\"")
	}
	// set +x first: under `sh -x` the code assignment below is not traced.
	preset := "set +x; AGENTSMITH_BASE_URL='" + publicURL + "/dl'; as_preset_join='" + publicURL + "'"
	if strings.HasPrefix(publicURL, "http://") {
		preset += "; as_preset_allow_http=1"
	}
	preset += "; as_preset_token='" + token + "'"
	lines[1] = []byte(preset)
	return bytes.Join(lines, []byte("\n")), nil
}
