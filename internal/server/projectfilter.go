package server

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/agent-grid/agentsmith/internal/store"
)

// maxFilterRepos caps the project filter (SPEC §7.1).
const maxFilterRepos = 20

// msgUnwatched is the rejection of a repo that isn't watched. The UI API
// answers it with its own code, unwatched_repo, so the dashboard can tell a
// filter gone stale (the repo was unwatched) from a bad request and recover.
const msgUnwatched = "repos must be watched repos"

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
	repos, msg, err := s.checkProjectFilter(r.Context(), strings.Split(raw, ","), legacy)
	if err != nil {
		s.internalError(w, r, err)
		return nil, false
	}
	if msg == msgUnwatched {
		writeError(w, http.StatusBadRequest, "unwatched_repo", msg)
		return nil, false
	}
	if msg != "" {
		badRequest(w, "%s", msg)
		return nil, false
	}
	return repos, true
}

// checkProjectFilter is the project filter's one set of rules (SPEC §7.1),
// for the UI and MCP: names lower-cased, deduplicated and sorted; msg (a
// fixed message) for a malformed name, more than 20, or (unless legacy, the
// one-repo repo= that reads any repo) a repo that isn't watched. nil: all.
func (s *Server) checkProjectFilter(ctx context.Context, names []string, legacy bool) (repos []string, msg string, err error) {
	for _, p := range names {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" {
			continue
		}
		if !validRepo(p) {
			return nil, "repos must be owner/repo names", nil
		}
		if !slices.Contains(repos, p) {
			repos = append(repos, p)
		}
	}
	if len(repos) > maxFilterRepos {
		return nil, "at most 20 repos", nil
	}
	if len(repos) == 0 {
		return nil, "", nil
	}
	if !legacy {
		settings, err := s.Store.Settings(ctx)
		if err != nil {
			return nil, "", err
		}
		watched := store.CanonicalJobRepos(settings.WatchedRepos)
		for _, p := range repos {
			if !slices.Contains(watched, p) {
				return nil, msgUnwatched, nil
			}
		}
	}
	slices.Sort(repos)
	return repos, "", nil
}
