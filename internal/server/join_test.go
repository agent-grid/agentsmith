package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// joinEnv is a test server with the real scripts/install.sh in dist/.
func joinEnv(t *testing.T) (*testEnv, []byte) {
	t.Helper()
	e := newTestEnv(t)
	inst, err := os.ReadFile("../../scripts/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	writeDist(t, e.srv.Cfg.DataDir, map[string]string{"install.sh": string(inst)})
	return e, inst
}

// shortCode creates a short join code through the dashboard API.
func (e *testEnv) shortCode(req api.JoinTokenRequest) api.JoinTokenResponse {
	e.t.Helper()
	req.Kind = api.JoinKindShort
	return e.joinToken(req)
}

func pathCode(tok string) string { return strings.TrimPrefix(tok, shortCodePrefix) }

// raw sends one request without following redirects and without cookies.
func (e *testEnv) raw(method, target string, hdr map[string]string) (*http.Response, []byte) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.ts.URL+target, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	for k, v := range hdr {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func (e *testEnv) resetJoinLimits() { e.srv.joinLimit = newJoinLimiter() }

func wantScriptHeaders(t *testing.T, resp *http.Response, body []byte) {
	t.Helper()
	h := resp.Header
	for k, v := range map[string]string{
		"Content-Type":            "text/plain; charset=utf-8",
		"X-Content-Type-Options":  "nosniff",
		"Cache-Control":           "no-store",
		"Referrer-Policy":         "no-referrer",
		"Content-Security-Policy": joinScriptCSP,
		"X-Robots-Tag":            "noindex, nofollow",
		"Content-Length":          strconv.Itoa(len(body)),
	} {
		if h.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, h.Get(k), v)
		}
	}
	for _, k := range []string{"ETag", "Last-Modified", "Set-Cookie", "Location"} {
		if h.Get(k) != "" {
			t.Errorf("unexpected %s: %q", k, h.Get(k))
		}
	}
}

// 1. A valid code: 200, the H1 headers, install.sh with only line 2 changed,
// ending with main "$@".
func TestJoinScriptServed(t *testing.T) {
	e, inst := joinEnv(t)
	jt := e.shortCode(api.JoinTokenRequest{})
	if !ascTokenRE.MatchString(jt.Token) || jt.ShortCommand == "" || jt.ID == 0 {
		t.Fatalf("short code response: %+v", jt)
	}
	if exp := time.Until(jt.ExpiresAt); exp < 14*time.Minute || exp > 16*time.Minute {
		t.Fatalf("default expiry %v, want 15 minutes", exp)
	}
	resp, body := e.raw("GET", "/join/"+pathCode(jt.Token), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	wantScriptHeaders(t, resp, body)
	want := bytes.Split(inst, []byte("\n"))
	got := bytes.Split(body, []byte("\n"))
	if len(got) != len(want) {
		t.Fatalf("line count %d, want %d", len(got), len(want))
	}
	for i := range want {
		if i == 1 {
			continue
		}
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("line %d changed: %q", i+1, got[i])
		}
	}
	line2 := "set +x; AGENTSMITH_BASE_URL='http://127.0.0.1:7878/dl'; as_preset_join='http://127.0.0.1:7878'; as_preset_allow_http=1; as_preset_token='" + jt.Token + "'"
	if string(got[1]) != line2 {
		t.Fatalf("line 2 = %q\nwant %q", got[1], line2)
	}
	if !bytes.HasSuffix(body, []byte("\nmain \"$@\"\n")) {
		t.Fatal("the script does not end with main \"$@\"")
	}
	// Upper-case path codes are accepted.
	if resp, _ := e.raw("GET", "/join/"+strings.ToUpper(pathCode(jt.Token)), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("upper-case code: %d", resp.StatusCode)
	}
}

