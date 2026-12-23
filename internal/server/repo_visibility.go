package server

import (
	"context"
	"maps"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Which watched repositories are public (SPEC.md §3.7 "Public repositories"),
// from what the runner group refresh reads anyway. It only gives a reason
// early: the live check before a start has the last word.

const (
	stateRepoVisibility = "repo_visibility" // map of owner/repo → repoVisibility
	visibilityStale     = 24 * time.Hour    // an older reading is unknown
	visibilityRewrite   = 6 * time.Hour     // an unchanged one is stored again after this
)

type repoVisibility struct {
	Public bool      `json:"public"`
	ReadAt time.Time `json:"read_at"`
}

// publicRepo is GitHub's answer, known only when both of its fields say the
// same.
func publicRepo(r github.Repo) (public, known bool) {
	switch r.Visibility {
	case "public":
		return true, !r.Private
	case "private", "internal":
		return false, r.Private
	}
	return false, false
}

// saveVisibility stores what one refresh read of the watched repositories. One
// it could not read keeps its last reading; one no longer watched loses it.
func (s *Server) saveVisibility(ctx context.Context, watched []string, read map[string]bool) error {
	old, next, now := map[string]repoVisibility{}, map[string]repoVisibility{}, s.Now().UTC()
	found, err := s.Store.GetState(ctx, stateRepoVisibility, &old)
	broken := found && err != nil // the value is there and does not decode: write it anew
	if broken {
		old = nil
	} else if err != nil {
		return err
	}
	for _, repo := range store.CanonicalJobRepos(watched) {
		v, have := old[repo]
		age := now.Sub(v.ReadAt)
		if public, ok := read[repo]; ok && (!have || v.Public != public || age < 0 || age >= visibilityRewrite) {
			v, have = repoVisibility{Public: public, ReadAt: now}, true
		}
		if have {
			next[repo] = v
		}
	}
	if !broken && maps.Equal(old, next) {
		return nil
	}
	return s.Store.PutState(ctx, stateRepoVisibility, next)
}

// publicRepos is the repositories known to be public, by lower-case name. When
// that can't be read none is known: a hint must not fail what asks for it.
func (s *Server) publicRepos(ctx context.Context, now time.Time) map[string]bool {
	var all map[string]repoVisibility
	if _, err := s.Store.GetState(ctx, stateRepoVisibility, &all); err != nil {
		s.Log.Warn("could not read which repositories are public; taken as not known", "err", err)
		return nil
	}
	out := map[string]bool{}
	for repo, v := range all {
		if v.Public && now.Sub(v.ReadAt) <= visibilityStale {
			out[repo] = true
		}
	}
	return out
}
