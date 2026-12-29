package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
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

// githubBudget is what is known of a credential's requests. GitHub counts
// endpoint families apart, whatever the token (SPEC.md §3.1 "Rate limits").
// The embedded reading is that of /repos (and /user), which runs out first: it
// alone drives the reserve, the pause and every number shown.
type githubBudget struct {
	rateReading
	// Provisional is the name GitHub gave the counter of that reading when it is
	// not the main one's (answered); "" when it is.
	Provisional string
	// Others are the readings of other families (pathFamily, answered). One
	// pauses only its own requests, once it is used up.
	Others  map[string]*rateReading
	Minutes map[int64]int
	// FastMinutes counts the fast queue read's requests, apart from Minutes:
	// it has a cap of its own and never slows or pauses the full sync.
	FastMinutes map[int64]int `json:",omitempty"`
	// PausedUntil holds a budget pause until resumeHeadroom requests have
	// expired from the window, so one expired minute does not end it. pause
	// recomputes it for the cap in effect.
	PausedUntil time.Time
}

// rateReading is one GitHub counter: the latest rate headers, and the wait
// after it refused a request.
type rateReading struct {
	Remaining *int
	Reset     time.Time
	// HeaderReset: Reset is from a header of this family. A row stored before
	// the families were kept apart does not have it, so the first header
	// replaces what may be another family's reading.
	HeaderReset       bool
	RetryAt           time.Time
	RetryReason       string
	SecondaryFailures int
}

// GitHub's names (x-ratelimit-resource) for the counter of /repos and for that
// of runner registrations.
const (
	mainResource         = "core"
	registrationResource = "actions_runner_registration"
)

// pathFamily is the endpoint family of an API path; "" for that of /repos,
// whose counter /user and /users share. Minting a runner registration token is
// a /repos path with a counter of its own.
func pathFamily(path string) string {
	if strings.HasSuffix(path, "/actions/runners/registration-token") {
		return registrationResource
	}
	first, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	switch first {
	case "repos", "user", "users":
		return ""
	}
	return first
}

// other is the reading of path's family, nil for that of /repos.
func (b *githubBudget) other(family string) *rateReading {
	if family == "" {
		return nil
	}
	if b.Others[family] == nil {
		if b.Others == nil {
			b.Others = map[string]*rateReading{}
		}
		b.Others[family] = &rateReading{}
	}
	return b.Others[family]
}

// answered is the reading an answer is about, nil for that of /repos. Other
// families stay apart whatever GitHub names the counter: it calls that of
// /orgs the same. A /repos or /user answer under a name not known here is
// apart only while there is a live reading of the main counter. Without one
// (GitHub renamed it) it drives the reserve, provisionally: the next answer of
// the main counter replaces it, whatever the resets.
func (b *githubBudget) answered(now time.Time, rate github.Rate) *rateReading {
	family, name := pathFamily(rate.Path), rate.Resource
	if name == mainResource {
		name = ""
	}
	switch {
	case family != "":
		return b.other(family)
	case name == registrationResource:
		return b.other(name)
	case rate.Remaining == nil || name == b.Provisional:
		return nil
	case name != "" && b.Remaining != nil && b.Reset.After(now) &&
		(b.Provisional == "" || *rate.Remaining >= *b.Remaining):
		// Of two unknown names, the one with less left drives.
		return b.other(name)
	}
	b.Provisional = name
	b.Remaining, b.Reset, b.HeaderReset = nil, time.Time{}, false
	return nil
}

// familyPause is a pause of the requests to path's family alone: its own
// counter is used up, or GitHub refused it.
func (b *githubBudget) familyPause(now time.Time, path string) *githubPause {
	family := pathFamily(path)
	if family == "" || b.Others[family] == nil {
		return nil
	}
	pause := b.Others[family].limitPause(now, 0)
	if pause != nil && pause.kind == api.GitHubPauseReserve {
		pause.reason = "GitHub limit for /" + family + " requests reached"
		if family == registrationResource {
			pause.reason = "GitHub limit for runner registrations reached"
		}
	}
	return pause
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
	client.BeforeRequest = func(ctx context.Context, path string) error {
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
			if pause == nil {
				pause = b.familyPause(now, path)
			}
			if pause != nil {
				// Save the pause (PausedUntil) without counting a request.
				return nil
			}
			b.spend(now, path)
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
			b.observe(s.Now().UTC(), rate, failure)
			if rate.NotModified && onRequest != nil {
				onRequest(-1)
			}
			return nil
		})
	}
}

