//go:build !windows

package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

// A read of the groups that brings no answer leaves the last one in force for its
// usual time. With an allowance of its own the next full sync tries again, on a
// login one 5 minutes later, as before. A refusal ends the answer at once.
func TestRunnerGroupsKeptWithoutAnAnswer(t *testing.T) {
	// One letter a minute. answers: o the groups, 5 a 503, 4 a 429, 3 a 403, t
	// the time is up after the first request. asked: + GitHub was asked. counts:
	// y the groups count.
	for name, c := range map[string]struct {
		login                  bool
		answers, asked, counts string
	}{
		"one failure":       {false, "oooo5oo", "----++-", "yyyyyyy"},
		"time limit":        {false, "ooootoo", "----++-", "yyyyyyy"},
		"rate limit":        {false, "oooo4", "----+", "yyyyy"},
		"refused":           {false, "oooo3ooooo", "----+----+", "yyyynnnnny"},
		"for long":          {false, "oooo" + strings.Repeat("5", 11) + "ooooo", "----" + strings.Repeat("+", 11) + "----+", "yyyyyy" + strings.Repeat("n", 13) + "y"},
		"for long, a login": {true, "oooo" + strings.Repeat("5", 11) + "ooooo", "----+----+----+----+", strings.Repeat("y", 14) + "nnnnny"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLiveFixture(t)
			srv, answer := l.e.srv, byte('o')
			l.hub(func() {
				l.gh.groups = func(w http.ResponseWriter, r *http.Request) {
					switch {
					case answer == '5':
						w.WriteHeader(http.StatusServiceUnavailable)
					case answer == '4':
						w.WriteHeader(http.StatusTooManyRequests)
					case answer == '3':
						w.WriteHeader(http.StatusForbidden)
					case strings.HasSuffix(r.URL.Path, "/runners"):
						testJSON(t, w, map[string]any{"total_count": 0, "runners": []any{}})
					default:
						testJSON(t, w, map[string]any{"total_count": 1, "runner_groups": []any{map[string]any{"id": 7, "name": "ci", "inherited": false}}})
					}
				}
			})
			cred, _, err := srv.scalerCredential(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if c.login {
				cred = pollCredential{Source: api.SourcePollToken, Token: "asa_TESTTOKEN", BudgetKey: "k", GroupKey: "k"}
			}
			client, err := srv.newGitHubClient(cred, func(int) {})
			if err != nil {
				t.Fatal(err)
			}
			sent, before := 0, client.BeforeRequest
			client.BeforeRequest = func(ctx context.Context, path string) error {
				if sent++; answer == 't' && sent > 1 {
					return context.DeadlineExceeded
				}
				return before(ctx, path)
			}
			refresh := func() { srv.refreshRunnerGroups(t.Context(), client, cred, []string{"acme/web"}, time.Minute) }
			refresh() // the login's first answer; the App token has one of this moment
			asked, counts := "", ""
			for i := range c.answers {
				l.e.advance(time.Minute)
				l.hub(func() { answer, sent = c.answers[i], 0 })
				refresh()
				asked += map[bool]string{true: "+", false: "-"}[sent > 0]
				stored, err := l.e.st.RunnerGroupSnapshots(t.Context(), []string{"acme"})
				if err != nil {
					t.Fatal(err)
				}
				fresh := stored["acme"].LastOK
				if !c.login { // the server's own credential: with the age
					now, err := srv.runnerGroupInventory(t.Context(), l.e.now())
					if err != nil {
						t.Fatal(err)
					}
					fresh = now.read["acme"].fresh
				}
				counts += map[bool]string{true: "y", false: "n"}[fresh]
			}
			if asked != c.asked || counts != c.counts {
				t.Errorf("asked  %s\nwant   %s\ncounts %s\nwant   %s", asked, c.asked, counts, c.counts)
			}
		})
	}
}

// Only what GitHub says of the groups ends its last answer, never that the time
// was up, wherever that was noticed.
func TestNoAnswer(t *testing.T) {
	over, cancel := context.WithCancel(t.Context())
	cancel()
	none := 0
	for i, c := range []struct {
		ctx  context.Context
		err  error
		want bool
	}{
		{t.Context(), nil, false}, {over, nil, false},
		{t.Context(), github.ErrTransport, true}, {t.Context(), &githubPause{}, true},
		{over, context.DeadlineExceeded, true}, {over, errors.New("the token was not read"), true},
		{t.Context(), github.ErrDecode, false}, {t.Context(), github.ErrPagination, false},
		{t.Context(), &github.HTTPError{Status: 502}, true}, {t.Context(), &github.HTTPError{Status: 429}, true},
		{t.Context(), &github.HTTPError{Status: 403, RetryAfter: "60"}, true}, {t.Context(), &github.HTTPError{Status: 403, Remaining: &none}, true},
		{t.Context(), &github.HTTPError{Status: 401}, false}, {t.Context(), &github.HTTPError{Status: 403}, false},
		{over, &github.HTTPError{Status: 403}, false}, {t.Context(), &github.HTTPError{Status: 404}, false},
	} {
		if got := noAnswer(c.ctx, c.err, time.Now()); got != c.want {
			t.Errorf("case %d, %v: %v", i, c.err, got)
		}
	}
}
