package server

// The operator's own GitHub App as the polling credential (SPEC.md §4.1.1).
// The server never holds the App's private key: a command or a URL named in
// server.json gives it installation tokens that last an hour. A token lives in
// this process's memory only. Nothing here logs or returns the token, the
// command, the URL or anything they answered: a failure is a fixed code.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/platform"
	"github.com/agent-grid/agentsmith/internal/store"
)

const (
	// tokenRenewBefore is how long before its expiry a token is renewed.
	tokenRenewBefore = 5 * time.Minute
	// tokenSourceTimeout bounds one call of the command or the URL.
	tokenSourceTimeout = 30 * time.Second
	// maxTokenAnswer bounds what is read of its answer.
	maxTokenAnswer = 64 << 10
	// maxAppTokenLen bounds the token itself: one that holds a JWT is longer
	// than a pasted token (maxGitHubTokenLen).
	maxAppTokenLen = 4096
	// minAppTokenLen: "ghs_" alone is no token, and internal/redact knows one
	// by at least this length.
	minAppTokenLen = 12
	// tokenMinLife is the least a new token must still have to live.
	tokenMinLife = time.Minute
	// tokenMaxLife is the longest a token is taken to live, whatever its
	// expires_at says: GitHub gives an hour, and a signer with a bug or a clock
	// far off must not put the renewal off for good.
	tokenMaxLife = time.Hour + time.Minute
	// tokenRetryMax bounds the wait between attempts while renewing fails:
	// 1, 2, 4, 8, then 15 minutes.
	tokenRetryMax = 15 * time.Minute
	// maxTokenCredential bounds the credential for the URL.
	maxTokenCredential = 4096
)

// tokenSourceConfig is what server.json names: a command or a URL, or neither.
type tokenSourceConfig struct {
	Command []string // argv, run without a shell
	URL     string
}

func (c Config) tokenSource() tokenSourceConfig {
	return tokenSourceConfig{Command: c.GitHubTokenCommand, URL: c.GitHubTokenURL}
}

func (c tokenSourceConfig) configured() bool { return len(c.Command) > 0 || c.URL != "" }

func (c tokenSourceConfig) equal(o tokenSourceConfig) bool {
	return c.URL == o.URL && slices.Equal(c.Command, o.Command)
}

// tokenURLCredential is the stored credential, in one record with the only URL
// it may be sent to.
type tokenURLCredential struct {
	URL        string `json:"url"`
	Credential string `json:"credential"`
}

// urlCredential is the credential the store has for address, "" when it has
// none or one for another URL.
func urlCredential(ctx context.Context, st *store.Store, address string) (string, error) {
	raw, found, err := st.GetSecret(ctx, store.SecretGitHubTokenURL)
	if err != nil || !found {
		return "", err
	}
	var c tokenURLCredential
	if json.Unmarshal([]byte(raw), &c) != nil || c.URL != address {
		return "", nil
	}
	return c.Credential, nil
}

func (c tokenSourceConfig) kind() string {
	if c.URL != "" {
		return api.TokenSourceURL
	}
	return api.TokenSourceCommand
}

// budgetKey is the source's own request budget row. It names the source, not
// the token, so the count goes on through renewals.
func (c tokenSourceConfig) budgetKey() string {
	hash := sha256.Sum256([]byte(c.kind() + "\x00" + c.URL + strings.Join(c.Command, "\x00")))
	return budgetKeyPrefix + "app/" + hex.EncodeToString(hash[:16])
}

