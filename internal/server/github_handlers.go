package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

// Discovery caps: total GitHub requests per listing and repos returned.
const (
	maxInstallationPages = 5
	maxRepoPagesPerInst  = 10
	maxDiscoveryRequests = 40
	maxDiscoveredRepos   = 1000
)

// requireGitHub is requireSession plus the demo rule: with the public demo
// password, no GitHub endpoint may act (403).
func (s *Server) requireGitHub(next http.HandlerFunc) http.HandlerFunc {
	return s.requireSession(func(w http.ResponseWriter, r *http.Request) {
		if s.Cfg.Demo {
			writeError(w, http.StatusForbidden, "forbidden", "GitHub is disabled in demo mode")
			return
		}
		next(w, r)
	})
}

// handleConnectionGet: GET /api/ui/github/connection.
func (s *Server) handleConnectionGet(w http.ResponseWriter, r *http.Request) {
	conn, err := s.githubConnection(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, conn)
}

// handleConnectionDelete: DELETE /api/ui/github/connection. Deletes this
// dashboard's app credentials and identity and fences pending work: any flow
// ends, and a refresh in flight finds the record gone and is dropped. It does
// not revoke the grant on GitHub.
func (s *Server) handleConnectionDelete(w http.ResponseWriter, r *http.Request) {
	g := s.gh
	ctx := context.WithoutCancel(r.Context())
	g.mu.Lock()
	if f := g.device.flow; f.active() {
		f.end(api.DeviceCancelled, "")
	}
	// A dashboard-created app goes back to being the candidate, so Connect
	// GitHub works again without pasting the Client ID.
	err := s.keepUIAppAsCandidate(ctx)
	if err == nil {
		err = s.deleteApp(ctx)
	}
	if err == nil {
		err = s.Store.PutState(ctx, "github_discovery", lastDiscovery{})
	}
	g.discovered = map[string]map[string]bool{}
	g.mu.Unlock()
	g.permMu.Lock()
	g.extraPerms = map[string][]string{}
	g.permMu.Unlock()
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	s.jobs.etags.Clear()
	s.Log.Info("GitHub App disconnected locally")
	s.onSettingsChanged(r.Context())
	w.WriteHeader(http.StatusNoContent)
}

