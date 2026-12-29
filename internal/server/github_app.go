package server

// Connect GitHub (SPEC.md §4.1): the app's configuration, the stored
// connection record and the versioned credential provider with fenced
// refresh. The device flow is in github_device.go, repo discovery and the
// HTTP handlers in github_handlers.go.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

// The built-in shared app: the public "Agent Smith CI" GitHub App of the
// agent-grid org. The Client ID is a public identifier (the device flow needs
// no secret). The slug is only a fallback for the install link before
// anything is installed: once /user/installations names the app's slug, the
// connection keeps that one, so a renamed app keeps working. server.json's
// github_app_client_id and github_app_slug, or a Client ID set up in
// Settings → Advanced, override all three.
const (
	DefaultGitHubAppClientID = "Iv23liSxKSwA1fXRMZZ9"
	DefaultGitHubAppSlug     = "agent-smith-ci"
	DefaultGitHubAppOwner    = "agent-grid"
)

var (
	appSlugRE     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,99}$`)
	appClientIDRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

// validateGitHubApp checks the bring-your-own-app pair: both or neither, the
// slug one URL path segment.
func validateGitHubApp(clientID, slug string) error {
	if (clientID == "") != (slug == "") {
		return errors.New("github_app_client_id and github_app_slug must be set together")
	}
	if clientID == "" {
		return nil
	}
	if !appClientIDRE.MatchString(clientID) {
		return fmt.Errorf("github_app_client_id %q must be letters, digits, '.', '_' or '-'", clientID)
	}
	if !appSlugRE.MatchString(slug) {
		return fmt.Errorf("github_app_slug %q must be one path segment of lower-case letters, digits and '-'", slug)
	}
	return nil
}

// githubApp is one app registration. Source is api.AppSource*.
type githubApp struct{ ClientID, Slug, Owner, Source string }

// configuredApp returns the configured app: server.json's when set, else the
// built-in one. ClientID "" means not configured. A Client ID pasted in
// Settings comes in through appFor.
func (s *Server) configuredApp() githubApp {
	if s.Cfg.GitHubAppClientID != "" {
		return githubApp{ClientID: s.Cfg.GitHubAppClientID, Slug: s.Cfg.GitHubAppSlug, Source: api.AppSourceServerJSON}
	}
	a := s.gh.builtIn
	if a.ClientID != "" {
		a.Source = api.AppSourceBuiltIn
	}
	return a
}

// appFor is the effective app for a stored connection c (nil: none):
// server.json wins, then the dashboard-created app the connection was made
// with, then the built-in app. A built-in connection uses the slug its
// installations reported, when it learnt one.
func (s *Server) appFor(c *appCredential) githubApp {
	if s.Cfg.GitHubAppClientID == "" && c != nil && c.UIApp && !s.isBuiltInID(c.ClientID) {
		return githubApp{ClientID: c.ClientID, Slug: c.Slug, Source: api.AppSourceDashboard}
	}
	a := s.configuredApp()
	if a.Source == api.AppSourceBuiltIn && c != nil && c.Slug != "" && c.ClientID == a.ClientID {
		a.Slug = c.Slug
	}
	return a
}

func (a githubApp) installURL() string {
	if a.Slug == "" {
		return ""
	}
	return "https://github.com/apps/" + a.Slug + "/installations/new"
}

// ghState is the in-memory side of Connect GitHub.
type ghState struct {
	mu        sync.Mutex
	base      context.Context // server lifetime, for background flow polling
	oauthBase string          // "" = https://github.com (tests point it at a fake)
	refreshMu sync.Mutex      // the single refresh lock
	device    deviceState
	// discovered is the last repo discovery per connection id: in app mode,
	// watch-list additions must come from it.
	discovered map[string]map[string]bool
	// extraPerms is what the last discovery found beyond read-only, per
	// connection id (SPEC §4.1, B4). Under permMu, not mu: the connection
	// view reads it while confirm holds mu.
	permMu     sync.Mutex
	extraPerms map[string][]string
	// builtIn is the shared app compiled in (tests clear it).
	builtIn githubApp
}

func (s *Server) initGitHubApp() {
	s.gh = &ghState{base: context.Background(), discovered: map[string]map[string]bool{}, extraPerms: map[string][]string{},
		builtIn: githubApp{ClientID: DefaultGitHubAppClientID, Slug: DefaultGitHubAppSlug, Owner: DefaultGitHubAppOwner}}
	m := s.mux
	m.HandleFunc("POST /api/ui/github/device", s.requireGitHub(s.handleDeviceStart))
	m.HandleFunc("GET /api/ui/github/device", s.requireGitHub(s.handleDeviceStatus))
	m.HandleFunc("DELETE /api/ui/github/device", s.requireGitHub(s.handleDeviceCancel))
	m.HandleFunc("POST /api/ui/github/device/confirm", s.requireGitHub(s.handleDeviceConfirm))
	m.HandleFunc("GET /api/ui/github/repos", s.requireGitHub(s.handleGitHubRepos))
	m.HandleFunc("GET /api/ui/github/sync", s.requireGitHub(s.handleGitHubSync))
	m.HandleFunc("POST /api/ui/github/sync", s.requireGitHub(s.handleGitHubRetry))
	m.HandleFunc("GET /api/ui/github/connection", s.requireGitHub(s.handleConnectionGet))
	m.HandleFunc("DELETE /api/ui/github/connection", s.requireGitHub(s.handleConnectionDelete))
	m.HandleFunc("PUT /api/ui/github/app", s.requireGitHub(s.handleAppPut))
	m.HandleFunc("DELETE /api/ui/github/app", s.requireGitHub(s.handleAppDelete))
}

func (g *ghState) setBase(ctx context.Context) {
	g.mu.Lock()
	g.base = ctx
	g.mu.Unlock()
}

// appCredential is the stored connection record (one row in secrets).
type appCredential struct {
	ConnectionID     string    `json:"connection_id"`
	Version          int64     `json:"version"`
	ClientID         string    `json:"client_id"`
	UserID           int64     `json:"user_id"`
	Login            string    `json:"login"`
	AccessToken      string    `json:"access_token"`
	AccessExpiresAt  time.Time `json:"access_expires_at"`
	RefreshToken     string    `json:"refresh_token"`
	RefreshExpiresAt time.Time `json:"refresh_expires_at"`
	ConnectedAt      time.Time `json:"connected_at"`
	// Broken is "" while usable, else why the admin must reconnect:
	// refresh_rejected or refresh_expired.
	Broken string `json:"broken,omitempty"`
	// UIApp: ClientID was pasted in Settings (a dashboard-created app), so
	// it is the active app unless server.json sets one. Slug is its slug,
	// learnt from the installations or a pasted app address.
	UIApp bool   `json:"ui_app,omitempty"`
	Slug  string `json:"slug,omitempty"`
}

// credVersion is what every request records: the connection and token
// version it used.
type credVersion struct {
	ConnectionID string
	Version      int64
}

func (c appCredential) version() credVersion { return credVersion{c.ConnectionID, c.Version} }

// Fixed errors of the provider. None carries upstream text.
var (
	errAppNotConnected    = errors.New("GitHub App is not connected")
	errAppReconnect       = errors.New("GitHub connection needs reconnecting")
	errAppConnChanged     = errors.New("GitHub connection changed during the request")
	errAppRefreshFailed   = errors.New("GitHub token refresh failed; will retry")
	errAppClientIDChanged = errors.New("GitHub connection was made with another app client ID")
)

// isAppCredentialErr reports whether err means the app credential cannot be
// used right now (the caller stops calling GitHub).
func isAppCredentialErr(err error) bool {
	return errors.Is(err, errAppNotConnected) || errors.Is(err, errAppReconnect) || errors.Is(err, errAppConnChanged) ||
		errors.Is(err, errAppRefreshFailed) || errors.Is(err, errAppTokenDown) || errors.Is(err, errAppClientIDChanged)
}

func (s *Server) loadAppCredential(ctx context.Context) (appCredential, bool, error) {
	raw, found, err := s.Store.GetSecret(ctx, store.SecretGitHubApp)
	if err != nil || !found {
		return appCredential{}, false, err
	}
	var c appCredential
	if err := json.Unmarshal([]byte(raw), &c); err != nil || c.ConnectionID == "" {
		return appCredential{}, false, errors.New("unreadable GitHub App connection record")
	}
	return c, true, nil
}

// reason is why a stored connection cannot be used now, or "".
func (s *Server) appReason(c appCredential) string {
	if c.ClientID != s.appFor(&c).ClientID {
		return "client_id_changed"
	}
	return c.Broken
}

// updateAppIf applies edit to the stored record only when it still is
// connection `v.ConnectionID` at version `v.Version`. A record that was
// deleted or replaced in the meantime is left alone and errAppConnChanged
// returned: a late write can never recreate or overwrite a connection.
func (s *Server) updateAppIf(ctx context.Context, v credVersion, edit func(*appCredential)) (appCredential, error) {
	var out appCredential
	err := s.Store.UpdateSecret(ctx, store.SecretGitHubApp, func(cur string, found bool) (string, store.SecretOp, error) {
		if !found {
			return "", store.SecretKeep, errAppConnChanged
		}
		var c appCredential
		if err := json.Unmarshal([]byte(cur), &c); err != nil {
			return "", store.SecretKeep, err
		}
		if c.ConnectionID != v.ConnectionID || c.Version != v.Version {
			return "", store.SecretKeep, errAppConnChanged
		}
		edit(&c)
		b, err := json.Marshal(c)
		if err != nil {
			return "", store.SecretKeep, err
		}
		out = c
		return string(b), store.SecretPut, nil
	})
	return out, err
}

// publishApp replaces whatever connection exists with a new one, in one
// write: new connection id, version 1.
func (s *Server) publishApp(ctx context.Context, c appCredential) (appCredential, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return c, err
	}
	c.ConnectionID, c.Version = hex.EncodeToString(id), 1
	b, err := json.Marshal(c)
	if err != nil {
		return c, err
	}
	return c, s.Store.UpdateSecret(ctx, store.SecretGitHubApp, func(string, bool) (string, store.SecretOp, error) {
		return string(b), store.SecretPut, nil
	})
}

// deleteApp removes the connection, whatever its version.
func (s *Server) deleteApp(ctx context.Context) error {
	return s.Store.UpdateSecret(ctx, store.SecretGitHubApp, func(_ string, found bool) (string, store.SecretOp, error) {
		if !found {
			return "", store.SecretKeep, nil
		}
		return "", store.SecretDelete, nil
	})
}

// oauth is the github.com OAuth client for one app's client ID.
func (s *Server) oauth(clientID string) (*github.OAuth, error) {
	s.gh.mu.Lock()
	base := s.gh.oauthBase
	s.gh.mu.Unlock()
	return github.NewOAuth(base, clientID)
}

// refreshSkew refreshes this long before the access token expires.
const refreshSkew = 5 * time.Minute

// appToken returns the access token to use now, refreshing first when it is
// about to expire.
func (s *Server) appToken(ctx context.Context) (appCredential, error) {
	c, found, err := s.loadAppCredential(ctx)
	if err != nil {
		return c, err
	}
	if !found {
		return c, errAppNotConnected
	}
	switch s.appReason(c) {
	case "":
	case "client_id_changed":
		return c, errAppClientIDChanged
	default:
		return c, errAppReconnect
	}
	if s.Now().Add(refreshSkew).Before(c.AccessExpiresAt) {
		return c, nil
	}
	return s.refreshApp(ctx, c.version())
}

// refreshApp runs under the single refresh lock. It reloads the stored
// record: a newer version is used as it is; otherwise it refreshes once and
// commits the new pair only if the connection id and version are unchanged.
func (s *Server) refreshApp(ctx context.Context, used credVersion) (appCredential, error) {
	s.gh.refreshMu.Lock()
	defer s.gh.refreshMu.Unlock()
	cur, found, err := s.loadAppCredential(ctx)
	if err != nil {
		return cur, err
	}
	if !found || cur.ConnectionID != used.ConnectionID {
		return cur, errAppConnChanged
	}
	if s.appReason(cur) != "" {
		return cur, errAppReconnect
	}
	now := s.Now()
	if cur.Version > used.Version && now.Add(refreshSkew).Before(cur.AccessExpiresAt) {
		return cur, nil // someone else already rotated
	}
	if !now.Before(cur.RefreshExpiresAt) {
		_, _ = s.updateAppIf(ctx, cur.version(), func(c *appCredential) { c.Broken = "refresh_expired" })
		s.Log.Warn("GitHub connection needs reconnecting", "reason", "refresh_expired")
		return cur, errAppReconnect
	}
	oa, err := s.oauth(cur.ClientID)
	if err != nil {
		return cur, errAppReconnect
	}
	// GitHub rotates both tokens on success: finish the exchange and the
	// commit even if the caller gives up.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	pair, err := oa.Refresh(rctx, cur.RefreshToken, now)
	if err != nil {
		var oe *github.OAuthError
		if errors.As(err, &oe) && (oe.Code == github.OAuthBadRefresh || oe.Code == github.OAuthBadClient || oe.Code == github.OAuthUnsupported) {
			if _, uerr := s.updateAppIf(rctx, cur.version(), func(c *appCredential) { c.Broken = "refresh_rejected" }); uerr == nil {
				s.Log.Warn("GitHub connection needs reconnecting", "reason", "refresh_rejected")
			}
			return cur, errAppReconnect
		}
		code := "unexpected"
		if errors.As(err, &oe) {
			code = oe.Code
		}
		s.Log.Warn("GitHub token refresh failed", "code", code)
		return cur, errAppRefreshFailed
	}
	next, err := s.updateAppIf(rctx, cur.version(), func(c *appCredential) {
		c.Version++
		c.AccessToken, c.AccessExpiresAt = pair.AccessToken, pair.AccessExpiresAt
		c.RefreshToken, c.RefreshExpiresAt = pair.RefreshToken, pair.RefreshExpiresAt
	})
	if errors.Is(err, errAppConnChanged) {
		s.Log.Info("dropped a GitHub token refresh for a connection that was replaced or removed")
	}
	return next, err
}

// appAuth is the github.Auth for the app connection.
type appAuth struct {
	s            *Server
	connectionID string
}

func (a appAuth) Token(ctx context.Context) (string, any, error) {
	c, err := a.s.appToken(ctx)
	if err != nil {
		return "", nil, err
	}
	if a.connectionID != "" && a.connectionID != c.ConnectionID {
		return "", nil, errAppConnChanged
	}
	return c.AccessToken, c.version(), nil
}

func (a appAuth) Unauthorized(ctx context.Context, v any) error {
	used, ok := v.(credVersion)
	if !ok {
		return errAppReconnect
	}
	_, err := a.s.refreshApp(ctx, used)
	return err
}

func appBudgetKey(userID int64) string {
	return budgetKeyPrefix + "user/" + strconv.FormatInt(userID, 10)
}

// pollCredential is the credential for polling and runner inventory: the token
// of the operator's own GitHub App while its source works (§4.1.1), else the
// login: the app connection when one exists, else the poll PAT. Never both,
// and never a fallback from one login to the other after a failure.
type pollCredential struct {
	Source    string // api.SourceAppToken, api.SourceApp, api.SourcePollToken or api.SourceNone
	Token     string // poll PAT
	BudgetKey string
	GroupKey  string // stable through app token refreshes, changes on reconnection
	Problem   error  // present but unusable
}

// usable: there is a credential, and it can be used.
func (c pollCredential) usable() bool { return c.Source != api.SourceNone && c.Problem == nil }

// pollingCredential never asks the token source: only the poller and its token
// loop do (renewAppToken).
func (s *Server) pollingCredential(ctx context.Context) (pollCredential, error) {
	if s.tokens == nil {
		return s.loginCredential(ctx)
	}
	app := pollCredential{Source: api.SourceAppToken, BudgetKey: s.tokens.key, GroupKey: s.tokens.key}
	if _, _, ok := s.tokens.current(s.Now()); ok {
		return app, nil
	}
	login, err := s.loginCredential(ctx)
	if err != nil || login.usable() {
		return login, err // a login that must be reconnected is no fallback
	}
	app.Problem = errAppTokenDown
	return app, nil
}

// tokenSourceView is the token source's state for the API, nil without one.
func (s *Server) tokenSourceView(ctx context.Context) (*api.GitHubTokenSource, error) {
	if s.tokens == nil {
		return nil, nil
	}
	login, err := s.loginCredential(ctx)
	if err != nil {
		return nil, err
	}
	fallback := login.Source
	if login.Problem != nil {
		fallback = api.SourceNone
	}
	return s.tokens.view(s.Now(), fallback), nil
}

// loginCredential is what polls without a token source, or while its token is
// not usable.
func (s *Server) loginCredential(ctx context.Context) (pollCredential, error) {
	c, found, err := s.loadAppCredential(ctx)
	if err != nil {
		return pollCredential{}, err
	}
	if found {
		pc := pollCredential{Source: api.SourceApp, BudgetKey: appBudgetKey(c.UserID), GroupKey: c.ConnectionID}
		switch s.appReason(c) {
		case "":
		case "client_id_changed":
			pc.Problem = errAppClientIDChanged
		default:
			pc.Problem = errAppReconnect
		}
		return pc, nil
	}
	tok, _, err := s.Store.GetSecret(ctx, store.SecretGitHubToken)
	if err != nil || tok == "" {
		return pollCredential{Source: api.SourceNone}, err
	}
	return pollCredential{Source: api.SourcePollToken, Token: tok, BudgetKey: budgetKey(tok), GroupKey: budgetKey(tok)}, nil
}

// newGitHubClient returns an API client for cred with the shared budget.
// onRequest: see configureGitHubBudget.
func (s *Server) newGitHubClient(cred pollCredential, onRequest func(int)) (*github.Client, error) {
	return s.newBudgetClient(cred, true, onRequest)
}

// newFastClient is the client of the fast queue read (configureFastBudget).
func (s *Server) newFastClient(cred pollCredential, onRequest func(int)) (*github.Client, error) {
	return s.fastClientKeeping(cred, onRequest, 0)
}

// A shared stop can take many pages. Leave the queue reader a reserve in
// both counters, checked under the existing budget lock on every request.
func (s *Server) fastClientKeeping(cred pollCredential, onRequest func(int), keep int) (*github.Client, error) {
	client, err := s.newBudgetClient(cred, false, nil)
	if err != nil {
		return nil, err
	}
	s.configureFastBudget(client, cred.BudgetKey, func(ctx context.Context) (int, error) {
		limit, err := s.hourlyLimit(ctx, cred)
		return max(0, cred.queueLimit(limit)-keep), err
	}, cred.queueFloor()+keep, onRequest)
	return client, nil
}

func (s *Server) newBudgetClient(cred pollCredential, pollBudget bool, onRequest func(int)) (*github.Client, error) {
	var client *github.Client
	var err error
	switch cred.Source {
	case api.SourceAppToken:
		client, err = github.NewWithAuth(s.jobs.githubBase, appTokenAuth{s: s}, api.Version)
	case api.SourceApp:
		client, err = github.NewWithAuth(s.jobs.githubBase, appAuth{s: s}, api.Version)
	default:
		client, err = github.New(s.jobs.githubBase, cred.Token, api.Version)
	}
	if err != nil {
		return nil, err
	}
	var limit func(context.Context) (int, error)
	if pollBudget {
		limit = func(ctx context.Context) (int, error) { return s.hourlyLimit(ctx, cred) }
	}
	s.configureGitHubBudget(client, cred.BudgetKey, limit, cred.rateFloor(), onRequest)
	return client, nil
}

// githubConnection is the sanitized connection view with effective sources.
func (s *Server) githubConnection(ctx context.Context) (api.GitHubConnection, error) {
	return s.githubConnectionView(ctx, !s.Cfg.Demo && s.confirmPending())
}

// githubConnectionView is githubConnection with the pending-confirm flag
// given: the confirm handler holds s.gh.mu, and its flow has just ended.
func (s *Server) githubConnectionView(ctx context.Context, confirmPending bool) (api.GitHubConnection, error) {
	c, found, err := s.loadAppCredential(ctx)
	if err != nil {
		return api.GitHubConnection{State: api.GitHubAppDisconnected}, err
	}
	var cp *appCredential
	if found {
		cp = &c
	}
	app := s.appFor(cp)
	out := api.GitHubConnection{State: api.GitHubAppDisconnected, ClientID: app.ClientID, AppSlug: app.Slug, AppOwner: app.Owner, ClientIDSource: app.Source}
	out.ConfirmPending = confirmPending
	if !s.Cfg.Demo && s.Cfg.GitHubAppClientID == "" {
		cand, have, err := s.loadCandidate(ctx)
		if err != nil {
			return out, err
		}
		if have {
			out.Candidate = &api.GitHubAppCandidate{ClientID: cand.ClientID, AppSlug: cand.Slug}
		}
	}
	if found {
		s.gh.permMu.Lock()
		out.ExtraPermissions = s.gh.extraPerms[c.ConnectionID]
		s.gh.permMu.Unlock()
	}
	_, pollSet, err := s.Store.GetSecret(ctx, store.SecretGitHubToken)
	if err != nil {
		return out, err
	}
	_, provSet, err := s.Store.GetSecret(ctx, store.SecretGitHubProvisionToken)
	if err != nil {
		return out, err
	}
	switch {
	case s.Cfg.Demo:
		out.State = api.GitHubAppDemoDisabled
	case found:
		out.State, out.Login, out.UserID = api.GitHubAppConnected, c.Login, c.UserID
		at := c.ConnectedAt.UTC()
		out.ConnectedAt = &at
		if r := s.appReason(c); r != "" {
			out.State, out.Reason = api.GitHubAppReconnectNeeded, r
		}
	case app.ClientID == "":
		out.State = api.GitHubAppNotConfigured
	}
	out.Sources = sources(found && !s.Cfg.Demo, pollSet, provSet)
	if s.tokens != nil {
		// A runner is registered with the same credentials as without it.
		cred, err := s.pollingCredential(ctx)
		if err != nil {
			return out, err
		}
		if cred.Source == api.SourceAppToken {
			out.Sources.Polling, out.Sources.Runners = cred.Source, cred.Source
			if cred.Problem != nil {
				out.Sources.Polling, out.Sources.Runners = api.SourceNone, api.SourceNone
			}
		}
	}
	return out, nil
}

// sources maps what is configured to the credential each operation uses
// (SPEC.md §4.1 step 7).
func sources(app, pollSet, provSet bool) api.GitHubSources {
	src := api.GitHubSources{Polling: api.SourceNone, Runners: api.SourceNone, Registration: api.SourceNone}
	switch {
	case app:
		src.Polling, src.Runners = api.SourceApp, api.SourceApp
	case pollSet:
		src.Polling, src.Runners = api.SourcePollToken, api.SourcePollToken
	}
	switch {
	case provSet:
		src.Registration = api.SourceProvision
	case pollSet && !app:
		src.Registration = api.SourcePollToken
	}
	return src
}