// spend reserves quota for one request before it is sent, including when
// requests share a token with enrollment. A failed transport still spent it.
func (b *githubBudget) spend(now time.Time, path string) {
	if b.Minutes == nil {
		b.Minutes = make(map[int64]int)
	}
	b.Minutes[now.Truncate(time.Minute).Unix()]++
	if left := b.reserved(path); left != nil {
		*left--
	}
}

// reserved is the count a request to path is reserved from, nil if not known.
func (b *githubBudget) reserved(path string) *int {
	if o := b.other(pathFamily(path)); o != nil {
		return o.Remaining
	}
	return b.Remaining
}

// observe takes in the answer to one request.
func (b *githubBudget) observe(now time.Time, rate github.Rate, failure *github.HTTPError) {
	if rate.NotModified {
		b.refund(now, rate.Path)
	}
	other := b.answered(now, rate)
	if other == nil {
		b.observeRate(now, rate)
	} else {
		other.observeRate(now, rate)
	}
	switch {
	case failure == nil:
		if other != nil {
			other.SecondaryFailures = 0
		}
	case failure.RetryAfter == "" && pathFamily(rate.Path) != "":
		other.observeFailure(now, failure)
	default:
		// Retry-After tells the whole credential to wait, whatever the path. So
		// does a refused /repos path on a counter no path is known for: nothing
		// else would hold its next request.
		b.observeFailure(now, failure)
	}
}

func (b *rateReading) observeFailure(now time.Time, failure *github.HTTPError) {
	retry, ok := failure.RetryAt(now)
	if !ok {
		return
	}
	if failure.RetryAfter == "" && (failure.Remaining == nil || *failure.Remaining > 0 || !failure.Reset.After(now)) {
		// Requests refused while one refusal is waited out were sent beside it:
		// they are the same failure.
		if b.SecondaryFailures == 0 || !b.RetryAt.After(now) {
			b.SecondaryFailures = min(b.SecondaryFailures+1, 5)
		}
		backoff := min(15*time.Minute, time.Minute<<uint(b.SecondaryFailures-1))
		retry = maxTime(retry, now.Add(backoff))
	}
	if retry.After(b.RetryAt) {
		b.RetryAt, b.RetryReason = retry, failure.Error()+" rate limit reached"
	}
}

// observeRate takes in the rate headers of a real answer, the only source of
// GitHub's count and reset (SPEC.md §3.1 "Rate limits").
func (b *rateReading) observeRate(now time.Time, rate github.Rate) {
	if rate.Remaining == nil {
		return
	}
	if b.HeaderReset && !rate.Reset.IsZero() && !rate.Reset.After(now) && b.Reset.After(now) {
		return // a late answer about the hour before the stored one
	}
	if rate.Reset.After(now) {
		if b.HeaderReset && b.Reset.After(rate.Reset) {
			return
		}
		if !b.HeaderReset || rate.Reset.After(b.Reset) {
			b.Remaining = rate.Remaining
		}
		b.Reset, b.HeaderReset = rate.Reset, true
	} else if !b.Reset.After(now) {
		// No reset to go by: guess one. A header whose reset has just passed
		// (the two clocks differ a little) is about an hour that is ending, so
		// ask again in a minute; none at all is taken as a whole hour.
		guess := time.Hour
		if !rate.Reset.IsZero() {
			guess = time.Minute
		}
		b.Reset, b.HeaderReset = now.Add(guess), false
	}
	// Preserve the low-water mark within a reset window. Another request may
	// have already reserved a slot or returned a newer balance.
	if b.Remaining == nil || *rate.Remaining < *b.Remaining {
		b.Remaining = rate.Remaining
	}
}

// refund takes back a request GitHub answered 304: it was reserved before
// sending but counts neither here nor against GitHub's primary limit.
func (b *githubBudget) refund(now time.Time, path string) { b.refundFrom(b.Minutes, now, path) }

