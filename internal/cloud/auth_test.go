package cloud

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

type authTransport func(*http.Request) *http.Response

func (f authTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }

func authReply(body string) *http.Response {
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

type authFixture struct {
	t         *testing.T
	s         *Server
	mux       http.Handler
	now       time.Time
	googleKey *rsa.PrivateKey
	googleID  string
	githubID  int
	params    url.Values
	calls     int
}

func setupAuth(t *testing.T) *authFixture {
	t.Helper()
	f := &authFixture{t: t, s: testServer(t), now: time.Unix(1800000000, 0), googleID: "example-subject", githubID: 42}
	f.s.Config.GoogleClientID, f.s.Config.GoogleClientSecret = "google-test", "test-only"
	f.s.Config.GitHubClientID, f.s.Config.GitHubClientSecret = "github-test", "test-only"
	f.s.Now = func() time.Time { return f.now }
	f.s.Client = &http.Client{Transport: authTransport(f.provider)}
	f.mux = f.s.Handler()
	return f
}

func (f *authFixture) provider(r *http.Request) *http.Response {
	f.t.Helper()
	f.calls++
	if _, ok := r.Context().Deadline(); !ok {
		f.t.Fatal("missing provider deadline")
	}
	if r.Method == "POST" {
		if r.ParseForm() != nil || r.Form.Get("code") != "TESTCODE" || r.Form.Get("client_id") != f.params.Get("client_id") ||
			r.Form.Get("client_secret") != "test-only" || r.Form.Get("redirect_uri") != f.params.Get("redirect_uri") ||
			authChallenge(r.Form.Get("code_verifier")) != f.params.Get("code_challenge") ||
			r.Header.Get("Authorization") != "" || r.URL.RawQuery != "" {
			f.t.Fatal("invalid provider exchange")
		}
	}
	switch r.URL.String() {
	case "https://github.com/login/oauth/access_token":
		if r.Method != "POST" {
			f.t.Fatal("expected code exchange")
		}
		return authReply(`{"token_type":"bearer","scope":"","access_token":"TESTONLY"}`)
	case "https://api.github.com/user":
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer TESTONLY" {
			f.t.Fatal("bad user lookup")
		}
		return authReply(authTestJSON(f.t, map[string]any{"id": f.githubID, "login": "example", "email": "test@example.com"}))
	case "https://oauth2.googleapis.com/token":
		if r.Method != "POST" || r.Form.Get("grant_type") != "authorization_code" {
			f.t.Fatal("bad google exchange")
		}
		return authReply(authTestJSON(f.t, map[string]string{"id_token": f.sign("RS256", f.claims())}))
	case "https://www.googleapis.com/oauth2/v3/certs":
		if r.Method != "GET" || r.Header.Get("Authorization") != "" {
			f.t.Fatal("bad key fetch")
		}
		k := f.googleKey.PublicKey
		return authReply(authTestJSON(f.t, map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "alg": "RS256", "kid": "test", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(k.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.E)).Bytes()),
		}}}))
	default:
		f.t.Fatal("unexpected provider request")
	}
	return nil
}

func authTestJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal("encoding test data")
	}
	return string(data)
}

func (f *authFixture) claims() map[string]any {
	return map[string]any{"iss": "https://accounts.google.com", "aud": "google-test", "azp": "google-test", "sub": f.googleID,
		"nonce": f.params.Get("nonce"), "iat": f.now.Unix(), "exp": f.now.Add(time.Hour).Unix(), "email": "test@example.com"}
}

