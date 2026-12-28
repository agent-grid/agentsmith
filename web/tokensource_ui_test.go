package web

import (
	"strings"
	"testing"
)

// #536: the GitHub card says which credential is in use, warns while the
// GitHub App token can't be renewed and says what syncs meanwhile.
func TestTokenSourceCard(t *testing.T) {
	t.Parallel()
	for state, tc := range map[string]struct{ want, not []string }{
		"apptoken": {
			[]string{"@octo-admin", "Syncing with a GitHub App token", "Renews at ", "The connected GitHub account takes over if it can't be renewed.",
				"GitHub App: requests per hour", "GitHub login: requests per hour", "Synced 23s ago"},
			[]string{"Try again now", "can't be renewed Try"},
		},
		"apptokenfail": {
			[]string{"@octo-admin", "GitHub App token can't be renewed", "The token source answered with an error, since ",
				"AgentSmith syncs with the connected GitHub account until it works again. Next try ", "Try again now", "Synced 23s ago"},
			[]string{"Syncing with a GitHub App token"},
		},
		"apptokendown": {
			[]string{"GitHub App token can't be renewed", "Sync has stopped, because no GitHub login is connected.", "Try again now", "Add repository", "Not syncing since ",
				"GitHub App: requests per hour", "Connect GitHub"},
			[]string{"GitHub login: requests per hour", "Disconnect"},
		},
		"apptokennotinstalled": {
			[]string{"@octo-admin", "GitHub App is not installed on the watched repositories", "Its token reads none of them, since ",
				"AgentSmith syncs with the connected GitHub account until it is. Next try ", "Try again now"},
			[]string{"Syncing with a GitHub App token", "can't be renewed"},
		},
		"apptokenrestart": {
			[]string{"Restart the server to use the new token source", "The token source was changed on the server, since ", "The current token works until ", "then the connected GitHub account takes over."},
			[]string{"Try again now", "Next try", "can't be renewed"},
		},
		"connected": {[]string{"@octo-admin", "GitHub requests per hour"}, []string{"App token", "GitHub App: requests"}},
	} {
		got := runCardJS(t, state)
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: no %q in\n%s", state, w, got)
			}
		}
		for _, w := range tc.not {
			if strings.Contains(got, w) {
				t.Errorf("%s: %q in\n%s", state, w, got)
			}
		}
	}
}

// "Try again now" asks the server and shows the App token once it is back.
func TestTokenSourceTryAgain(t *testing.T) {
	t.Parallel()
	got := runCardScript(t, "apptokenfail", cardReady+`const all = (n, out = []) => { out.push(n); for (const k of n.kids || []) all(k, out); return out; };
const flat = () => card.textContent.replace(/\s+/g, " ").trim();
all(card).find(n => n.tag === "button" && n.textContent === "Try again now").listeners.click[0]();
await waitFor(() => flat().includes("Syncing with a GitHub App token"), "the renewed GitHub App token");
console.log(flat().includes("Syncing with a GitHub App token"), flat().includes("Try again now"), flat().includes("can't be renewed ·"));
process.exit(0);`)
	if got != "true false false" {
		t.Fatalf("got %s", got)
	}
}