// 2. Fetching spends nothing; no 206 or 304.
func TestJoinFetchSpendsNothing(t *testing.T) {
	e, _ := joinEnv(t)
	jt := e.shortCode(api.JoinTokenRequest{})
	p := "/join/" + pathCode(jt.Token)
	var full []byte
	for i := 0; i < 5; i++ {
		resp, b := e.raw("GET", p, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %d: %d", i, resp.StatusCode)
		}
		full = b
	}
	for i := 0; i < 3; i++ {
		resp, b := e.raw("HEAD", p, nil)
		if resp.StatusCode != http.StatusOK || len(b) != 0 || resp.Header.Get("Content-Length") != strconv.Itoa(len(full)) {
			t.Fatalf("HEAD: %d len %d cl %q", resp.StatusCode, len(b), resp.Header.Get("Content-Length"))
		}
	}
	for _, h := range []map[string]string{{"Range": "bytes=100-"}, {"If-None-Match": `"x"`}, {"If-Modified-Since": time.Now().UTC().Format(http.TimeFormat)}} {
		resp, b := e.raw("GET", p, h)
		if resp.StatusCode != http.StatusOK || !bytes.Equal(b, full) {
			t.Fatalf("%v: %d, %d bytes", h, resp.StatusCode, len(b))
		}
	}
	if code, _ := e.enroll(jt.Token); code != http.StatusOK {
		t.Fatalf("enroll after fetches: %d", code)
	}
}

// 3. Every invalid case: the same 404, byte for byte; never a 3xx.
func TestJoinInvalidIsOne404(t *testing.T) {
	e, _ := joinEnv(t)
	valid := e.shortCode(api.JoinTokenRequest{})
	vc := pathCode(valid.Token)
	expired := e.shortCode(api.JoinTokenRequest{TTLMinutes: 1})
	spent := e.shortCode(api.JoinTokenRequest{})
	if code, _ := e.enroll(spent.Token); code != http.StatusOK {
		t.Fatalf("enroll: %d", code)
	}
	revoked := e.shortCode(api.JoinTokenRequest{})
	e.mustStatus(http.StatusNoContent, "DELETE", fmt.Sprintf("/api/ui/join-tokens/%d", revoked.ID), nil)
	long := e.joinToken(api.JoinTokenRequest{})
	e.advance(2 * time.Minute)

	var first []byte
	var firstHdr http.Header
	check := func(name, target string) {
		t.Helper()
		e.resetJoinLimits()
		resp, b := e.raw("GET", target, nil)
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			t.Fatalf("%s: redirect %d to %q", name, resp.StatusCode, resp.Header.Get("Location"))
		}
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s: status %d", name, resp.StatusCode)
		}
		if first == nil {
			first, firstHdr = b, resp.Header
			if string(b) != joinNotFoundBody {
				t.Fatalf("404 body %q", b)
			}
			return
		}
		if !bytes.Equal(b, first) {
			t.Fatalf("%s: body differs: %q", name, b)
		}
		for _, k := range []string{"Content-Type", "Content-Length", "Cache-Control", "Content-Security-Policy"} {
			if resp.Header.Get(k) != firstHdr.Get(k) {
				t.Fatalf("%s: %s differs", name, k)
			}
		}
	}
	check("unknown", "/join/aaaaaaaaaaaaaaaa")
	check("malformed", "/join/ABC")
	check("15 chars", "/join/"+vc[:15])
	check("17 chars", "/join/"+vc+"a")
	check("bad alphabet", "/join/"+vc[:15]+"1")
	check("trailing slash", "/join/"+vc+"/")
	check("double slash", "//join/"+vc)
	check("double inner slash", "/join//"+vc)
	check("dot segment", "/join/../join/"+vc)
	check("query", "/join/"+vc+"?x")
	check("empty query", "/join/"+vc+"?")
	check("extra segment", "/join/"+vc+"/x")
	check("bare", "/join")
	check("bare slash", "/join/")
	check("upper-case route", "/JOIN/"+vc)
	check("mixed-case route", "/Join/"+vc)
	check("expired", "/join/"+pathCode(expired.Token))
	check("spent", "/join/"+pathCode(spent.Token))
	check("revoked", "/join/"+pathCode(revoked.Token))
	check("long token", "/join/"+strings.TrimPrefix(long.Token, "asj_"))
	e.srv.Cfg.Demo = true
	check("demo", "/join/"+vc)
	e.srv.Cfg.Demo = false
	pub := e.srv.Cfg.PublicURL
	e.srv.Cfg.PublicURL = "http://192.0.2.9:7878" // plain http off loopback, not approved
	e.srv.Cfg.PlainHTTPOK = false
	check("plain http not approved", "/join/"+vc)
	e.srv.Cfg.PublicURL = pub
	// The valid code still works: none of the above touched it.
	e.resetJoinLimits()
	if resp, _ := e.raw("GET", "/join/"+vc, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("valid code after the misses: %d", resp.StatusCode)
	}
}

// 4. Other methods: 405.
func TestJoinMethods(t *testing.T) {
	e, _ := joinEnv(t)
	jt := e.shortCode(api.JoinTokenRequest{})
	for _, m := range []string{"POST", "PUT", "DELETE", "PATCH"} {
		if resp, _ := e.raw(m, "/join/"+pathCode(jt.Token), nil); resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s: %d", m, resp.StatusCode)
		}
	}
}