func (f *authFixture) sign(alg string, claims map[string]any) string {
	if f.googleKey == nil {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			f.t.Fatal("generate synthetic key")
		}
		f.googleKey = key
	}
	encode := func(v any) string { return base64.RawURLEncoding.EncodeToString([]byte(authTestJSON(f.t, v))) }
	text := encode(map[string]string{"kid": "test", "alg": alg}) + "." + encode(claims)
	sum := sha256.Sum256([]byte(text))
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.googleKey, crypto.SHA256, sum[:])
	if err != nil {
		f.t.Fatal("signing fixture")
	}
	return text + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func (f *authFixture) request(status int, method, path, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	f.t.Helper()
	r := httptest.NewRequest(method, f.s.Config.Origin+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	if method != http.MethodGet {
		r.Header.Set("Origin", f.s.Config.Origin)
	}
	for _, c := range cookies {
		if c != nil {
			r.AddCookie(c)
		}
	}
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	if w.Code != status {
		f.t.Fatalf("%s %s status %d, want %d", method, r.URL.Path, w.Code, status)
	}
	return w
}

func authTestCookie(t *testing.T, w *httptest.ResponseRecorder, name string) *http.Cookie {
	t.Helper()
	for _, c := range w.Result().Cookies() {
		if c.Name == name && c.MaxAge > 0 && c.Value != "" && c.HttpOnly && c.Secure && c.Domain == "" && c.Path == "/" && c.SameSite == http.SameSiteLaxMode {
			return c
		}
	}
	t.Fatal("missing secure cookie")
	return nil
}

func (f *authFixture) start(provider, intent string, session *http.Cookie) (string, *http.Cookie) {
	f.t.Helper()
	w := f.request(302, "GET", "/auth/"+provider+"/start?intent="+intent, "", session)
	u, err := url.Parse(w.Header().Get("Location"))
	if err != nil {
		f.t.Fatal("bad redirect")
	}
	f.params = u.Query()
	p := f.params
	if p.Get("redirect_uri") != "https://example.com/auth/"+provider+"/callback" || p.Get("client_id") != provider+"-test" ||
		p.Get("state") == "" || p.Get("code_challenge_method") != "S256" || p.Get("prompt") != "select_account" || p.Has("client_secret") {
		f.t.Fatal("bad authorization request")
	}
	if provider == "google" {
		if p.Get("scope") != "openid email" || p.Get("nonce") == "" || u.Host != "accounts.google.com" {
			f.t.Fatal("bad Google request")
		}
	} else if p.Has("scope") || u.Host != "github.com" {
		f.t.Fatal("bad GitHub request")
	}
	c := authTestCookie(f.t, w, authFlowCookie)
	if p.Get("code_challenge") != authChallenge(c.Value) || strings.Contains(u.String(), c.Value) {
		f.t.Fatal("bad PKCE challenge")
	}
	return "/auth/" + provider + "/callback?state=" + url.QueryEscape(p.Get("state")), c
}

func (f *authFixture) callback(path, want string, cookies ...*http.Cookie) *http.Cookie {
	f.t.Helper()
	w := f.request(303, "GET", path+"&code=TESTCODE", "", cookies...)
	if w.Header().Get("Location") != want {
		f.t.Fatalf("callback did not return expected destination %s", want)
	}
	if want == "/" {
		return authTestCookie(f.t, w, authCookie)
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == authCookie {
			f.t.Fatal("unexpected session on error")
		}
	}
	return nil
}

func (f *authFixture) authorize(provider, intent string, session *http.Cookie) *http.Cookie {
	f.t.Helper()
	path, c := f.start(provider, intent, session)
	return f.callback(path, "/", c, session)
}

type authTestAccount struct {
	ID        string
	Providers []string
	Sessions  []authSession
	Fresh     bool
}

func (f *authFixture) account(session *http.Cookie) authTestAccount {
	f.t.Helper()
	w := f.request(200, "GET", "/api/account", "", session)
	var a authTestAccount
	if json.Unmarshal(w.Body.Bytes(), &a) != nil || a.ID == "" {
		f.t.Fatal("invalid account response")
	}
	for _, forbidden := range []string{session.Value, digest(session.Value), "example.com", f.googleID, "TESTONLY", "token_hash", "user_id"} {
		if strings.Contains(w.Body.String(), forbidden) {
			f.t.Fatal("account leaked private data")
		}
	}
	return a
}

func TestAuthStateAndReplay(t *testing.T) {
	f := setupAuth(t)
	f.request(401, "GET", "/auth/github/start?intent=link", "")
	f.request(400, "GET", "/auth/github/start?intent=unknown", "")
	f.request(404, "GET", "/auth/unknown/start?intent=login", "")
	path, c := f.start("github", "login", nil)
	f.callback(path, "/?auth=invalid")
	f.callback(path, "/?auth=invalid", &http.Cookie{Name: authFlowCookie, Value: "wrong"})
	f.callback(path+"&state=another", "/?auth=invalid", c)
	f.callback(strings.Replace(path, "github", "google", 1), "/?auth=invalid", c)
	f.callback(path+"&error=access_denied", "/?auth=cancelled", c)
	f.callback(path, "/?auth=invalid", c)
	path, c = f.start("github", "login", nil)
	f.now = f.now.Add(authFlowLifetime)
	f.callback(path, "/?auth=invalid", c)
	if f.calls != 0 {
		t.Fatal("provider called on invalid flow")
	}
	path, c = f.start("github", "login", nil)
	session := f.callback(path, "/", c)
	f.callback(path, "/?auth=invalid", c)
	if f.calls != 2 {
		t.Fatal("replayed exchange")
	}
	if w := f.request(303, "GET", "/auth/github/start?intent=login", "", session); w.Header().Get("Location") != "/" || len(w.Result().Cookies()) != 0 {
		t.Fatal("stale login must return locally")
	}
	f.request(401, "GET", "/api/account", "", &http.Cookie{Name: authCookie, Value: f.account(session).Sessions[0].ID})
	r := httptest.NewRequest("GET", "https://example.com/auth/google/start?intent=link", nil)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	r.AddCookie(session)
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("cross-site link permitted")
	}
}

