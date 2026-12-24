package cloud

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Only callers below choose endpoints. No redirects, cookie jar, provider
// error strings or response bodies escape this boundary.
func (s *Server) authJSON(ctx context.Context, endpoint string, form url.Values, bearer string, dst any) bool {
	return s.authRequest(ctx, endpoint, form, bearer, nil, dst)
}

func (s *Server) authRequest(ctx context.Context, endpoint string, form url.Values, bearer string, basic *authProvider, dst any) bool {
	method := http.MethodGet
	var body io.Reader
	if form != nil {
		method = http.MethodPost
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return false
	}
	req.Header.Set("Accept", "application/json")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if basic != nil {
		// AgentGrid decodes both confidential endpoints as literal HTTP Basic.
		req.SetBasicAuth(basic.clientID, basic.clientSecret)
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if s.Client != nil {
		client.Transport = s.Client.Transport
		client.Timeout = s.Client.Timeout
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	if bearer != "" {
		// The token response must explicitly report an empty grant. Reject
		// any contradictory scopes also reported on GitHub's /user response.
		for _, scope := range resp.Header.Values("X-OAuth-Scopes") {
			if strings.TrimSpace(scope) != "" {
				return false
			}
		}
	}
	const maxBytes = 128 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	return err == nil && len(data) <= maxBytes && authObject(data, dst)
}

// Do not let a second scope, subject or claim override the first. The Go
// JSON decoder also treats case variants as the same struct field.
func authObject(data []byte, dst any) bool {
	return uniqueMembers(data, false) && json.Unmarshal(data, dst) == nil
}

// Versioned browser operations have only lowercase ASCII field names.
func uniqueMembers(data []byte, exact bool) bool {
	d := json.NewDecoder(bytes.NewReader(data))
	if first, err := d.Token(); err != nil || first != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool)
	var raw json.RawMessage
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if exact && strings.IndexFunc(name, func(c rune) bool { return (c < 'a' || c > 'z') && c != '_' }) != -1 {
			return false
		}
		name = strings.ToLower(name)
		if err != nil || !ok || seen[name] || d.Decode(&raw) != nil {
			return false
		}
		seen[name] = true
	}
	return true
}

func (s *Server) authSubject(ctx context.Context, p authProvider, code, verifier string) (string, bool) {
	form := url.Values{
		"client_id": {p.clientID}, "client_secret": {p.clientSecret},
		"code": {code}, "redirect_uri": {p.callback}, "code_verifier": {verifier},
	}
	if p.name == "google" {
		form.Set("grant_type", "authorization_code")
		var reply struct {
			Error   json.RawMessage `json:"error"`
			IDToken string          `json:"id_token"`
		}
		if !s.authJSON(ctx, p.exchange, form, "", &reply) || reply.Error != nil {
			return "", false
		}
		return s.googleSubject(ctx, reply.IDToken, p.clientID, authNonce(verifier))
	}
	if p.name != "github" {
		return "", false
	}
	// GitHub can reuse earlier scopes even when no scope was requested.
	// Check the grant before making any authenticated API call.
	var reply struct {
		Error       json.RawMessage `json:"error"`
		Scope       *string         `json:"scope"`
		TokenType   string          `json:"token_type"`
		AccessToken string          `json:"access_token"`
	}
	if !s.authJSON(ctx, p.exchange, form, "", &reply) || reply.Error != nil || reply.Scope == nil || *reply.Scope != "" ||
		!strings.EqualFold(reply.TokenType, "bearer") || reply.AccessToken == "" {
		return "", false
	}
	var user struct {
		ID int64 `json:"id"`
	}
	if !s.authJSON(ctx, "https://api.github.com/user", nil, reply.AccessToken, &user) || user.ID <= 0 {
		return "", false
	}
	return strconv.FormatInt(user.ID, 10), true
}

func authJWTPart(part string, dst any) bool {
	data, ok := oidcDecode(part)
	return ok && authObject(data, dst)
}

// Use only Google's pinned JWKS endpoint, never a URL or key from the JWT.
// Fetch per exchange so rotation takes effect without shared cache state.
func (s *Server) googleSigningKey(ctx context.Context, kid string) *rsa.PublicKey {
	var jwks struct {
		Keys []struct {
			Kid, Kty, Alg, Use, N, E string
		} `json:"keys"`
	}
	if !s.authJSON(ctx, "https://www.googleapis.com/oauth2/v3/certs", nil, "", &jwks) {
		return nil
	}
	var key *rsa.PublicKey
	for _, k := range jwks.Keys {
		if k.Kid != kid {
			continue
		}
		if key != nil || k.Kty != "RSA" || k.Alg != "RS256" || k.Use != "sig" {
			return nil
		}
		n, err := base64.RawURLEncoding.Strict().DecodeString(k.N)
		if err != nil || len(n) > 1024 {
			return nil
		}
		modulus := new(big.Int).SetBytes(n)
		if modulus.BitLen() < 2048 || modulus.Bit(0) == 0 {
			return nil
		}
		e, err := base64.RawURLEncoding.Strict().DecodeString(k.E)
		if err != nil || len(e) > 4 {
			return nil
		}
		exponent := new(big.Int).SetBytes(e).Int64()
		if exponent < 3 || exponent > 1<<31-1 || exponent%2 == 0 {
			return nil
		}
		key = &rsa.PublicKey{N: modulus, E: int(exponent)}
	}
	return key
}

func (s *Server) googleSubject(ctx context.Context, token, audience, nonce string) (string, bool) {
	parts := strings.Split(token, ".")
	var header struct {
		Alg, Kid string
		Crit     json.RawMessage
	}
	if len(parts) != 3 || !authJWTPart(parts[0], &header) || header.Alg != "RS256" || header.Kid == "" || header.Crit != nil {
		return "", false
	}
	sig, err := base64.RawURLEncoding.Strict().DecodeString(parts[2])
	if err != nil {
		return "", false
	}
	key := s.googleSigningKey(ctx, header.Kid)
	hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if key == nil || rsa.VerifyPKCS1v15(key, crypto.SHA256, hash[:], sig) != nil {
		return "", false
	}

	// Deliberately decode neither email nor profile. Only this issuer's
	// case-sensitive, immutable subject participates in identity lookup.
	var claims struct {
		Iss, Sub, Aud, Nonce string
		Azp                  json.RawMessage
		Iat, Exp, Nbf        int64
	}
	if !authJWTPart(parts[1], &claims) {
		return "", false
	}
	var presenter string
	if claims.Azp != nil && (json.Unmarshal(claims.Azp, &presenter) != nil || presenter != audience) {
		return "", false
	}
	now := s.Now().Unix()
	if (claims.Iss != "https://accounts.google.com" && claims.Iss != "accounts.google.com") ||
		claims.Aud != audience ||
		claims.Nonce != nonce || claims.Exp <= now || claims.Exp <= claims.Iat || claims.Nbf > now ||
		claims.Iat <= 0 || claims.Iat > now+60 || claims.Iat < now-int64(authFlowLifetime.Seconds())-60 ||
		claims.Sub == "" || len(claims.Sub) > 255 {
		return "", false
	}
	for _, c := range claims.Sub {
		if c < '!' || c > '~' {
			return "", false
		}
	}
	return claims.Sub, true
}
