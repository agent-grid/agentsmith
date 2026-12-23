package azure

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/burst"
)

// tokenMargin is how long before its end a token is renewed, so that none
// expires on its way. A token lasts about an hour.
const tokenMargin = 5 * time.Minute

type token struct {
	value   burst.Secret
	renewAt time.Time
}

// bearer returns the cached token, or a new one when it is about to expire
// or is the one Azure just refused.
func (p *Provider) bearer(ctx context.Context, refused string) (string, *burst.CloudError) {
	select {
	case p.tokenLock <- struct{}{}:
		defer func() { <-p.tokenLock }()
	case <-ctx.Done():
		return "", unavailable
	}
	if t := p.cached.value.Reveal(); t != "" && t != refused && p.now().Before(p.cached.renewAt) {
		return t, nil
	}
	value, lifetime, err := p.requestToken(ctx)
	if err != nil {
		return "", err
	}
	p.cached = token{burst.NewSecret(value), p.now().Add(lifetime - min(tokenMargin, lifetime/2))}
	return value, nil
}

// requestToken is the client credentials grant.
// https://learn.microsoft.com/en-us/entra/identity-platform/v2-oauth2-client-creds-grant-flow
func (p *Provider) requestToken(ctx context.Context) (string, time.Duration, *burst.CloudError) {
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {p.cfg.ClientID},
		"client_secret": {p.secret.Reveal()},
		"scope":         {managementURL + "/.default"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.login+"/"+p.cfg.TenantID+"/oauth2/v2.0/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, unavailable
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	status, body, ok := p.roundTrip(req)
	if !ok {
		return "", 0, unavailable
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
			return "", 0, unavailable
		}
		return answer.Token, time.Duration(answer.Seconds) * time.Second, nil
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		// An unknown tenant or client is a 400. So is Entra being busy.
		if answer.Error == "temporarily_unavailable" {
			return "", 0, unavailable
		}
		return "", 0, &burst.CloudError{Code: burst.CloudCredential, Definite: true}
	case http.StatusTooManyRequests:
		return "", 0, &burst.CloudError{Code: burst.CloudRateLimited, Definite: true}
	}
	return "", 0, unavailable
}