// 5. The Host check applies; the URL is public_url, never the Host.
func TestJoinHostAndURL(t *testing.T) {
	e, _ := joinEnv(t)
	jt := e.shortCode(api.JoinTokenRequest{})
	p := "/join/" + pathCode(jt.Token)
	if resp, _ := e.raw("GET", p, map[string]string{"Host": "evil.example"}); resp.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("evil Host: %d", resp.StatusCode)
	}
	_, port, _ := strings.Cut(e.srv.Cfg.Listen, ":")
	resp, b := e.raw("GET", p, map[string]string{"Host": "localhost:" + port, "X-Forwarded-Host": "evil.example", "X-Forwarded-Proto": "https"})
	line2 := strings.Split(string(b), "\n")[1]
	if resp.StatusCode != http.StatusOK || strings.Contains(line2, "localhost") || strings.Contains(string(b), "evil") ||
		!strings.Contains(line2, "as_preset_join='http://127.0.0.1:7878'") {
		t.Fatalf("loopback Host: %d", resp.StatusCode)
	}
}

// 6. Rate limits before the lookup; RemoteAddr only.
func TestJoinRateLimits(t *testing.T) {
	e, _ := joinEnv(t)
	jt := e.shortCode(api.JoinTokenRequest{})
	for i := 0; i < joinMissesPerIP; i++ {
		if resp, _ := e.raw("GET", fmt.Sprintf("/join/%016d", 0)[:22], nil); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("miss %d: %d", i, resp.StatusCode)
		}
	}
	resp, _ := e.raw("GET", "/join/bbbbbbbbbbbbbbbb", map[string]string{"X-Forwarded-For": "203.0.113.9"})
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("sixth miss: %d", resp.StatusCode)
	}
	if resp, _ := e.raw("GET", "/join/"+pathCode(jt.Token), nil); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("valid code from a blocked IP: %d", resp.StatusCode)
	}
	// Another IP is unaffected (the limiter is keyed by RemoteAddr).
	l, now := e.srv.joinLimit, e.now()
	if l.check("192.0.2.7", now, true) != 0 {
		t.Fatal("another IP was limited")
	}
	// Until the global miss limit.
	for i := 0; i < joinGlobalMisses; i++ {
		l.miss(fmt.Sprintf("198.51.100.%d", i%250), now)
	}
	if l.check("192.0.2.8", now, true) == 0 {
		t.Fatal("global miss limit not applied")
	}
	// After the block, the IP may try again.
	e.advance(joinIPBlock + joinGlobalBlock + time.Second)
	if resp, _ := e.raw("GET", "/join/"+pathCode(jt.Token), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("after the block: %d", resp.StatusCode)
	}
	// Per minute: 30 requests.
	e.resetJoinLimits()
	for i := 0; i < joinReqPerMinute; i++ {
		e.raw("HEAD", "/join/"+pathCode(jt.Token), nil)
	}
	if resp, _ := e.raw("GET", "/join/"+pathCode(jt.Token), nil); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("31st request: %d", resp.StatusCode)
	}
	// A refused enroll with an asc_ code counts as a miss.
	e.resetJoinLimits()
	for i := 0; i < joinMissesPerIP; i++ {
		if code, _ := e.enroll("asc_cccccccccccccccc"); code != http.StatusUnauthorized {
			t.Fatalf("bad code enroll: %d", code)
		}
	}
	if code, _ := e.enroll(jt.Token); code != http.StatusTooManyRequests {
		t.Fatalf("enroll after five refused codes: %d", code)
	}
}

