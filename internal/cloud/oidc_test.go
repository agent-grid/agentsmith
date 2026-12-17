package cloud

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

type oidcFixture struct {
	*authFixture
	key                              ed25519.PrivateKey
	kid, sub                         string
	authTime                         int64
	discoveries, exchanges, keyReads int
	metadata                         map[string]any
	changeClaims                     func(map[string]any)
	changeHeader                     func(map[string]any)
	changeKeys                       func(map[string]any)
	changeReply                      func(map[string]any)
}

func setupOIDC(t *testing.T) *oidcFixture {
	t.Helper()
	a := setupAuth(t)
	f := &oidcFixture{authFixture: a, sub: a.googleID, authTime: a.now.Unix()}
	c := &a.s.Config
	c.GoogleClientID, c.GoogleClientSecret, c.GitHubClientID, c.GitHubClientSecret = "", "", "", ""
	c.AgentGridIssuer, c.AgentGridClientID, c.AgentGridClientSecret = "https://id.example.com", "example+cloud", "TEST:ONLY+"
	f.rotate("test")
	f.metadata = map[string]any{
		"issuer":                                c.AgentGridIssuer,
		"authorization_endpoint":                c.AgentGridIssuer + "/api/auth/oauth2/authorize",
		"token_endpoint":                        c.AgentGridIssuer + "/api/auth/oauth2/token",
		"jwks_uri":                              c.AgentGridIssuer + "/.well-known/jwks.json",
		"response_types_supported":              []string{"code"},
		"scopes_supported":                      []string{"openid"},
		"id_token_signing_alg_values_supported": []string{"EdDSA"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"client_secret_basic"},
	}
	a.s.Client.Transport = authTransport(f.respond)
	a.mux = a.s.Handler()
	return f
}

func (f *oidcFixture) rotate(id string) {
	f.t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		f.t.Fatal("generate synthetic key")
	}
	f.key, f.kid = key, id
}

func (f *oidcFixture) publicKey() string {
	return base64.RawURLEncoding.EncodeToString(f.key.Public().(ed25519.PublicKey))
}

func (f *oidcFixture) signedToken() string {
	c := f.s.Config
	h := map[string]any{"alg": "EdDSA", "kid": f.kid, "typ": "JWT"}
	claims := map[string]any{
		"iss": c.AgentGridIssuer, "sub": f.sub, "aud": c.AgentGridClientID,
		"iat": f.now.Unix(), "exp": f.now.Add(10 * time.Hour).Unix(), "nonce": f.params.Get("nonce"),
		"acr": "example", "auth_time": f.authTime, "email": "test@example.com",
	}
	if f.changeHeader != nil {
		f.changeHeader(h)
	}
	if f.changeClaims != nil {
		f.changeClaims(claims)
	}
	encode := base64.RawURLEncoding.EncodeToString
	input := encode([]byte(authTestJSON(f.t, h))) + "." + encode([]byte(authTestJSON(f.t, claims)))
	return input + "." + encode(ed25519.Sign(f.key, []byte(input)))
}

func (f *oidcFixture) respond(r *http.Request) *http.Response {
	f.t.Helper()
	f.calls++
	c := f.s.Config
	if _, ok := r.Context().Deadline(); !ok || r.Header.Get("Cookie") != "" || r.URL.RawQuery != "" ||
		(r.Method == "GET" && r.Header.Get("Authorization") != "") {
		f.t.Fatal("unsafe provider request")
	}
	switch r.URL.String() {
	case c.AgentGridIssuer + "/.well-known/openid-configuration":
		if r.Method != "GET" {
			f.t.Fatal("bad discovery method")
		}
		f.discoveries++
		return authReply(authTestJSON(f.t, f.metadata))
	case c.AgentGridIssuer + "/.well-known/jwks.json":
		if r.Method != "GET" {
			f.t.Fatal("bad key method")
		}
		f.keyReads++
		k := map[string]any{"kid": f.kid, "alg": "EdDSA", "kty": "OKP", "use": "sig", "crv": "Ed25519",
			"x": f.publicKey()}
		if f.changeKeys != nil {
			f.changeKeys(k)
		}
		return authReply(authTestJSON(f.t, map[string]any{"keys": []any{k}}))
	case c.AgentGridIssuer + "/api/auth/oauth2/token":
		f.exchanges++
		id, secret, ok := r.BasicAuth()
		if r.Method != "POST" || !ok || id != c.AgentGridClientID || secret != c.AgentGridClientSecret ||
			r.ParseForm() != nil || len(r.PostForm) != 4 || r.PostForm.Get("grant_type") != "authorization_code" ||
			r.PostForm.Get("code") != "TESTCODE" || r.PostForm.Get("redirect_uri") != f.params.Get("redirect_uri") ||
			authChallenge(r.PostForm.Get("code_verifier")) != f.params.Get("code_challenge") {
			f.t.Fatal("bad confidential code exchange")
		}
		reply := map[string]any{"id_token": f.signedToken(), "scope": "openid", "access_token": "TESTONLY", "expires_in": 600, "token_type": "Bearer"}
		if f.changeReply != nil {
			f.changeReply(reply)
		}
		return authReply(authTestJSON(f.t, reply))
	default:
		f.t.Fatal("unexpected provider destination")
	}
	return nil
}

