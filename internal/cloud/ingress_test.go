package cloud

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestCloudRailwayIngress(t *testing.T) {
	s := testServer(t)
	s.Config.RailwayIngress = true
	h := s.Handler()
	makeRequest := func() *http.Request {
		r := httptest.NewRequest("GET", s.Config.Origin+"/api/account", nil)
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("X-Real-IP", host)
		r.Header.Set("X-Forwarded-Host", r.Host)
		r.Header.Set("X-Forwarded-Proto", "https")
		return r
	}
	check := func(r *http.Request, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want || strings.Contains(w.Body.String(), "sensitive") || w.Header().Get("Location") != "" {
			t.Fatalf("unexpected ingress result %d, wanted %d", w.Code, want)
		}
	}
	check(makeRequest(), 401)
	for _, key := range []string{"X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-IP"} {
		r := makeRequest()
		r.Header.Del(key)
		check(r, 400)
		r = makeRequest()
		r.Header.Add(key, r.Header.Get(key))
		check(r, 400)
		r = makeRequest()
		r.Header.Set(key, r.Header.Get(key)+",sensitive")
		check(r, 400)
	}
	r := makeRequest()
	r.Host = "other.example.com"
	check(r, 400)
	r = makeRequest()
	r.Header.Set("X-Forwarded-Host", "other.example.com")
	check(r, 400)
	r = makeRequest()
	r.Header.Set("X-Forwarded-Proto", "http")
	check(r, 400)
	r = makeRequest()
	r.Header.Set("X-Real-IP", netip.IPv6Loopback().String())
	check(r, 400)
	r = makeRequest()
	r.Header.Set("X-Forwarded-For", "sensitive")
	if src, ok := requestSource(r, true); !ok || src != r.Header.Get("X-Real-IP") {
		t.Fatal("unexpected forwarding chain")
	}
	for _, probe := range []string{"/healthz", "/readyz"} {
		check(httptest.NewRequest("GET", "https://probe.example.com"+probe, nil), 204)
	}
	check(httptest.NewRequest("GET", "https://probe.example.com/readyz/../api/account", nil), 400)
	r = makeRequest()
	r.ContentLength = 2<<20 + 1
	check(r, 413)
}

func TestCloudIngressTransferIsolation(t *testing.T) {
	s := testServer(t)
	s.Config.RailwayIngress = true
	s.Config.TXBudgetBytes = 31 * 24 * 8192
	now := s.Now()
	s.Now = func() time.Time { return now }
	h := s.Handler()
	for i, want := range []int{401, 503, 401} {
		r := httptest.NewRequest("GET", s.Config.Origin+"/api/account", nil)
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		addr := netip.MustParseAddr(host)
		if i == 2 {
			addr = addr.Next()
		}
		r.Header.Set("X-Real-IP", addr.String())
		r.Header.Set("X-Forwarded-Host", r.Host)
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("X-Forwarded-For", strings.Repeat("x", i+1))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("transfer request %d returned %d, want %d", i, w.Code, want)
		}
	}
	var first [16]byte
	first[0] = 0x20
	addr := netip.AddrFrom16(first)
	if sourceKey(addr) != sourceKey(addr.Next()) {
		t.Fatal("IPv6 rotation bypassed source limit")
	}
}

func TestCloudRateIsolation(t *testing.T) {
	now := time.Now()
	var l limiter
	for source := range 4 {
		for range 128 {
			if l.allow(string(rune('a'+source)), "/report/v1/heartbeat", now) != 0 {
				t.Fatal("unrelated source throttled")
			}
		}
		if l.allow(string(rune('a'+source)), "/api/account", now) != time.Second {
			t.Fatal("source budget not enforced")
		}
	}
	if l.allow("new", "/api/account", now) != time.Second || l.allow("new", "/api/account", now.Add(time.Second)) != 0 {
		t.Fatal("aggregate limit or reset failed")
	}
	var auth limiter
	for source := range 20 {
		for range 120 {
			if auth.allow(string(rune('a'+source)), "/auth/agentgrid/start", now.Add(time.Duration(source)*time.Second)) != 0 {
				t.Fatal("premature login throttle")
			}
		}
	}
	if auth.allow("new", "/auth/agentgrid/callback", now.Add(30*time.Second)) != time.Minute ||
		auth.allow("new", "/report/v1/heartbeat", now.Add(30*time.Second)) != 0 ||
		auth.allow("new", "/auth/agentgrid/start", now.Add(time.Minute)) != 0 {
		t.Fatal("login limit blocked reporting or failed to reset")
	}
}

func TestCloudIngressUsesTrustedSource(t *testing.T) {
	s := testServer(t)
	s.Config.RailwayIngress = true
	now := time.Now()
	s.Now = func() time.Time { return now }
	h := s.Handler()
	for i := range 130 {
		r := httptest.NewRequest("GET", s.Config.Origin+"/api/account", nil)
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		src := netip.MustParseAddr(host)
		want := http.StatusUnauthorized
		if i == 128 {
			want = http.StatusTooManyRequests
		}
		if i == 129 {
			src = src.Next()
		}
		r.Header.Set("X-Real-IP", src.String())
		r.Header.Set("X-Forwarded-Host", r.Host)
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("X-Forwarded-For", strings.Repeat("x", i))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want || want == 429 && w.Header().Get("Retry-After") != "1" {
			t.Fatalf("request %d returned %d", i, w.Code)
		}
	}
}