// 7. No code in any log; the path is /join/[redacted].
func TestJoinNeverLogsTheCode(t *testing.T) {
	e, _ := joinEnv(t)
	logs := e.captureLogs()
	jt := e.shortCode(api.JoinTokenRequest{})
	code := pathCode(jt.Token)
	e.raw("GET", "/join/"+code, nil)
	e.raw("HEAD", "/join/"+code, nil)
	e.raw("GET", "/join/"+code+"/", nil)
	e.raw("GET", "/join/"+code+"?q="+code, nil)
	e.raw("GET", "//join/"+code, nil)
	e.raw("GET", "/JOIN/"+code, nil)
	e.raw("GET", "/Join/"+strings.ToUpper(code), nil)
	e.raw("GET", "/jOiN//"+code+"/", nil)
	e.raw("POST", "/join/"+code, nil)
	e.raw("GET", "/join/"+code, map[string]string{"Host": "evil.example"})
	e.resetJoinLimits()
	// A forced panic inside the handler.
	st := e.srv.Store
	e.srv.Store = nil
	if resp, _ := e.raw("GET", "/join/"+code, nil); resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("forced panic: %d", resp.StatusCode)
	}
	e.srv.Store = st
	if c, _ := e.enroll(jt.Token); c != http.StatusOK {
		t.Fatalf("enroll: %d", c)
	}
	for i := 0; i < 7; i++ {
		e.raw("GET", "/join/"+code, nil)
	}
	l := logs.String()
	if strings.Contains(strings.ToLower(l), code) || strings.Contains(strings.ToLower(l), "asc_") {
		t.Fatalf("the code reached the log:\n%s", l)
	}
	if !strings.Contains(l, joinRedactedPath) || !strings.Contains(l, "panic serving request") {
		t.Fatalf("log:\n%s", l)
	}
}

// 8. Creation limits; a stored row that is not single use and short-lived
// is refused at enroll with 403; only the SHA-256 is stored.
func TestJoinCodeLimits(t *testing.T) {
	e, _ := joinEnv(t)
	e.login()
	for _, req := range []api.JoinTokenRequest{
		{Kind: api.JoinKindShort, Uses: 2},
		{Kind: api.JoinKindShort, TTLMinutes: 61},
		{Kind: api.JoinKindShort, TTLMinutes: -1},
		{Kind: "medium"},
	} {
		e.mustStatus(http.StatusBadRequest, "POST", "/api/ui/join-tokens", req)
	}
	jt := e.shortCode(api.JoinTokenRequest{TTLMinutes: 60})
	var n int
	_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM join_tokens WHERE hash = ?`, hashToken(jt.Token)).Scan(&n)
	if n != 1 {
		t.Fatal("hash not stored")
	}
	_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM join_tokens WHERE hash = ? OR hash = ?`, jt.Token, pathCode(jt.Token)).Scan(&n)
	if n != 0 {
		t.Fatal("raw code stored")
	}
	// Rows that break the rule, written behind the server's back.
	now := e.now()
	for _, row := range []store.JoinToken{
		{Kind: store.JoinKindShort, CreatedAt: now, ExpiresAt: now.Add(30 * time.Minute), UsesLeft: 2},
		{Kind: store.JoinKindShort, CreatedAt: now, ExpiresAt: now.Add(2 * time.Hour), UsesLeft: 1},
	} {
		tok, _ := newShortCode()
		row.Hash = hashToken(tok)
		if _, err := e.st.CreateJoinToken(context.Background(), row); err != nil {
			t.Fatal(err)
		}
		if code, _ := e.enroll(tok); code != http.StatusForbidden {
			t.Fatalf("broad short row: %d", code)
		}
		e.resetJoinLimits()
		if resp, _ := e.raw("GET", "/join/"+pathCode(tok), nil); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("broad short row served: %d", resp.StatusCode)
		}
	}
}