// Every state in words, the Overview row, and the form's third field.
func TestTokenSourceWords(t *testing.T) {
	t.Parallel()
	out := runCardScript(t, "apptoken", `const { tokenWords, tokenWarning, tokenBanner } = await import("./js/tokensource.js");
const { pauseWhy, slowedWhy } = await import("./js/syncpause.js");
const { syncPatch, syncForm, requestsHelp, appRequestsHelp } = await import("./js/syncsettings.js");
const { makeStore } = await import("./js/settingsstore.js");
const { cardState, githubReady } = await import("./js/ghstate.js");
const at = (h, m) => new Date(2026, 0, 2, h, m).toISOString();
const bad = { kind: "url", error: "timeout", failing_since: at(1, 0), next_attempt_at: at(1, 8) };
const say = w => w && [w.kind, w.title, w.detail].join(" | ");
console.log(say(tokenWords(null)));
console.log(say(tokenWords({ in_use: false, fallback: "none" })));
console.log(say(tokenWords({ ...bad, in_use: true, expires_at: at(1, 5), fallback: "poll_token" })));
console.log(say(tokenWords({ ...bad, in_use: true, expires_at: at(1, 5), fallback: "none" })));
const row = tokenWarning({ configured: true, token_source: { ...bad, in_use: false, fallback: "app" } });
console.log(row.kind, row.key, row.sig, row.meta);
console.log(tokenWarning({ configured: true, token_source: { in_use: true, fallback: "app" } }), tokenWarning({ configured: false, token_source: { ...bad, fallback: "none" } }), tokenWarning({ configured: true }));
console.log(say(tokenWords({ ...bad, error: "not_installed", in_use: false, fallback: "none" })));
console.log(say(tokenWords({ ...bad, error: "restart_needed", next_attempt_at: undefined, in_use: false, fallback: "app" })));
console.log(tokenBanner({ ...bad, in_use: false, fallback: "none" }).textContent.replace(/\s+/g, " ").trim());
console.log(pauseWhy({ configured: true, source: "app_token", pause_reason: "github_reserve", rate_remaining: 200 }));
console.log(slowedWhy({ source: "app_token", slowed_by: "github_reserve" }));
console.log(cardState({ github_app: { state: "disconnected" }, github_token_source: bad }), githubReady({ github_token_source: bad }));
console.log(syncPatch("60", "", "").error || JSON.stringify(syncPatch("60", "", "9000").patch), syncPatch("60", "", "15001").error);
const st2 = await api.settings();
console.log(requestsHelp(st2));
console.log(appRequestsHelp(st2));
const saved = await makeStore(st2).sync({ github_app_requests_per_hour: 9000 });
console.log(saved.github_app_requests_per_hour, saved.github_sync.requests_per_hour, saved.github_requests_per_hour);
process.exit(0);`)
	want := strings.Join([]string{
		"null",
		"queued | Getting the first GitHub App token | ",
		"warn | GitHub App token can't be renewed | The token source did not answer in time, since 01:00 PT. The current token works until 01:05 PT; then the stored token takes over. Next try 01:08 PT.",
		"fail | GitHub App token can't be renewed | The token source did not answer in time, since 01:00 PT. The current token works until 01:05 PT; then sync stops, because no GitHub login is connected. Next try 01:08 PT.",
		"warn github-token-source warn:timeout:false Syncing with the connected GitHub account",
		"null null null",
		"fail | GitHub App is not installed on the watched repositories | Its token reads none of them, since 01:00 PT. Sync has stopped, because no GitHub login is connected. Next try 01:08 PT.",
		"warn | Restart the server to use the new token source | The token source was changed on the server, since 01:00 PT. AgentSmith syncs with the connected GitHub account until then.",
		"GitHub App token can't be renewed · The token source did not answer in time, since 01:00 PT. Sync has stopped, because no GitHub login is connected. Next try 01:08 PT. GitHub settings",
		"The GitHub App AgentSmith polls with has 200 requests left this hour, and AgentSmith leaves them to whatever else uses the App.",
		"GitHub has few requests left this hour for the GitHub App AgentSmith polls with.",
		"apptoken true",
		`{"poll_interval_s":60,"github_requests_per_hour":0,"github_app_requests_per_hour":9000} Requests per hour must be 60 to 15,000, or empty for the default.`,
		"Empty: the default, 400. Used while the login syncs instead of the GitHub App.",
		"Empty: the default, 4,000. GitHub gives an App's installation at least 5,000 an hour.",
		"9000 9000 0",
	}, "\n")
	if out != want {
		t.Fatalf("got\n%s\nwant\n%s", out, want)
	}
}