// validate checks the source in server.json. Errors never repeat the URL or an
// argument: either may hold something private.
func (c tokenSourceConfig) validate() error {
	if len(c.Command) > 0 && c.URL != "" {
		return errors.New("github_token_command and github_token_url cannot both be set")
	}
	if len(c.Command) > 0 {
		if !filepath.IsAbs(c.Command[0]) {
			return errors.New("github_token_command must start with the absolute path of a program (it runs without a shell and without PATH)")
		}
		for _, a := range c.Command {
			if strings.ContainsRune(a, 0) {
				return errors.New("github_token_command has an argument with a NUL character")
			}
		}
		return nil
	}
	if c.URL == "" {
		return nil
	}
	u, err := url.Parse(c.URL)
	switch {
	case err != nil || u.Hostname() == "":
		return errors.New("github_token_url is not a URL")
	case u.User != nil:
		return errors.New("github_token_url must not contain a user or password; the credential is stored with `agentsmith server github token-source set --url`")
	case u.Scheme == "https", u.Scheme == "http" && isLoopbackHost(u.Hostname()):
		return nil
	}
	return errors.New("github_token_url must be https:// (http:// only to this machine)")
}

// tokenSourceError is why no token could be had: an api.TokenErr* code.
type tokenSourceError struct{ code string }

func (e *tokenSourceError) Error() string {
	return "GitHub App token could not be renewed: " + tokenErrWords(e.code)
}

func tokenErrWords(code string) string {
	switch code {
	case api.TokenErrFailed:
		return "the token source answered with an error"
	case api.TokenErrTimeout:
		return "the token source did not answer in time"
	case api.TokenErrUnreachable:
		return "the token URL could not be reached"
	case api.TokenErrAnswer:
		return "the token source's answer is not in the expected form"
	case api.TokenErrExpired:
		return "the token source gave a token that has expired"
	case api.TokenErrRefused:
		return "GitHub did not accept the token"
	case api.TokenErrCredential:
		return "no credential is stored for the token URL"
	case api.TokenErrNotInstalled:
		return "the GitHub App is not installed on any watched repository"
	case api.TokenErrRestart:
		return "the token source was changed; the server must be restarted to use it"
	}
	return "unknown reason"
}

// errAppTokenDown: the App token cannot be used and there is no login to fall
// back to, or it stopped working during a cycle.
var errAppTokenDown = errors.New("GitHub App token could not be renewed")

// installationToken is one token of the App.
type installationToken struct {
	token     string
	expiresAt time.Time
}

// fetchToken asks the source for a token. credential is sent to a URL.
// stderr, when set, gets what the command writes there (the CLI's check only;
// the server discards it, since it may hold anything).
func (c tokenSourceConfig) fetchToken(ctx context.Context, credential string, stderr io.Writer, now func() time.Time) (installationToken, error) {
	ctx, cancel := context.WithTimeout(ctx, tokenSourceTimeout)
	defer cancel()
	var raw []byte
	var err error
	if c.URL != "" {
		raw, err = fetchTokenURL(ctx, c.URL, credential)
	} else {
		raw, err = runTokenCommand(ctx, c.Command, stderr)
	}
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			err = &tokenSourceError{api.TokenErrTimeout}
		}
		return installationToken{}, err
	}
	return parseTokenAnswer(raw, now())
}

// parseTokenAnswer reads {"token": "ghs_...", "expires_at": "<RFC 3339>"}, also
// what GitHub itself answers when a token is made. Only an installation token
// (ghs_) is taken: any other acts as a GitHub user, whose limit is that
// person's and needs the user rules.
func parseTokenAnswer(raw []byte, now time.Time) (installationToken, error) {
	var body struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	bad := &tokenSourceError{api.TokenErrAnswer}
	if len(raw) > maxTokenAnswer || json.Unmarshal(raw, &body) != nil {
		return installationToken{}, bad
	}
	if !strings.HasPrefix(body.Token, "ghs_") || len(body.Token) < minAppTokenLen || len(body.Token) > maxAppTokenLen || body.ExpiresAt.IsZero() ||
		strings.ContainsFunc(body.Token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return installationToken{}, bad
	}
	if !body.ExpiresAt.After(now.Add(tokenMinLife)) {
		return installationToken{}, &tokenSourceError{api.TokenErrExpired}
	}
	expires := body.ExpiresAt.UTC()
	if most := now.Add(tokenMaxLife).UTC(); expires.After(most) {
		expires = most
	}
	return installationToken{token: body.Token, expiresAt: expires}, nil
}

