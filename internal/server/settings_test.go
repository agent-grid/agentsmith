package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runnername"
)

func validSettings() api.Settings {
	return api.Settings{WatchedRepos: []string{"acme/web"}, PollIntervalS: 60, BackfillHours: 72,
		MergesPerDayTarget: 0}
}

func TestSettingsValidation(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	bad := map[string]func(*api.Settings){
		"repo without slash": func(s *api.Settings) { s.WatchedRepos = []string{"acme"} },
		"repo with space":    func(s *api.Settings) { s.WatchedRepos = []string{"acme/we b"} },
		"repo dot segments":  func(s *api.Settings) { s.WatchedRepos = []string{"../.."} },
		"repo extra segment": func(s *api.Settings) { s.WatchedRepos = []string{"acme/web/x"} },
		"poll too low":       func(s *api.Settings) { s.PollIntervalS = 29 },
		"poll too high":      func(s *api.Settings) { s.PollIntervalS = 3601 },
		"backfill zero":      func(s *api.Settings) { s.BackfillHours = 0 },
		"backfill over 168":  func(s *api.Settings) { s.BackfillHours = 169 },
		"negative target":    func(s *api.Settings) { s.MergesPerDayTarget = -1 },
		"too many repos": func(s *api.Settings) {
			s.WatchedRepos = nil
			for i := 0; i <= maxWatchedRepos; i++ {
				s.WatchedRepos = append(s.WatchedRepos, "acme/repo-"+strings.Repeat("x", i%3)+string(rune('a'+i%26))+string(rune('a'+i/26)))
			}
		},
	}
	for name, mutate := range bad {
		s := validSettings()
		mutate(&s)
		if resp, out := e.do("PUT", "/api/ui/settings", s); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, resp.StatusCode, out)
		}
	}
	if resp, _ := e.do("PUT", "/api/ui/settings", `{"poll_interval_s":"sixty"}`); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("wrong type accepted")
	}

	s := validSettings()
	s.WatchedRepos = []string{"acme/web", " Acme/API ", "ACME/Web", "acme/api"}
	s.BackfillHours = 168
	s.MergesPerDayTarget = 25
	got := decode[api.Settings](t, e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", s))
	if strings.Join(got.WatchedRepos, ",") != "acme/web,acme/api" || got.BackfillHours != 168 || got.MergesPerDayTarget != 25 {
		t.Fatalf("saved settings: %+v", got)
	}
	if got.PublicURL != e.srv.Cfg.PublicURL {
		t.Fatalf("public_url = %q", got.PublicURL)
	}
	again := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	if len(again.WatchedRepos) != 2 || again.PollIntervalS != 60 {
		t.Fatalf("settings did not persist: %+v", again)
	}

	// The removed price table: an old client's field is ignored, never returned.
	old := `{"watched_repos":["acme/web"],"poll_interval_s":60,"backfill_hours":72,"merges_per_day_target":0,"price_per_minute_usd":{"linux":-1}}`
	if out := e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", old); strings.Contains(string(out), "price_per_minute") {
		t.Fatalf("settings still carry a price: %s", out)
	}
}

