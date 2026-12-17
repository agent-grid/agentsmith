package cloud

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"strings"
	"time"
)

// The only trusted audience is this client. OIDC allows a one-element
// array as well as a string. No additional audiences are trusted.
func (o oidcObject) audience(id string) bool {
	if o["azp"] != nil && o.str("azp") != id {
		return false
	}
	var aud []string
	return o.str("aud") == id || (json.Unmarshal(o["aud"], &aud) == nil && len(aud) == 1 && aud[0] == id)
}

func (o oidcObject) timestamp(field string) int64 {
	var n int64
	if json.Unmarshal(o[field], &n) != nil || n <= 0 {
		return 0
	}
	return n
}

func (s *authRouter) verifyIDToken(ctx context.Context, token, nonce string, f authFlow) (string, int64, bool) {
	parts := strings.SplitN(token, ".", 4)
	var h, claims oidcObject
	if len(parts) != 3 || !authJWTPart(parts[0], &h) || h.str("alg") != "EdDSA" ||
		h.str("kid") == "" || len(h.str("kid")) > 256 ||
		(h["typ"] != nil && h.str("typ") != "JWT") {
		return "", 0, false
	}
	for name := range h {
		if name != "alg" && name != "kid" && name != "typ" {
			return "", 0, false
		}
	}
	sig, ok := oidcDecode(parts[2])
	if !ok || len(sig) != ed25519.SignatureSize ||
		!s.verifySignature(ctx, h.str("kid"), parts[0]+"."+parts[1], sig) ||
		!authJWTPart(parts[1], &claims) {
		return "", 0, false
	}
	now := s.Now().Unix()
	start := f.expiresAt - int64(authFlowLifetime/time.Second)
	sub := claims.str("sub")
	iat, exp, authenticated := claims.timestamp("iat"), claims.timestamp("exp"), claims.timestamp("auth_time")
	nbf := claims.timestamp("nbf")
	if claims.str("iss") != s.Config.AgentGridIssuer || !claims.audience(s.Config.AgentGridClientID) ||
		nonce == "" || claims.str("nonce") != nonce || sub == "" || len(sub) > 255 ||
		now < start || now >= f.expiresAt || iat == 0 || iat < start-60 || iat > now+60 ||
		exp <= now || exp <= iat || (claims["nbf"] != nil && (nbf == 0 || nbf > now)) ||
		authenticated == 0 || authenticated > iat || authenticated > now+2 ||
		(f.intent == "reauth" && authenticated < start) {
		return "", 0, false
	}
	for _, c := range sub {
		if c < '!' || c > '~' {
			return "", 0, false
		}
	}
	// A newly issued token from an existing SSO login carries the original
	// authentication time. Never substitute the token or session issue time.
	// Retain the verified immutable subject for server-side plan checks.
	return digest(s.Config.AgentGridIssuer) + ":" + sub, min(authenticated, now), true
}