// cappedBuffer fails the write that would pass max and calls full.
// The buffer is not embedded: io.Copy would use its ReadFrom, past the cap.
type cappedBuffer struct {
	buf  bytes.Buffer
	max  int
	full func()
	over bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.max {
		b.over = true
		b.full()
		return 0, errors.New("answer too long")
	}
	return b.buf.Write(p)
}

// killGroup kills cmd and everything in its process group, but only while cmd
// itself has not been waited for: until then its PID, which is the group's too,
// cannot be another process's. Afterwards it answers os.ErrProcessDone.
func killGroup(cmd *exec.Cmd) error {
	if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
		return err
	}
	return platform.SignalGroup(cmd.Process.Pid, syscall.SIGKILL)
}

// runTokenCommand runs argv for its stdout. Past the time limit or the cap it
// is killed with its process group. What a command that ended by itself leaves
// running stays: its PID may be another process's by then, and macOS has no
// reliable way to see it end without giving the PID back (Go issue 19314).
func runTokenCommand(ctx context.Context, argv []string, stderr io.Writer) ([]byte, error) {
	ctx, kill := context.WithCancel(ctx)
	defer kill()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	// Killed here and not only through ctx: once Write has failed the pipe
	// closes, and a command that dies of that would leave its children.
	out := &cappedBuffer{max: maxTokenAnswer, full: func() { _ = killGroup(cmd); kill() }}
	cmd.Stdout, cmd.Stderr, cmd.Env = out, stderr, platform.MinimalEnv()
	// Its own process group, so that whatever it started ends with it.
	if err := platform.NewProcessGroup(cmd); err != nil {
		return nil, &tokenSourceError{api.TokenErrFailed}
	}
	cmd.Cancel = func() error { return killGroup(cmd) }
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	switch {
	case out.over:
		return nil, &tokenSourceError{api.TokenErrAnswer}
	case err != nil:
		return nil, &tokenSourceError{api.TokenErrFailed}
	}
	return out.buf.Bytes(), nil
}

// tokenURLClient follows no redirect: the credential goes to the configured
// address and nowhere else.
var tokenURLClient = &http.Client{
	Timeout:       tokenSourceTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func fetchTokenURL(ctx context.Context, address, credential string) ([]byte, error) {
	if credential == "" {
		return nil, &tokenSourceError{api.TokenErrCredential}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, &tokenSourceError{api.TokenErrFailed}
	}
	req.Header.Set("Authorization", "Bearer "+credential)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-store")
	req.Header.Set("User-Agent", "agentsmith/"+api.Version)
	resp, err := tokenURLClient.Do(req)
	if err != nil {
		// The error holds the address: only its kind goes on.
		var ne interface{ Timeout() bool }
		if errors.As(err, &ne) && ne.Timeout() {
			return nil, &tokenSourceError{api.TokenErrTimeout}
		}
		return nil, &tokenSourceError{api.TokenErrUnreachable}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &tokenSourceError{api.TokenErrFailed}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenAnswer+1))
	if err != nil {
		return nil, &tokenSourceError{api.TokenErrUnreachable}
	}
	return raw, nil
}

// tokenSource holds the current token and how renewing goes.
type tokenSource struct {
	cfg tokenSourceConfig
	key string // budget key

	renewMu sync.Mutex // one renewal at a time

	mu       sync.Mutex
	cur      installationToken
	version  int64
	obtained time.Time
	renewAt  time.Time
	// While renewing fails: the code, since when, how often in a row and when
	// to try again.
	failure  string
	since    time.Time
	failures int
	nextTry  time.Time // zero: at once
	// again: a manual retry was asked for since the last attempt began, which
	// may have begun before the operator put things right.
	again bool
	// repos is the watch list the App's access was last checked for.
	repos string
}

// newTokenSource is nil unless a source is configured and this server polls.
func newTokenSource(cfg Config) *tokenSource {
	c := cfg.tokenSource()
	if !c.configured() || cfg.Demo || cfg.Dev {
		return nil
	}
	return &tokenSource{cfg: c, key: c.budgetKey()}
}