func TestGitHubTokensWriteOnly(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	const pollTok = "ghp_TESTTOKENpoll000000000000000000000"
	const provTok = "github_pat_TESTTOKEN_provision_0000000"

	e.mustStatus(http.StatusNoContent, "PUT", "/api/ui/settings/github-token", api.SetTokenRequest{Token: "  " + pollTok + "\n"})
	e.mustStatus(http.StatusNoContent, "PUT", "/api/ui/settings/github-token?kind=provision", api.SetTokenRequest{Token: provTok})
	st := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	if !st.GitHubTokenSet || !st.ProvisionTokenSet {
		t.Fatalf("flags: %+v", st)
	}
	if v, _, _ := e.st.GetSecret(t.Context(), "github_token"); v != pollTok {
		t.Fatal("poll token not stored trimmed")
	}

	// Kind can come from the body too; disagreements and unknown kinds fail.
	e.mustStatus(http.StatusNoContent, "PUT", "/api/ui/settings/github-token", api.SetTokenRequest{Token: provTok, Kind: "provision"})
	e.mustStatus(http.StatusBadRequest, "PUT", "/api/ui/settings/github-token?kind=poll", api.SetTokenRequest{Token: provTok, Kind: "provision"})
	e.mustStatus(http.StatusBadRequest, "PUT", "/api/ui/settings/github-token?kind=admin", api.SetTokenRequest{Token: provTok})
	e.mustStatus(http.StatusBadRequest, "DELETE", "/api/ui/settings/github-token?kind=admin", nil)
	e.mustStatus(http.StatusBadRequest, "PUT", "/api/ui/settings/github-token", api.SetTokenRequest{Token: "   "})
	e.mustStatus(http.StatusBadRequest, "PUT", "/api/ui/settings/github-token", api.SetTokenRequest{Token: strings.Repeat("t", maxGitHubTokenLen+1)})

	// No endpoint returns either token.
	er := e.mustEnroll()
	for _, path := range []string{"/api/ui/settings", "/api/ui/me", "/api/ui/machines", "/api/ui/machines/" + er.MachineID, "/", "/healthz"} {
		_, out := e.do("GET", path, nil)
		if strings.Contains(string(out), "TESTTOKEN") {
			t.Fatalf("%s returned a GitHub token", path)
		}
	}

	// Forgetting a token asks for the admin password again.
	e.mustStatus(http.StatusBadRequest, "DELETE", "/api/ui/settings/github-token?kind=provision", nil)
	e.mustStatus(http.StatusUnauthorized, "DELETE", "/api/ui/settings/github-token?kind=provision", api.ClearTokenRequest{Password: "wrong-password"})
	if st := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil)); !st.ProvisionTokenSet {
		t.Fatal("a refused remove deleted the provision token")
	}
	e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/settings/github-token?kind=provision", api.ClearTokenRequest{Password: testPassword})
	st = decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	if !st.GitHubTokenSet || st.ProvisionTokenSet {
		t.Fatalf("after deleting provision: %+v", st)
	}
	e.mustStatus(http.StatusNoContent, "DELETE", "/api/ui/settings/github-token", api.ClearTokenRequest{Password: testPassword})
	st = decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	if st.GitHubTokenSet {
		t.Fatalf("after deleting poll: %+v", st)
	}
}

var joinTokenRE = regexp.MustCompile(`^asj_[a-z2-7]{52}$`)

