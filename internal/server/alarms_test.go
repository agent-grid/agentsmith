package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

const alarmToken = "1234567890:OBVIOUSLY-FAKE-TEST-TOKEN-0000"

// alarmEnv is a server with a fake clock and a fake Telegram.
type alarmEnv struct {
	*testEnv
	asked   []string          // methods, in order
	bodies  []string          // of sendMessage
	answers map[string]string // by method, instead of the usual one
	once    map[string]string // the same, for one request
	cut     bool              // the network is down
}

func newAlarmEnv(t *testing.T, adjust func(*Config)) *alarmEnv {
	e := &alarmEnv{testEnv: newTestEnvWith(t, adjust), answers: map[string]string{}}
	e.freeze()
	e.srv.alarms.rt = e
	return e
}

func (e *alarmEnv) RoundTrip(r *http.Request) (*http.Response, error) {
	method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	body, _ := io.ReadAll(r.Body)
	e.asked = append(e.asked, method)
	if e.cut {
		return nil, errors.New("no route for " + r.URL.String())
	}
	answer := map[string]string{
		"getMe":         `{"ok":true,"result":{"id":5,"username":"fake_bot","can_join_groups":true}}`,
		"getUpdates":    `{"ok":true,"result":[]}`,
		"getChatMember": `{"ok":true,"result":{"status":"member"}}`,
		"getChat":       `{"ok":true,"result":{"permissions":{"can_send_messages":true}}}`,
		"sendMessage":   `{"ok":true,"result":{"message_id":1,"chat":{"id":-100}}}`,
	}[method]
	if a, ok := e.answers[method]; ok {
		answer = a
	}
	if a, ok := e.once[method]; ok {
		answer = a
		delete(e.once, method)
	}
	if method == "sendMessage" {
		e.bodies = append(e.bodies, string(body))
	}
	status := 200
	var code struct {
		N int `json:"error_code"`
	}
	if json.Unmarshal([]byte(answer), &code) == nil && code.N != 0 {
		status = code.N
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer)), Request: r}, nil
}

// call wants status 200 and no secret in the answer.
func (e *alarmEnv) call(method, path string, body any) api.AlarmStatus {
	e.t.Helper()
	out := e.mustStatus(http.StatusOK, method, "/api/ui/alarms"+path, body)
	if strings.Contains(string(out), alarmToken) || strings.Contains(string(out), "-100") {
		e.t.Fatalf("%s %s gives a secret away: %s", method, path, out)
	}
	return decode[api.AlarmStatus](e.t, out)
}

func (e *alarmEnv) update(text, kind string) {
	b, _ := json.Marshal(map[string]any{"ok": true, "result": []any{map[string]any{"update_id": 7,
		"message": map[string]any{"text": text, "chat": map[string]any{"id": -100, "type": kind, "title": "CI\u202e alarms"}}}}})
	e.answers["getUpdates"] = string(b)
}

// code is the one-time code of a new link.
func (e *alarmEnv) code() string {
	e.t.Helper()
	st := e.call("POST", "/group", nil)
	if st.Setup == nil {
		e.t.Fatal("no link")
	}
	code, ok := strings.CutPrefix(st.Setup.Link, "https://t.me/fake_bot?startgroup=")
	if !ok || len(code) < 20 {
		e.t.Fatalf("link %q", st.Setup.Link)
	}
	return code
}

// connect does the first two steps.
func (e *alarmEnv) connect() {
	e.t.Helper()
	e.login()
	e.call("PUT", "/token", api.SetTokenRequest{Token: alarmToken})
	e.update("/start@fake_bot "+e.code(), "supergroup")
	if e.srv.findAlarmGroup(e.t.Context()) {
		e.t.Fatal("the group was not found")
	}
	e.asked = nil
}

func (e *alarmEnv) round(after time.Duration) []string {
	e.advance(after)
	e.asked = nil
	e.srv.alarmRound(e.t.Context())
	return e.asked
}

var checkAsks = []string{"getMe", "getChatMember", "getChat"}