func (b *githubBudget) refundFrom(minutes map[int64]int, now time.Time, path string) {
	minute := now.Truncate(time.Minute).Unix()
	if minutes[minute] == 0 {
		// The request was reserved in an earlier minute: take the newest.
		minute = 0
		for m, n := range minutes {
			if n > 0 && m > minute {
				minute = m
			}
		}
	}
	if minutes[minute] > 0 {
		minutes[minute]--
	}
	if left := b.reserved(path); left != nil {
		*left++
	}
}

// queueIntervalS is the fast queue read's interval in effect for the one in
// Settings (0: the default). A GitHub user's login is read half as often: its
// allowance is shared with that person's other tools.
func (c pollCredential) queueIntervalS(setting int) int {
	if setting > 0 {
		return setting
	}
	if c.userLogin() {
		return 120
	}
	return 60
}

// queueFloor is GitHub's remaining count under which the fast queue read
// stops. On a GitHub user's login that is the login's reserve, where the full
// sync stops too: stops of machines need the fast read, which costs less. On a
// credential with an allowance of its own it is the floor of a sync on request
// (syncNowFloor), above that of the full sync, which goes on alone.
func (c pollCredential) queueFloor() int {
	if c.userLogin() {
		return c.rateFloor()
	}
	return max(syncNowFloor, c.rateFloor())
}

// queueLimit is the fast read's own hourly cap for the full sync's, limit. On a
// credential with an allowance of its own (an App installation has 5,000 or
// more an hour) it leaves room for the full sync above queueFloor.
func (c pollCredential) queueLimit(limit int) int {
	if c.userLogin() {
		return limit
	}
	return min(limit, queueRequestsOwn)
}

const queueRequestsOwn = 3000

// queueRoomDelay keeps the full sync out of what the fast read needs, and
// spreads the syncs that still fit evenly until GitHub's reset. The next cycle,
// about as large as the last (spent), waits for the later of two times: its
// even share of what is left above floor after the fast read at its pace, and
// when that also covers the fast read at its cap until the reset. 0 at floor or
// under: the fast read is paused then, and the full sync alone still reads the
// queue.
func queueRoomDelay(spent int, b githubBudget, queueLimit, floor int, now time.Time) time.Duration {
	if b.Remaining == nil || *b.Remaining <= floor || !b.Reset.After(now) {
		return 0
	}
	left, room, pace := b.Reset.Sub(now), float64(*b.Remaining-floor), min(b.fastPace(now), float64(queueLimit))
	spare := room - pace*left.Hours()
	if spare <= 0 {
		return left
	}
	wait := left.Hours() * float64(spent) / spare
	if short := float64(spent) + float64(queueLimit)*left.Hours() - room; short > 0 {
		if pace >= float64(queueLimit) {
			return left
		}
		wait = max(wait, short/(float64(queueLimit)-pace))
	}
	if wait >= left.Hours() {
		return left
	}
	return time.Duration(wait * float64(time.Hour))
}

// fastPace is the fast read's requests an hour over the last 10 minutes, or
// since it began when that is later.
func (b githubBudget) fastPace(now time.Time) float64 {
	const window = 10 * time.Minute
	count, first := 0, now
	for minute, n := range b.FastMinutes {
		if at := time.Unix(minute, 0); n > 0 && at.After(now.Add(-window)) {
			count += n
			first = minTime(first, at)
		}
	}
	return float64(count) / min(window, now.Sub(first)+time.Minute).Hours()
}

// fastUsed is how many requests the fast read made in the last hour.
func (b githubBudget) fastUsed(now time.Time) (used int) {
	for minute, n := range b.FastMinutes {
		if time.Unix(minute, 0).Add(budgetWindow).After(now) {
			used += n
		}
	}
	return used
}

// queuePerRead is how many counted requests one fast read may make, so that
// reads at the interval of set stay within limit an hour, less what is left for
// the scaler (scalerReserve) and, while it may stop machines, half as much again:
// with more to spare one read for a hold covers more repositories (fastSpare).
// Runs with waiting jobs are read first (queueCycle.run).
func (c pollCredential) queuePerRead(set api.Settings, limit int) int {
	reserve := scalerReserve(c, set.Scaler, limit)
	if set.Scaler.StopEnabled {
		reserve += reserve / 2
	}
	return max(8, (limit-reserve)*c.queueIntervalS(set.QueueIntervalS)/3600)
}