func TestAuthLinkReauthAndUnlink(t *testing.T) {
	f := setupAuth(t)
	first := f.authorize("google", "login", nil)
	a := f.account(first)
	if !a.Fresh || !slices.Equal(a.Providers, []string{"google"}) {
		t.Fatal("bad initial account")
	}
	f.request(409, "DELETE", "/api/identities/google", "{}", first)
	f.now = f.now.Add(authFreshness)
	if f.account(first).Fresh {
		t.Fatal("stale session fresh")
	}
	f.request(403, "GET", "/auth/github/start?intent=link", "", first)
	f.request(403, "POST", "/api/recovery/codes", "{}", first)
	f.request(403, "DELETE", "/api/identities/google", "{}", first)
	path, c := f.start("github", "reauth", first)
	f.callback(path, "/?auth=conflict", c, first)
	if f.account(first).Fresh {
		t.Fatal("wrong identity elevated")
	}
	second := f.authorize("google", "reauth", first)
	f.request(401, "GET", "/api/account", "", first)
	if b := f.account(second); !b.Fresh || a.Sessions[0].ExpiresAt != b.Sessions[0].ExpiresAt {
		t.Fatal("reauth expiry or freshness")
	}
	linked := f.authorize("github", "link", second)
	f.request(401, "GET", "/api/account", "", second)
	other := f.authorize("github", "login", nil)
	if b := f.account(other); a.ID != b.ID || !slices.Equal(b.Providers, []string{"github", "google"}) {
		t.Fatal("link mismatch")
	}
	f.request(200, "DELETE", "/api/identities/github", "{}", linked)
	f.request(401, "GET", "/api/account", "", other)
	f.request(409, "DELETE", "/api/identities/google", "{}", linked)
	f.now = f.now.Add(authLifetime)
	f.request(401, "GET", "/api/account", "", linked)
}

func TestAuthIsolation(t *testing.T) {
	f := setupAuth(t)
	google := f.authorize("google", "login", nil)
	github := f.authorize("github", "login", nil)
	a, b := f.account(google), f.account(github)
	if a.ID == b.ID {
		t.Fatal("same email merged accounts")
	}
	path, c := f.start("github", "link", google)
	f.callback(path, "/?auth=conflict", c, google)
	path, c = f.start("google", "reauth", google)
	f.callback(path, "/?auth=invalid", c, github)
	f.googleID = "another-subject"
	path, c = f.start("google", "reauth", google)
	f.callback(path, "/?auth=conflict", c, google)
	path, c = f.start("google", "link", google)
	f.callback(path, "/?auth=conflict", c, google)
	f.request(404, "DELETE", "/api/sessions/"+a.Sessions[0].ID, "{}", github)
	f.request(404, "DELETE", "/api/identities/google", "{}", github)
	f.account(google)
	another := f.authorize("github", "login", nil)
	if f.account(another).ID != b.ID {
		t.Fatal("changed account on login")
	}
	f.request(200, "DELETE", "/api/sessions/"+b.Sessions[0].ID, "{}", another)
	f.request(401, "GET", "/api/account", "", github)
	f.request(200, "POST", "/api/logout", "{}", another)
	f.request(401, "GET", "/api/account", "", another)
}