func TestAlarmSetup(t *testing.T) {
	e := newAlarmEnv(t, nil)
	e.mustStatus(http.StatusUnauthorized, "GET", "/api/ui/alarms", nil)
	e.login()
	if st := e.call("GET", "", nil); st.Missing != "token" || !st.Available {
		t.Fatalf("at first: %+v", st)
	}
	e.mustStatus(http.StatusBadRequest, "POST", "/api/ui/alarms/group", nil)
	e.mustStatus(http.StatusBadRequest, "POST", "/api/ui/alarms/test", nil)
	if got := e.round(time.Hour); len(got) > 0 || e.srv.findAlarmGroup(t.Context()) {
		t.Fatalf("asked %v without a token", got)
	}

	if st := e.call("PUT", "/token", api.SetTokenRequest{Token: " " + alarmToken + "\n"}); st.Missing != "group" || st.Bot != "fake_bot" {
		t.Fatalf("with a token: %+v", st)
	}
	if got := e.round(time.Hour); len(got) > 0 {
		t.Fatalf("asked %v without a group", got)
	}

	// Only /start with the code in a group counts.
	code := e.code()
	for _, x := range [][2]string{{"/start@fake_bot WRONG", "group"}, {"/start@fake_bot " + code, "private"}, {"/start@other_bot " + code, "group"}, {code, "group"}} {
		e.update(x[0], x[1])
		if !e.srv.findAlarmGroup(t.Context()) || e.call("GET", "", nil).Group != "" {
			t.Fatalf("%q in a %s chat was taken", x[0], x[1])
		}
	}
	e.update("/start@fake_bot "+code, "group")
	if e.srv.findAlarmGroup(t.Context()) {
		t.Fatal("still looking")
	}
	st := e.call("GET", "", nil)
	if st.Missing != "test" || st.Setup != nil || st.LastCheck == nil || st.LastCheck.Problem != "" || !strings.HasPrefix(st.Group, "CI") || strings.Contains(st.Group, "\u202e") {
		t.Fatalf("with a group: %+v", st)
	}
	e.asked = nil
	if e.srv.findAlarmGroup(t.Context()); len(e.asked) > 0 {
		t.Fatalf("the code was used up, but it asked %v", e.asked)
	}

	st = e.call("POST", "/test", nil)
	if st.Missing != "" || st.LastSentAt == nil || st.LastFailure != nil {
		t.Fatalf("after the test: %+v", st)
	}
	if len(e.bodies) != 1 || !strings.Contains(e.bodies[0], "This is a test from AgentSmith") || !strings.Contains(e.bodies[0], `"disable_notification":false`) {
		t.Fatalf("sent %q", e.bodies)
	}

}

// The file that holds the token is only for the server's account.
func TestAlarmTokenFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no file modes")
	}
	e := newAlarmEnv(t, nil)
	e.connect()
	db := filepath.Join(e.srv.Cfg.DataDir, dbFileName)
	files, err := filepath.Glob(db + "*") // with SQLite's own files beside it
	if err != nil || !slices.Contains(files, db) {
		t.Fatal(files, err)
	}
	holds := false
	for _, f := range files {
		info, err := os.Stat(f)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", filepath.Base(f), info.Mode(), err)
		}
		b, err := os.ReadFile(f)
		holds = holds || err == nil && strings.Contains(string(b), alarmToken)
	}
	if !holds {
		t.Error("the token is in none of them")
	}
}

// No answer has the token again: not those of the alarms (call looks at each),
// nor the settings and the start page's.
func TestAlarmTokenNotShownAgain(t *testing.T) {
	e := newAlarmEnv(t, nil)
	e.connect()
	e.call("GET", "", nil)
	e.call("POST", "/test", nil)
	for _, path := range []string{"/api/ui/settings", "/api/ui/overview", "/api/ui/alarms/token"} {
		if _, out := e.do("GET", path, nil); strings.Contains(string(out), alarmToken) {
			t.Errorf("%s shows it", path)
		}
	}
}

// Neither the token nor the one-time code is logged, whatever goes wrong.
func TestAlarmTokenNotLogged(t *testing.T) {
	e := newAlarmEnv(t, nil)
	logs := e.captureLogs()
	e.login()
	put := func() { e.do("PUT", "/api/ui/alarms/token", api.SetTokenRequest{Token: alarmToken}) }
	e.cut = true
	put()
	e.cut = false
	put()
	code := e.code()
	e.srv.findAlarmGroup(t.Context())
	e.update("/start "+code, "group")
	e.srv.findAlarmGroup(t.Context())
	e.cut = true
	e.round(10 * time.Minute)
	e.call("POST", "/test", nil)
	out := logs.String()
	if !strings.Contains(out, "the alarm channel failed") || !strings.Contains(out, "alarm bot set") {
		t.Fatalf("the log lacks what the test is about: %s", out)
	}
	if strings.Contains(out, alarmToken) || strings.Contains(out, "OBVIOUSLY") || strings.Contains(out, code) {
		t.Fatalf("a secret in the log: %s", out)
	}
}