// fastSpare is how many requests the reads of a hold may make now so that neither
// the fast read nor a start has to wait for them: what stays of limit, the fast
// read's own cap, and of what GitHub has left above floor, if from now on each
// read, one every interval, makes perRead requests, and starts take half of what is
// reserved for the scaler.
func (b githubBudget) fastSpare(now time.Time, limit, floor, perRead int, interval time.Duration) int {
	need := func(until time.Time) int {
		return perRead*(int(until.Sub(now)/interval)+1) + limit/scalerAskPart/2
	}
	// A request counts for budgetWindow from its minute on. So the cap is nearest
	// right before the requests of a minute expire, those of now or older ones.
	spare, used := limit-need(now.Truncate(time.Minute).Add(budgetWindow)), 0
	for _, minute := range slices.Backward(slices.Sorted(maps.Keys(b.FastMinutes))) {
		until := time.Unix(minute, 0).Add(budgetWindow)
		if !until.After(now) {
			break
		}
		used += b.FastMinutes[minute]
		spare = min(spare, limit-used-need(until))
	}
	if b.Remaining != nil && b.Reset.After(now) {
		spare = min(spare, *b.Remaining-floor-need(b.Reset))
	}
	return spare
}

// fastPause is a pause of the fast queue read: GitHub asked to wait, its
// remaining count is at floor or under, or the fast read's own cap, limit
// requests an hour, is used up.
func (b *githubBudget) fastPause(now time.Time, limit, floor int) *githubPause {
	if pause := b.limitPause(now, floor); pause != nil {
		return pause
	}
	count, oldest := 0, int64(0)
	for minute, n := range b.FastMinutes {
		if !time.Unix(minute, 0).Add(budgetWindow).After(now) {
			delete(b.FastMinutes, minute)
			continue
		}
		if count += n; n > 0 && (oldest == 0 || minute < oldest) {
			oldest = minute
		}
	}
	if count < limit {
		return nil
	}
	return &githubPause{time.Unix(oldest, 0).UTC().Add(budgetWindow), "request budget of the queue read reached", api.GitHubPauseBudget}
}

// spareKey has the spareCheck of a request in its context.
type spareKey struct{}

// spareCheck is why a request is not made at now although b has room for it: others
// come first (fastSpare).
type spareCheck func(b githubBudget, now time.Time) error

// configureFastBudget is configureGitHubBudget for the fast queue read: its
// requests are counted in FastMinutes against limit, GitHub's answers update
// the same readings, and it stops at floor (queueFloor). A request with a
// spareCheck is checked under the lock that it is counted under: of several at
// once each sees the ones before it.
func (s *Server) configureFastBudget(client *github.Client, key string, limit func(context.Context) (int, error), floor int, onRequest func(int)) {
	client.ETags, client.ETagKey = s.jobs.etags, key
	client.BeforeRequest = func(ctx context.Context, path string) error {
		hourly, err := limit(ctx)
		if err != nil {
			return err
		}
		var pause *githubPause
		err = s.editGitHubBudget(ctx, key, func(b *githubBudget) error {
			now := s.Now().UTC()
			if spare, ok := ctx.Value(spareKey{}).(spareCheck); ok {
				if err := spare(*b, now); err != nil {
					return err
				}
			}
			if pause = b.fastPause(now, hourly, floor); pause == nil {
				pause = b.familyPause(now, path)
			}
			if pause != nil {
				return nil
			}
			if b.FastMinutes == nil {
				b.FastMinutes = make(map[int64]int)
			}
			b.FastMinutes[now.Truncate(time.Minute).Unix()]++
			if left := b.reserved(path); left != nil {
				*left--
			}
			return nil
		})
		if err != nil {
			return err
		}
		if pause != nil {
			return pause
		}
		onRequest(1)
		return nil
	}
	client.AfterResponse = func(ctx context.Context, rate github.Rate, failure *github.HTTPError) error {
		return s.editGitHubBudget(ctx, key, func(b *githubBudget) error {
			now := s.Now().UTC()
			if rate.NotModified {
				b.refundFrom(b.FastMinutes, now, rate.Path)
				rate.NotModified = false
				onRequest(-1)
			}
			b.observe(now, rate, failure)
			return nil
		})
	}
}

