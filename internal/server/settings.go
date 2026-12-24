package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runnername"
	"github.com/agent-grid/agentsmith/internal/store"
)

var repoRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

const (
	maxWatchedRepos   = 50
	maxGitHubTokenLen = 512
)

// inputError is a validation failure that maps to 400.
type inputError struct{ msg string }

func (e *inputError) Error() string { return e.msg }

func inputErrorf(format string, args ...any) error { return &inputError{fmt.Sprintf(format, args...)} }

// writeInputOrInternal writes 400 for an inputError, else 500.
func (s *Server) writeInputOrInternal(w http.ResponseWriter, r *http.Request, err error) {
	var ie *inputError
	if errors.As(err, &ie) {
		badRequest(w, "%s", ie.msg)
		return
	}
	s.internalError(w, r, err)
}

// validRepo checks "owner/repo" and refuses dot-only segments.
func validRepo(repo string) bool {
	if !repoRE.MatchString(repo) {
		return false
	}
	for _, part := range strings.Split(repo, "/") {
		if strings.Trim(part, ".") == "" {
			return false
		}
	}
	return true
}

// normalizeSettings validates the editable fields and returns the cleaned
// value (repos trimmed and de-duplicated).
func normalizeSettings(in api.Settings) (api.Settings, error) {
	var repos []string
	for _, r := range in.WatchedRepos {
		r = strings.ToLower(strings.TrimSpace(r)) // GitHub names are case-insensitive
		if !validRepo(r) {
			return in, inputErrorf("watched repo %q is not owner/repo", r)
		}
		if !slices.Contains(repos, r) {
			repos = append(repos, r)
		}
	}
	if len(repos) > maxWatchedRepos {
		return in, inputErrorf("at most %d watched repos", maxWatchedRepos)
	}
	if repos == nil {
		repos = []string{}
	}
	in.WatchedRepos = repos
	if err := checkSyncLimits(in.PollIntervalS, in.GitHubRequestsPerHour, in.GitHubAppRequestsPerHour); err != nil {
		return in, err
	}
	if in.BackfillHours < 1 || in.BackfillHours > 168 {
		return in, inputErrorf("backfill_hours must be 1–168")
	}
	if in.MergesPerDayTarget < 0 || math.IsNaN(in.MergesPerDayTarget) || math.IsInf(in.MergesPerDayTarget, 0) {
		return in, inputErrorf("merges_per_day_target must be ≥ 0")
	}
	return in, nil
}

// checkSyncLimits validates the sync interval and the hourly request caps (0 =
// the default).
func checkSyncLimits(pollIntervalS, requestsPerHour, appRequestsPerHour int) error {
	if pollIntervalS < 30 || pollIntervalS > 3600 {
		return inputErrorf("poll_interval_s must be 30–3600")
	}
	if requestsPerHour != 0 && (requestsPerHour < 60 || requestsPerHour > 5000) {
		return inputErrorf("github_requests_per_hour must be 60–5000, or 0 for the default")
	}
	// GitHub gives an installation up to 15,000 an hour.
	if appRequestsPerHour != 0 && (appRequestsPerHour < 60 || appRequestsPerHour > 15000) {
		return inputErrorf("github_app_requests_per_hour must be 60–15000, or 0 for the default")
	}
	return nil
}

// syncLimits is what the poller works with for the settings st.
func (s *Server) syncLimits(ctx context.Context, st api.Settings) (*api.GitHubSyncLimits, error) {
	cred, err := s.pollingCredential(ctx)
	if err != nil {
		return nil, err
	}
	limit, err := s.hourlyLimit(ctx, cred)
	if err != nil {
		return nil, err
	}
	login, err := s.loginCredential(ctx)
	if err != nil {
		return nil, err
	}
	out := &api.GitHubSyncLimits{
		UserLogin: cred.userLogin(), PollIntervalS: cred.pollIntervalS(st.PollIntervalS), MinPollIntervalS: cred.pollIntervalS(0),
		QueueIntervalS: cred.queueIntervalS(st.QueueIntervalS), DefaultQueueIntervalS: cred.queueIntervalS(0),
		RequestsPerHour: limit, DefaultRequestsPerHour: login.defaultHourlyLimit(),
	}
	if s.tokens != nil {
		app := pollCredential{Source: api.SourceAppToken}
		out.AppRequestsPerHour, out.DefaultAppRequestsPerHour = app.hourlyLimit(st.GitHubAppRequestsPerHour), app.defaultHourlyLimit()
	}
	return out, nil
}

func (s *Server) settings(ctx context.Context) (api.Settings, error) {
	st, err := s.Store.Settings(ctx)
	st.PublicURL = s.Cfg.PublicURL
	if err != nil {
		return st, err
	}
	conn, err := s.githubConnection(ctx)
	st.GitHubApp = &conn
	if err != nil {
		return st, err
	}
	if st.GitHubTokenSource, err = s.tokenSourceView(ctx); err != nil {
		return st, err
	}
	st.GitHubSync, err = s.syncLimits(ctx, st)
	return st, err
}