func (e *alarmEnv) settings() (set alarmSettings) {
	e.t.Helper()
	if _, err := e.st.GetSetting(e.t.Context(), store.SettingAlarms, &set); err != nil {
		e.t.Fatal(err)
	}
	return set
}

// A token that isn't confirmed isn't stored, and the answer never repeats it.
func TestAlarmTokenRefused(t *testing.T) {
	e := newAlarmEnv(t, nil)
	e.login()
	for _, c := range []struct {
		name, token, me string
		cut             bool
		status          int
	}{
		{"form", "hello", "", false, 400},
		{"unknown", alarmToken, `{"ok":false,"error_code":401,"description":"Unauthorized"}`, false, 400},
		{"no groups", alarmToken, `{"ok":true,"result":{"id":5,"username":"fake_bot","can_join_groups":false}}`, false, 400},
		{"unclear", alarmToken, `{}`, false, 502},
		{"unreachable", alarmToken, "", true, 502},
	} {
		if e.cut = c.cut; c.me != "" {
			e.answers["getMe"] = c.me
		}
		out := e.mustStatus(c.status, "PUT", "/api/ui/alarms/token", api.SetTokenRequest{Token: c.token})
		if strings.Contains(string(out), c.token) || strings.Contains(string(out), "api.telegram.org") {
			t.Errorf("%s: %s", c.name, out)
		}
		if _, has, err := e.st.GetSecret(t.Context(), store.SecretTelegram); has || err != nil {
			t.Fatalf("%s: stored (%v)", c.name, err)
		}
	}
}

// The code ends after 10 minutes, and a new one ends the old one.
func TestAlarmCodeEnds(t *testing.T) {
	e := newAlarmEnv(t, nil)
	e.login()
	e.call("PUT", "/token", api.SetTokenRequest{Token: alarmToken})
	old := e.code()
	if e.code() == old {
		t.Fatal("the same code twice")
	}
	e.update("/start "+old, "group")
	if !e.srv.findAlarmGroup(t.Context()) || e.settings().Address != "" {
		t.Fatal("an old code was taken")
	}
	e.update("/start "+e.code(), "group")
	e.advance(alarmSetupFor)
	e.asked = nil
	if e.srv.findAlarmGroup(t.Context()) || len(e.asked) > 0 || e.settings().Address != "" || e.call("GET", "", nil).Setup != nil {
		t.Fatalf("an expired code still works: asked %v", e.asked)
	}
}

func TestAlarmCheck(t *testing.T) {
	e := newAlarmEnv(t, nil)
	e.connect()
	if got := e.round(9 * time.Minute); len(got) > 0 {
		t.Fatalf("asked %v after 9 minutes", got)
	}
	if got := e.round(time.Minute); !slices.Equal(got, checkAsks) {
		t.Fatalf("asked %v, want %v", got, checkAsks)
	}
	e.answers["getChatMember"] = `{"ok":true,"result":{"status":"left"}}`
	e.round(10 * time.Minute)
	if c := e.call("GET", "", nil).LastCheck; c == nil || c.Problem != "group" || !c.At.Equal(e.now()) {
		t.Fatalf("left the group: %+v", c)
	}
	delete(e.answers, "getChatMember")

	// Telegram names a time to wait: nothing before it is over.
	e.answers["getMe"] = `{"ok":false,"error_code":429,"parameters":{"retry_after":1200}}`
	e.round(10 * time.Minute)
	delete(e.answers, "getMe")
	if got := e.round(15 * time.Minute); len(got) > 0 {
		t.Fatalf("asked %v during the wait", got)
	}
	if out := e.mustStatus(http.StatusTooManyRequests, "POST", "/api/ui/alarms/test", nil); len(e.asked) > 0 {
		t.Fatalf("asked %v during the wait: %s", e.asked, out)
	}
	if got := e.round(5 * time.Minute); !slices.Equal(got, checkAsks) {
		t.Fatalf("asked %v after the wait", got)
	}
	if len(e.bodies) > 0 {
		t.Fatalf("the check posted %q", e.bodies)
	}
}

