package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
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

// syncNowFloor is GitHub's remaining count under which a sync on request is
// refused. One costs about 100 requests, and under githubRateEase the poller is
// already saving them; this keeps a person or an agent who asks every 30
// seconds from spending the rest. At the poller's own floor (rateFloor) the
// request is taken again: there it starts no sync, only the one request that
// reads the allowance afresh (retryReserve).
const syncNowFloor = 1600

// syncRefusal is why a sync on request did not start.
type syncRefusal struct {
	Status      int // of the HTTP answer
	Code, Msg   string
	RetryAfterS int // 0 when no number of seconds is known
}

// startGitHubSync asks the poll loop for a cycle now, for the dashboard and for
// MCP alike. A nil refusal means a sync is on its way: this one, or the one
// already asked for. paused: polling is paused, so that cycle only reads the
// allowance again and syncs nothing unless the pause is over. Every sync is a full one today; a later fast read becomes
// the default here, with the full one on request.
func (s *Server) startGitHubSync(ctx context.Context) (no *syncRefusal, paused bool, err error) {
	if s.Cfg.Dev {
		return &syncRefusal{Status: http.StatusForbidden, Code: "forbidden", Msg: "GitHub polling is disabled in development mode."}, false, nil
	}
	if s.Cfg.Demo {
		return &syncRefusal{Status: http.StatusForbidden, Code: "forbidden", Msg: "GitHub is disabled in demo mode"}, false, nil
	}
	cred, err := s.pollingCredential(ctx)
	if err != nil {
		return nil, false, err
	}
	noToken := cred.Source == api.SourceAppToken && cred.Problem != nil
	if cred.Source == api.SourceNone || cred.Problem != nil && !noToken {
		return &syncRefusal{Status: http.StatusConflict, Code: "conflict", Msg: "Connect GitHub before retrying sync."}, false, nil
	}
	budget, err := s.readGitHubBudget(ctx, cred.BudgetKey)
	if err != nil {
		return nil, false, err
	}
	r := &s.jobs.retry
	r.mu.Lock()
	defer r.mu.Unlock()
	now := s.Now()
	wait := func(until time.Time) int { return int((until.Sub(now) + time.Second - 1) / time.Second) }
	low := budget.Remaining != nil && budget.Reset.After(now) && *budget.Remaining < syncNowFloor && *budget.Remaining > cred.rateFloor()
	paused = budget.limitPause(now, cred.rateFloor()) != nil
	switch {
	case r.key == cred.GroupKey:
		// The same request is already queued or in progress.
	case r.key != "":
		return &syncRefusal{Status: http.StatusConflict, Code: "conflict", Msg: "The previous connection is still syncing."}, false, nil
	case now.Before(r.after):
		seconds := wait(r.after)
		return &syncRefusal{http.StatusTooManyRequests, "rate_limited", "Try again in " + strconv.Itoa(seconds) + " seconds.", seconds}, false, nil
	case low:
		// No cooldown starts: nothing was spent.
		return &syncRefusal{Status: http.StatusTooManyRequests, Code: "rate_limited", Msg: fmt.Sprintf(
			"The GitHub allowance is low: %d requests are left and a sync on request needs %d. It refills in %s; the regular sync goes on.",
			*budget.Remaining, syncNowFloor, retryWords(wait(budget.Reset)))}, false, nil
	default:
		r.key, r.after = cred.GroupKey, now.Add(syncRetryInterval)
		if s.tokens != nil {
			s.tokens.retryNow()
		}
		s.onSettingsChanged(ctx)
	}
	return nil, paused, nil
}

// handleGitHubRetry: POST /api/ui/github/sync. The body is not read today.
func (s *Server) handleGitHubRetry(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	no, _, err := s.startGitHubSync(req.Context())
	if err != nil {
		s.internalError(w, req, err)
		return
	}
	if no != nil {
		if no.RetryAfterS > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(no.RetryAfterS))
		}
		writeError(w, no.Status, no.Code, no.Msg)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// toolSyncGitHubNow: the same start for an agent with the operate grant.
func (s *Server) toolSyncGitHubNow(ctx context.Context, _ json.RawMessage) (any, int, error) {
	if _, tokenID := mcp.OperateActor(ctx); tokenID == "" {
		return nil, 0, &mcp.ToolError{Refusal: "missing_actor", Msg: "operate token required"}
	}
	no, paused, err := s.startGitHubSync(ctx)
	if err != nil {
		return nil, 0, err
	}
	if no != nil {
		refusal := map[int]string{http.StatusTooManyRequests: "sync_limit", http.StatusConflict: "sync_unavailable", http.StatusForbidden: "sync_unavailable"}[no.Status]
		if no.Status == http.StatusTooManyRequests && no.RetryAfterS == 0 {
			refusal = "github_allowance"
		}
		return nil, 0, &mcp.ToolError{Refusal: refusal, Msg: "GitHub sync not started. " + no.Msg}
	}
	out := &mcp.SyncStart{AsOf: mcp.Time(s.mcpNow()), Started: !paused}
	if paused {
		out.Reason = "paused: GitHub sync is paused, so only the GitHub allowance is being read again; no sync starts unless that ends the pause"
	}
	return out, 1, nil
}

func (s *Server) mcpSyncTool() mcp.Tool {
	return mcp.Tool{
		Access: mcp.OperateWriteTool, Name: "sync_github_now", Title: "Sync GitHub now",
		Description:  "Ask for a fresh read of jobs from GitHub now, ahead of the regular sync. At most one start every 30 seconds, and none while the GitHub allowance is low: a refusal says how long to wait. The read takes a moment; call fleet_summary or list_jobs afterwards.",
		InputSchema:  mcp.Obj(map[string]mcp.Schema{}),
		OutputSchema: mcp.SyncStartSchema,
		Call:         s.toolSyncGitHubNow,
	}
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
	if cred.Source == api.SourceAppToken && cred.Problem != nil {
		out.RetryPending = s.jobs.retry.pending() == cred.GroupKey
		status, err := s.Store.JobGitHubStatus(ctx)
		if err != nil {
			return out, err
		}
		out.LastSuccessAt, out.Stale = status.LastSuccessAt, true
	}
	if cred.Source == api.SourceNone || cred.Problem != nil {
		return out, nil
	}
	// Sample pending first. Once it is false the retry's writes are visible.
	out.RetryPending = s.jobs.retry.pending() == cred.GroupKey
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