// handleGitHubRepos: GET /api/ui/github/repos. Lists the repos the app
// connection can see, with allow-listed fields only.
func (s *Server) handleGitHubRepos(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	out := s.discoverRepos(r.Context())
	if out.Items == nil {
		out.Items = []api.GitHubRepo{}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) discoverRepos(ctx context.Context) api.GitHubRepoList {
	out := api.GitHubRepoList{}
	c, found, err := s.loadAppCredential(ctx)
	if found {
		out.InstallURL = s.appFor(&c).installURL()
	} else {
		out.InstallURL = s.configuredApp().installURL()
	}
	switch {
	case err != nil:
		out.Error = "unavailable"
		return out
	case !found:
		out.Error = "not_connected"
		return out
	case s.appReason(c) != "":
		out.Error = "reconnect_needed"
		return out
	}
	cred := pollCredential{Source: api.SourceApp, BudgetKey: appBudgetKey(c.UserID)}
	requests := 0
	// Not paused by the poller's own hourly budget: only by GitHub's limits
	// and maxDiscoveryRequests (SPEC.md §3.1).
	client, err := s.newBudgetClient(cred, false, func(n int) { requests += n })
	if err != nil {
		out.Error = "unavailable"
		return out
	}
	budget := client.BeforeRequest
	client.BeforeRequest = func(ctx context.Context, path string) error {
		if requests >= maxDiscoveryRequests {
			return github.ErrPagination
		}
		return budget(ctx, path)
	}
	insts, err := client.Installations(ctx, maxInstallationPages)
	if err != nil {
		out.Error = discoveryError(err, s.Now())
		out.Incomplete = out.Error == "incomplete"
		s.discoveryFallback(ctx, c.ConnectionID, &out)
		s.rememberDiscovery(c.ConnectionID, out)
		return out
	}
	// A user token lists only this app's installations, so their app_slug
	// is this app's slug: a dashboard-created or built-in app learns it here
	// (and follows a rename).
	if s.Cfg.GitHubAppClientID == "" && (c.UIApp || c.ClientID == s.gh.builtIn.ClientID) {
		if slug := installedSlug(insts); slug != "" && slug != c.Slug {
			if nc, err := s.updateAppIf(ctx, c.version(), func(x *appCredential) { x.Slug = slug }); err == nil {
				c = nc
				out.InstallURL = s.appFor(&c).installURL()
			}
		}
	}
	out.ExtraPermissions = extraPermissions(insts)
	s.gh.permMu.Lock()
	s.gh.extraPerms = map[string][]string{c.ConnectionID: out.ExtraPermissions}
	s.gh.permMu.Unlock()
	if len(out.ExtraPermissions) > 0 {
		s.Log.Warn("the GitHub App can do more than AgentSmith needs", "permissions", strings.Join(out.ExtraPermissions, ","))
	}
	seen := map[int64]bool{}
	suspended := 0
	for _, inst := range insts {
		if inst.SuspendedAt != nil {
			suspended++
			continue
		}
		repos, err := client.InstallationRepos(ctx, inst.ID, maxRepoPagesPerInst)
		if err != nil {
			out.Incomplete = true
			if code := discoveryError(err, s.Now()); out.Error == "" || code != "incomplete" {
				out.Error = code
			}
			if isAppCredentialErr(err) || out.Error == "rate_limited" {
				break
			}
			continue
		}
		for _, repo := range repos {
			if seen[repo.ID] || !validRepo(repo.FullName) {
				continue
			}
			if len(out.Items) >= maxDiscoveredRepos {
				out.Incomplete, out.Error = true, "incomplete"
				break
			}
			seen[repo.ID] = true
			out.Items = append(out.Items, api.GitHubRepo{ID: repo.ID, FullName: strings.ToLower(repo.FullName), Private: repo.Private, InstallationID: inst.ID})
		}
	}
	if out.Error == "" && len(out.Items) == 0 {
		switch {
		case len(insts) == 0:
			out.Error = "no_installations"
		case suspended == len(insts):
			out.Error = "suspended"
		}
	}
	s.discoveryFallback(ctx, c.ConnectionID, &out)
	s.rememberDiscovery(c.ConnectionID, out)
	return out
}

// completeDiscovery: GitHub answered every page. No installations, or only
// suspended ones, is a complete (empty) answer.
func completeDiscovery(out api.GitHubRepoList) bool {
	switch out.Error {
	case "", "no_installations", "suspended":
		return !out.Incomplete
	}
	return false
}

// lastDiscovery is the last complete repo listing, kept for one connection
// at a time: a new connection's listing replaces it.
type lastDiscovery struct {
	ConnectionID string
	Items        []api.GitHubRepo
}

// discoveryFallback stores a complete listing, and answers a listing GitHub
// rate limited with the last complete one of this connection, marked
// incomplete, so Settings still shows the repos.
func (s *Server) discoveryFallback(ctx context.Context, connectionID string, out *api.GitHubRepoList) {
	switch {
	case completeDiscovery(*out):
		if err := s.Store.PutState(ctx, "github_discovery", lastDiscovery{connectionID, out.Items}); err != nil {
			s.Log.Warn("could not save the repo listing")
		}
	case out.Error == "rate_limited":
		var last lastDiscovery
		if found, err := s.Store.GetState(ctx, "github_discovery", &last); err == nil && found && last.ConnectionID == connectionID && len(last.Items) > 0 {
			out.Items = last.Items
		}
		out.Incomplete = true
	}
}

// rememberDiscovery records what this connection may add to the watch list.
// A complete listing (completeDiscovery) replaces the cached set, so a repo
// GitHub no longer lists cannot be added from an old listing. A failed or
// incomplete listing keeps the previous set; it seeds one only when there is
// none yet and it has repos (such as the stored listing served on
// rate_limited).
// The cached sets are never mutated after they are stored: readers may hold
// one without the lock.
func (s *Server) rememberDiscovery(connectionID string, out api.GitHubRepoList) {
	complete := completeDiscovery(out)
	s.gh.mu.Lock()
	defer s.gh.mu.Unlock()
	// A failed listing with nothing in it seeds nothing: a later listing
	// (or the stored one) may still seed the set.
	if _, have := s.gh.discovered[connectionID]; !complete && (have || len(out.Items) == 0) {
		return
	}
	set := make(map[string]bool, len(out.Items))
	for _, repo := range out.Items {
		set[repo.FullName] = true
	}
	// One connection at a time: earlier connections' listings are dropped.
	s.gh.discovered = map[string]map[string]bool{connectionID: set}
}

// discoveryError maps a failure to a fixed code; no upstream text.
func discoveryError(err error, now time.Time) string {
	var he *github.HTTPError
	var pause *githubPause
	switch {
	case errors.As(err, &pause):
		return "rate_limited"
	case errors.Is(err, errAppReconnect), errors.Is(err, errAppClientIDChanged), errors.Is(err, errAppConnChanged):
		return "reconnect_needed"
	case errors.As(err, &he):
		if _, throttled := he.RetryAt(now); throttled {
			return "rate_limited"
		}
		if he.SSO {
			return "sso_required"
		}
		if he.Status == http.StatusForbidden || he.Status == http.StatusNotFound {
			return "forbidden"
		}
		if he.Status == http.StatusUnauthorized {
			return "reconnect_needed"
		}
	}
	return "incomplete"
}

// checkAppAdditions enforces, in app mode, that repos added to the watch
// list come from this connection's discovery. GitHub stays authoritative at
// use time; this only stops typos and repos the app cannot see.
func (s *Server) checkAppAdditions(ctx context.Context, current, next []string) error {
	c, found, err := s.loadAppCredential(ctx)
	if err != nil || !found {
		return err
	}
	have := map[string]bool{}
	for _, r := range current {
		have[strings.ToLower(r)] = true
	}
	s.gh.mu.Lock()
	defer s.gh.mu.Unlock()
	set := s.gh.discovered[c.ConnectionID]
	for _, r := range next {
		if !have[r] && !set[r] {
			return inputErrorf("%s is not among the repos the GitHub App can see; refresh the list", r)
		}
	}
	return nil
}
