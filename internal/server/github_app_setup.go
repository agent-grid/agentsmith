package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Settings → GitHub → "Set up GitHub" (SPEC.md §4.1, "Bring your own app
// from the dashboard"). The owner creates an app on github.com from a
// prefilled link, then pastes its Client ID here. Nothing secret is ever
// sent or stored: no private key, no client secret, no callback.
//
// The pasted ID is a candidate. It becomes the active app only when a
// device flow made with it is confirmed, so a wrong or hostile ID can never
// displace a working connection. server.json's github_app_client_id wins
// over it.

var (
	// pastedClientIDRE is what a GitHub App Client ID looks like.
	pastedClientIDRE = regexp.MustCompile(`^Iv[0-9A-Za-z.]{1,64}$`)
	// orgLoginRE is a GitHub organization login.
	orgLoginRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	permNameRE = regexp.MustCompile(`^[a-z_]{1,64}$`)
)

// readPermissions are the repository permissions that AgentSmith can use, checks
// only for jobs that no runner took, and the optional organization permission
// for runner groups. TestAskedPermissionsAreAllowed holds them against those
// that the docs and the prefilled link ask for.
var readPermissions = map[string]bool{
	"actions": true, "administration": true, "checks": true, "metadata": true,
	"organization_self_hosted_runners": true,
}

type appCandidate struct {
	ClientID string    `json:"client_id"`
	Slug     string    `json:"slug,omitempty"`
	SavedAt  time.Time `json:"saved_at"`
}

func (s *Server) loadCandidate(ctx context.Context) (appCandidate, bool, error) {
	var c appCandidate
	found, err := s.Store.GetSetting(ctx, store.SettingGitHubAppCandidate, &c)
	if err != nil || !found || !pastedClientIDRE.MatchString(c.ClientID) {
		return appCandidate{}, false, err
	}
	// The built-in app's own Client ID pasted by hand is the built-in app,
	// not your own one: drop it, so no flow asks for a confirm it doesn't
	// need. A different Client ID is left alone.
	if s.isBuiltInID(c.ClientID) {
		if err := s.Store.DeleteSetting(ctx, store.SettingGitHubAppCandidate); err != nil {
			return appCandidate{}, false, err
		}
		s.Log.Info("dropped a saved GitHub App Client ID that is the built-in app's")
		return appCandidate{}, false, nil
	}
	if c.Slug != "" && !appSlugRE.MatchString(c.Slug) {
		c.Slug = ""
	}
	return c, true, nil
}

// dropCandidateIf removes the candidate when it is clientID.
func (s *Server) dropCandidateIf(ctx context.Context, clientID string) error {
	c, found, err := s.loadCandidate(ctx)
	if err != nil || !found || c.ClientID != clientID {
		return err
	}
	return s.Store.DeleteSetting(ctx, store.SettingGitHubAppCandidate)
}

// keepUIAppAsCandidate, before a disconnect: a dashboard-created app becomes
// the candidate again (unless another one is pending), so the owner can
// reconnect without pasting the Client ID.
func (s *Server) keepUIAppAsCandidate(ctx context.Context) error {
	c, found, err := s.loadAppCredential(ctx)
	if err != nil || !found || !c.UIApp || !pastedClientIDRE.MatchString(c.ClientID) || s.isBuiltInID(c.ClientID) {
		return err
	}
	if _, have, err := s.loadCandidate(ctx); err != nil || have {
		return err
	}
	return s.Store.PutSetting(ctx, store.SettingGitHubAppCandidate, appCandidate{ClientID: c.ClientID, Slug: c.Slug, SavedAt: s.Now().UTC()})
}

// isBuiltInID reports whether id is the built-in shared app's Client ID.
func (s *Server) isBuiltInID(id string) bool {
	return id != "" && id == s.gh.builtIn.ClientID
}

// healBuiltInCandidate runs at start: a saved candidate equal to the
// built-in app's Client ID is dropped (loadCandidate does it).
func (s *Server) healBuiltInCandidate(ctx context.Context) {
	if _, _, err := s.loadCandidate(ctx); err != nil {
		s.Log.Warn("could not check the saved GitHub App Client ID", "err", err)
	}
}

// confirmPending reports whether a device flow is waiting for a person to
// confirm the account (your own app, rule B2): GitHub approved, but nothing
// is connected until someone confirms in Settings.
func (s *Server) confirmPending() bool {
	s.gh.mu.Lock()
	defer s.gh.mu.Unlock()
	f := s.gh.device.flow
	return f != nil && f.state == api.DeviceAwaiting && f.app.Source == api.AppSourceDashboard
}

// flowApp is the app a new device flow authorizes: server.json's; else a
// pasted candidate; else the dashboard-created app of the stored
// connection; else the built-in app.
func (s *Server) flowApp(ctx context.Context) (githubApp, error) {
	if s.Cfg.GitHubAppClientID != "" {
		return s.configuredApp(), nil
	}
	cand, have, err := s.loadCandidate(ctx)
	if err != nil {
		return githubApp{}, err
	}
	if have {
		return githubApp{ClientID: cand.ClientID, Slug: cand.Slug, Source: api.AppSourceDashboard}, nil
	}
	c, found, err := s.loadAppCredential(ctx)
	if err != nil {
		return githubApp{}, err
	}
	if found {
		return s.appFor(&c), nil
	}
	return s.configuredApp(), nil
}

// parseAppURL accepts only an app's address on github.com and returns its
// slug: https://github.com/apps/<slug>, …/settings/apps/<slug> or
// …/organizations/<org>/settings/apps/<slug>. No userinfo, port, query or
// fragment; a trailing slash is allowed.
func parseAppURL(raw string) (string, error) {
	bad := errors.New("not a GitHub App address")
	raw = strings.TrimSpace(raw)
	if len(raw) > 300 {
		return "", bad
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") || u.RawPath != "" {
		return "", bad
	}
	parts := strings.Split(strings.TrimPrefix(strings.TrimSuffix(u.Path, "/"), "/"), "/")
	var slug string
	switch {
	case len(parts) == 2 && parts[0] == "apps":
		slug = parts[1]
	case len(parts) == 3 && parts[0] == "settings" && parts[1] == "apps":
		slug = parts[2]
	case len(parts) == 5 && parts[0] == "organizations" && orgLoginRE.MatchString(parts[1]) && parts[2] == "settings" && parts[3] == "apps":
		slug = parts[4]
	default:
		return "", bad
	}
	if len(slug) > 64 || !appSlugRE.MatchString(slug) {
		return "", bad
	}
	return slug, nil
}

// installedSlug is the app slug the installations agree on, or "".
func installedSlug(insts []github.Installation) string {
	slug := ""
	for _, in := range insts {
		if in.AppSlug == "" {
			continue
		}
		if !appSlugRE.MatchString(in.AppSlug) || len(in.AppSlug) > 64 || (slug != "" && slug != in.AppSlug) {
			return ""
		}
		slug = in.AppSlug
	}
	return slug
}

// extraPermissions lists, sorted, every installation permission beyond
// the read permissions AgentSmith uses, as "name:access". Names
// that are not plain identifiers read "other".
func extraPermissions(insts []github.Installation) []string {
	set := map[string]bool{}
	for _, in := range insts {
		for name, access := range in.Permissions {
			if readPermissions[name] && access == "read" {
				continue
			}
			if !permNameRE.MatchString(name) {
				name = "other"
			}
			if !permNameRE.MatchString(access) {
				access = "other"
			}
			set[name+":"+access] = true
		}
	}
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// handleAppPut: PUT /api/ui/github/app. Saves a pasted Client ID as the
// candidate, or attaches a pasted app address's slug to the candidate (or to
// the connected dashboard-created app).
func (s *Server) handleAppPut(w http.ResponseWriter, r *http.Request) {
	var req api.GitHubAppSetup
	if !readObject(w, r, &req, maxJSONBody) {
		return
	}
	if s.Cfg.GitHubAppClientID != "" {
		writeError(w, http.StatusConflict, "conflict", "server.json sets the GitHub App (github_app_client_id); change it there")
		return
	}
	ctx := r.Context()
	g := s.gh
	g.mu.Lock()
	status, msg, err := s.applyAppSetup(ctx, req)
	g.mu.Unlock()
	switch {
	case err != nil:
		s.internalError(w, r, err)
		return
	case status != 0:
		writeError(w, status, map[int]string{http.StatusBadRequest: "bad_request", http.StatusConflict: "conflict"}[status], msg)
		return
	}
	conn, err := s.githubConnection(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, conn)
}

// applyAppSetup runs under s.gh.mu, so a confirm cannot interleave.
func (s *Server) applyAppSetup(ctx context.Context, req api.GitHubAppSetup) (int, string, error) {
	switch {
	case req.ClientID != "" && req.AppURL == "":
		if !pastedClientIDRE.MatchString(req.ClientID) {
			return http.StatusBadRequest, "a Client ID starts with Iv and has only letters, digits and dots", nil
		}
		if s.isBuiltInID(req.ClientID) {
			// That is the built-in app: nothing to save, and any older
			// candidate goes, so Connect GitHub uses the built-in app.
			return 0, "", s.Store.DeleteSetting(ctx, store.SettingGitHubAppCandidate)
		}
		s.Log.Info("GitHub App candidate saved")
		return 0, "", s.Store.PutSetting(ctx, store.SettingGitHubAppCandidate, appCandidate{ClientID: req.ClientID, SavedAt: s.Now().UTC()})
	case req.AppURL != "" && req.ClientID == "":
		slug, err := parseAppURL(req.AppURL)
		if err != nil {
			return http.StatusBadRequest, "paste the app's address, like https://github.com/apps/agent-smith-1a2b", nil
		}
		cand, have, err := s.loadCandidate(ctx)
		if err != nil {
			return 0, "", err
		}
		if have {
			cand.Slug = slug
			return 0, "", s.Store.PutSetting(ctx, store.SettingGitHubAppCandidate, cand)
		}
		c, found, err := s.loadAppCredential(ctx)
		if err != nil {
			return 0, "", err
		}
		if !found || !c.UIApp {
			return http.StatusConflict, "paste the Client ID first", nil
		}
		if _, err := s.updateAppIf(ctx, c.version(), func(x *appCredential) { x.Slug = slug }); err != nil {
			if errors.Is(err, errAppConnChanged) {
				return http.StatusConflict, "the GitHub connection changed; reload", nil
			}
			return 0, "", err
		}
		return 0, "", nil
	}
	return http.StatusBadRequest, "send client_id or app_url", nil
}

// handleAppDelete: DELETE /api/ui/github/app. Drops the candidate (cancels
// the setup); the active connection is not touched. Idempotent.
func (s *Server) handleAppDelete(w http.ResponseWriter, r *http.Request) {
	s.gh.mu.Lock()
	err := s.Store.DeleteSetting(r.Context(), store.SettingGitHubAppCandidate)
	s.gh.mu.Unlock()
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