func TestAlarmTestMessage(t *testing.T) {
	e := newAlarmEnv(t, nil)
	e.connect()
	// An answer that names no message confirms nothing.
	e.answers["sendMessage"] = `{"ok":true,"result":{}}`
	if st := e.call("POST", "/test", nil); st.Missing != "test" || st.LastSentAt != nil || st.LastFailure == nil || st.LastFailure.Problem != "unclear" {
		t.Fatalf("unclear: %+v", st)
	}
	delete(e.answers, "sendMessage")
	if st := e.call("POST", "/test", nil); st.Missing != "" || st.LastFailure != nil {
		t.Fatalf("confirmed: %+v", st)
	}
}

// Removed from the group after all was well: the next check says so, and so
// does a test message at once. Neither leaves the last check green.
func TestAlarmBotRemovedFromGroup(t *testing.T) {
	for _, by := range []string{"check", "test"} {
		t.Run(by, func(t *testing.T) {
			e := newAlarmEnv(t, nil)
			e.connect()
			if st := e.call("POST", "/test", nil); st.Missing != "" {
				t.Fatalf("before: %+v", st)
			}
			e.answers["getChatMember"] = `{"ok":true,"result":{"status":"kicked"}}`
			e.answers["sendMessage"] = `{"ok":false,"error_code":403}`
			var st api.AlarmStatus
			if by == "check" {
				e.round(10 * time.Minute)
				st = e.call("GET", "", nil)
			} else {
				e.advance(time.Minute)
				st = e.call("POST", "/test", nil)
			}
			if st.Missing != "check" || st.LastCheck == nil || st.LastCheck.Problem != "group" || !st.LastCheck.At.Equal(e.now()) {
				t.Fatalf("after: %+v, last check %+v", st, st.LastCheck)
			}
		})
	}
}

// The group becomes a supergroup: the status says so, and what was confirmed
// at the old id counts no more.
func TestAlarmGroupMoved(t *testing.T) {
	const moved = `{"ok":false,"error_code":400,"parameters":{"migrate_to_chat_id":-200}}`
	ready := func(t *testing.T) *alarmEnv {
		e := newAlarmEnv(t, nil)
		e.connect()
		e.call("POST", "/test", nil)
		e.once = map[string]string{}
		return e
	}
	t.Run("found by the check", func(t *testing.T) {
		e := ready(t)
		e.once["getChatMember"] = moved
		e.round(10 * time.Minute)
		st := e.call("GET", "", nil)
		if e.settings().Address != "-200" || st.MovedAt == nil || !st.MovedAt.Equal(e.now()) || st.LastSentAt != nil || st.Missing != "test" || !st.LastCheck.At.Equal(e.now()) {
			t.Fatalf("%q %+v", e.settings().Address, st)
		}
	})
	t.Run("and nothing works there", func(t *testing.T) {
		e := ready(t)
		e.answers["getChatMember"] = moved
		e.round(10 * time.Minute)
		if st := e.call("GET", "", nil); st.MovedAt == nil || st.Missing != "check" || st.LastCheck.Problem == "" || st.LastSentAt != nil {
			t.Fatalf("%+v, last check %+v", st, st.LastCheck)
		}
	})
	t.Run("found by a message", func(t *testing.T) {
		e := ready(t)
		e.once["sendMessage"] = moved
		e.answers["sendMessage"] = `{"ok":true,"result":{"message_id":2,"chat":{"id":-200}}}`
		e.advance(time.Minute)
		st := e.call("POST", "/test", nil)
		if e.settings().Address != "-200" || st.MovedAt == nil || st.Missing != "" || !st.LastSentAt.Equal(e.now()) || !st.LastCheck.At.Equal(e.now()) {
			t.Fatalf("%q %+v", e.settings().Address, st)
		}
	})
}

// A public group is taken and named as one, a channel is not taken.
func TestAlarmGroupPublicOrChannel(t *testing.T) {
	e := newAlarmEnv(t, nil)
	e.connect()
	if e.call("GET", "", nil).Public {
		t.Fatal("a private group shows as public")
	}
	e.answers["getChat"] = `{"ok":true,"result":{"username":"ci_alarms","permissions":{"can_send_messages":true}}}`
	e.round(10 * time.Minute)
	if st := e.call("GET", "", nil); !st.Public || st.Missing != "test" {
		t.Fatalf("public: %+v", st)
	}

	before := e.settings()
	e.answers["getUpdates"] = `{"ok":true,"result":[{"update_id":9,"channel_post":{"text":"/start@fake_bot ` + e.code() + `","chat":{"id":-300,"type":"channel","title":"News"}}}]}`
	for range 2 { // it stays until the page has seen it
		if !e.srv.findAlarmGroup(t.Context()) {
			t.Fatal("the search ended")
		}
		e.answers["getUpdates"] = `{"ok":true,"result":[]}`
	}
	if st := e.call("GET", "", nil); st.Setup == nil || st.Setup.Problem != "channel" || e.settings().Address != before.Address {
		t.Fatalf("channel: %+v", st)
	}
}

