package cloud

import (
	"net/http"
	"strings"
	"testing"
)

func TestOIDCRejectDiscovery(t *testing.T) {
	f := setupOIDC(t)
	for field, value := range map[string]any{
		"issuer":                                "https://id.example.com/",
		"token_endpoint":                        "https://other.example.com/api/auth/oauth2/token",
		"authorization_endpoint":                "https://id.example.com/wrong",
		"jwks_uri":                              "http://id.example.com/.well-known/jwks.json",
		"response_types_supported":              []string{"token"},
		"grant_types_supported":                 []string{"implicit"},
		"scopes_supported":                      []string{"profile"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"token_endpoint_auth_methods_supported": []string{"client_secret_post"},
		"code_challenge_methods_supported":      []string{"plain"},
	} {
		t.Run(field, func(t *testing.T) {
			f.t = t
			old, ok := f.metadata[field]
			f.metadata[field] = value
			f.mux = f.s.Handler()
			f.request(503, "GET", "/auth/agentgrid/start?intent=login", "")
			if ok {
				f.metadata[field] = old
			} else {
				delete(f.metadata, field)
			}
		})
	}
	if f.exchanges != 0 || f.keyReads != 0 {
		t.Fatal("used untrusted discovery")
	}
}

func TestOIDCRejectToken(t *testing.T) {
	f := setupOIDC(t)
	now := f.now.Unix()
	for _, test := range []struct {
		part, field string
		value       any
	}{
		{"claim", "iss", "https://other.example.com"}, {"claim", "sub", nil}, {"claim", "sub", " "},
		{"claim", "sub", strings.Repeat("a", 256)}, {"claim", "nonce", nil}, {"claim", "nonce", "wrong"},
		{"claim", "aud", "other"}, {"claim", "aud", []string{f.s.Config.AgentGridClientID, "other"}},
		{"claim", "azp", "other"}, {"claim", "azp", nil}, {"claim", "iat", nil}, {"claim", "iat", now + 61},
		{"claim", "iat", now - 61}, {"claim", "exp", now}, {"claim", "nbf", now + 1}, {"claim", "nbf", nil},
		{"claim", "auth_time", nil}, {"claim", "auth_time", now + 1}, {"claim", "auth_time", "invalid"},
		{"claim", "auth_time", 0}, {"claim", "auth_time", false},
		{"header", "alg", "none"}, {"header", "alg", "RS256"}, {"header", "kid", "missing"},
		{"header", "kid", ""}, {"header", "crit", []string{"b64"}}, {"header", "jku", "https://example.com"},
		{"header", "typ", "at+jwt"}, {"header", "ALG", "EdDSA"},
		{"reply", "error", "denied"}, {"reply", "id_token", nil}, {"reply", "refresh_token", "TESTONLY"},
		{"reply", "scope", "openid profile"}, {"reply", "ID_TOKEN", "another"},
	} {
		t.Run(test.part+"-"+test.field, func(t *testing.T) {
			f.t = t
			f.changeClaims, f.changeHeader, f.changeReply = nil, nil, nil
			change := func(m map[string]any) { m[test.field] = test.value }
			switch test.part {
			case "claim":
				f.changeClaims = change
			case "header":
				f.changeHeader = change
			case "reply":
				f.changeReply = change
			}
			path, c := f.begin("login", nil)
			f.callback(path, "/?auth=failed", c)
			f.callback(path, "/?auth=invalid", c)
		})
	}
	var count int
	if err := f.s.DB.QueryRow("SELECT count(*) FROM users").Scan(&count); err != nil || count != 0 {
		t.Fatal("invalid token provisioned an account")
	}
}

func TestOIDCNonceAndSignature(t *testing.T) {
	f := setupOIDC(t)
	path, c := f.begin("login", nil)
	old := f.signedToken()
	f.callback(path, "/", c)
	path, c = f.begin("login", nil)
	f.changeReply = func(m map[string]any) { m["id_token"] = old }
	f.callback(path, "/?auth=failed", c)
	path, c = f.begin("login", nil)
	f.changeReply = func(m map[string]any) {
		parts := strings.Split(m["id_token"].(string), ".")
		parts[2] = strings.Split(old, ".")[2]
		m["id_token"] = strings.Join(parts, ".")
	}
	f.callback(path, "/?auth=failed", c)
}

func TestOIDCRejectKey(t *testing.T) {
	f := setupOIDC(t)
	for field, value := range map[string]any{
		"alg": "RS256", "use": "enc", "kty": "RSA", "crv": "X25519", "kid": "", "x": "AA", "d": "TESTONLY",
		"key_ops": []string{"sign"}, "X": "invalid",
	} {
		t.Run(field, func(t *testing.T) {
			f.t = t
			f.mux = f.s.Handler()
			f.changeKeys = func(k map[string]any) { k[field] = value }
			path, c := f.begin("login", nil)
			f.callback(path, "/?auth=failed", c)
		})
	}
	f.t = t
	f.changeKeys = nil
	f.mux = f.s.Handler()
	f.s.Client.Transport = authTransport(func(r *http.Request) *http.Response {
		if r.URL.Path == oidcJWKS {
			key := `{"kid":"test","kty":"OKP","crv":"Ed25519","x":"` + f.publicKey() + `"}`
			return authReply(`{"keys":[` + key + "," + key + `]}`)
		}
		return f.respond(r)
	})
	path, c := f.begin("login", nil)
	f.callback(path, "/?auth=failed", c)
}

func TestOIDCCacheAndRotation(t *testing.T) {
	f := setupOIDC(t)
	first := f.account(f.login())
	f.changeClaims = func(m map[string]any) {
		m["aud"] = []string{f.s.Config.AgentGridClientID}
		m["azp"] = f.s.Config.AgentGridClientID
	}
	f.login()
	if f.keyReads != 1 || f.discoveries != 1 {
		t.Fatal("cache miss within TTL")
	}
	f.rotate("next")
	if f.account(f.login()).ID != first.ID || f.keyReads != 2 {
		t.Fatal("new kid not refreshed")
	}
	f.rotate("another")
	for range 3 {
		path, c := f.begin("login", nil)
		f.callback(path, "/?auth=failed", c)
	}
	if f.keyReads != 2 {
		t.Fatal("refresh not throttled")
	}
	f.now = f.now.Add(oidcRetry)
	f.login()
	f.now = f.now.Add(oidcRetry)
	f.rotate(f.kid)
	f.login()
	if f.keyReads != 4 {
		t.Fatal("same kid replacement not refreshed")
	}
	f.now = f.now.Add(oidcTTL)
	f.changeKeys = func(k map[string]any) { delete(k, "x") }
	path, c := f.begin("login", nil)
	f.callback(path, "/?auth=failed", c)
	if f.keyReads != 5 || f.discoveries != 2 {
		t.Fatal("stale discovery or signing key")
	}
}

func TestOIDCRejectRedirects(t *testing.T) {
	f := setupOIDC(t)
	for _, path := range []string{oidcDiscovery, oidcToken, oidcJWKS} {
		f.mux = f.s.Handler()
		f.s.Client.Transport = authTransport(func(r *http.Request) *http.Response {
			if r.URL.Path != path {
				return f.respond(r)
			}
			res := authReply("")
			res.StatusCode = http.StatusTemporaryRedirect
			res.Header.Set("Location", "https://other.example.com/untrusted")
			return res
		})
		if path == oidcDiscovery {
			f.request(503, "GET", "/auth/agentgrid/start?intent=login", "")
		} else {
			cb, c := f.begin("login", nil)
			f.callback(cb, "/?auth=failed", c)
		}
	}
}
