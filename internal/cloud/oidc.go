package cloud

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// Discovery confirms the configured endpoints. Neither discovery nor a JWT
// can choose a destination for the browser, client credentials or key fetch.
const (
	oidcDiscovery = "/.well-known/openid-configuration"
	oidcAuthorize = "/api/auth/oauth2/authorize"
	oidcToken     = "/api/auth/oauth2/token"
	oidcJWKS      = "/.well-known/jwks.json"
	oidcTTL       = 5 * time.Minute
	oidcRetry     = 10 * time.Second
)

type oidcCache struct {
	once                            sync.Once
	gate                            chan struct{}
	issuer                          string
	discoveredUntil, retryDiscovery time.Time
	keys                            map[string]ed25519.PublicKey
	keysUntil, retryKeys            time.Time
}

// Serialize cache fills without holding canceled requests behind a slow issuer.
// The handler has one immutable issuer and each request has its own deadline.
func (c *oidcCache) acquire(ctx context.Context) bool {
	c.once.Do(func() { c.gate = make(chan struct{}, 1) })
	select {
	case <-ctx.Done():
		return false
	case c.gate <- struct{}{}:
		return true
	}
}

func (c *oidcCache) release() { <-c.gate }

// Decode only exact, case-sensitive member names. authObject additionally
// rejects repeated names before encoding/json can silently replace them.
type oidcObject map[string]json.RawMessage

func (o oidcObject) str(field string) string {
	var v string
	if json.Unmarshal(o[field], &v) != nil {
		return ""
	}
	return v
}

func (o oidcObject) supports(field, value string) bool {
	var list []string
	return json.Unmarshal(o[field], &list) == nil && slices.Contains(list, value)
}

func (s *authRouter) discover(ctx context.Context) bool {
	c := &s.oidc
	if !c.acquire(ctx) {
		return false
	}
	defer c.release()
	now, issuer := s.Now(), s.Config.AgentGridIssuer
	if c.issuer != issuer {
		c.issuer, c.keys = issuer, nil
		c.discoveredUntil, c.retryDiscovery, c.retryKeys = time.Time{}, time.Time{}, time.Time{}
	}
	if now.Before(c.discoveredUntil) {
		return true
	}
	if now.Before(c.retryDiscovery) || ctx.Err() != nil {
		return false
	}
	var d oidcObject
	if !s.authJSON(ctx, issuer+oidcDiscovery, nil, "", &d) ||
		d.str("issuer") != issuer || d.str("authorization_endpoint") != issuer+oidcAuthorize ||
		d.str("token_endpoint") != issuer+oidcToken || d.str("jwks_uri") != issuer+oidcJWKS ||
		!d.supports("response_types_supported", "code") ||
		!d.supports("id_token_signing_alg_values_supported", "EdDSA") ||
		!d.supports("token_endpoint_auth_methods_supported", "client_secret_basic") ||
		!d.supports("code_challenge_methods_supported", "S256") ||
		!d.supports("scopes_supported", "openid") ||
		(d["grant_types_supported"] != nil && !d.supports("grant_types_supported", "authorization_code")) {
		c.retryDiscovery = s.Now().Add(oidcRetry)
		return false
	}
	c.discoveredUntil = now.Add(oidcTTL)
	return true
}

func oidcDecode(part string) ([]byte, bool) {
	b, err := base64.RawURLEncoding.Strict().DecodeString(part)
	return b, err == nil && !strings.ContainsAny(part, "\r\n")
}

func (s *authRouter) signingKeys(ctx context.Context) map[string]ed25519.PublicKey {
	var set oidcObject
	var keys []json.RawMessage
	if !s.authJSON(ctx, s.Config.AgentGridIssuer+oidcJWKS, nil, "", &set) ||
		json.Unmarshal(set["keys"], &keys) != nil || len(keys) == 0 || len(keys) > 32 {
		return nil
	}
	out := make(map[string]ed25519.PublicKey, len(keys))
	for _, raw := range keys {
		var k oidcObject
		if !authObject(raw, &k) {
			return nil
		}
		id := k.str("kid")
		var ops []string
		x, ok := oidcDecode(k.str("x"))
		if !ok || len(x) != ed25519.PublicKeySize || id == "" || len(id) > 256 || out[id] != nil ||
			k.str("kty") != "OKP" || k.str("crv") != "Ed25519" || k["d"] != nil ||
			(k["alg"] != nil && k.str("alg") != "EdDSA") || (k["use"] != nil && k.str("use") != "sig") ||
			(k["key_ops"] != nil && (json.Unmarshal(k["key_ops"], &ops) != nil || len(ops) != 1 || ops[0] != "verify")) {
			return nil
		}
		out[id] = ed25519.PublicKey(x)
	}
	return out
}

// A miss or a changed key under the same kid gets one immediate refresh.
// Serialize fetches, throttle subsequent misses and never use expired keys.
func (s *authRouter) verifySignature(ctx context.Context, kid, input string, sig []byte) bool {
	c := &s.oidc
	if !c.acquire(ctx) {
		return false
	}
	defer c.release()
	now := s.Now()
	verify := func() bool {
		key := c.keys[kid]
		return key != nil && ed25519.Verify(key, []byte(input), sig)
	}
	cached := c.keys != nil && now.Before(c.keysUntil)
	if cached && verify() {
		return true
	}
	if now.Before(c.retryKeys) || ctx.Err() != nil {
		return false
	}
	keys := s.signingKeys(ctx)
	c.retryKeys = s.Now().Add(oidcRetry)
	if keys == nil {
		return false
	}
	c.keys, c.keysUntil = keys, now.Add(oidcTTL)
	ok := verify()
	if !cached && ok {
		c.retryKeys = time.Time{}
	}
	return ok
}

func oidcNonce(verifier string) string {
	return digest("agentgrid-oidc-nonce:" + verifier)
}

func (s *authRouter) agentGridSubject(ctx context.Context, p authProvider, code, verifier string, f authFlow) (string, int64, bool) {
	form := url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {p.callback}, "code_verifier": {verifier},
	}
	var reply oidcObject
	if !s.discover(ctx) || !s.authRequest(ctx, p.exchange, form, "", &p, &reply) ||
		reply["error"] != nil || reply["refresh_token"] != nil ||
		(reply["scope"] != nil && reply.str("scope") != "openid") {
		return "", 0, false
	}
	return s.verifyIDToken(ctx, reply.str("id_token"), oidcNonce(verifier), f)
}