// handleSettingsGet: GET /api/ui/settings.
func (s *Server) handleSettingsGet(w http.ResponseWriter, r *http.Request) {
	st, err := s.settings(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// handleSettingsPatch: PATCH /api/ui/settings. Changes only the fields
// present (SettingsPatch); 400 when none is.
func (s *Server) handleSettingsPatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		api.SettingsPatch
		Burst  json.RawMessage `json:"burst"` // which of its fields were sent matters
		Scaler json.RawMessage `json:"scaler"`
	}
	if !readObject(w, r, &body, maxSettingsBody) {
		return
	}
	in := body.SettingsPatch
	if jsonSent(body.Scaler) {
		in.Scaler = nil // decoded from the raw body
		in.Password = ""
		if jsonSent(body.Burst) || !reflect.DeepEqual(in, api.SettingsPatch{}) {
			badRequest(w, "send scaler in a request of its own")
			return
		}
		s.patchScaler(w, r, body.Scaler, body.Password)
		return
	}
	change, err := parseBurstChange(body.Burst, in)
	if err != nil {
		badRequest(w, "invalid JSON body")
		return
	}
	if in.MergesPerDayTarget == nil && in.Watch == nil && in.ProviderRules == nil &&
		in.PollIntervalS == nil && in.QueueIntervalS == nil && in.GitHubRequestsPerHour == nil && in.GitHubAppRequestsPerHour == nil && in.VMPrices == nil && in.VMLimit == nil && change == nil {
		badRequest(w, "nothing to change: send poll_interval_s, queue_interval_s, github_requests_per_hour, github_app_requests_per_hour, merges_per_day_target, watch, provider_rules, vm_prices, vm_limit, burst or scaler")
		return
	}
	ctx := r.Context()
	if change != nil && in.Watch != nil {
		// Each can still be refused when it is written, after the other was.
		badRequest(w, "send watch and burst in two requests")
		return
	}
	if change != nil && in.VMLimit != nil {
		badRequest(w, "send vm_limit and burst in two requests")
		return
	}
	if change != nil && change.set.Mode == api.BurstOn && s.Cfg.Demo {
		writeError(w, http.StatusForbidden, "forbidden", "On-demand VMs can't be turned on in demo mode.")
		return
	}
	// Validate everything before writing anything: the target's value
	// first, then the watch change (validated and written in one step), and
	// the target is written last, so a 400 leaves both unchanged.
	if t := in.MergesPerDayTarget; t != nil && (*t < 0 || math.IsNaN(*t) || math.IsInf(*t, 0)) {
		badRequest(w, "merges_per_day_target must be ≥ 0")
		return
	}
	interval, hourly, appHourly := 60, 0, 0 // valid stand-ins for a field not sent
	if in.PollIntervalS != nil {
		interval = *in.PollIntervalS
	}
	if in.GitHubRequestsPerHour != nil {
		hourly = *in.GitHubRequestsPerHour
	}
	if in.GitHubAppRequestsPerHour != nil {
		appHourly = *in.GitHubAppRequestsPerHour
	}
	if err := checkSyncLimits(interval, hourly, appHourly); err != nil {
		s.writeInputOrInternal(w, r, err)
		return
	}
	if q := in.QueueIntervalS; q != nil && *q != 0 && (*q < 30 || *q > 3600) {
		badRequest(w, "queue_interval_s must be 30–3600, or 0 for the default")
		return
	}
	var rules []api.ProviderRule
	if in.ProviderRules != nil {
		var err error
		if rules, err = cleanProviderRules(*in.ProviderRules); err != nil {
			s.writeInputOrInternal(w, r, err)
			return
		}
	}
	costs, err := cleanCostSettings(in)
	if err != nil {
		s.writeInputOrInternal(w, r, err)
		return
	}
	// So can the limit, without the password it may need.
	if in.VMLimit != nil && !s.patchVMLimit(w, r, *in.VMLimit, in.Password) {
		return
	}
	// Burst goes first: it can be refused for what is stored, and then
	// nothing else may be saved.
	if change != nil {
		if err := change.clean(); err != nil {
			s.writeInputOrInternal(w, r, err)
			return
		}
		if !s.saveBurst(w, r, change) {
			return
		}
	}
	if in.Watch != nil {
		if err := s.applyWatch(ctx, *in.Watch); err != nil {
			s.writeInputOrInternal(w, r, err)
			return
		}
	}
	if in.PollIntervalS != nil {
		if err := s.Store.PutSetting(ctx, store.SettingPollIntervalS, interval); err != nil {
			s.internalError(w, r, err)
			return
		}
	}
	if in.GitHubRequestsPerHour != nil {
		if err := s.Store.PutSetting(ctx, store.SettingGitHubRequestsPerHour, hourly); err != nil {
			s.internalError(w, r, err)
			return
		}
	}
	if in.GitHubAppRequestsPerHour != nil {
		if err := s.Store.PutSetting(ctx, store.SettingGitHubAppRequestsPerHour, appHourly); err != nil {
			s.internalError(w, r, err)
			return
		}
	}
	if in.QueueIntervalS != nil {
		if err := s.Store.PutSetting(ctx, store.SettingQueueIntervalS, *in.QueueIntervalS); err != nil {
			s.internalError(w, r, err)
			return
		}
	}
	if in.MergesPerDayTarget != nil {
		if err := s.Store.PutSetting(ctx, store.SettingMergesTarget, *in.MergesPerDayTarget); err != nil {
			s.internalError(w, r, err)
			return
		}
	}
	if in.ProviderRules != nil {
		if err := s.Store.PutSetting(ctx, store.SettingProviderRules, rules); err != nil {
			s.internalError(w, r, err)
			return
		}
	}
	for key, v := range costs {
		if err := s.Store.PutSetting(ctx, key, v); err != nil {
			s.internalError(w, r, err)
			return
		}
	}
	s.onSettingsChanged(ctx)
	st, err := s.settings(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// Provider rule limits (SPEC.md §3.1.1).
const (
	maxProviderRules  = 50
	maxRulePrefixLen  = 100
	maxRuleNameLength = 40
)

// cleanProviderRules trims and validates user-defined provider rules: a
// prefix without spaces or control characters, unique case-insensitively;
// a printable name that is not the fleet.
func cleanProviderRules(in []api.ProviderRule) ([]api.ProviderRule, error) {
	if len(in) > maxProviderRules {
		return nil, inputErrorf("at most %d provider rules", maxProviderRules)
	}
	out := make([]api.ProviderRule, 0, len(in))
	seen := map[string]bool{}
	for i, r := range in {
		r.Prefix, r.Name = strings.TrimSpace(r.Prefix), strings.TrimSpace(r.Name)
		n := i + 1
		switch {
		case r.Prefix == "" || utf8.RuneCountInString(r.Prefix) > maxRulePrefixLen:
			return nil, inputErrorf("rule %d: prefix must be 1–%d characters", n, maxRulePrefixLen)
		case strings.IndexFunc(r.Prefix, func(c rune) bool { return unicode.IsSpace(c) || !unicode.IsPrint(c) }) >= 0:
			return nil, inputErrorf("rule %d: prefix must not contain spaces or control characters", n)
		case r.Name == "" || utf8.RuneCountInString(r.Name) > maxRuleNameLength:
			return nil, inputErrorf("rule %d: name must be 1–%d characters", n, maxRuleNameLength)
		case strings.IndexFunc(r.Name, func(c rune) bool { return !unicode.IsPrint(c) }) >= 0:
			return nil, inputErrorf("rule %d: name must not contain control characters", n)
		case strings.EqualFold(r.Name, "fleet"):
			return nil, inputErrorf("rule %d: the fleet is not a provider rule; jobs on your machines are always the fleet", n)
		case seen[strings.ToLower(r.Prefix)]:
			return nil, inputErrorf("rule %d: prefix %q is already in another rule", n, r.Prefix)
		}
		seen[strings.ToLower(r.Prefix)] = true
		out = append(out, r)
	}
	return out, nil
}

// applyWatch adds or removes one repo in one read-modify-write of the
// watch list, so concurrent ticks (another row, another tab) all land and
// nothing else in Settings is touched. An addition must come from the app's
// repo discovery, as with PUT.
func (s *Server) applyWatch(ctx context.Context, c api.WatchChange) error {
	repo := strings.ToLower(strings.TrimSpace(c.Repo))
	if !validRepo(repo) {
		return inputErrorf("watched repo %q is not owner/repo", c.Repo)
	}
	var addErr error
	if c.Watch {
		addErr = s.checkAppAdditions(ctx, nil, []string{repo})
	}
	_, err := s.Store.UpdateWatchedRepos(ctx, func(cur []string) ([]string, error) {
		has := slices.Contains(cur, repo)
		switch {
		case c.Watch && has, !c.Watch && !has:
			return cur, nil
		case !c.Watch:
			return slices.DeleteFunc(slices.Clone(cur), func(r string) bool { return r == repo }), nil
		case addErr != nil:
			return nil, addErr
		case len(cur) >= maxWatchedRepos:
			return nil, inputErrorf("at most %d watched repos", maxWatchedRepos)
		}
		return append(slices.Clone(cur), repo), nil
	})
	return err
}

// handleSettingsPut: PUT /api/ui/settings. Replaces the editable fields.
func (s *Server) handleSettingsPut(w http.ResponseWriter, r *http.Request) {
	// A client that does not send the sync interval or a request cap must not
	// reset them: these fields take the values from the embedded ones, and nil
	// is "not sent". Burst is never changed here (PATCH only).
	var body struct {
		api.Settings
		PollIntervalS            *int `json:"poll_interval_s"`
		GitHubRequestsPerHour    *int `json:"github_requests_per_hour"`
		GitHubAppRequestsPerHour *int `json:"github_app_requests_per_hour"`
	}
	if !readObject(w, r, &body, maxSettingsBody) {
		return
	}
	ctx := r.Context()
	cur, err := s.Store.Settings(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	in := body.Settings
	in.PollIntervalS, in.GitHubRequestsPerHour, in.GitHubAppRequestsPerHour = cur.PollIntervalS, cur.GitHubRequestsPerHour, cur.GitHubAppRequestsPerHour
	if body.PollIntervalS != nil {
		in.PollIntervalS = *body.PollIntervalS
	}
	if body.GitHubRequestsPerHour != nil {
		in.GitHubRequestsPerHour = *body.GitHubRequestsPerHour
	}
	if body.GitHubAppRequestsPerHour != nil {
		in.GitHubAppRequestsPerHour = *body.GitHubAppRequestsPerHour
	}
	if in, err = normalizeSettings(in); err != nil {
		s.writeInputOrInternal(w, r, err)
		return
	}
	if err := s.checkAppAdditions(ctx, cur.WatchedRepos, in.WatchedRepos); err != nil {
		s.writeInputOrInternal(w, r, err)
		return
	}
	if err := s.Store.ReplaceSettings(ctx, in); err != nil {
		s.internalError(w, r, err)
		return
	}
	s.onSettingsChanged(ctx)
	st, err := s.settings(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// tokenSecretKey maps ?kind= (or the body's kind) to the secrets key.
func tokenSecretKey(queryKind, bodyKind string) (string, error) {
	kind := queryKind
	if kind == "" {
		kind = bodyKind
	} else if bodyKind != "" && bodyKind != kind {
		return "", inputErrorf("kind in the query and the body disagree")
	}
	switch kind {
	case "", "poll":
		return store.SecretGitHubToken, nil
	case "provision":
		return store.SecretGitHubProvisionToken, nil
	}
	return "", inputErrorf("kind must be poll or provision")
}

// cleanGitHubToken trims and bounds a pasted GitHub token.
func cleanGitHubToken(tok string) (string, error) {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return "", inputErrorf("token is empty")
	}
	if len(tok) > maxGitHubTokenLen {
		return "", inputErrorf("token is longer than %d bytes", maxGitHubTokenLen)
	}
	if strings.ContainsAny(tok, " \t\r\n") {
		return "", inputErrorf("token must not contain whitespace")
	}
	return tok, nil
}

// handleGitHubTokenPut: PUT /api/ui/settings/github-token?kind=poll|provision.
// The token is never echoed or logged.
func (s *Server) handleGitHubTokenPut(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.Demo {
		writeError(w, http.StatusForbidden, "forbidden", "GitHub tokens are disabled in demo mode")
		return
	}
	var req api.SetTokenRequest
	if !readObject(w, r, &req, maxJSONBody) {
		return
	}
	key, err := tokenSecretKey(r.URL.Query().Get("kind"), req.Kind)
	if err != nil {
		s.writeInputOrInternal(w, r, err)
		return
	}
	tok, err := cleanGitHubToken(req.Token)
	if err != nil {
		s.writeInputOrInternal(w, r, err)
		return
	}
	if err := s.Store.PutSecret(r.Context(), key, tok); err != nil {
		s.internalError(w, r, err)
		return
	}
	s.Log.Info("github token set", "kind", key)
	s.credentialChanged(key)
	s.onSettingsChanged(r.Context())
	w.WriteHeader(http.StatusNoContent)
}

// handleGitHubTokenDelete: DELETE /api/ui/settings/github-token?kind=poll|provision.
func (s *Server) handleGitHubTokenDelete(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.Demo {
		writeError(w, http.StatusForbidden, "forbidden", "GitHub tokens are disabled in demo mode")
		return
	}
	key, err := tokenSecretKey(r.URL.Query().Get("kind"), "")
	if err != nil {
		s.writeInputOrInternal(w, r, err)
		return
	}
	// Forgetting a stored token asks for the admin password again.
	var req api.ClearTokenRequest
	if !s.passwordConfirmed(w, r, &req, func() string { return req.Password }, "github token remove") {
		return
	}
	if err := s.Store.DeleteSecret(r.Context(), key); err != nil {
		s.internalError(w, r, err)
		return
	}
	s.Log.Info("github token removed", "kind", key)
	s.credentialChanged(key)
	s.onSettingsChanged(r.Context())
	w.WriteHeader(http.StatusNoContent)
}

// errDemoRunnerToken: the public demo never takes a GitHub token.
var errDemoRunnerToken = errors.New("GitHub tokens are disabled in demo mode")

// errInstallerOutdated: a short join link needs the level-3 install.sh in
// <data-dir>/dist, which serves the code preset.
var errInstallerOutdated = errors.New("short join links need the current install.sh in the server's dist/ (installer level 3): refresh dist (make dist, or unpack this release) and try again, or use the full command")

// errPlainHTTP is returned when join tokens are refused because the server
// would send agents over plain HTTP without the admin having allowed it.
var errPlainHTTP = errors.New("refusing to create a join token: agents would reach this server over plain HTTP across the network and that was not allowed; " +
	"re-run `agentsmith server init` with --tailscale or --insecure-http (only over an encrypted overlay), or serve HTTPS with --tls-cert/--tls-key")

// A join token with a runner spec mints a GitHub registration token for the
// watched repo on every use, so it is single-use and short-lived: whoever
// sees the join command could otherwise register their own runners.
const (
	runnerJoinUses       = 1
	runnerJoinTTLMinutes = 60
)

// runnerJoinPolicy tags each runner-spec join token with the rules it was
// issued under. Enroll accepts only tokens carrying the current value, and
// startup deletes the rest (store.DeleteRunnerJoinTokensNotIssuedUnder),
// independent of timestamps or of which binary wrote the row.
const runnerJoinPolicy = 1

// storedRunnerSpec is what join_tokens.runner_spec_json holds: the public
// spec plus the issuance tag. The tag never reaches the API.
type storedRunnerSpec struct {
	api.RunnerSpec
	IssuedUnder int `json:"issued_under,omitempty"` // runnerJoinPolicy; absent on older rows
}

// runnerJoinSpec decodes a stored runner-spec token for enrollment. ok is
// false, and the token must be refused, when it was not issued under the
// current policy, exceeds the limits (defence in depth) or does not decode.
func runnerJoinSpec(jt store.JoinToken) (spec api.RunnerSpec, ok bool) {
	var st storedRunnerSpec
	if err := json.Unmarshal([]byte(jt.RunnerSpecJSON), &st); err != nil || st.IssuedUnder != runnerJoinPolicy {
		return spec, false
	}
	if jt.UsesLeft > runnerJoinUses || jt.ExpiresAt.Sub(jt.CreatedAt) > runnerJoinTTLMinutes*time.Minute {
		return spec, false
	}
	return st.RunnerSpec, true
}

// checkJoinTokenRequest validates what needs no database: lifetime, uses,
// the runner-token policy, count and labels. It returns ttl and uses with
// defaults applied.
func checkJoinTokenRequest(req api.JoinTokenRequest) (ttl, uses int, err error) {
	ttl, uses = req.TTLMinutes, req.Uses
	switch req.Kind {
	case "", api.JoinKindLong:
	case api.JoinKindShort:
		// A short code is single use and lives at most an hour (SPEC.md §4).
		if uses != 0 && uses != 1 {
			return 0, 0, inputErrorf("a short join code is single use (uses 1)")
		}
		if ttl == 0 {
			ttl = shortTTLDefault
		}
		if ttl < 1 || ttl > shortTTLMax {
			return 0, 0, inputErrorf("a short join code expires within 1–%d minutes", shortTTLMax)
		}
	default:
		return 0, 0, inputErrorf("kind must be short or long")
	}
	if ttl == 0 {
		ttl = 60
	}
	if ttl < 1 || ttl > 10080 {
		return 0, 0, inputErrorf("ttl_minutes must be 1–10080")
	}
	if uses == 0 {
		uses = 1
	}
	if uses < 1 || uses > 50 {
		return 0, 0, inputErrorf("uses must be 1–50")
	}
	if req.Runner == nil {
		return ttl, uses, nil
	}
	if uses != runnerJoinUses {
		return 0, 0, inputErrorf("a join token that creates a runner must be single-use (uses 1): it registers a runner on your repo")
	}
	if ttl > runnerJoinTTLMinutes {
		return 0, 0, inputErrorf("a join token that creates a runner must expire within %d minutes (ttl_minutes 1–%d): it registers a runner on your repo",
			runnerJoinTTLMinutes, runnerJoinTTLMinutes)
	}
	if c := req.Runner.Count; c != 0 && (c < 1 || c > 8) {
		return 0, 0, inputErrorf("runner count must be 1–8")
	}
	if err := checkRunnerLabels(*req.Runner); err != nil {
		return 0, 0, err
	}
	return ttl, uses, nil
}

// createJoinToken validates req, stores a new join token and returns it with
// the install command. Validation failures are inputErrors.
func (s *Server) createJoinToken(ctx context.Context, req api.JoinTokenRequest, actor, goos string) (api.JoinTokenResponse, error) {
	var out api.JoinTokenResponse
	if s.Cfg.transportRefused() {
		return out, errPlainHTTP
	}
	ttl, uses, err := checkJoinTokenRequest(req)
	if err != nil {
		return out, err
	}
	if req.Runner == nil && (req.RunnerToken != "" || req.RememberRunnerToken) {
		return out, inputErrorf("runner_token needs a runner")
	}
	if req.RunnerToken != "" && s.Cfg.Demo {
		return out, errDemoRunnerToken
	}
	specJSON := ""
	if req.Runner != nil {
		spec := *req.Runner
		spec.Repo = strings.ToLower(strings.TrimSpace(spec.Repo))
		st, err := s.Store.Settings(ctx)
		if err != nil {
			return out, err
		}
		if !slices.ContainsFunc(st.WatchedRepos, func(r string) bool { return strings.EqualFold(r, spec.Repo) }) {
			return out, inputErrorf("runner repo %q must be on the watch list", spec.Repo)
		}
		if spec.Count == 0 {
			spec.Count = 1
		}
		if spec.Count < 1 || spec.Count > 8 {
			return out, inputErrorf("runner count must be 1–8")
		}
		// Defaults kept, exactly one role (ci when none), and the role
		// passes the server's checks: never a machine's, repo's or reserved
		// runner's label (SPEC.md §3.2).
		msg, err := s.specProblem(ctx, &spec, st.WatchedRepos)
		if err != nil {
			return out, err
		}
		if msg != "" {
			return out, inputErrorf("%s", msg)
		}
		b, err := json.Marshal(storedRunnerSpec{RunnerSpec: spec, IssuedUnder: runnerJoinPolicy})
		if err != nil {
			return out, err
		}
		specJSON = string(b)
	}
	short := req.Kind == api.JoinKindShort
	// A short link serves dist/install.sh with presets that only a level-3
	// installer understands: without one the link would be a dead 404.
	if short {
		if _, err := s.joinInstaller(); err != nil {
			return out, errInstallerOutdated
		}
	}
	// The Windows installer enrolls without preparing a runner: with a runner
	// spec the join would spend this token and leave the runner uncreated
	// (SPEC.md §3.6), so no Windows command is offered for it.
	if req.Runner != nil {
		out.Windows = api.WindowsRunnerUnsupported
	} else {
		out.Windows = s.windowsInstallState()
	}
	// An explicit Windows request must have both forms available before
	// issuing anything. The dashboard can still offer the POSIX commands.
	if goos == "windows" && out.Windows != api.WindowsInstallOK {
		return out, errWindowsJoinUnavailable
	}
	// A one-time runner token (SPEC §4): mint the registration token now,
	// after every other check (so a refused request never remembers a
	// token) and before the join token exists (so a GitHub refusal creates
	// nothing).
	var pre *premint
	remember := ""
	if req.Runner != nil && req.RunnerToken != "" {
		tok, err := cleanGitHubToken(req.RunnerToken)
		if err != nil {
			return out, err
		}
		reg, regExp, err := s.mintWith(ctx, tok, strings.ToLower(strings.TrimSpace(req.Runner.Repo)))
		if err != nil {
			s.Log.Warn("runner registration token mint failed", "category", "github_mint")
			return out, inputErrorf("GitHub refused the token for this repo: it needs Administration: write on %s", strings.ToLower(req.Runner.Repo))
		}
		pre = &premint{token: reg, expires: regExp, repo: strings.ToLower(strings.TrimSpace(req.Runner.Repo))}
		if req.RememberRunnerToken {
			remember = tok
		}
	}
	kind := store.JoinKindLong
	var tok string
	if short {
		kind = store.JoinKindShort
	}
	// A token is random letters, and four of them can spell a name PowerShell
	// logs (psLoggedWords): the pasted Windows line would then be written to
	// the machine's event log with the token in it. Draw again.
	for {
		if short {
			tok, err = newShortCode()
		} else {
			tok, err = newToken("asj_")
		}
		if err != nil {
			return out, err
		}
		if psLoggedWord(tok) == "" {
			break
		}
	}
	now := s.Now()
	issued, err := s.Store.CreateJoinTokenAs(ctx, store.JoinToken{
		Hash: hashToken(tok), Kind: kind, CreatedAt: now, ExpiresAt: now.Add(time.Duration(ttl) * time.Minute),
		UsesLeft: uses, RunnerSpecJSON: specJSON,
	}, actor)
	if err != nil {
		return out, err
	}
	id, exp := issued.ID, issued.ExpiresAt
	if pre != nil {
		pre.joinExpires = exp
		s.premints.put(id, *pre, now)
	}
	// Remembered only once everything else succeeded.
	if remember != "" {
		if err := s.Store.PutSecret(ctx, store.SecretGitHubProvisionToken, remember); err != nil {
			return out, err
		}
		s.Log.Info("provision token remembered")
	}
	out.ID, out.Token, out.ExpiresAt = id, tok, exp.UTC()
	out.Command = joinCommand(s.Cfg.PublicURL, tok)
	if out.Windows == api.WindowsInstallOK {
		out.PowerShellCommand = powerShellCommand(s.Cfg.PublicURL, tok, false)
		if short {
			out.PowerShellShortCommand = powerShellCommand(s.Cfg.PublicURL, tok, true)
		}
	}
	if short {
		out.ShortCommand = shortJoinCommand(s.Cfg.PublicURL, tok)
	}
	return out, nil
}

// joinCommand is the long one-line install-and-join command. The UI shows it
// for an invitation without a short link (a long token, or dist/install.sh
// older than short links); `server token create` prints it for every token.
func joinCommand(publicURL, token string) string {
	return installerCommand(publicURL, cmdJoin, token)
}

// shortJoinCommand is `curl -fsS [--noproxy '*'] <public_url>/join/<code> | sh`.
func shortJoinCommand(publicURL, code string) string {
	return installerCommand(publicURL, cmdJoinShort, code)
}

// upgradeCommand is the installer line that upgrades an enrolled agent
// (SPEC.md §9.1). It carries no token.
func upgradeCommand(publicURL string) string {
	return installerCommand(publicURL, cmdUpgrade, "")
}

// upgradeCommandWindows is the line that upgrades the agent on a Windows
// machine (SPEC.md §3.6, "Upgrade"), pasted into an elevated PowerShell:
// `agentsmith upgrade` itself, which verifies what it downloads, until an
// `install.ps1 -Upgrade` exists. The URL is single-quoted, which in
// PowerShell leaves only quote characters special; it is empty when
// public_url holds anything but printable ASCII or a quote (PowerShell also
// reads typographic quotes as quotes).
func upgradeCommandWindows(publicURL string) string {
	if !safeForQuotes(publicURL) {
		return ""
	}
	for i := 0; i < len(publicURL); i++ {
		if c := publicURL[i]; c < 0x21 || c > 0x7e || c == '"' || c == '`' {
			return ""
		}
	}
	cmd := `& "$env:ProgramFiles\agentsmith\agentsmith.exe" upgrade --server '` + publicURL + `'`
	if strings.HasPrefix(publicURL, "http://") {
		cmd += " --allow-http"
	}
	return cmd
}

// upgradeCommandFor is the upgrade line for a machine of goos.
func upgradeCommandFor(publicURL, goos string) string {
	if strings.EqualFold(goos, "windows") {
		return upgradeCommandWindows(publicURL)
	}
	return upgradeCommand(publicURL)
}

type installerCmd int

const (
	cmdJoin installerCmd = iota
	cmdJoinShort
	cmdUpgrade
)

// installerCommand is the one function that builds every pasted installer
// line (SPEC.md §9.1 "One function builds it").
//
// The short join line (SPEC.md §5.3) is `curl -fsS <url>/join/<code> | sh`:
// no -L, so no redirect is followed; -f, so a 4xx or 5xx pipes nothing; and
// for plain http `--noproxy '*'`, so a proxy never sees the code (rule T1).
// The URL is single-quoted only when it holds brackets (an IPv6 literal),
// which a shell would glob.
func installerCommand(publicURL string, c installerCmd, token string) string {
	switch c {
	case cmdJoinShort:
		u := publicURL + "/join/" + strings.TrimPrefix(token, shortCodePrefix)
		if strings.ContainsAny(u, "[]") {
			u = "'" + u + "'"
		}
		// --connect-timeout: an unreachable dashboard (a machine off the
		// tailnet) fails in 10 s with curl's own error instead of hanging.
		// Plain http: -x '' turns every proxy off, as --noproxy '*' does, in
		// fewer characters (rule T1).
		if strings.HasPrefix(publicURL, "http://") {
			return "curl -fsS --connect-timeout 10 -x '' " + u + " | sh"
		}
		return "curl -fsS --connect-timeout 10 " + u + " | sh"
	case cmdUpgrade:
		return bootstrapCommand(publicURL, "", "--upgrade")
	default:
		return bootstrapCommand(publicURL, "AGENTSMITH_JOIN_TOKEN="+token+" ", "--join")
	}
}

// bootstrapCommand builds every pasted installer line, so the join and the
// upgrade command share one fetch prefix and one quoting rule.
//
//   - Both URLs are single-quoted (public_url never holds a quote; see
//     normalizePublicURL), so bracketed IPv6 hosts survive shells that glob.
//   - The first hop stays on the chosen origin: `-L --max-redirs 0` turns
//     any redirect into a curl error (without -L, curl would print the 3xx
//     body and exit 0). For https, --proto refuses any other scheme; for
//     plain http (an approved overlay), --noproxy sends the request straight
//     to the overlay address.
//   - The script is fetched in full into a variable with curl's final HTTP
//     status appended (-w '%{http_code}', always three digits), and runs only
//     when curl exits 0 and that status is exactly 200. A refused redirect,
//     a 3xx without a Location (curl exits 0 there), any other 2xx, an HTTP
//     error or a cut-off download executes nothing. The status is stripped
//     before the script runs. POSIX sh, bash and zsh read the line alike;
//     the failure branch uses `false`, never `exit`, so a pasted line cannot
//     close the user's shell.
func bootstrapCommand(publicURL, env, mode string) string {
	plain := strings.HasPrefix(publicURL, "http://")
	fetch := "curl -fsS --connect-timeout 10 --proto '=https' -L --max-redirs 0 -w '%{http_code}'"
	if plain {
		fetch = "curl -fsS --connect-timeout 10 --noproxy '*' -L --max-redirs 0 -w '%{http_code}'"
	}
	cmd := fmt.Sprintf(`if as_sh=$(%s '%s/install.sh'); then case $as_sh in *200) printf '%%s\n' "${as_sh%%200}" | %ssh -s -- %s '%s'`,
		fetch, publicURL, env, mode, publicURL)
	if plain {
		cmd += " --allow-http"
	}
	// curl 6, 7 or 28 (no such host, refused, the connect timeout): the
	// machine cannot reach the dashboard, which says so in one line.
	return cmd + `;; *) echo 'agentsmith: install.sh was not served with HTTP 200' >&2; false;; esac; ` +
		`else case $? in 6|7|28) echo 'agentsmith: Can'\''t reach the dashboard at ` + publicURL + `. Is this machine on the same network (Tailscale)?' >&2;; ` +
		`*) echo 'agentsmith: install.sh was not served with HTTP 200' >&2;; esac; false; fi`
}

// safeForQuotes reports whether s can sit inside single quotes in a shell.
func safeForQuotes(s string) bool { return s != "" && !strings.ContainsAny(s, "'\\\n\r") }

// handleJoinTokenCreate: POST /api/ui/join-tokens.
func (s *Server) handleJoinTokenCreate(w http.ResponseWriter, r *http.Request) {
	var req api.JoinTokenRequest
	if !readObject(w, r, &req, maxJSONBody) {
		return
	}
	out, err := s.createJoinToken(r.Context(), req, store.ActorDashboard, "")
	if errors.Is(err, errPlainHTTP) {
		writeError(w, http.StatusForbidden, "forbidden", err.Error())
		return
	}
	if errors.Is(err, errInstallerOutdated) {
		writeError(w, http.StatusConflict, "installer_outdated", err.Error())
		return
	}
	if errors.Is(err, errDemoRunnerToken) {
		writeError(w, http.StatusForbidden, "forbidden", err.Error())
		return
	}
	if err != nil {
		s.writeInputOrInternal(w, r, err)
		return
	}
	s.Log.Info("join token created", "uses", max(req.Uses, 1), "runner_spec", req.Runner != nil)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

func joinTokenID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id, err == nil && id > 0
}

// handleJoinTokenGet: GET /api/ui/join-tokens/{id}. What happened to one
// join token: unused, used (by which machine, from which IP, when), expired
// or revoked. Never the token itself.
func (s *Server) handleJoinTokenGet(w http.ResponseWriter, r *http.Request) {
	id, ok := joinTokenID(r)
	if !ok {
		notFound(w)
		return
	}
	out, err := s.joinCodeStatus(r.Context(), id, store.ActorDashboard)
	if errors.Is(err, store.ErrNotFound) {
		notFound(w)
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) joinCodeStatus(ctx context.Context, id int64, actor string) (api.JoinCode, error) {
	st, err := s.Store.JoinCodeStatus(ctx, id, actor)
	if err != nil {
		return api.JoinCode{}, err
	}
	out := api.JoinCode{ID: st.ID, Kind: st.Kind, ExpiresAt: st.ExpiresAt, State: st.State(s.Now())}
	if st.UsedBy != "" {
		out.MachineID, out.FromIP, out.UsedAt = st.UsedBy, st.UsedIP, st.UsedAt
		if m, err := s.Store.GetMachine(ctx, st.UsedBy); err == nil {
			out.Machine = m.DisplayName
		}
	}
	return out, nil
}

// handleJoinTokenRevoke: DELETE /api/ui/join-tokens/{id}. Revokes an unused
// join token at once; 409 when it was already used or revoked.
func (s *Server) handleJoinTokenRevoke(w http.ResponseWriter, r *http.Request) {
	id, ok := joinTokenID(r)
	if !ok {
		notFound(w)
		return
	}
	_, changed, err := s.revokeJoinCode(r.Context(), id, store.ActorDashboard)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.internalError(w, r, err)
		return
	}
	if !changed {
		writeError(w, http.StatusConflict, "conflict", "this join token was already used or revoked, or no longer exists")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) revokeJoinCode(ctx context.Context, id int64, actor string) (store.JoinCodeStatus, bool, error) {
	st, changed, err := s.Store.RevokeJoinCode(ctx, id, actor)
	if changed {
		s.premints.drop(id)
		s.Log.Info("join token revoked", "join_token_id", id, "actor", actor)
	}
	return st, changed, err
}

// checkRunnerLabels is the format check that needs no database: a runner a
// join token creates keeps GitHub's default labels and adds only as-<slug>
// rule labels and at most one role label (SPEC.md §3.2). createJoinToken
// then applies the server's checks (specProblem); the agent checks again.
func checkRunnerLabels(spec api.RunnerSpec) error {
	if spec.NoDefaultLabels {
		return inputErrorf("new runners keep GitHub's default labels (self-hosted, OS, arch); no_default_labels is no longer supported")
	}
	if err := runnername.ValidateLabels(spec.Labels); err != nil {
		return inputErrorf("runner labels: %v", err)
	}
	return nil
}
