package server

import (
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

// noSessionRoutes are the only routes that take a write without a session, and
// what they ask for instead.
var noSessionRoutes = map[string]string{
	"POST /api/ui/login":           "the admin password, which gives the session",
	"POST /api/agent/v1/enroll":    "a join code",
	"POST /api/agent/v1/heartbeat": "the agent token, for its own machine only",
	"/mcp":                         "an API token; the operate tools have a switch of their own",
	"/":                            "serves the dashboard's files; a write is refused below",
}

// unguarded calls every registered route that could take a write with no
// credentials, an agent token, an API token and either of them as the session
// cookie, and returns those that answer anything but 401.
func unguarded(t *testing.T, e *testEnv) []string {
	t.Helper()
	agent := e.mustEnroll().AgentToken
	e.login()
	resp, body := e.do("POST", "/api/ui/api-tokens", api.APITokenCreate{Name: "claude", ExpiresDays: 365, Password: testPassword})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("API token: %d", resp.StatusCode)
	}
	apiToken := decode[api.APITokenCreated](t, body).Token
	e.client.Jar = nil // signed out
	wildcard := regexp.MustCompile(`\{[^}]*\}`)
	out := []string{}
	for _, pattern := range e.srv.mux.patterns {
		method, path, ok := strings.Cut(pattern, " ")
		if !ok {
			method, path = "POST", pattern // it takes every method
		}
		if method == http.MethodGet || noSessionRoutes[pattern] != "" {
			continue
		}
		path = wildcard.ReplaceAllString(path, "1")
		for who, opts := range map[string][]reqOpt{
			"nobody":                        nil,
			"an agent":                      {withHeader("Authorization", "Bearer "+agent)},
			"an API token":                  {withHeader("Authorization", "Bearer "+apiToken)},
			"an agent token as the session": {withHeader("Cookie", e.srv.sessionCookieName()+"="+agent)},
			// As a probe from outside would: no body, no browser headers.
			"nobody, bare": {withoutHeader("Origin"), withoutHeader("Content-Type")},
		} {
			if resp, _ := e.do(method, path, nil, opts...); resp.StatusCode != http.StatusUnauthorized {
				out = append(out, pattern+" as "+who+": "+http.StatusText(resp.StatusCode))
			}
		}
	}
	slices.Sort(out)
	return out
}

// Every route is registered through routeMux, so a new one that forgets its
// session check fails here.
func TestWriteRoutesNeedASession(t *testing.T) {
	e := newTestEnv(t)
	if got := unguarded(t, e); len(got) != 0 {
		t.Errorf("not guarded:\n%s", strings.Join(got, "\n"))
	}
	writes := 0
	for _, p := range e.srv.mux.patterns {
		if !strings.HasPrefix(p, "GET ") {
			writes++
		}
	}
	if writes < 25 {
		t.Errorf("only %d write routes recorded", writes)
	}
	for p := range noSessionRoutes {
		if !slices.Contains(e.srv.mux.patterns, p) {
			t.Errorf("%s is an exception but no route", p)
		}
	}
	for _, method := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		if resp, _ := e.do(method, "/", nil); resp.StatusCode < 400 {
			t.Errorf("%s / answers %d", method, resp.StatusCode)
		}
	}
}

// The test above is worth something: a route without the check is found.
func TestWriteRouteWithoutSessionIsFound(t *testing.T) {
	e := newTestEnv(t)
	e.srv.mux.HandleFunc("POST /api/ui/forgotten/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	got := unguarded(t, e)
	if len(got) != 5 || !strings.HasPrefix(got[0], "POST /api/ui/forgotten/{id} as ") {
		t.Errorf("%q", got)
	}
}
