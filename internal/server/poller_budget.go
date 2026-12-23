package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Hourly request caps when Settings has none (SPEC.md §3.1 "Own request
// budget"). A credential that acts as a GitHub user shares that user's 5,000
// an hour with every other tool signed in as them, so it gets a small part.
const (
	hourlyGitHubRequests     = 1200
	hourlyGitHubRequestsUser = 400
	// hourlyGitHubRequestsApp is for the operator's own GitHub App: GitHub
	// gives an installation at least 5,000 an hour, and the rest is left to
	// whatever else uses that App.
	hourlyGitHubRequestsApp = 4000
	// minUserPollIntervalS is the shortest sync interval on a user login.
	minUserPollIntervalS = 120
)

// How the poller backs off as GitHub's remaining count falls (SPEC.md §3.1
// "Less work as the shared quota falls"): optional work shrinks from
// githubRateEase to none at githubRateReserve and cycles move further apart.
// On a GitHub user's login everything stops at the reserve: the rest is for
// that person's other tools. Only a credential with a quota of its own goes on
// below it, with live work alone, down to githubRateFloor.
const (
	githubRateEase    = 2500
	githubRateReserve = 1000
	githubRateFloor   = 200
)

// rateProbeEvery is how often a reserve pause asks GitHub for its own count
// and reset (GET /rate_limit, not counted by GitHub), so the poller resumes
// on GitHub's real reset rather than a guess (#303).
const rateProbeEvery = 5 * time.Minute

// etagCacheBytes bounds the bodies kept for conditional GitHub reads.
const etagCacheBytes = 32 << 20

// budgetWindow is how long a request counts against the hourly budget.
const budgetWindow = 61 * time.Minute

// resumeHeadroom is how much of the hourly budget must have expired before a
// budget pause ends: a quarter. Resuming as soon as one minute bucket expired
// spent that bucket on a partial cycle and paused again (#263).
func resumeHeadroom(limit int) int { return max(1, limit/4) }

// pacedDelay spreads a cycle's requests at the sustainable rate (limit per
// hour), so a busy queue slows the poller down well before the hard stop.
// Requests GitHub answered 304 are not in spent; the poll interval still
// applies to them.
func pacedDelay(interval time.Duration, spent, limit int) time.Duration {
	return max(interval, time.Duration(spent)*time.Hour/time.Duration(max(limit, 1)))
}

// slowedMargin is how long after the due time of a slowed cycle the last one's
// data stays current, within store.SyncCurrentMax: the time the next one has
// to read GitHub.
func slowedMargin(intervalS int) time.Duration {
	return max(time.Duration(intervalS)*time.Second, 2*time.Minute)
}

// optionalCap scales a per-cycle cap on optional work (open-run refreshes
// outside the live listing, backfill) down linearly once half of the hourly
// budget is in use, reaching floor at the limit, so the live part of a
// cycle keeps fitting.
func optionalCap(base, used, limit, floor int) int {
	half := max(limit/2, 1)
	return max(floor, base*min(half, max(limit-used, 0))/half)
}

// optionalShare is how much of its optional work a cycle may do with
// remaining requests left in GitHub's own count: all of it (1) down to
// githubRateEase, none (0) from githubRateReserve. nil: not known, so all.
func optionalShare(remaining *int) float64 {
	if remaining == nil {
		return 1
	}
	return min(1, max(0, float64(*remaining-githubRateReserve)/(githubRateEase-githubRateReserve)))
}

// quotaDelay spaces cycles of spent requests so that until GitHub's reset the
// poller uses at most a quarter of what GitHub has left above floor (the
// credential's rateFloor). Above githubRateEase only pacedDelay applies.
func quotaDelay(spent int, b githubBudget, floor int, now time.Time) time.Duration {
	if b.Remaining == nil || *b.Remaining >= githubRateEase || !b.Reset.After(now) {
		return 0
	}
	left := b.Reset.Sub(now)
	return min(left, time.Duration(spent)*left/time.Duration(max(1, (*b.Remaining-floor)/4)))
}

// userLogin reports whether cred acts as a GitHub user, whose request limit
// it then shares: an app connection's user token and every personal token.
// Only an installation token (ghs_, or that of a token source) has a quota of
// its own.
func (c pollCredential) userLogin() bool {
	if c.Source == api.SourceAppToken {
		return false
	}
	return c.Source == api.SourceApp || !strings.HasPrefix(c.Token, "ghs_")
}

// rateFloor is GitHub's remaining count at which all polling stops.
func (c pollCredential) rateFloor() int {
	if c.userLogin() {
		return githubRateReserve
	}
	return githubRateFloor
}

func (c pollCredential) defaultHourlyLimit() int {
	if c.Source == api.SourceAppToken {
		return hourlyGitHubRequestsApp
	}
	if c.userLogin() {
		return hourlyGitHubRequestsUser
	}
	return hourlyGitHubRequests
}

// pollIntervalS is the sync interval in effect for the one in Settings.
func (c pollCredential) pollIntervalS(setting int) int {
	if c.userLogin() {
		return max(setting, minUserPollIntervalS)
	}
	return max(setting, 1)
}

// hourlyLimit is the request cap in effect for the one in Settings (0: the
// default).
func (c pollCredential) hourlyLimit(setting int) int {
	if setting > 0 {
		return setting
	}
	return c.defaultHourlyLimit()
}

// hourlyLimit is the poller's own request cap in effect: the one in Settings
// (github_requests_per_hour, or github_app_requests_per_hour for a GitHub App
// token), else the credential's default. It is read for every request, so a
// change needs no restart.
func (s *Server) hourlyLimit(ctx context.Context, cred pollCredential) (int, error) {
	if s.jobs.requestLimit > 0 {
		return s.jobs.requestLimit, nil
	}
	key, limit := store.SettingGitHubRequestsPerHour, 0
	if cred.Source == api.SourceAppToken {
		key = store.SettingGitHubAppRequestsPerHour
	}
	if _, err := s.Store.GetSetting(ctx, key, &limit); err != nil {
		return 0, err
	}
	return cred.hourlyLimit(limit), nil
}

type githubBudget struct {
	Minutes           map[int64]int
	Remaining         *int
	Reset             time.Time
	ResetFromHeader   bool
	RetryAt           time.Time
	RetryReason       string
	SecondaryFailures int
	// PausedUntil holds a budget pause until resumeHeadroom requests have
	// expired from the window, so one expired minute does not end it.
	PausedUntil time.Time
	// RateProbedAt is when a reserve pause last read GET /rate_limit.
	RateProbedAt time.Time
}

type githubPause struct {
	at     time.Time
	reason string
	kind   string // api.GitHubPause*
}

func (p *githubPause) Error() string {
	return fmt.Sprintf("%s, resuming at %s", p.reason, p.at.UTC().Format(time.RFC3339))
}

// budgetKeyPrefix starts the state key of every budget row (budgetKey,
// appBudgetKey).
const budgetKeyPrefix = "github_budget/"

func budgetKey(token string) string {
	hash := sha256.Sum256([]byte(token))
	return budgetKeyPrefix + hex.EncodeToString(hash[:])
}

// retiredBudgetKey returns previous when the poller may delete that budget
// row, and "" when the row must stay. A stored token keeps its row, because
// its requests still read GitHub's limits (Retry-After, the secondary-limit
// backoff, the reserve) from it: the provision token when polling just moved
// off the same token, and the poll token kept while an app connection polls.
// A key that is not a budget key is never deleted.
func (s *Server) retiredBudgetKey(ctx context.Context, previous string) (string, error) {
	if !strings.HasPrefix(previous, budgetKeyPrefix) {
		return "", nil
	}
	if s.tokens != nil {
		// Polling moves between the App token and the login it falls back to:
		// each keeps its count.
		if previous == s.tokens.key {
			return "", nil
		}
		if login, err := s.loginCredential(ctx); err != nil || login.BudgetKey == previous {
			return "", err
		}
	}
	for _, secret := range []string{store.SecretGitHubToken, store.SecretGitHubProvisionToken} {
		token, _, err := s.Store.GetSecret(ctx, secret)
		if err != nil {
			return "", err
		}
		if token != "" && budgetKey(token) == previous {
			return "", nil
		}
	}
	return previous, nil
}

func (s *Server) readGitHubBudget(ctx context.Context, key string) (githubBudget, error) {
	s.jobs.budgetMu.Lock()
	defer s.jobs.budgetMu.Unlock()
	var budget githubBudget
	_, err := s.Store.GetState(ctx, key, &budget)
	return budget, err
}

func (s *Server) editGitHubBudget(ctx context.Context, key string, edit func(*githubBudget) error) error {
	s.jobs.budgetMu.Lock()
	defer s.jobs.budgetMu.Unlock()
	var budget githubBudget
	if _, err := s.Store.GetState(ctx, key, &budget); err != nil {
		return err
	}
	if err := edit(&budget); err != nil {
		return err
	}
	return s.Store.PutState(ctx, key, budget)
}

// configureGitHubBudget counts the client's requests against key's budget.
// onRequest gets +1 for each request sent and -1 when GitHub answers 304
// (not counted, SPEC.md §3.1). limit is the poller's hourly cap; when nil
// (repo discovery, minting) only GitHub's own limits pause the client:
// Retry-After, a secondary-limit backoff and the reserve; the requests still
// count for the poller. floor is the credential's rateFloor, used with limit.
func (s *Server) configureGitHubBudget(client *github.Client, key string, limit func(context.Context) (int, error), floor int, onRequest func(int)) {
	client.ETags, client.ETagKey = s.jobs.etags, key
	client.BeforeRequest = func(ctx context.Context) error {
		var pause *githubPause
		hourly := 0
		if limit != nil {
			var err error
			if hourly, err = limit(ctx); err != nil {
				return err
			}
		}
		err := s.editGitHubBudget(ctx, key, func(b *githubBudget) error {
			now := s.Now().UTC()
			if limit == nil {
				pause = b.limitPause(now, githubRateReserve)
			} else {
				pause = b.pause(now, hourly, floor)
			}
			if pause != nil {
				// Save the pause (PausedUntil) without counting a request.
				return nil
			}
			if b.Minutes == nil {
				b.Minutes = make(map[int64]int)
			}
			minute := now.Truncate(time.Minute).Unix()
			b.Minutes[minute]++
			// Reserve quota before sending, including when requests share a token
			// with enrollment. A failed transport still spent a request.
			if b.Remaining != nil {
				*b.Remaining--
			}
			return nil
		})
		if err != nil {
			return err
		}
		if pause != nil {
			return pause
		}
		if onRequest != nil {
			onRequest(1)
		}
		return nil
	}
	client.AfterResponse = func(ctx context.Context, rate github.Rate, failure *github.HTTPError) error {
		return s.editGitHubBudget(ctx, key, func(b *githubBudget) error {
			now := s.Now().UTC()
			if rate.NotModified {
				b.refund(now)
				if onRequest != nil {
					onRequest(-1)
				}
			}
			b.observeRate(now, rate)
			if failure != nil {
				b.observeFailure(now, failure)
			}
			return nil
		})
	}
}

func (b *githubBudget) observeFailure(now time.Time, failure *github.HTTPError) {
	retry, ok := failure.RetryAt(now)
	if !ok {
		return
	}
	if failure.RetryAfter == "" && (failure.Remaining == nil || *failure.Remaining > 0 || !failure.Reset.After(now)) {
		b.SecondaryFailures = min(b.SecondaryFailures+1, 5)
		backoff := min(15*time.Minute, time.Minute<<uint(b.SecondaryFailures-1))
		retry = maxTime(retry, now.Add(backoff))
	}
	if retry.After(b.RetryAt) {
		b.RetryAt, b.RetryReason = retry, failure.Error()+" rate limit reached"
	}
}

func (b *githubBudget) observeRate(now time.Time, rate github.Rate) {
	if rate.Remaining == nil {
		return
	}
	if rate.Reset.After(now) {
		if b.ResetFromHeader && b.Reset.After(rate.Reset) {
			return
		}
		if !b.ResetFromHeader || rate.Reset.After(b.Reset) {
			b.Remaining = rate.Remaining
		}
		b.Reset, b.ResetFromHeader = rate.Reset, true
	} else if !b.Reset.After(now) {
		b.Reset, b.ResetFromHeader = now.Add(time.Hour), false
	}
	// Preserve the low-water mark within a reset window. Another request may
	// have already reserved a slot or returned a newer balance.
	if b.Remaining == nil || *rate.Remaining < *b.Remaining {
		b.Remaining = rate.Remaining
	}
}

// refund takes back a request GitHub answered 304: it was reserved before
// sending but counts neither here nor against GitHub's primary limit.
func (b *githubBudget) refund(now time.Time) {
	minute := now.Truncate(time.Minute).Unix()
	if b.Minutes[minute] == 0 {
		// The request was reserved in an earlier minute: take the newest.
		minute = 0
		for m, n := range b.Minutes {
			if n > 0 && m > minute {
				minute = m
			}
		}
	}
	if b.Minutes[minute] > 0 {
		b.Minutes[minute]--
	}
	if b.Remaining != nil {
		*b.Remaining++
	}
}

// limitPause is a pause GitHub asked for: Retry-After, a secondary-limit
// backoff, or the primary limit down to floor until its reset.
func (b *githubBudget) limitPause(now time.Time, floor int) *githubPause {
	if b.RetryAt.After(now) {
		return &githubPause{b.RetryAt, b.RetryReason, api.GitHubPauseRetry}
	}
	if !b.Reset.After(now) {
		b.Remaining = nil
	}
	if b.Remaining != nil && *b.Remaining <= floor {
		return &githubPause{b.Reset, "request budget reached (GitHub reserve)", api.GitHubPauseReserve}
	}
	return nil
}

// used is the number of requests counted in the rolling window.
func (b *githubBudget) used(now time.Time) int {
	count := 0
	for minute, n := range b.Minutes {
		if !time.Unix(minute, 0).Add(budgetWindow).After(now) {
			delete(b.Minutes, minute)
			continue
		}
		count += n
	}
	return count
}

// pause is a pause of the poller: GitHub's (limitPause, at the
// credential's rateFloor) or that of its own cap, limit requests an hour.
func (b *githubBudget) pause(now time.Time, limit, floor int) *githubPause {
	if pause := b.limitPause(now, floor); pause != nil {
		return pause
	}
	if b.PausedUntil.After(now) {
		return &githubPause{b.PausedUntil, "request budget reached", api.GitHubPauseBudget}
	}
	count := b.used(now)
	if count < limit {
		return nil
	}
	// Resume once enough buckets expired to leave resumeHeadroom free.
	need := count - limit + resumeHeadroom(limit)
	minutes := make([]int64, 0, len(b.Minutes))
	for minute := range b.Minutes {
		minutes = append(minutes, minute)
	}
	slices.Sort(minutes)
	for _, minute := range minutes {
		need -= b.Minutes[minute]
		b.PausedUntil = time.Unix(minute, 0).UTC().Add(budgetWindow)
		if need <= 0 {
			break
		}
	}
	return &githubPause{b.PausedUntil, "request budget reached", api.GitHubPauseBudget}
}

// observeProbe stores GitHub's own count and reset from GET /rate_limit. It
// is authoritative: unlike a response header it replaces the low-water mark,
// since no request is in flight while the poller is paused.
func (b *githubBudget) observeProbe(now time.Time, core github.CoreRate) {
	b.RateProbedAt = now
	if !core.Reset.After(now) {
		return
	}
	remaining := core.Remaining
	b.Remaining, b.Reset, b.ResetFromHeader = &remaining, core.Reset, true
}

// wake is when the poller should look again during pause: at its end, or
// sooner for a reserve pause, to probe GitHub's count again.
func (p *githubPause) wake(now time.Time, probedAt time.Time) time.Duration {
	d := p.at.Sub(now)
	if p.kind == api.GitHubPauseReserve {
		d = min(d, max(probedAt.Add(rateProbeEvery).Sub(now), time.Second))
	}
	return max(time.Second, d)
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// probeGitHubRate reads GitHub's own count and reset for the credential's
// identity (GET /rate_limit) during a reserve pause, stores them and returns
// the pause pauseOf finds then, if any. A failed probe keeps the pause it had
// and waits rateProbeEvery before the next one.
func (s *Server) probeGitHubRate(ctx context.Context, cred pollCredential, key string, now time.Time, pauseOf func(*githubBudget) *githubPause) (*githubPause, githubBudget, error) {
	var core github.CoreRate
	client, err := s.newGitHubClient(cred, nil)
	if err == nil {
		core, err = client.RateLimit(ctx)
	}
	probed := err == nil
	var failure *github.HTTPError
	errors.As(err, &failure)
	if err != nil && ctx.Err() != nil {
		return nil, githubBudget{}, ctx.Err()
	}
	var pause *githubPause
	var budget githubBudget
	err = s.editGitHubBudget(ctx, key, func(b *githubBudget) error {
		if probed {
			b.observeProbe(now, core)
		} else {
			b.RateProbedAt = now
			// Free requests still respect GitHub's secondary limits.
			if failure != nil {
				b.observeFailure(s.Now().UTC(), failure)
			}
		}
		pause, budget = pauseOf(b), *b
		return nil
	})
	return pause, budget, err
}
