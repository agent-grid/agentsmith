package server

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// The poll loop owns the work. A retry stays pending through publication,
// so two tabs cannot run overlapping cycles or repeat the retry's request.
type syncRetry struct {
	mu    sync.Mutex
	key   string // credential group, empty when idle
	after time.Time
}

const syncRetryInterval = 30 * time.Second

func (r *syncRetry) pending() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.key
}

func (r *syncRetry) finish() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.key = ""
}

func (s *Server) handleGitHubRetry(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.Cfg.Dev {
		writeError(w, http.StatusForbidden, "forbidden", "GitHub polling is disabled in development mode.")
		return
	}
	cred, err := s.pollingCredential(req.Context())
	if err != nil {
		s.internalError(w, req, err)
		return
	}
	// With a token source there is always something to retry, whatever the
	// state of the login.
	if s.tokens == nil && !cred.usable() {
		writeError(w, http.StatusConflict, "conflict", "Connect GitHub before retrying sync.")
		return
	}
	key := s.retryKey(cred)
	r := &s.jobs.retry
	r.mu.Lock()
	defer r.mu.Unlock()
	now := s.Now()
	switch {
	case r.key == key:
		// The same request is already queued or in progress.
	case r.key != "":
		writeError(w, http.StatusConflict, "conflict", "The previous connection is still syncing.")
		return
	case now.Before(r.after):
		seconds := int((r.after.Sub(now) + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		writeError(w, http.StatusTooManyRequests, "rate_limited", "Try again in "+strconv.Itoa(seconds)+" seconds.")
		return
	default:
		r.key, r.after = key, now.Add(syncRetryInterval)
		if s.tokens != nil {
			s.tokens.retryNow()
		}
		s.onSettingsChanged(req.Context())
	}
	w.WriteHeader(http.StatusAccepted)
}

// retryKey names what a retry asked for while cred is in use is about: the
// token source when nothing else can poll.
func (s *Server) retryKey(cred pollCredential) string {
	if s.tokens != nil && !cred.usable() {
		return s.tokens.key
	}
	return cred.GroupKey
}

func (s *Server) handleGitHubSync(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	out, err := s.githubSync(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// Settings needs the current budget even before the first poll. Discovery
// alone can hit a limit, including when no repository is watched yet.
func (s *Server) githubSync(ctx context.Context) (api.GitHubSync, error) {
	var out api.GitHubSync
	cred, err := s.pollingCredential(ctx)
	if err != nil {
		return out, err
	}
	if out.TokenSource, err = s.tokenSourceView(ctx); err != nil {
		return out, err
	}
	// Sample pending first. Once it is false the retry's writes are visible.
	out.RetryPending = cred.Source != api.SourceNone && s.jobs.retry.pending() == s.retryKey(cred)
	if s.tokens != nil && !cred.usable() {
		status, err := s.Store.JobGitHubStatus(ctx)
		if err != nil {
			return out, err
		}
		out.LastSuccessAt, out.Stale = status.LastSuccessAt, true
	}
	if !cred.usable() {
		return out, nil
	}
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return out, err
	}
	out.Configured, out.Source = true, cred.Source
	out.WatchedRepos = len(store.CanonicalJobRepos(settings.WatchedRepos))
	var key string
	if _, err := s.Store.GetState(ctx, "github_poll_budget_key", &key); err != nil {
		return out, err
	}
	if key == cred.BudgetKey && out.WatchedRepos > 0 {
		status, err := s.Store.JobGitHubStatus(ctx)
		if err != nil {
			return out, err
		}
		out.LastSuccessAt = status.LastSuccessAt
		out.SlowedBy, out.NextSyncAt, out.CurrentUntil = status.SlowedBy, status.NextSyncAt, status.CurrentUntil
		if !strings.HasSuffix(status.LastError, pausedSuffix(status.NextRetryAt)) {
			out.LastError = status.LastError
		}
	}
	b, err := s.readGitHubBudget(ctx, cred.BudgetKey)
	if err != nil {
		return out, err
	}
	now := s.Now().UTC()
	if out.RequestsPerHour, err = s.hourlyLimit(ctx, cred); err != nil {
		return out, err
	}
	out.PollIntervalS = cred.pollIntervalS(settings.PollIntervalS)
	// With nothing watched only discovery reads GitHub, and it leaves the
	// whole reserve.
	pause := b.limitPause(now, githubRateReserve)
	if out.WatchedRepos > 0 {
		pause = b.pause(now, out.RequestsPerHour, cred.rateFloor())
	}
	if pause != nil {
		out.NextRetryAt, out.PauseReason = &pause.at, pause.kind
		out.SlowedBy, out.NextSyncAt = "", nil
	}
	out.RateRemaining = b.Remaining
	out.Stale = store.SyncStale(out.GitHubStatus, now, settings.PollIntervalS)
	return out, nil
}