// usableNow is usable for a caller that does not hold mu.
func (t *tokenSource) usableNow(now time.Time) bool {
	_, _, ok := t.current(now)
	return ok
}

// current is the token to use at now, if there is one.
func (t *tokenSource) current(now time.Time) (token string, version int64, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cur.token, t.version, t.usable(now)
}

func (t *tokenSource) usable(now time.Time) bool {
	return t.cur.token != "" && now.Before(t.cur.expiresAt)
}

// next is when to ask the source again.
func (t *tokenSource) next() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.failure != "" {
		return t.nextTry
	}
	return t.renewAt
}

// due says whether to ask the source now for a token to read repos with.
func (t *tokenSource) due(now time.Time, repos string) bool {
	if !now.Before(t.next()) {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.failure == api.TokenErrNotInstalled && repos != t.repos // another watch list
}

// view is the state for the API. fallback is the login that polls meanwhile.
func (t *tokenSource) view(now time.Time, fallback string) *api.GitHubTokenSource {
	t.mu.Lock()
	defer t.mu.Unlock()
	at := func(v time.Time) *time.Time { v = v.UTC(); return &v }
	out := &api.GitHubTokenSource{Kind: t.cfg.kind(), InUse: t.usable(now), Fallback: fallback}
	if out.InUse {
		out.ExpiresAt, out.RenewsAt = at(t.cur.expiresAt), at(t.renewAt)
	}
	if t.failure != "" {
		out.Error, out.FailingSince = t.failure, at(t.since)
		if t.failure != api.TokenErrRestart && !t.nextTry.IsZero() {
			out.NextAttemptAt = at(t.nextTry)
		}
	}
	return out
}

func (t *tokenSource) succeeded(now time.Time, tok installationToken) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cur, t.obtained = tok, now
	t.version++
	// A token with little left (a source that caches them) is renewed halfway,
	// not at once again.
	left := tok.expiresAt.Sub(now)
	t.renewAt = tok.expiresAt.Add(-min(tokenRenewBefore, left/2))
	t.failure, t.failures, t.since, t.nextTry = "", 0, time.Time{}, time.Time{}
}

func (t *tokenSource) failed(now time.Time, code string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.failLocked(now, code)
}

// failLocked is failed for a caller that holds mu.
func (t *tokenSource) failLocked(now time.Time, code string) {
	if t.failure == "" {
		t.since = now
	}
	t.failure = code
	t.nextTry = now.Add(min(tokenRetryMax, time.Minute<<min(t.failures, 4)))
	if t.again {
		t.nextTry = time.Time{}
	}
	t.failures++
}

// setChanged records whether server.json names another source than this one,
// which is then not asked: it is no longer the operator's choice.
func (t *tokenSource) setChanged(now time.Time, changed bool) (first bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !changed {
		if t.failure == api.TokenErrRestart { // changed back
			t.failure, t.since, t.nextTry = "", time.Time{}, time.Time{}
		}
		return false
	}
	if first = t.failure != api.TokenErrRestart; first {
		t.failure, t.since, t.failures = api.TokenErrRestart, now, 0
	}
	t.nextTry, t.again = now.Add(time.Minute), false // to look again
	return first
}

// unchecked is the token in use when its access to repos was not checked yet.
func (t *tokenSource) unchecked(now time.Time, repos string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cur.token, t.usable(now) && repos != "" && repos != t.repos
}

func (t *tokenSource) checked(repos string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.repos = repos
}

// notInstalled puts the token in use away: it reads none of the watched
// repositories, and the login may.
func (t *tokenSource) notInstalled(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cur, t.failures = installationToken{}, 0
	t.failLocked(now, api.TokenErrNotInstalled)
}