func TestAuthRevokedDuringExchange(t *testing.T) {
	f := setupAuth(t)
	session := f.authorize("github", "login", nil)
	path, c := f.start("google", "link", session)
	f.s.Client.Transport = authTransport(func(r *http.Request) *http.Response {
		if r.Method == "POST" {
			f.request(200, "POST", "/api/logout", "{}", session)
		}
		return f.provider(r)
	})
	f.callback(path, "/?auth=invalid", c, session)
	f.request(401, "GET", "/api/account", "", session)
}

func TestAuthRecoveryAndCascade(t *testing.T) {
	f := setupAuth(t)
	session := f.authorize("github", "login", nil)
	a := f.account(session)
	codes := func() []string {
		w := f.request(200, "POST", "/api/recovery/codes", "{}", session)
		var result struct{ Codes []string }
		if json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Codes) < 2 {
			t.Fatal("codes missing")
		}
		return result.Codes
	}
	recoverCode := func(status int, code string) *httptest.ResponseRecorder {
		return f.request(status, "POST", "/api/recovery", authTestJSON(t, map[string]string{"code": code}))
	}
	old, current := codes(), codes()
	recoverCode(401, old[0])
	var stored string
	if err := f.s.DB.QueryRow("SELECT code_hash FROM recovery_codes WHERE code_hash=?", digest(current[0])).Scan(&stored); err != nil || stored == current[0] {
		t.Fatal("recovery hash missing")
	}
	next := authTestCookie(t, recoverCode(200, current[0]), authCookie)
	recoverCode(401, current[0])
	f.request(401, "GET", "/api/account", "", session)
	if b := f.account(next); !b.Fresh || b.ID != a.ID || len(b.Sessions) != 1 || !b.Sessions[0].Current {
		t.Fatal("invalid recovery session")
	}
	path, c := f.start("google", "link", next)
	if _, err := f.s.DB.Exec("DELETE FROM users WHERE id=?", a.ID); err != nil {
		t.Fatal("delete account")
	}
	f.callback(path, "/?auth=invalid", c, next)
	recoverCode(401, current[1])
	f.request(401, "GET", "/api/account", "", next)
	for _, table := range []string{"identities", "sessions", "auth_challenges", "recovery_codes"} {
		var n int
		if err := f.s.DB.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("cascade failed for %s", table)
		}
	}
}

func TestAuthConcurrentRecovery(t *testing.T) {
	f := setupAuth(t)
	session := f.authorize("github", "login", nil)
	w := f.request(200, "POST", "/api/recovery/codes", "{}", session)
	var result struct{ Codes []string }
	if json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Codes) == 0 {
		t.Fatal("missing recovery codes")
	}
	body := authTestJSON(t, map[string]string{"code": result.Codes[0]})
	post := func(origin string) int {
		r := httptest.NewRequest("POST", f.s.Config.Origin+"/api/recovery", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		f.mux.ServeHTTP(w, r)
		return w.Code
	}
	if post("https://other.example.com") != 403 {
		t.Fatal("cross-site recovery")
	}
	results := make(chan int, 2)
	for range 2 {
		go func() { results <- post(f.s.Config.Origin) }()
	}
	got := []int{<-results, <-results}
	slices.Sort(got)
	if !slices.Equal(got, []int{200, 401}) {
		t.Fatalf("recovery statuses %v", got)
	}
}

func TestAuthSignupRollback(t *testing.T) {
	f := setupAuth(t)
	if _, err := f.s.DB.Exec(`CREATE TRIGGER refuse_session BEFORE INSERT ON sessions
        BEGIN SELECT RAISE(ABORT,'simulated storage failure'); END`); err != nil {
		t.Fatal("create trigger")
	}
	path, c := f.start("github", "login", nil)
	f.callback(path, "/?auth=failed", c)
	var count int
	if err := f.s.DB.QueryRow("SELECT count(*) FROM users").Scan(&count); err != nil || count != 0 {
		t.Fatal("partial signup")
	}
}