// The same bot's new token keeps the group; another bot's doesn't. Removing
// needs the password and leaves nothing.
func TestAlarmTokenChange(t *testing.T) {
	e := newAlarmEnv(t, nil)
	e.connect()
	e.call("POST", "/test", nil)
	e.advance(time.Minute)
	// Until a check with the new token passed, neither group nor test counts.
	e.answers["getChatMember"] = `{"ok":true,"result":{"status":"left"}}`
	if st := e.call("PUT", "/token", api.SetTokenRequest{Token: alarmToken + "1"}); st.Missing != "check" || st.LastCheck == nil || st.LastCheck.Problem != "group" {
		t.Fatalf("same bot, check fails: %+v", st)
	}
	delete(e.answers, "getChatMember")
	e.once = map[string]string{"getChatMember": `{"ok":false,"error_code":429,"parameters":{"retry_after":60}}`}
	if st := e.call("PUT", "/token", api.SetTokenRequest{Token: alarmToken + "1"}); st.Missing != "check" {
		t.Fatalf("same bot, Telegram wants to wait: %+v", st)
	}
	if st := e.call("PUT", "/token", api.SetTokenRequest{Token: alarmToken + "2"}); st.Missing != "check" || st.LastCheck != nil {
		t.Fatalf("same bot, no check possible yet: %+v", st)
	}
	e.round(time.Minute)
	if st := e.call("GET", "", nil); st.Missing != "" || st.LastCheck == nil || !st.LastCheck.At.Equal(e.now()) {
		t.Fatalf("same bot, check passed: %+v", st)
	}
	e.answers["getMe"] = `{"ok":true,"result":{"id":6,"username":"other_bot","can_join_groups":true}}`
	if st := e.call("PUT", "/token", api.SetTokenRequest{Token: alarmToken}); st.Missing != "group" || st.Group != "" || st.LastSentAt != nil {
		t.Fatalf("other bot: %+v", st)
	}
	e.mustStatus(http.StatusUnauthorized, "DELETE", "/api/ui/alarms/token", api.ClearTokenRequest{Password: "wrong"})
	if _, has, _ := e.st.GetSecret(t.Context(), store.SecretTelegram); !has {
		t.Fatal("removed with a wrong password")
	}
	st := e.call("DELETE", "/token", api.ClearTokenRequest{Password: testPassword})
	if _, has, err := e.st.GetSecret(t.Context(), store.SecretTelegram); has || err != nil || st.Missing != "token" || e.settings().Address != "" {
		t.Fatalf("after removing: %+v %v %v", st, has, err)
	}
}

// A demo or development server asks Telegram nothing, also with a stored token.
func TestAlarmsNeverFromDemoOrDev(t *testing.T) {
	for name, adjust := range map[string]func(*Config){"demo": func(c *Config) { c.Demo = true }, "dev": func(c *Config) { c.Dev = true }} {
		t.Run(name, func(t *testing.T) {
			e := newAlarmEnv(t, adjust)
			if err := errors.Join(e.st.PutSecret(t.Context(), store.SecretTelegram, alarmToken),
				e.st.PutSetting(t.Context(), store.SettingAlarms, alarmSettings{BotID: 5, Bot: "fake_bot", Address: "-100"})); err != nil {
				t.Fatal(err)
			}
			e.login()
			if e.call("GET", "", nil).Available {
				t.Error("it says that it can send")
			}
			for _, x := range [][2]string{{"PUT", "/token"}, {"DELETE", "/token"}, {"POST", "/group"}, {"POST", "/test"}} {
				e.mustStatus(http.StatusForbidden, x[0], "/api/ui/alarms"+x[1], api.SetTokenRequest{Token: alarmToken})
			}
			ctx, stop := context.WithCancel(t.Context())
			e.srv.startAlarms(ctx)
			time.Sleep(50 * time.Millisecond)
			stop()
			if len(e.asked) > 0 {
				t.Errorf("asked %v", e.asked)
			}
		})
	}
}