func (f *oidcFixture) begin(intent string, session *http.Cookie) (string, *http.Cookie) {
	f.t.Helper()
	w := f.request(302, "GET", "/auth/agentgrid/start?intent="+intent, "", session)
	u, err := url.Parse(w.Header().Get("Location"))
	c := f.s.Config
	if err != nil || u.Scheme+"://"+u.Host+u.Path != c.AgentGridIssuer+"/api/auth/oauth2/authorize" {
		f.t.Fatal("incorrect authorization endpoint")
	}
	cookie := authTestCookie(f.t, w, authFlowCookie)
	q := u.Query()
	if q.Get("client_id") != c.AgentGridClientID || q.Get("redirect_uri") != c.Origin+"/auth/agentgrid/callback" ||
		q.Get("response_type") != "code" || q.Get("scope") != "openid" || q.Has("resource") || q.Has("max_age") ||
		q.Get("state") == "" || q.Get("nonce") == "" || q.Get("nonce") == q.Get("state") ||
		q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") != authChallenge(cookie.Value) ||
		q.Has("client_secret") || strings.Contains(u.String(), cookie.Value) ||
		(intent == "login" && q.Has("prompt")) || (intent == "reauth" && q.Get("prompt") != "login") {
		f.t.Fatal("bad authorization request")
	}
	f.params = q
	return "/auth/agentgrid/callback?state=" + url.QueryEscape(q.Get("state")), cookie
}

func (f *oidcFixture) login() *http.Cookie {
	f.t.Helper()
	path, c := f.begin("login", nil)
	return f.callback(path, "/", c)
}

func TestOIDCLoginAndReauth(t *testing.T) {
	f := setupOIDC(t)
	first := f.login()
	a := f.account(first)
	if !a.Fresh || !slices.Equal(a.Providers, []string{"agentgrid"}) {
		t.Fatal("incorrect login")
	}
	f.now = f.now.Add(authFreshness)
	f.request(200, "POST", "/api/logout", "{}", first)
	second := f.login()
	b := f.account(second)
	if a.ID != b.ID || b.Fresh {
		t.Fatal("ordinary SSO login renewed freshness or changed identity")
	}
	f.request(403, "DELETE", "/api/account", "{}", second)
	path, c := f.begin("reauth", second)
	f.authTime = f.now.Unix() - 1
	f.callback(path, "/?auth=failed", c, second)
	if f.account(second).Fresh {
		t.Fatal("accepted pre-request authentication")
	}
	path, c = f.begin("reauth", second)
	f.authTime = f.now.Unix()
	f.sub = "different"
	f.callback(path, "/?auth=conflict", c, second)
	f.sub = f.googleID
	path, c = f.begin("reauth", second)
	f.now = f.now.Add(time.Minute)
	third := f.callback(path, "/", c, second)
	f.request(401, "GET", "/api/account", "", second)
	if got := f.account(third); !got.Fresh || got.ID != a.ID || got.Sessions[0].ExpiresAt != b.Sessions[0].ExpiresAt {
		t.Fatal("reauthentication did not rotate the session at its original expiry")
	}
	f.now = f.now.Add(authFreshness - time.Minute)
	if f.account(third).Fresh {
		t.Fatal("freshness measured from callback")
	}
}