func TestJoinTokens(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	s := validSettings()
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", s)

	resp, out := e.do("POST", "/api/ui/join-tokens", api.JoinTokenRequest{})
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("create: %d %q %s", resp.StatusCode, resp.Header.Get("Cache-Control"), out)
	}
	jt := decode[api.JoinTokenResponse](t, out)
	if !joinTokenRE.MatchString(jt.Token) {
		t.Fatalf("token shape: %d chars", len(jt.Token))
	}
	if d := jt.ExpiresAt.Sub(e.now()); d < 59*time.Minute || d > 61*time.Minute {
		t.Fatalf("default ttl: %v", d)
	}
	// fail: a non-200 answer; else: curl failed, and 6, 7 or 28 mean the
	// dashboard cannot be reached from this machine.
	fail := func(url string) string {
		return `;; *) echo 'agentsmith: install.sh was not served with HTTP 200' >&2; false;; esac; else case $? in 6|7|28) echo 'agentsmith: Can'\''t reach the dashboard at ` +
			url + `. Is this machine on the same network (Tailscale)?' >&2;; *) echo 'agentsmith: install.sh was not served with HTTP 200' >&2;; esac; false; fi`
	}
	want := `if as_sh=$(curl -fsS --connect-timeout 10 --noproxy '*' -L --max-redirs 0 -w '%{http_code}' 'http://127.0.0.1:7878/install.sh'); then case $as_sh in *200) printf '%s\n' "${as_sh%200}" | AGENTSMITH_JOIN_TOKEN=` + jt.Token + ` sh -s -- --join 'http://127.0.0.1:7878' --allow-http` + fail("http://127.0.0.1:7878")
	if jt.Command != want {
		t.Fatalf("command:\n%s\nwant\n%s", jt.Command, want)
	}
	// https: the bootstrap fetch refuses any other scheme and every redirect,
	// and runs the script only after a final 200.
	if got, want := joinCommand("https://ci.example.com", "asj_TESTTOKEN"),
		`if as_sh=$(curl -fsS --connect-timeout 10 --proto '=https' -L --max-redirs 0 -w '%{http_code}' 'https://ci.example.com/install.sh'); then case $as_sh in *200) printf '%s\n' "${as_sh%200}" | AGENTSMITH_JOIN_TOKEN=asj_TESTTOKEN sh -s -- --join 'https://ci.example.com'`+fail("https://ci.example.com"); got != want {
		t.Fatalf("https command:\n%s\nwant\n%s", got, want)
	}
	// http (approved overlay): no proxy, quoted IPv6, --allow-http.
	if got, want := joinCommand("http://[2001:db8::1]:7878", "asj_TESTTOKEN"),
		`if as_sh=$(curl -fsS --connect-timeout 10 --noproxy '*' -L --max-redirs 0 -w '%{http_code}' 'http://[2001:db8::1]:7878/install.sh'); then case $as_sh in *200) printf '%s\n' "${as_sh%200}" | AGENTSMITH_JOIN_TOKEN=asj_TESTTOKEN sh -s -- --join 'http://[2001:db8::1]:7878' --allow-http`+fail("http://[2001:db8::1]:7878"); got != want {
		t.Fatalf("http command:\n%s\nwant\n%s", got, want)
	}

	bad := map[string]api.JoinTokenRequest{
		"ttl too long":   {TTLMinutes: 10081},
		"negative ttl":   {TTLMinutes: -1},
		"too many uses":  {Uses: 51},
		"unwatched repo": {Runner: &api.RunnerSpec{Repo: "acme/other"}},
		"too many":       {Runner: &api.RunnerSpec{Repo: "acme/web", Count: 9}},
		"bad label":      {Runner: &api.RunnerSpec{Repo: "acme/web", Labels: []string{"has space"}}},
		"no defaults":    {Runner: &api.RunnerSpec{Repo: "acme/web", Labels: []string{"as-gpu"}, NoDefaultLabels: true}},
		"two roles":      {Runner: &api.RunnerSpec{Repo: "acme/web", Labels: []string{"overflow-ci", "spare-ci"}}},
		"release label":  {Runner: &api.RunnerSpec{Repo: "acme/web", Labels: []string{"release-mac"}}},
		"default label":  {Runner: &api.RunnerSpec{Repo: "acme/web", Labels: []string{"linux"}}},
		"free text":      {Runner: &api.RunnerSpec{Repo: "acme/web", Labels: []string{"gpu.big_1"}}},
		"label too long": {Runner: &api.RunnerSpec{Repo: "acme/web", Labels: []string{strings.Repeat("l", 65)}}},
		"empty label":    {Runner: &api.RunnerSpec{Repo: "acme/web", Labels: []string{""}}},
	}
	for name, req := range bad {
		if resp, out := e.do("POST", "/api/ui/join-tokens", req); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, resp.StatusCode, out)
		}
	}
	// A valid role does not make it acceptable, and the answer says where it works.
	own := api.JoinTokenRequest{Runner: &api.RunnerSpec{Repo: "acme/web", Labels: []string{"size-s"}, NoDefaultLabels: true}}
	if resp, out := e.do("POST", "/api/ui/join-tokens", own); resp.StatusCode != http.StatusBadRequest || !strings.Contains(decode[api.ErrorResponse](t, out).Error.Message, runnername.NoDefaultLabelsRefused) {
		t.Errorf("no defaults with a role: %d %s", resp.StatusCode, out)
	}
	// Refused already before the database is asked.
	if err := checkRunnerLabels(*own.Runner); err == nil || err.Error() != runnername.NoDefaultLabelsRefused {
		t.Errorf("format check: %v", err)
	}
	// Without a runner spec the wide limits still apply.
	e.mustStatus(http.StatusOK, "POST", "/api/ui/join-tokens", api.JoinTokenRequest{TTLMinutes: 10080, Uses: 50})
	jt = decode[api.JoinTokenResponse](t, e.mustStatus(http.StatusOK, "POST", "/api/ui/join-tokens", api.JoinTokenRequest{TTLMinutes: 60, Uses: 1,
		Runner: &api.RunnerSpec{Repo: "ACME/web", Labels: []string{"as-gpu", "overflow-ci"}, Count: 8}}))
	var specJSON string
	_ = e.st.DB.QueryRow(`SELECT runner_spec_json FROM join_tokens WHERE hash = ?`, hashToken(jt.Token)).Scan(&specJSON)
	var spec api.RunnerSpec
	if err := json.Unmarshal([]byte(specJSON), &spec); err != nil || spec.Repo != "acme/web" || spec.Count != 8 || spec.NoDefaultLabels || len(spec.Labels) != 2 {
		t.Fatalf("stored spec %q: %v", specJSON, err)
	}
}