// limitPause is a pause GitHub asked for: Retry-After, a secondary-limit
// backoff, or the primary limit down to floor until its reset.
func (b *rateReading) limitPause(now time.Time, floor int) *githubPause {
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

// requestsUsed is what b counts of its credential's caps; limit is the hourlyLimit.
func (b *githubBudget) requestsUsed(now time.Time, cred pollCredential, limit int) *api.GitHubRequests {
	return &api.GitHubRequests{Sync: b.used(now), SyncCap: limit, Queue: b.fastUsed(now), QueueCap: cred.queueLimit(limit)}
}

// pause is a pause of the poller: GitHub's (limitPause, at the
// credential's rateFloor) or that of its own cap, limit requests an hour.
func (b *githubBudget) pause(now time.Time, limit, floor int) *githubPause {
	if pause := b.limitPause(now, floor); pause != nil {
		return pause
	}
	// A pause starts at the cap and ends once enough buckets expired to leave
	// resumeHeadroom free. Its end is worked out again on every check, so a
	// changed cap moves or ends a saved pause too.
	count := b.used(now)
	need := count - limit + resumeHeadroom(limit)
	if count < limit && (need <= 0 || !b.PausedUntil.After(now)) {
		b.PausedUntil = time.Time{}
		return nil
	}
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

// pauseCheckEvery bounds one sleep in a pause. Waking sends nothing while the
// pause holds; it only notices a server clock that has been put right.
const pauseCheckEvery = 5 * time.Minute

// wake is how long the poller sleeps before it looks at the pause again: at
// its end at the latest, unless Settings wakes it.
func (p *githubPause) wake(now time.Time) time.Duration {
	return min(pauseCheckEvery, max(time.Second, p.at.Sub(now)))
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// retryReserve makes the one real request a manual retry may make during a
// reserve pause (to a watched repo, else GET /user: the same counter), and
// returns the pause pauseOf finds then, if any.
// The rate headers of its answer replace the stored count and reset; without
// them the pause stays as it was. It counts like any request and still waits
// for GitHub's backoff and the poller's own cap. GET /rate_limit is never
// asked: its count and reset can differ from the headers the token really gets.
func (s *Server) retryReserve(ctx context.Context, cred pollCredential, repos []string, limit int, pauseOf func(*githubBudget) *githubPause) (*githubPause, githubBudget, error) {
	client, err := s.newGitHubClient(cred, nil)
	if err != nil {
		return nil, githubBudget{}, err
	}
	client.BeforeRequest = func(ctx context.Context, path string) error {
		var held *githubPause
		err := s.editGitHubBudget(ctx, cred.BudgetKey, func(b *githubBudget) error {
			now := s.Now().UTC()
			other := *b
			other.Remaining = nil // every pause but the reserve
			if held = other.pause(now, limit, 0); held == nil {
				b.spend(now, path)
			}
			return nil
		})
		if err == nil && held != nil {
			return held
		}
		return err
	}
	client.AfterResponse = func(ctx context.Context, rate github.Rate, failure *github.HTTPError) error {
		return s.editGitHubBudget(ctx, cred.BudgetKey, func(b *githubBudget) error {
			now := s.Now().UTC()
			if rate.Remaining != nil && rate.Reset.After(now) && b.answered(now, rate) == nil {
				b.Remaining, b.Reset, b.HeaderReset = nil, time.Time{}, false
			}
			b.observe(now, rate, failure)
			return nil
		})
	}
	// Whatever the answer, the budget now says whether the pause goes on.
	if len(repos) > 0 {
		_, _ = client.Repo(ctx, repos[0])
	} else {
		_, _ = client.User(ctx)
	}
	if ctx.Err() != nil {
		return nil, githubBudget{}, ctx.Err()
	}
	var pause *githubPause
	var budget githubBudget
	err = s.editGitHubBudget(ctx, cred.BudgetKey, func(b *githubBudget) error {
		pause, budget = pauseOf(b), *b
		return nil
	})
	return pause, budget, err
}