func TestAuthGoogleValidation(t *testing.T) {
	f := setupAuth(t)
	f.start("google", "login", nil)
	verify := func(token string) bool {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		sub, ok := f.s.googleSubject(ctx, token, "google-test", f.params.Get("nonce"))
		if ok && sub != f.googleID {
			t.Fatal("wrong subject")
		}
		return ok
	}
	valid := f.sign("RS256", f.claims())
	if !verify(valid) {
		t.Fatal("valid ID token rejected")
	}
	for _, test := range []struct {
		field string
		bad   any
	}{
		{"iss", "https://example.com"}, {"aud", "other-app"}, {"azp", "other-app"}, {"azp", nil},
		{"sub", ""}, {"sub", "two words"}, {"sub", strings.Repeat("s", 256)},
		{"nonce", "wrong"}, {"nonce", nil}, {"iat", nil}, {"iat", f.now.Unix() + 120},
		{"iat", f.now.Unix() - 3600}, {"nbf", f.now.Unix() + 1}, {"exp", f.now.Unix()},
	} {
		claims := f.claims()
		claims[test.field] = test.bad
		if verify(f.sign("RS256", claims)) {
			t.Fatalf("accepted invalid %s", test.field)
		}
	}
	if verify(f.sign("none", f.claims())) || verify(valid+".extra") {
		t.Fatal("accepted invalid JWT structure or algorithm")
	}
	parts := strings.Split(valid, ".")
	parts[2] = base64.RawURLEncoding.EncodeToString(make([]byte, 256))
	if verify(strings.Join(parts, ".")) {
		t.Fatal("accepted bad signature")
	}
	// A different key with the same kid must not validate the old signature.
	f.googleKey = nil
	rotated := f.sign("RS256", f.claims())
	if verify(valid) || !verify(rotated) {
		t.Fatal("signing key rotation")
	}
}

func TestAuthGitHubGrantAndProviderFailure(t *testing.T) {
	for _, test := range []struct{ name, body string }{
		{"broad", `{"token_type":"bearer","scope":"repo","access_token":"TESTONLY"}`},
		{"ambiguous", `{"token_type":"bearer","scope":"repo","scope":"","access_token":"TESTONLY"}`},
		{"missing", `{"token_type":"bearer","access_token":"TESTONLY"}`},
		{"null", `{"token_type":"bearer","scope":null,"access_token":"TESTONLY"}`},
		{"wrong-type", `{"token_type":"other","scope":"","access_token":"TESTONLY"}`},
		{"error", `{"error":"denied","token_type":"bearer","scope":"","access_token":"TESTONLY"}`},
		{"oversized", strings.Repeat(" ", 129<<10) + `{"token_type":"bearer","scope":"","access_token":"TESTONLY"}`},
		{"redirect", ""}, {"outage", ""}, {"contradictory", ""}, {"missing-id", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := setupAuth(t)
			path, c := f.start("github", "login", nil)
			calls := 0
			f.s.Client.Transport = authTransport(func(r *http.Request) *http.Response {
				calls++
				if calls == 1 {
					resp := authReply(test.body)
					switch test.name {
					case "redirect":
						resp.StatusCode = 307
						resp.Header.Set("Location", "https://example.com/other")
					case "outage":
						resp.StatusCode = 503
					case "contradictory", "missing-id":
						return f.provider(r)
					}
					return resp
				}
				switch test.name {
				case "contradictory":
					resp := f.provider(r)
					resp.Header.Set("X-OAuth-Scopes", "user")
					return resp
				case "missing-id":
					return authReply(`{"login":"example"}`)
				default:
					t.Fatal("followed redirect or used untrusted grant")
				}
				return nil
			})
			f.callback(path, "/?auth=failed", c)
			f.callback(path, "/?auth=invalid", c)
			var count int
			if err := f.s.DB.QueryRow("SELECT count(*) FROM users").Scan(&count); err != nil || count != 0 {
				t.Fatal("account created on provider error")
			}
		})
	}
}
