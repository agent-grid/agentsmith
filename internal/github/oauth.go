package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultOAuthBase is where the device flow and token refresh go. Tests point
// OAuth.Base at a fake.
const DefaultOAuthBase = "https://github.com"

// DeviceVerificationURI is the only place the admin is ever sent to enter a
// user code.
const DeviceVerificationURI = "https://github.com/login/device"

const maxOAuthBody = 64 << 10

// OAuth talks to github.com's device-flow and token endpoints for one public
// client ID. No client secret exists: device-flow tokens are requested and
// refreshed without one.
type OAuth struct {
	base     *url.URL
	clientID string
	http     *http.Client
}

func NewOAuth(base, clientID string) (*OAuth, error) {
	if base == "" {
		base = DefaultOAuthBase
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("invalid GitHub OAuth base URL")
	}
	if clientID == "" {
		return nil, errors.New("no GitHub App client ID")
	}
	return &OAuth{base: u, clientID: clientID, http: &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// OAuthError is a failure with a fixed local code. It never carries upstream
// text, the device code or any token.
type OAuthError struct{ Code string }

func (e *OAuthError) Error() string { return "GitHub OAuth: " + e.Code }

// Fixed codes. The first group are GitHub's own error values, passed through
// only when they are on this list.
const (
	OAuthPending      = "authorization_pending"
	OAuthSlowDown     = "slow_down"
	OAuthExpired      = "expired_token"
	OAuthDenied       = "access_denied"
	OAuthBadClient    = "incorrect_client_credentials"
	OAuthBadDevice    = "incorrect_device_code"
	OAuthDisabled     = "device_flow_disabled"
	OAuthBadRefresh   = "bad_refresh_token"
	OAuthUnsupported  = "unsupported_grant_type"
	OAuthIncomplete   = "incomplete_token_response" // a field was missing
	OAuthUnexpected   = "unexpected_response"
	OAuthUnavailable  = "github_unavailable" // transport or 5xx
	OAuthRateLimited  = "rate_limited"
	OAuthBadDeviceRsp = "incomplete_device_response"
	// Finer fixed codes for what used to be one unexpected_response, so a
	// failure is diagnosable from the log line alone.
	OAuthRedirected   = "unexpected_redirect"    // a 3xx
	OAuthUnreadable   = "unreadable_response"    // body cut off or too large
	OAuthNotJSON      = "non_json_response"      // e.g. an HTML error page
	OAuthUnknownError = "unknown_error_response" // an "error" value not on our list
)

// Retryable reports whether a device-code request that failed with err may
// simply be sent again: GitHub answered with something transient or
// unreadable, not a definite refusal. A device code that was issued but lost
// just expires unused.
func Retryable(err error) bool {
	var oe *OAuthError
	if !errors.As(err, &oe) {
		return false
	}
	switch oe.Code {
	case OAuthUnavailable, OAuthUnreadable, OAuthNotJSON, OAuthUnexpected, OAuthUnknownError, "http_404":
		return true
	}
	return false
}

var knownOAuthErrors = map[string]bool{
	OAuthPending: true, OAuthSlowDown: true, OAuthExpired: true, OAuthDenied: true, OAuthBadClient: true,
	OAuthBadDevice: true, OAuthDisabled: true, OAuthBadRefresh: true, OAuthUnsupported: true,
}

// DeviceCode is GitHub's answer to a device-code request.
type DeviceCode struct {
	DeviceCode string
	UserCode   string
	ExpiresAt  time.Time
	Interval   time.Duration
}

// TokenPair is a user access token with its refresh token and both expiries.
type TokenPair struct {
	AccessToken      string
	AccessExpiresAt  time.Time
	RefreshToken     string
	RefreshExpiresAt time.Time
}

// DeviceCode starts a device flow (scope offline_access forces expiring,
// refreshable tokens).
func (o *OAuth) DeviceCode(ctx context.Context, now time.Time) (DeviceCode, error) {
	var body struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int64  `json:"expires_in"`
		Interval        int64  `json:"interval"`
		Error           string `json:"error"`
	}
	if err := o.post(ctx, "/login/device/code", url.Values{"client_id": {o.clientID}, "scope": {"offline_access"}}, &body); err != nil {
		return DeviceCode{}, err
	}
	if body.Error != "" {
		return DeviceCode{}, oauthErr(body.Error)
	}
	if body.DeviceCode == "" || body.UserCode == "" || body.ExpiresIn <= 0 || len(body.UserCode) > 32 {
		return DeviceCode{}, &OAuthError{OAuthBadDeviceRsp}
	}
	interval := time.Duration(max(body.Interval, 5)) * time.Second
	return DeviceCode{DeviceCode: body.DeviceCode, UserCode: body.UserCode,
		ExpiresAt: now.Add(time.Duration(min(body.ExpiresIn, 3600)) * time.Second), Interval: interval}, nil
}

// PollDevice exchanges a device code once. authorization_pending and
// slow_down come back as *OAuthError for the caller to wait on.
func (o *OAuth) PollDevice(ctx context.Context, deviceCode string, now time.Time) (TokenPair, error) {
	return o.token(ctx, url.Values{
		"client_id":   {o.clientID},
		"device_code": {deviceCode},
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
	}, now)
}

// Refresh trades a refresh token for a new pair. On success GitHub
// invalidates both old tokens.
func (o *OAuth) Refresh(ctx context.Context, refreshToken string, now time.Time) (TokenPair, error) {
	return o.token(ctx, url.Values{
		"client_id":     {o.clientID},
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	}, now)
}

func (o *OAuth) token(ctx context.Context, form url.Values, now time.Time) (TokenPair, error) {
	var body struct {
		AccessToken           string `json:"access_token"`
		ExpiresIn             int64  `json:"expires_in"`
		RefreshToken          string `json:"refresh_token"`
		RefreshTokenExpiresIn int64  `json:"refresh_token_expires_in"`
		Error                 string `json:"error"`
	}
	if err := o.post(ctx, "/login/oauth/access_token", form, &body); err != nil {
		return TokenPair{}, err
	}
	if body.Error != "" {
		return TokenPair{}, oauthErr(body.Error)
	}
	if body.AccessToken == "" || body.RefreshToken == "" || body.ExpiresIn <= 0 || body.RefreshTokenExpiresIn <= 0 {
		return TokenPair{}, &OAuthError{OAuthIncomplete}
	}
	return TokenPair{
		AccessToken: body.AccessToken, AccessExpiresAt: now.Add(time.Duration(body.ExpiresIn) * time.Second),
		RefreshToken: body.RefreshToken, RefreshExpiresAt: now.Add(time.Duration(body.RefreshTokenExpiresIn) * time.Second),
	}, nil
}

func oauthErr(code string) error {
	if knownOAuthErrors[code] {
		return &OAuthError{code}
	}
	return &OAuthError{OAuthUnknownError}
}

// post sends a form and decodes a bounded JSON answer. The form travels only
// in the body, never in the URL.
func (o *OAuth) post(ctx context.Context, path string, form url.Values, dst any) error {
	u := *o.base
	u.Path = strings.TrimRight(u.Path, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return &OAuthError{OAuthUnexpected}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "agentsmith")
	resp, err := o.http.Do(req)
	if err != nil {
		return &OAuthError{OAuthUnavailable}
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return &OAuthError{OAuthRateLimited}
	case resp.StatusCode >= 500:
		return &OAuthError{OAuthUnavailable}
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return &OAuthError{OAuthRedirected}
	}
	// GitHub answers device-flow errors with 200 or 400 and an "error" field.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthBody+1))
	if err != nil || len(raw) > maxOAuthBody {
		return &OAuthError{OAuthUnreadable}
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusUnauthorized {
			return &OAuthError{fmt.Sprintf("http_%d", resp.StatusCode)}
		}
		return &OAuthError{OAuthNotJSON}
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusUnauthorized {
		return &OAuthError{fmt.Sprintf("http_%d", resp.StatusCode)}
	}
	return nil
}