// A runner-spec join token registers a runner on the repo, so it must be
// single-use and expire within an hour (issue #12).
func TestRunnerJoinTokenLimits(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", validSettings())
	spec := func() *api.RunnerSpec { return &api.RunnerSpec{Repo: "acme/web"} }

	bad := map[string]struct {
		req  api.JoinTokenRequest
		want string
	}{
		"two uses":     {api.JoinTokenRequest{Uses: 2, Runner: spec()}, "must be single-use (uses 1)"},
		"fifty uses":   {api.JoinTokenRequest{Uses: 50, TTLMinutes: 15, Runner: spec()}, "must be single-use (uses 1)"},
		"61 minutes":   {api.JoinTokenRequest{TTLMinutes: 61, Runner: spec()}, "must expire within 60 minutes"},
		"seven days":   {api.JoinTokenRequest{TTLMinutes: 10080, Uses: 1, Runner: spec()}, "must expire within 60 minutes"},
		"both too big": {api.JoinTokenRequest{TTLMinutes: 240, Uses: 3, Runner: spec()}, "must be single-use"},
	}
	for name, c := range bad {
		resp, out := e.do("POST", "/api/ui/join-tokens", c.req)
		eb := decode[api.ErrorResponse](t, out).Error
		if resp.StatusCode != http.StatusBadRequest || eb.Code != "bad_request" || !strings.Contains(eb.Message, c.want) {
			t.Errorf("%s: %d %+v", name, resp.StatusCode, eb)
		}
	}
	var n int
	_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM join_tokens`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d tokens stored by refused requests", n)
	}

	// Omitted uses and ttl default to 1 and 60; the limits themselves pass.
	for _, req := range []api.JoinTokenRequest{{Runner: spec()}, {Uses: 1, TTLMinutes: 60, Runner: spec()}, {TTLMinutes: 15, Runner: spec()}} {
		jt := decode[api.JoinTokenResponse](t, e.mustStatus(http.StatusOK, "POST", "/api/ui/join-tokens", req))
		tok, err := e.st.UsableJoinToken(context.Background(), hashToken(jt.Token), e.now())
		want := time.Hour
		if req.TTLMinutes != 0 {
			want = time.Duration(req.TTLMinutes) * time.Minute
		}
		if err != nil || tok.UsesLeft != 1 || tok.ExpiresAt.Sub(tok.CreatedAt) != want {
			t.Fatalf("%+v stored as %+v %v", req, tok, err)
		}
	}
}

func TestJoinTokensRefusedOverUnapprovedPlainHTTP(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	e.srv.Cfg.PublicURL = "http://build-1.example.com:7878"
	resp, out := e.do("POST", "/api/ui/join-tokens", api.JoinTokenRequest{}, withHeader("Origin", e.ts.URL))
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(out), "insecure-http") {
		t.Fatalf("unapproved plain http: %d %s", resp.StatusCode, out)
	}
	e.srv.Cfg.PlainHTTPOK = true
	jt := decode[api.JoinTokenResponse](t, e.mustStatus(http.StatusOK, "POST", "/api/ui/join-tokens", api.JoinTokenRequest{}))
	if !strings.Contains(jt.Command, " --join 'http://build-1.example.com:7878' --allow-http;; ") {
		t.Fatalf("command: %s", jt.Command)
	}
	e.srv.Cfg.PlainHTTPOK = false
	e.srv.Cfg.PublicURL = "https://build-1.example.com"
	e.mustStatus(http.StatusOK, "POST", "/api/ui/join-tokens", api.JoinTokenRequest{})

	// The policy follows the actual listener too: an https URL in front of a
	// plain-HTTP non-loopback listener is still plain HTTP on the network.
	_, port, _ := net.SplitHostPort(e.ts.Listener.Addr().String())
	e.srv.Cfg.Listen = "192.0.2.10:" + port
	e.mustStatus(http.StatusForbidden, "POST", "/api/ui/join-tokens", api.JoinTokenRequest{})
	e.srv.Cfg.TLSCert, e.srv.Cfg.TLSKey = "/srv/tls/cert.pem", "/srv/tls/key.pem"
	e.mustStatus(http.StatusOK, "POST", "/api/ui/join-tokens", api.JoinTokenRequest{})
}

func TestSettingsWritesAreAtomic(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	s := validSettings()
	s.PollIntervalS = 120
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", s)
	// A failing write in the middle leaves every value as it was.
	if _, err := e.st.DB.Exec(`CREATE TRIGGER block_backfill BEFORE UPDATE ON settings WHEN NEW.key = 'backfill_hours'
		BEGIN SELECT RAISE(ABORT, 'blocked'); END`); err != nil {
		t.Fatal(err)
	}
	s2 := s
	s2.WatchedRepos, s2.PollIntervalS, s2.BackfillHours = []string{"acme/api"}, 300, 24
	if resp, _ := e.do("PUT", "/api/ui/settings", s2); resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("blocked write: %d", resp.StatusCode)
	}
	got := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	if got.PollIntervalS != 120 || len(got.WatchedRepos) != 1 || got.WatchedRepos[0] != "acme/web" {
		t.Fatalf("partial write: %+v", got)
	}
	if _, err := e.st.DB.Exec(`DROP TRIGGER block_backfill`); err != nil {
		t.Fatal(err)
	}
	// The watch-list update touches only watched_repos, atomically.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := e.st.UpdateWatchedRepos(context.Background(), func(cur []string) ([]string, error) {
				return append(cur, fmt.Sprintf("acme/repo-%d", i)), nil
			})
			if err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	got = decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	if len(got.WatchedRepos) != 9 || got.PollIntervalS != 120 {
		t.Fatalf("concurrent watch edits lost an update: %+v", got)
	}
}

// PATCH changes only the capacity target: a watch list saved meanwhile
// (another tab, another panel) is kept.
func TestSettingsPatchTargetOnly(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	before := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	now := before
	now.WatchedRepos = []string{"acme/web", "acme/api"}
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", now)
	target := 21.0
	out := decode[api.Settings](t, e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{MergesPerDayTarget: &target}))
	if out.MergesPerDayTarget != 21 || len(out.WatchedRepos) != 2 {
		t.Fatalf("after patch: target %v, repos %v", out.MergesPerDayTarget, out.WatchedRepos)
	}
	zero := 0.0
	if out := decode[api.Settings](t, e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{MergesPerDayTarget: &zero})); out.MergesPerDayTarget != 0 {
		t.Fatalf("auto: %v", out.MergesPerDayTarget)
	}
	e.mustStatus(http.StatusBadRequest, "PATCH", "/api/ui/settings", map[string]any{})
	e.mustStatus(http.StatusBadRequest, "PATCH", "/api/ui/settings", map[string]any{"merges_per_day_target": -1})
	e.mustStatus(http.StatusBadRequest, "PATCH", "/api/ui/settings", map[string]any{"watched_repos": []string{}})
	if got := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil)); len(got.WatchedRepos) != 2 {
		t.Fatalf("patch touched the watch list: %v", got.WatchedRepos)
	}
}

// The sync interval and the hourly request cap: PATCH changes one alone, 0 is
// the default, a PUT from a client that does not know the cap keeps it, and
// github_sync says what is in effect.
func TestSettingsSyncLimits(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	put := validSettings()
	put.GitHubRequestsPerHour = 900
	got := decode[api.Settings](t, e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", put))
	want := api.GitHubSyncLimits{UserLogin: true, PollIntervalS: 120, MinPollIntervalS: 120, RequestsPerHour: 900, DefaultRequestsPerHour: 400, QueueIntervalS: 120, DefaultQueueIntervalS: 120}
	if got.GitHubSync == nil || *got.GitHubSync != want || got.GitHubRequestsPerHour != 900 || got.PollIntervalS != 60 {
		t.Fatalf("after PUT: %+v, limits %+v", got, got.GitHubSync)
	}
	got = decode[api.Settings](t, e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", `{"watched_repos":["acme/web"],"poll_interval_s":90,"backfill_hours":72,"merges_per_day_target":0}`))
	if got.GitHubRequestsPerHour != 900 || got.PollIntervalS != 90 {
		t.Fatalf("PUT without the cap: %+v", got)
	}
	got = decode[api.Settings](t, e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", `{"poll_interval_s":180}`))
	if got.PollIntervalS != 180 || got.GitHubSync.PollIntervalS != 180 || got.GitHubRequestsPerHour != 900 || len(got.WatchedRepos) != 1 {
		t.Fatalf("PATCH interval: %+v, limits %+v", got, got.GitHubSync)
	}
	// Burst and the sync limits, together and apart: a PATCH of one keeps the
	// other, and a PUT without any of them keeps them all.
	burst := burstDryRun()
	got = decode[api.Settings](t, e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &burst}))
	if got.Burst.Mode != api.BurstDryRun || got.PollIntervalS != 180 || got.GitHubRequestsPerHour != 900 {
		t.Fatalf("PATCH burst: %+v", got)
	}
	got = decode[api.Settings](t, e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", `{"poll_interval_s":240,"github_requests_per_hour":800}`))
	if got.Burst.Mode != api.BurstDryRun || len(got.Burst.Pools) != 1 || got.PollIntervalS != 240 || got.GitHubRequestsPerHour != 800 {
		t.Fatalf("PATCH sync limits: %+v", got)
	}
	got = decode[api.Settings](t, e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", `{"watched_repos":["acme/web"],"backfill_hours":48,"merges_per_day_target":0}`))
	if got.Burst.Mode != api.BurstDryRun || len(got.Burst.Pools) != 1 || got.PollIntervalS != 240 || got.GitHubRequestsPerHour != 800 || got.BackfillHours != 48 {
		t.Fatalf("PUT without them: %+v", got)
	}
	e.mustStatus(http.StatusBadRequest, "PUT", "/api/ui/settings", `{"watched_repos":["acme/web"],"poll_interval_s":0,"backfill_hours":72,"merges_per_day_target":0}`)
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", `{"poll_interval_s":180}`)
	got = decode[api.Settings](t, e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", `{"github_requests_per_hour":0}`))
	if got.GitHubRequestsPerHour != 0 || got.GitHubSync.RequestsPerHour != 400 || got.PollIntervalS != 180 {
		t.Fatalf("PATCH default: %+v, limits %+v", got, got.GitHubSync)
	}
	for _, body := range []string{`{"poll_interval_s":29}`, `{"poll_interval_s":3601}`, `{"github_requests_per_hour":59}`,
		`{"github_requests_per_hour":5001}`, `{"github_requests_per_hour":-1}`, `{"poll_interval_s":300,"github_requests_per_hour":10}`} {
		e.mustStatus(http.StatusBadRequest, "PATCH", "/api/ui/settings", body)
	}
	put.GitHubRequestsPerHour = 59
	e.mustStatus(http.StatusBadRequest, "PUT", "/api/ui/settings", put)
	if got = decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil)); got.PollIntervalS != 180 {
		t.Fatalf("a refused change was written: %+v", got)
	}
}