// 9. Enroll: one transaction, single use; a 502 and a 426 leave it unspent;
// the dashboard sees who used it.
func TestJoinCodeEnroll(t *testing.T) {
	e, _ := joinEnv(t)
	jt := e.shortCode(api.JoinTokenRequest{})
	// 426: an agent outside the protocol window consumes nothing.
	body, _ := json.Marshal(map[string]any{"join_token": jt.Token, "protocol_version": 99, "host": testHost("build-1")})
	resp, _ := e.do("POST", "/api/agent/v1/enroll", body, withoutHeader("Origin"))
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("426 case: %d", resp.StatusCode)
	}
	// 502: a runner spec GitHub refuses consumes nothing.
	e.login()
	st := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	st.WatchedRepos = []string{"acme/web"}
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", st)
	rj := e.shortCode(api.JoinTokenRequest{TTLMinutes: 10, Runner: &api.RunnerSpec{Repo: "acme/web"}})
	if _, _, err := e.srv.mintRegistrationToken(context.Background(), "acme/web"); err != nil {
		if code, _ := e.enroll(rj.Token); code != http.StatusBadGateway {
			t.Fatalf("502 case: %d", code)
		}
		if _, err := e.st.UsableJoinToken(context.Background(), hashToken(rj.Token), e.now()); err != nil {
			t.Fatalf("502 spent the code: %v", err)
		}
	}
	// Two concurrent enrolls: one 200, one 401.
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			b, _ := json.Marshal(api.EnrollRequest{JoinToken: jt.Token, Host: testHost(fmt.Sprintf("build-%d", i))})
			r, err := http.Post(e.ts.URL+"/api/agent/v1/enroll", "application/json", bytes.NewReader(b))
			if err != nil {
				t.Error(err)
				return
			}
			r.Body.Close()
			codes[i] = r.StatusCode
		}(i)
	}
	wg.Wait()
	if !(codes[0] == 200 && codes[1] == 401 || codes[0] == 401 && codes[1] == 200) {
		t.Fatalf("concurrent enrolls: %v", codes)
	}
	jc := decode[api.JoinCode](t, e.mustStatus(http.StatusOK, "GET", fmt.Sprintf("/api/ui/join-tokens/%d", jt.ID), nil))
	if jc.State != "used" || jc.MachineID == "" || jc.Machine == "" || jc.FromIP != "127.0.0.1" || jc.UsedAt == nil {
		t.Fatalf("join code status: %+v", jc)
	}
	// A used code cannot be revoked; an unused one can.
	e.mustStatus(http.StatusConflict, "DELETE", fmt.Sprintf("/api/ui/join-tokens/%d", jt.ID), nil)
	other := e.shortCode(api.JoinTokenRequest{})
	e.mustStatus(http.StatusNoContent, "DELETE", fmt.Sprintf("/api/ui/join-tokens/%d", other.ID), nil)
	if jc := decode[api.JoinCode](t, e.mustStatus(http.StatusOK, "GET", fmt.Sprintf("/api/ui/join-tokens/%d", other.ID), nil)); jc.State != "revoked" {
		t.Fatalf("revoked state: %+v", jc)
	}
	e.resetJoinLimits()
	if code, _ := e.enroll(other.Token); code != http.StatusUnauthorized {
		t.Fatalf("revoked code enrolled: %d", code)
	}
}

// 10. A public_url holding a quote cannot be saved, and no script is served
// for one.
func TestJoinRefusesUnsafePublicURL(t *testing.T) {
	if _, err := normalizePublicURL("http://a'b:7878"); err == nil {
		t.Fatal("a public_url with a quote was accepted")
	}
	e, _ := joinEnv(t)
	jt := e.shortCode(api.JoinTokenRequest{})
	e.srv.Cfg.PublicURL = "http://x'; rm -rf ~; '"
	resp, b := e.raw("GET", "/join/"+pathCode(jt.Token), nil)
	if resp.StatusCode != http.StatusNotFound || strings.Contains(string(b), "rm -rf") {
		t.Fatalf("unsafe public_url: %d %q", resp.StatusCode, b)
	}
}

// An installer older than level 3 would ignore the presets: no script.
func TestJoinNeedsLevel3Installer(t *testing.T) {
	e, inst := joinEnv(t)
	jt := e.shortCode(api.JoinTokenRequest{})
	old := strings.Replace(string(inst), "# agentsmith-installer-level: 3", "# agentsmith-installer-level: 2", 1)
	writeDist(t, e.srv.Cfg.DataDir, map[string]string{"install.sh": old})
	if resp, _ := e.raw("GET", "/join/"+pathCode(jt.Token), nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("level 2 installer served: %d", resp.StatusCode)
	}
}