// drop forgets the token of version, which GitHub refused, and makes a new one
// due. fresh: it was fetched within the last minute, so another one from the
// same source is no better.
func (t *tokenSource) drop(version int64, now time.Time) (dropped, fresh bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.version != version || t.cur.token == "" {
		return false, false
	}
	t.cur, t.renewAt = installationToken{}, now
	if fresh = now.Sub(t.obtained) < time.Minute; fresh {
		t.failLocked(now, api.TokenErrRefused)
	}
	return true, fresh
}

// retryNow lets the next cycle try again at once (a manual retry).
func (t *tokenSource) retryNow() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.nextTry, t.again = time.Time{}, true
}

// begin starts an attempt, which serves the retries asked for so far.
func (t *tokenSource) begin() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.again = false
}

// renewAppToken asks the source for a token when one is due. moved: polling
// goes to the App token now, or away from it. A caller that is not a poll cycle
// wakes the poller then. A cycle does not: it goes on with what is there, and
// taking a wake of its own back could take a manual retry's.
func (s *Server) renewAppToken(ctx context.Context) (moved bool) {
	t := s.tokens
	if t == nil {
		return false
	}
	t.renewMu.Lock()
	defer t.renewMu.Unlock()
	now := s.Now().UTC()
	changed := s.tokenSourceChanged()
	if t.setChanged(now, changed) {
		s.Log.Warn("GitHub App token source changed in server.json: restart the server to use it")
	}
	if changed {
		return false
	}
	repos, err := s.watchedRepos(ctx)
	if err != nil {
		return false
	}
	watched := strings.Join(repos, "\n")
	_, _, before := t.current(now)
	if token, ok := t.unchecked(now, watched); ok {
		// The watch list changed, or every repository answered 404.
		covered := s.appCovers(ctx, token, repos)
		if ctx.Err() != nil {
			return false
		}
		t.checked(watched)
		if !covered {
			t.notInstalled(now)
			s.Log.Warn("GitHub App token not used", "reason", api.TokenErrNotInstalled)
			return true
		}
	}
	if !t.due(now, watched) {
		return false
	}
	t.begin()
	tok, err := s.fetchAppToken(ctx, repos)
	if ctx.Err() != nil {
		return false // shutting down
	}
	now = s.Now().UTC()
	code := ""
	if err != nil {
		code = api.TokenErrFailed
		var te *tokenSourceError
		if errors.As(err, &te) {
			code = te.code
		}
	}
	if err == nil || code == api.TokenErrNotInstalled {
		t.checked(watched) // GitHub was asked about this watch list
	}
	if err != nil {
		t.failed(now, code)
		s.Log.Warn("GitHub App token could not be renewed", "reason", code)
	} else {
		t.succeeded(now, tok)
		s.Log.Info("GitHub App token renewed", "expires_at", tok.expiresAt.Format(time.RFC3339))
	}
	_, _, after := t.current(now)
	return after != before
}

// tokenSourceChanged says whether server.json names another source than the one
// this server started with. One that cannot be read says nothing.
func (s *Server) tokenSourceChanged() bool {
	cfg, err := loadConfig(s.Cfg.DataDir)
	return err == nil && !cfg.tokenSource().equal(s.tokens.cfg)
}

func (s *Server) watchedRepos(ctx context.Context) ([]string, error) {
	settings, err := s.Store.Settings(ctx)
	return store.CanonicalJobRepos(settings.WatchedRepos), err
}

// appTokenClient is a client for one token of the App, counted in its budget.
func (s *Server) appTokenClient(token string) (*github.Client, error) {
	client, err := github.New(s.jobs.githubBase, token, api.Version)
	if err == nil {
		// With the App's own cap and floor: with less than a login's reserve
		// left the App still polls, so its tokens are still checked.
		cred := pollCredential{Source: api.SourceAppToken}
		s.configureGitHubBudget(client, s.tokens.key, func(ctx context.Context) (int, error) { return s.hourlyLimit(ctx, cred) }, cred.rateFloor(), nil)
	}
	return client, err
}

