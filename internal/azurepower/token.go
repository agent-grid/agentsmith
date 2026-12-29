package azurepower

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// tokenMargin is how long before its end a token is renewed, so that none
	// expires on its way. A token lasts about an hour.
	tokenMargin = 5 * time.Minute
	// assertionLife is how long one signed assertion can be used. It is used
	// at once; the rest allows for clocks that differ.
	assertionLife = 5 * time.Minute
	clockSkew     = time.Minute
)

// secret keeps a value out of every log line and JSON document: it sits in a
// closure, of which fmt can print only an address.
type secret struct{ get func() string }

func newSecret(s string) secret { return secret{func() string { return s }} }

func (s secret) reveal() string {
	if s.get == nil {
		return ""
	}
	return s.get()
}

type token struct {
	value   secret
	renewAt time.Time
}

// bearer returns the cached token, or a new one when it is about to expire
// or is the one Azure just refused.
func (c *Client) bearer(ctx context.Context, refused string) (string, *Error) {
	return c.bearerFor(ctx, managementURL, &c.cached, refused)
}

// VaultToken is a token for Azure Key Vault, for the caller's own request: this
// package sends none to a vault. refused is a token the vault answered 401, or "".
func (c *Client) VaultToken(ctx context.Context, refused string) (string, error) {
	return c.tokenFor(ctx, vaultURL, &c.vault, refused)
}

// ManagementToken is a token for the management host, for the one request that
// is not in this package: the keeper's move of a shutdown time (SPEC.md §3.12).
func (c *Client) ManagementToken(ctx context.Context, refused string) (string, error) {
	return c.tokenFor(ctx, managementURL, &c.cached, refused)
}

func (c *Client) tokenFor(ctx context.Context, resource string, cached *token, refused string) (string, error) {
	if now := c.now(); now.Before(c.cert.notBefore) || !now.Before(c.cert.notAfter) {
		return "", &Error{Code: CodeCredential, Definite: true}
	}
	value, err := c.bearerFor(ctx, resource, cached, refused)
	return value, orNil(err)
}

// bearerFor is the token for one resource, kept in cached.
func (c *Client) bearerFor(ctx context.Context, resource string, cached *token, refused string) (string, *Error) {
	select {
	case c.tokenLock <- struct{}{}:
		defer func() { <-c.tokenLock }()
	case <-ctx.Done():
		return "", &Error{Code: CodeUnavailable, Definite: true}
	}
	if t := cached.value.reveal(); t != "" && t != refused && c.now().Before(cached.renewAt) {
		return t, nil
	}
	value, lifetime, err := c.requestToken(ctx, resource)
	if err != nil {
		return "", err
	}
	*cached = token{newSecret(value), c.now().Add(lifetime - min(tokenMargin, lifetime/2))}
	return value, nil
}

// tokenEndpoint is where the token is asked for, and the assertion's audience.
func (c *Client) tokenEndpoint() string {
	return c.login + "/" + c.tenant + "/oauth2/v2.0/token"
}

// assertion is the signed JWT that stands in for a client secret.
// https://learn.microsoft.com/en-us/entra/identity-platform/certificate-credentials
func (c *Client) assertion() (string, bool) {
	// The jti is a random GUID (version 4), as Entra's page asks.
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return "", false
	}
	id[6], id[8] = id[6]&0x0f|0x40, id[8]&0x3f|0x80
	jti := fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
	now := c.now()
	header, _ := json.Marshal(map[string]string{"alg": "PS256", "typ": "JWT", "x5t#S256": c.cert.thumbprint})
	claims, _ := json.Marshal(map[string]any{
		"aud": c.tokenEndpoint(),
		"iss": c.clientID,
		"sub": c.clientID,
		"jti": jti,
		"iat": now.Unix(),
		"nbf": now.Add(-clockSkew).Unix(),
		"exp": now.Add(assertionLife).Unix(),
	})
	encode := base64.RawURLEncoding.EncodeToString
	signed := encode(header) + "." + encode(claims)
	digest := sha256.Sum256([]byte(signed))
	signature, err := c.sign(digest[:])
	if err != nil {
		return "", false
	}
	return signed + "." + encode(signature), true
}

// requestToken is the client credentials grant with a certificate. Its
// failures are definite: no request to the management host was made.
// https://learn.microsoft.com/en-us/entra/identity-platform/v2-oauth2-client-creds-grant-flow#second-case-access-token-request-with-a-certificate
func (c *Client) requestToken(ctx context.Context, resource string) (string, time.Duration, *Error) {
	failed := func(code string) (string, time.Duration, *Error) {
		return "", 0, &Error{Code: code, Definite: true}
	}
	signed, ok := c.assertion()
	if !ok {
		return failed(CodeCredential)
	}
	form := url.Values{
		"grant_type":            {"client_credentials"},
		"client_id":             {c.clientID},
		"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
		"client_assertion":      {signed},
		"scope":                 {resource + "/.default"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenEndpoint(), strings.NewReader(form.Encode()))
	if err != nil {
		return failed(CodeUnavailable)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	status, _, body, ok := roundTrip(c.http, req)
	if !ok {
		return failed(CodeUnavailable)
	}
	var answer struct {
		Error   string `json:"error"`
		Token   string `json:"access_token"`
		Seconds int64  `json:"expires_in"`
	}
	broken := json.Unmarshal(body, &answer) != nil
	switch status {
	case http.StatusOK:
		if broken || answer.Token == "" || answer.Seconds <= 0 || answer.Seconds > 7*24*3600 {
			return failed(CodeUnavailable)
		}
		return answer.Token, time.Duration(answer.Seconds) * time.Second, nil
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		// An unknown tenant, client or certificate is a 400 or 401. So is
		// Entra being busy.
		if answer.Error == "temporarily_unavailable" {
			return failed(CodeUnavailable)
		}
		return failed(CodeCredential)
	case http.StatusTooManyRequests:
		return failed(CodeRateLimited)
	}
	return failed(CodeUnavailable)
}