func TestOIDCModeIsolation(t *testing.T) {
	f := setupOIDC(t)
	providers := func(want string) {
		w := f.request(200, "GET", "/api/auth/providers", "")
		if strings.TrimSpace(w.Body.String()) != want {
			t.Fatal("wrong provider list")
		}
	}
	providers(`{"providers":["agentgrid"]}`)
	f.request(404, "GET", "/auth/google/start?intent=login", "")
	f.request(404, "GET", "/auth/github/start?intent=login", "")
	f.request(401, "GET", "/auth/agentgrid/start?intent=reauth", "")
	session := f.login()
	account := f.account(session)
	f.request(400, "GET", "/auth/agentgrid/start?intent=link", "", session)
	f.request(404, "DELETE", "/api/identities/agentgrid", "{}", session)
	f.request(404, "POST", "/api/recovery/codes", "{}", session)
	f.request(404, "POST", "/api/recovery", `{"code":"TESTONLY"}`)
	path, c := f.begin("login", nil)
	original := f.s.Config
	metadata := maps.Clone(f.metadata)
	f.s.Config.AgentGridIssuer = "https://other.example.com"
	f.mux = f.s.Handler()
	f.request(401, "GET", "/api/account", "", session)
	f.callback(path, "/?auth=invalid", c)
	for _, field := range []string{"issuer", "authorization_endpoint", "token_endpoint", "jwks_uri"} {
		f.metadata[field] = strings.Replace(f.metadata[field].(string), original.AgentGridIssuer, f.s.Config.AgentGridIssuer, 1)
	}
	if f.account(f.login()).ID == account.ID {
		t.Fatal("same subject across issuers merged")
	}
	f.s.Config = original
	f.metadata = metadata
	f.s.Config.AgentGridClientID = "other"
	f.mux = f.s.Handler()
	f.request(401, "GET", "/api/account", "", session)
	if f.account(f.login()).ID != account.ID {
		t.Fatal("client change replaced stable identity")
	}
	legacy := setupAuth(t)
	legacy.s.DB = f.s.DB
	f.s.Config = legacy.s.Config
	f.s.Client = legacy.s.Client
	f.mux = f.s.Handler()
	providers(`{"providers":["google","github"]}`)
	f.request(401, "GET", "/api/account", "", session)
	f.request(404, "GET", "/auth/agentgrid/start?intent=login", "")
	direct := legacy.authorize("google", "login", nil)
	if legacy.account(direct).ID == account.ID {
		t.Fatal("direct identity merged")
	}
	f.s.Config = original
	f.mux = f.s.Handler()
	f.request(401, "GET", "/api/account", "", direct)
}

func TestOIDCStateAndRevocation(t *testing.T) {
	f := setupOIDC(t)
	path, c := f.begin("login", nil)
	f.callback(path, "/?auth=invalid")
	f.callback(path, "/?auth=invalid", &http.Cookie{Name: authFlowCookie, Value: "wrong"})
	f.callback(path+"&iss=wrong", "/?auth=invalid", c)
	f.callback(path, "/?auth=invalid", c)
	if f.exchanges != 0 {
		t.Fatal("unbound state reached exchange")
	}
	path, c = f.begin("login", nil)
	session := f.callback(path, "/", c)
	f.callback(path, "/?auth=invalid", c)
	if f.exchanges != 1 {
		t.Fatal("state replayed")
	}
	req := httptest.NewRequest("GET", f.s.Config.Origin+"/auth/agentgrid/start?intent=reauth", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.AddCookie(session)
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, req)
	if w.Code != 403 {
		t.Fatal("cross-site reauth")
	}
	path, c = f.begin("reauth", session)
	f.changeReply = func(map[string]any) { f.request(200, "POST", "/api/logout", "{}", session) }
	f.callback(path, "/?auth=invalid", c, session)
	f.request(401, "GET", "/api/account", "", session)
}

func TestOIDCReauthRequiresLiveSession(t *testing.T) {
	f := setupOIDC(t)
	first, second := f.login(), f.login()
	exchanges := f.exchanges
	path, c := f.begin("reauth", first)
	f.callback(path, "/?auth=invalid", c, second)
	f.callback(path, "/?auth=invalid", c, first)
	path, c = f.begin("reauth", first)
	f.now = f.now.Add(authFlowLifetime)
	f.callback(path, "/?auth=invalid", c, first)
	f.now = f.now.Add(authLifetime - authFlowLifetime - time.Second)
	path, c = f.begin("reauth", first)
	f.now = f.now.Add(time.Second)
	f.callback(path, "/?auth=invalid", c, first)
	if f.exchanges != exchanges {
		t.Fatal("invalid session or expired challenge reached exchange")
	}
}

func TestOIDCSessionScope(t *testing.T) {
	f := setupOIDC(t)
	cookie := f.login()
	r := httptest.NewRequest("GET", f.s.Config.Origin+"/api/account", nil)
	r.AddCookie(cookie)
	lookup := func() bool {
		_, err := authLookup(f.s.DB, f.s.bindAuthRequest(r), f.now.Unix())
		return err == nil
	}
	if !lookup() {
		t.Fatal("transactional session lookup lost the configured issuer")
	}
	f.s.Config.Origin = "https://elsewhere.example.com"
	if lookup() {
		t.Fatal("session accepted on another Cloud origin")
	}
}

func TestOIDCSmallClockDifference(t *testing.T) {
	f := setupOIDC(t)
	f.authTime = f.now.Unix() + 1
	f.changeClaims = func(claims map[string]any) { claims["iat"] = f.authTime }
	session := f.login()
	if !f.account(session).Fresh {
		t.Fatal("one second of issuer skew broke sign-in")
	}
	f.now = f.now.Add(authFreshness)
	if f.account(session).Fresh {
		t.Fatal("clock skew extended freshness")
	}
}