// appCovers says whether token reads at least one of repos; it stops at the
// first. Only a 404 for each says no.
func (s *Server) appCovers(ctx context.Context, token string, repos []string) bool {
	client, err := s.appTokenClient(token)
	if err != nil {
		return true
	}
	for _, repo := range repos {
		if in, err := repoReadable(ctx, client, repo); in || err != nil {
			return true
		}
	}
	return len(repos) == 0
}

// repoReadable: GitHub answers 404 for a repository the token has no access to.
func repoReadable(ctx context.Context, client *github.Client, repo string) (bool, error) {
	_, err := client.Repo(ctx, repo)
	var he *github.HTTPError
	if errors.As(err, &he) && he.Status == http.StatusNotFound {
		return false, nil
	}
	return err == nil, err
}

// fetchAppToken gets a token and has GitHub accept it, so that a token that
// does not work, or reads none of repos, never takes over from the login. When
// GitHub cannot be asked (it is down, or limits us), the token is taken as it is.
func (s *Server) fetchAppToken(ctx context.Context, repos []string) (installationToken, error) {
	t := s.tokens
	credential := ""
	if t.cfg.URL != "" {
		var err error
		if credential, err = urlCredential(ctx, s.Store, t.cfg.URL); err != nil {
			s.Log.Warn("could not read the credential for the token URL from the database")
			return installationToken{}, &tokenSourceError{api.TokenErrFailed}
		}
	}
	tok, err := t.cfg.fetchToken(ctx, credential, nil, s.Now)
	if err != nil {
		return tok, err
	}
	client, err := s.appTokenClient(tok.token)
	if err != nil {
		return tok, nil
	}
	var he *github.HTTPError
	if _, err := client.CheckInstallation(ctx); errors.As(err, &he) {
		_, throttled := he.RetryAt(s.Now())
		if !throttled && (he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden) {
			return installationToken{}, &tokenSourceError{api.TokenErrRefused}
		}
	}
	if !s.appCovers(ctx, tok.token, repos) {
		return installationToken{}, &tokenSourceError{api.TokenErrNotInstalled}
	}
	return tok, nil
}

// tokenLoop keeps the token renewed, also while the poller waits.
func (s *Server) tokenLoop(ctx context.Context) {
	for ctx.Err() == nil {
		if s.renewAppToken(ctx) {
			s.onSettingsChanged(ctx)
		}
		// Looks again at least once a minute, so a corrected clock and a
		// changed server.json count.
		timer := time.NewTimer(min(time.Minute, max(time.Second, s.tokens.next().Sub(s.Now()))))
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
	}
}

// appTokenAuth is the github.Auth for the App token.
type appTokenAuth struct{ s *Server }

func (a appTokenAuth) Token(ctx context.Context) (string, any, error) {
	token, version, ok := a.s.tokens.current(a.s.Now())
	if !ok {
		// A request sent beside this one may have been refused, and be renewing
		// it: renewAppToken waits for that.
		a.s.renewAppToken(ctx)
		token, version, ok = a.s.tokens.current(a.s.Now())
	}
	if !ok {
		return "", nil, errAppTokenDown
	}
	return token, version, nil
}

// Unauthorized: GitHub refused the token. A new one is fetched once; when that
// fails, or a token just fetched is refused, the login takes over.
func (a appTokenAuth) Unauthorized(ctx context.Context, v any) error {
	used, ok := v.(int64)
	if !ok {
		return errAppTokenDown
	}
	t := a.s.tokens
	now := a.s.Now().UTC()
	switch dropped, fresh := t.drop(used, now); {
	case dropped && fresh:
		a.s.Log.Warn("GitHub App token could not be renewed", "reason", api.TokenErrRefused)
	case dropped, !t.usableNow(now):
		// Not dropped here: a request sent beside this one was refused first and
		// is renewing it. renewAppToken waits for that, and does no second one.
		a.s.renewAppToken(ctx)
	}
	if _, _, ok := t.current(a.s.Now()); !ok {
		a.s.onSettingsChanged(ctx) // the next cycle, with the login, comes at once
		return errAppTokenDown
	}
	return nil
}
