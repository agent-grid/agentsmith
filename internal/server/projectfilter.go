package server

import (
	"net/http"
	"slices"
	"strings"

	"github.com/agent-grid/agentsmith/internal/store"
)

// maxFilterRepos caps the project filter (SPEC §7.1).
const maxFilterRepos = 20

// projectFilter reads ?repos=a/b,c/d (or the one-repo ?repo=) into
// canonical, sorted, watched repo names. nil means all projects. It answers
// 400 itself for both at once, more than 20, a malformed name, or a repo
// that isn't watched (repos= only).
func (s *Server) projectFilter(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	q := r.URL.Query()
	return s.parseProjectFilter(w, r, q.Get("repos"), q.Get("repo"))
}

// parseProjectFilter is projectFilter on given values: raw is repos=, one
// the one-repo repo= ("" when the endpoint gives repo= another meaning).
func (s *Server) parseProjectFilter(w http.ResponseWriter, r *http.Request, raw, one string) ([]string, bool) {
	if raw != "" && one != "" {
		badRequest(w, "send repos or repo, not both")
		return nil, false
	}
	legacy := one != ""
	if legacy {
		raw = one
	}
	if raw == "" {
		return nil, true
	}
	var repos []string
	for _, p := range strings.Split(raw, ",") {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" {
			continue
		}
		if !validRepo(p) {
			badRequest(w, "repos must be owner/repo names")
			return nil, false
		}
		if !slices.Contains(repos, p) {
			repos = append(repos, p)
		}
	}
	if len(repos) > maxFilterRepos {
		badRequest(w, "at most 20 repos")
		return nil, false
	}
	if len(repos) == 0 {
		return nil, true
	}
	if legacy {
		// The one-repo ?repo= keeps its old meaning: any repo, watched
		// or not (history of a repo no longer watched stays readable).
		return repos, true
	}
	settings, err := s.Store.Settings(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return nil, false
	}
	watched := store.CanonicalJobRepos(settings.WatchedRepos)
	for _, p := range repos {
		if !slices.Contains(watched, p) {
			// Its own code, so the dashboard can tell a filter gone stale
			// (the repo was unwatched) from a bad request and recover.
			writeError(w, http.StatusBadRequest, "unwatched_repo", "repos must be watched repos")
			return nil, false
		}
	}
	slices.Sort(repos)
	return repos, true
}