// 16. The command builder.
func TestShortJoinCommand(t *testing.T) {
	const code = "asc_abcdefghijklmnop"
	// The longest IPv4 literal (15 characters).
	plain := shortJoinCommand("http://255.255.255.254:7878", code)
	if plain != "curl -fsS --connect-timeout 10 -x '' http://255.255.255.254:7878/join/abcdefghijklmnop | sh" {
		t.Fatalf("plain: %q", plain)
	}
	if len(plain) > 95 {
		t.Fatalf("plain-http IPv4 command is %d characters, want ≤ 95", len(plain))
	}
	tls := shortJoinCommand("https://agentsmith.example.com", code)
	if tls != "curl -fsS --connect-timeout 10 https://agentsmith.example.com/join/abcdefghijklmnop | sh" {
		t.Fatalf("https: %q", tls)
	}
	v6 := shortJoinCommand("http://[fd7a:115c::1]:7878", code)
	if v6 != "curl -fsS --connect-timeout 10 -x '' 'http://[fd7a:115c::1]:7878/join/abcdefghijklmnop' | sh" {
		t.Fatalf("ipv6: %q", v6)
	}
	// Every pasted command fails fast on an unreachable dashboard.
	long := joinCommand("http://192.0.2.9:7878", code)
	for _, c := range []string{plain, tls, v6, long, upgradeCommand("https://agentsmith.example.com")} {
		if !strings.Contains(c, "--connect-timeout 10") {
			t.Fatalf("no connect timeout: %q", c)
		}
	}
	if !strings.Contains(long, "Can'\\''t reach the dashboard at http://192.0.2.9:7878. Is this machine on the same network (Tailscale)?") {
		t.Fatalf("long command has no unreachable message: %q", long)
	}
	for _, c := range []string{plain, tls, v6, joinCommand("https://agentsmith.example.com", code), upgradeCommand("https://agentsmith.example.com")} {
		if strings.Contains(c, " -L") && !strings.Contains(c, "--max-redirs 0") {
			t.Fatalf("command follows redirects: %q", c)
		}
	}
	for _, c := range []string{plain, tls, v6} {
		if strings.Contains(c, "-L") {
			t.Fatalf("short command has -L: %q", c)
		}
	}
	if strings.Contains(tls, "-x ''") || strings.Contains(tls, "noproxy") {
		t.Fatal("https command turns proxies off")
	}
}

// Short links only with the level-3 installer in dist/: otherwise the link
// would be a dead 404, so creating one is a 409 the dialog falls back from.
func TestShortCodeNeedsCurrentInstaller(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	resp, out := e.do("POST", "/api/ui/join-tokens", api.JoinTokenRequest{Kind: api.JoinKindShort})
	if resp.StatusCode != http.StatusConflict || decode[api.ErrorResponse](t, out).Error.Code != "installer_outdated" {
		t.Fatalf("no dist: %d %s", resp.StatusCode, out)
	}
	inst, err := os.ReadFile("../../scripts/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	old := strings.Replace(string(inst), "# agentsmith-installer-level: 3", "# agentsmith-installer-level: 2", 1)
	writeDist(t, e.srv.Cfg.DataDir, map[string]string{"install.sh": old})
	if resp, _ := e.do("POST", "/api/ui/join-tokens", api.JoinTokenRequest{Kind: api.JoinKindShort}); resp.StatusCode != http.StatusConflict {
		t.Fatalf("level 2 installer: %d", resp.StatusCode)
	}
	// The full command still works.
	if jt := e.joinToken(api.JoinTokenRequest{}); jt.Command == "" || jt.ShortCommand != "" {
		t.Fatalf("long token: %+v", jt)
	}
	writeDist(t, e.srv.Cfg.DataDir, map[string]string{"install.sh": string(inst)})
	if jt := e.shortCode(api.JoinTokenRequest{}); jt.ShortCommand == "" {
		t.Fatal("no short command with the current installer")
	}
}

// Under `sh -x` the code assignment on line 2 is not traced.
func TestJoinScriptNotTraced(t *testing.T) {
	e, _ := joinEnv(t)
	jt := e.shortCode(api.JoinTokenRequest{})
	_, body := e.raw("GET", "/join/"+pathCode(jt.Token), nil)
	line2 := strings.Split(string(body), "\n")[1]
	if !strings.HasPrefix(line2, "set +x; ") {
		t.Fatalf("line 2 does not turn tracing off first: %q", line2)
	}
}

// The pasted commands fail fast, and the long one says why in one line, when
// the dashboard cannot be reached (here: a port nothing listens on).
func TestPastedCommandsFailFastWhenUnreachable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Linux and macOS installer command uses /bin/sh")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	addr := testutil.RefusedAddr(t)
	url, facts := "http://"+addr, testutil.PortFacts(addr)
	run := func(cmd string) (string, error) {
		out, err := exec.Command("/bin/sh", "-c", cmd).CombinedOutput()
		return string(out), err
	}
	out, err := run(joinCommand(url, "asj_TESTTOKEN"))
	if err == nil || !strings.Contains(out, "agentsmith: Can't reach the dashboard at "+url+". Is this machine on the same network (Tailscale)?") {
		t.Fatalf("long command: err %v, output %q; %s", err, out, facts)
	}
	if strings.Contains(out, "not served with HTTP 200") {
		t.Fatalf("long command blamed the answer, not the connection: %q; %s", out, facts)
	}
	out, _ = run(shortJoinCommand(url, "asc_abcdefghijklmnop"))
	if !strings.Contains(out, "curl: (7)") {
		t.Fatalf("short command did not fail on connect: %q; %s", out, facts)
	}
}
