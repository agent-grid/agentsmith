package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

const alarmToken = "1234567890:OBVIOUSLY-FAKE-TEST-TOKEN-0000"

// alarmEnv is a server with a fake clock and a fake Telegram.
type alarmEnv struct {
	*testEnv
	asked   []string                             // methods, in order
	bodies  []string                             // of sendMessage
	answers map[string]string                    // by method, instead of the usual one
	once    map[string]string                    // the same, for one request
	cut     bool                                 // the network is down
	during  func(r *http.Request, method string) // while a request is under way
}

func newAlarmEnv(t *testing.T, adjust func(*Config)) *alarmEnv {
	e := &alarmEnv{testEnv: newTestEnvWith(t, adjust), answers: map[string]string{}}
	e.freeze()
	e.srv.alarms.rt = e
	return e
}

// machines are those that the alarms find, by id.
func (e *alarmEnv) machines(ids ...string) {
	e.srv.alarms.fleet = func(context.Context, alarmSettings) (alarmFleet, error) {
		f := alarmFleet{names: map[string]api.AlarmMachine{}, stopped: map[string]bool{}}
		for _, id := range ids {
			f.names[id], f.stopped[id] = api.AlarmMachine{ID: id, Short: id}, false
		}
		return f, nil
	}
}

func (e *alarmEnv) RoundTrip(r *http.Request) (*http.Response, error) {
	method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	body, _ := io.ReadAll(r.Body)
	e.asked = append(e.asked, method)
	if e.during != nil {
		e.during(r, method)
	}
	if err := r.Context().Err(); err != nil && method == "sendMessage" {
		return nil, err
	}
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
	st, err := e.ask(method, path, body)
	if err != nil {
		e.t.Fatal(err)
	}
	return st
}

// ask is call for a goroutine, which must not stop the test: it returns the error.
func (e *alarmEnv) ask(method, path string, body any) (st api.AlarmStatus, err error) {
	resp, out, err := e.try(method, "/api/ui/alarms"+path, body)
	if err != nil {
		return st, err
	}
	if resp.StatusCode != http.StatusOK {
		return st, fmt.Errorf("%s %s: status %d: %s", method, path, resp.StatusCode, out)
	}
	if strings.Contains(string(out), alarmToken) || strings.Contains(string(out), "-100") {
		return st, fmt.Errorf("%s %s gives a secret away: %s", method, path, out)
	}
	if err := json.Unmarshal(out, &st); err != nil {
		return st, fmt.Errorf("%s %s: %w: %s", method, path, err, out)
	}
	return st, nil
}

func (e *alarmEnv) update(text, kind string) {
	b, _ := json.Marshal(map[string]any{"ok": true, "result": []any{map[string]any{"update_id": 7,
		"message": map[string]any{"text": text, "chat": map[string]any{"id": -100, "type": kind, "title": "CI\u202e alarms"}}}}})
	e.answers["getUpdates"] = string(b)
}

// code is the one-time code of a new link.
func (e *alarmEnv) code() string {
	e.t.Helper()
	st := e.call("POST", "/group", api.AlarmConfirm{Password: testPassword})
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
	e.call("PUT", "/token", api.AlarmToken{Token: alarmToken, Password: testPassword})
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
	e.mustStatus(http.StatusBadRequest, "POST", "/api/ui/alarms/group", api.AlarmConfirm{})
	e.mustStatus(http.StatusBadRequest, "POST", "/api/ui/alarms/test", nil)
	if got := e.round(time.Hour); len(got) > 0 || e.srv.findAlarmGroup(t.Context()) {
		t.Fatalf("asked %v without a token", got)
	}

	if st := e.call("PUT", "/token", api.AlarmToken{Token: " " + alarmToken + "\n"}); st.Missing != "group" || st.Bot != "fake_bot" {
		t.Fatalf("with a token: %+v", st)
	}
	if got := e.round(time.Hour); len(got) > 0 {
		t.Fatalf("asked %v without a group", got)
	}

	code := e.code()
	e.update("/start@fake_bot WRONG", "group")
	if !e.srv.findAlarmGroup(t.Context()) || e.call("GET", "", nil).Group != "" {
		t.Fatal("another code was taken")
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
	if st.Missing != "enable" || st.LastSentAt == nil || st.LastFailure != nil {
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
	put := func() { e.do("PUT", "/api/ui/alarms/token", api.AlarmToken{Token: alarmToken, Password: testPassword}) }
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
		out := e.mustStatus(c.status, "PUT", "/api/ui/alarms/token", api.AlarmToken{Token: c.token, Password: testPassword})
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
	e.call("PUT", "/token", api.AlarmToken{Token: alarmToken, Password: testPassword})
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
	if x := e.call("GET", "", nil).Setup; x == nil || x.Link != "" || x.Problem != "expired" {
		t.Fatalf("the status before the next search: %+v", x)
	}
	e.asked = nil
	if e.srv.findAlarmGroup(t.Context()) || len(e.asked) > 0 || e.settings().Address != "" {
		t.Fatalf("an expired code still works: asked %v", e.asked)
	}
	if x := e.call("GET", "", nil).Setup; x == nil || x.Link != "" || x.Problem != "expired" {
		t.Fatalf("the status doesn't say so: %+v", x)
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
	if st := e.call("POST", "/test", nil); st.Missing != "enable" || st.LastFailure != nil {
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
			if st := e.call("POST", "/test", nil); st.Missing != "enable" {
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
		if e.settings().Address != "-200" || st.MovedAt == nil || st.Missing != "enable" || !st.LastSentAt.Equal(e.now()) || !st.LastCheck.At.Equal(e.now()) {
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

}

// The code seen anywhere but where the link puts it ends at once: whoever read
// it there can't bring in a group any more.
func TestAlarmCodeSeenElsewhere(t *testing.T) {
	const post = `{"ok":true,"result":[{"update_id":9,"channel_post":{"%s":"%s","chat":{"id":-300,"type":"channel","title":"News"}}}]}`
	for name, c := range map[string]struct{ kind, text, problem string }{
		"channel":         {"", "/start@fake_bot CODE", "channel"},
		"channel, quoted": {"", "use CODE please", "channel"},
		"private chat":    {"private", "/start CODE", "seen"},
		"another bot":     {"group", "/start@other_bot CODE", "seen"},
		"without command": {"group", "CODE", "seen"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAlarmEnv(t, nil)
			e.connect()
			before, code := e.settings(), e.code()
			text := strings.Replace(c.text, "CODE", code, 1)
			if e.update(text, c.kind); c.kind == "" {
				e.answers["getUpdates"] = fmt.Sprintf(post, "text", text)
			}
			if e.srv.findAlarmGroup(t.Context()) {
				t.Fatal("the search goes on")
			}
			if x := e.call("GET", "", nil).Setup; x == nil || x.Link != "" || x.Problem != c.problem {
				t.Fatalf("status: %+v", x)
			}
			e.update("/start@fake_bot "+code, "group")
			if e.asked = nil; e.srv.findAlarmGroup(t.Context()) || len(e.asked) > 0 || fmt.Sprint(e.settings()) != fmt.Sprint(before) {
				t.Fatalf("the code still works: %+v", e.settings())
			}
			if e.code() == code {
				t.Fatal("the same code again")
			}
		})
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
	if st := e.call("PUT", "/token", api.AlarmToken{Token: alarmToken + "1", Password: testPassword}); st.Missing != "check" || st.LastCheck == nil || st.LastCheck.Problem != "group" {
		t.Fatalf("same bot, check fails: %+v", st)
	}
	delete(e.answers, "getChatMember")
	e.once = map[string]string{"getChatMember": `{"ok":false,"error_code":429,"parameters":{"retry_after":60}}`}
	if st := e.call("PUT", "/token", api.AlarmToken{Token: alarmToken + "1", Password: testPassword}); st.Missing != "check" {
		t.Fatalf("same bot, Telegram wants to wait: %+v", st)
	}
	if st := e.call("PUT", "/token", api.AlarmToken{Token: alarmToken + "2", Password: testPassword}); st.Missing != "check" || st.LastCheck != nil {
		t.Fatalf("same bot, no check possible yet: %+v", st)
	}
	e.round(time.Minute)
	if st := e.call("GET", "", nil); st.Missing != "enable" || st.LastCheck == nil || !st.LastCheck.At.Equal(e.now()) {
		t.Fatalf("same bot, check passed: %+v", st)
	}
	e.answers["getMe"] = `{"ok":true,"result":{"id":6,"username":"other_bot","can_join_groups":true}}`
	if st := e.call("PUT", "/token", api.AlarmToken{Token: alarmToken, Password: testPassword}); st.Missing != "group" || st.Group != "" || st.LastSentAt != nil {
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
				e.mustStatus(http.StatusForbidden, x[0], "/api/ui/alarms"+x[1], api.AlarmToken{Token: alarmToken, Password: testPassword})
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

// The newest test counts: one that fails after a confirmed one is what is
// missing, and the next look at the status still says so.
func TestAlarmLaterTestFails(t *testing.T) {
	e := newAlarmEnv(t, nil)
	e.connect()
	e.call("POST", "/test", nil)
	e.answers["sendMessage"] = `{"ok":false,"error_code":400}`
	e.call("POST", "/test", nil)
	if st := e.call("GET", "", nil); st.Missing != "test" || st.LastFailure == nil || st.LastFailure.Problem != "refused" || st.LastCheck.Problem != "" {
		t.Fatalf("%+v", st)
	}
}

// A write that fails, or a request that ends, leaves the old token and group
// with what was confirmed for them, never a part of the new ones.
func TestAlarmChangeIsWhole(t *testing.T) {
	stored := func(e *alarmEnv) string {
		set, st, token, _, err := e.srv.alarmConfig(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%+v %v %v %s", set, st.SentAt, st.Check, token)
	}
	ready := func(t *testing.T) *alarmEnv {
		e := newAlarmEnv(t, nil)
		e.connect()
		e.call("POST", "/test", nil)
		e.answers["getMe"] = `{"ok":true,"result":{"id":6,"username":"other_bot","can_join_groups":true}}`
		return e
	}
	other := api.AlarmToken{Token: alarmToken + "1", Password: testPassword}
	for _, table := range []string{"secrets", "settings", "state"} {
		t.Run("write to "+table+" fails", func(t *testing.T) {
			e := ready(t)
			before := stored(e)
			e.code()
			if _, err := e.st.DB.Exec(`CREATE TRIGGER no_write BEFORE UPDATE ON ` + table + ` BEGIN SELECT RAISE(ABORT, 'no'); END`); err != nil {
				t.Fatal(err)
			}
			e.mustStatus(http.StatusInternalServerError, "PUT", "/api/ui/alarms/token", other)
			if got := stored(e); got != before {
				t.Errorf("after the token: %s, want %s", got, before)
			}
			link := e.srv.alarms.setup.Load()
			if link == nil || link.ended {
				t.Fatal("the link is gone, though nothing changed")
			}
			e.update("/start "+link.code, "group")
			e.answers["getUpdates"] = strings.Replace(e.answers["getUpdates"], "-100", "-500", 1)
			e.srv.findAlarmGroup(t.Context())
			if got := stored(e); got != before {
				t.Errorf("after the group: %s, want %s", got, before)
			}
			if x := e.call("GET", "", nil).Setup; x == nil || x.Link != "" || x.Problem != "unsaved" {
				t.Errorf("the status doesn't name the cause: %+v", x)
			}
		})
	}
	t.Run("the browser leaves during the write", func(t *testing.T) {
		e := ready(t)
		before := stored(e)
		// The last of the three writes takes seconds, unless it is ended.
		for _, q := range []string{`CREATE VIEW slow AS WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 100000000) SELECT count(*) AS c FROM n`,
			`CREATE TRIGGER slow_write AFTER UPDATE ON state WHEN NEW.key = 'alarms' BEGIN SELECT c FROM slow; END`} {
			if _, err := e.st.DB.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		ctx, leave := context.WithCancel(t.Context())
		e.during = func(*http.Request, string) { time.AfterFunc(500*time.Millisecond, leave) }
		e.leaving(ctx, "PUT", "/token", other)
		e.srv.alarms.mu.Lock()
		defer e.srv.alarms.mu.Unlock()
		if got := stored(e); got != before {
			t.Errorf("%s, want %s", got, before)
		}
	})
	t.Run("the browser leaves", func(t *testing.T) {
		e := ready(t)
		before := stored(e)
		ctx, leave := context.WithCancel(t.Context())
		e.during = func(r *http.Request, _ string) { leave(); <-r.Context().Done() }
		e.leaving(ctx, "PUT", "/token", other)
		e.srv.alarms.mu.Lock() // the handler is through with it
		defer e.srv.alarms.mu.Unlock()
		if got := stored(e); got != before {
			t.Errorf("%s, want %s", got, before)
		}
	})
}

// leaving sends a request whose browser goes away before the answer.
func (e *alarmEnv) leaving(ctx context.Context, method, path string, body any) {
	e.t.Helper()
	var raw io.Reader // none for nil: a server sees that the browser left only once a body is read
	if body != nil {
		b, _ := json.Marshal(body)
		raw = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, e.ts.URL+"/api/ui/alarms"+path, raw)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", e.ts.URL)
	if resp, err := e.client.Do(req); err == nil {
		resp.Body.Close()
		e.t.Fatal("it was answered")
	}
}

// The browser leaves while a test message is under way: how it ended is kept.
func TestAlarmTestOutlivesTheBrowser(t *testing.T) {
	for name, answer := range map[string]string{"": "", "refused": `{"ok":false,"error_code":400}`} {
		t.Run(name, func(t *testing.T) {
			e := newAlarmEnv(t, nil)
			e.connect()
			e.call("POST", "/test", nil)
			first := *e.call("GET", "", nil).LastSentAt
			e.advance(time.Minute)
			if answer != "" {
				e.answers["sendMessage"] = answer
			}
			ctx, leave := context.WithCancel(t.Context())
			e.during = func(_ *http.Request, method string) {
				if method == "sendMessage" {
					leave()
					time.Sleep(100 * time.Millisecond)
				}
			}
			e.leaving(ctx, "POST", "/test", nil)
			var st api.AlarmStatus
			for range 100 {
				if st = e.call("GET", "", nil); st.LastFailure != nil || !st.LastSentAt.Equal(first) {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if name == "" && (st.LastFailure != nil || !st.LastSentAt.Equal(e.now())) || name != "" && (st.LastFailure == nil || st.LastFailure.Problem != name || st.Missing != "test") {
				t.Fatalf("%+v", st)
			}
		})
	}
}

// One that the server itself cuts off may have arrived: not confirmed.
func TestAlarmMessageCutOff(t *testing.T) {
	e := newAlarmEnv(t, nil)
	e.connect()
	set, st, token, _, err := e.srv.alarmConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	e.during = func(r *http.Request, _ string) { stop(); <-r.Context().Done() }
	e.cut = true
	ch := e.srv.alarmChannel(token, set)
	if e.srv.sendAlarm(ctx, ch, &set, &st, "x", false) {
		t.Fatal("confirmed")
	}
	if got := e.call("GET", "", nil).LastFailure; got == nil || got.Problem != "unclear" {
		t.Fatalf("%+v", got)
	}
}

// While Telegram takes its time the status answers, and a second request waits
// its turn: never two at once.
func TestAlarmRequestsAtOnce(t *testing.T) {
	e := newAlarmEnv(t, nil)
	e.connect()
	under, most := 0, 0
	var mu sync.Mutex
	arrived, answer := make(chan struct{}, 8), make(chan struct{})
	e.during = func(_ *http.Request, method string) {
		mu.Lock()
		under++
		most = max(most, under)
		mu.Unlock()
		if method == "sendMessage" {
			arrived <- struct{}{}
			<-answer
		}
		mu.Lock()
		under--
		mu.Unlock()
	}
	var all sync.WaitGroup
	finish := sync.OnceFunc(func() { close(answer); all.Wait() })
	defer finish() // also when a check stops the test
	sent := make(chan error, 2)
	for range 2 {
		all.Go(func() { _, err := e.ask("POST", "/test", nil); sent <- err })
	}
	select {
	case <-arrived:
	case err := <-sent:
		t.Fatalf("answered before Telegram did: %v", err)
	}
	type result struct {
		st  api.AlarmStatus
		err error
	}
	done := make(chan result, 1)
	all.Go(func() { st, err := e.ask("GET", "", nil); done <- result{st, err} })
	select {
	case got := <-done:
		if got.err != nil || got.st.Missing != "test" {
			t.Errorf("status: %+v", got)
		}
	case <-time.After(10 * time.Second):
		t.Error("the status waits for Telegram")
	}
	finish()
	for range 2 {
		if err := <-sent; err != nil {
			t.Error(err)
		}
	}
	if most != 1 || len(e.bodies) != 2 {
		t.Fatalf("%d at once, %d messages", most, len(e.bodies))
	}
}

// A wait holds for the bot it was named for, its new token included, and the
// one that a new token brings is kept too.
func TestAlarmTokenRespectsTheWait(t *testing.T) {
	const wait = `{"ok":false,"error_code":429,"parameters":{"retry_after":600}}`
	same := api.AlarmToken{Token: "5" + strings.Repeat("0", 5) + ":OBVIOUSLY-FAKE-TEST-TOKEN-0000", Password: testPassword}
	e := newAlarmEnv(t, nil)
	e.answers["getMe"] = strings.Replace(`{"ok":true,"result":{"id":ID,"username":"fake_bot","can_join_groups":true}}`, "ID", "500000", 1)
	e.connect()
	e.once = map[string]string{"sendMessage": wait}
	e.call("POST", "/test", nil)
	e.asked = nil
	e.mustStatus(http.StatusTooManyRequests, "PUT", "/api/ui/alarms/token", same)
	if len(e.asked) > 0 {
		t.Fatalf("asked %v during the wait", e.asked)
	}
	e.advance(10 * time.Minute)
	e.once["getMe"] = wait
	e.mustStatus(http.StatusTooManyRequests, "PUT", "/api/ui/alarms/token", same)
	e.asked = nil
	e.mustStatus(http.StatusTooManyRequests, "PUT", "/api/ui/alarms/token", same)
	if got := e.round(9 * time.Minute); len(got) > 0 {
		t.Fatalf("asked %v during the second wait", got)
	}
	e.advance(time.Minute)
	e.call("PUT", "/token", same)

	// A first token has no stored state; its wait is kept all the same.
	e = newAlarmEnv(t, nil)
	e.login()
	e.once = map[string]string{"getMe": wait}
	e.mustStatus(http.StatusTooManyRequests, "PUT", "/api/ui/alarms/token", same)
	e.asked = nil
	e.mustStatus(http.StatusTooManyRequests, "PUT", "/api/ui/alarms/token", same)
	if len(e.asked) > 0 {
		t.Fatalf("asked %v", e.asked)
	}
	e.call("PUT", "/token", api.AlarmToken{Token: alarmToken}) // another bot
}

// Once there is a group, turning the alarms away needs the admin password.
func TestAlarmPassword(t *testing.T) {
	e := newAlarmEnv(t, nil)
	e.login()
	e.call("PUT", "/token", api.AlarmToken{Token: alarmToken})
	st := e.call("POST", "/group", api.AlarmConfirm{})
	e.update("/start "+strings.TrimPrefix(st.Setup.Link, "https://t.me/fake_bot?startgroup="), "group")
	e.srv.findAlarmGroup(t.Context())
	before := e.settings()
	e.asked = nil
	for _, password := range []string{"", "wrong"} {
		for path, x := range map[string]struct {
			method string
			body   any
		}{"/token": {"PUT", api.AlarmToken{Token: alarmToken, Password: password}}, "/group": {"POST", api.AlarmConfirm{Password: password}}} {
			if out := e.mustStatus(http.StatusUnauthorized, x.method, "/api/ui/alarms"+path, x.body); !strings.Contains(string(out), "wrong_password") {
				t.Errorf("%s: %s", path, out)
			}
		}
	}
	if len(e.asked) > 0 || fmt.Sprint(e.settings()) != fmt.Sprint(before) || e.call("GET", "", nil).Setup != nil {
		t.Fatalf("something changed: asked %v, %+v", e.asked, e.settings())
	}
	e.call("POST", "/group", api.AlarmConfirm{Password: testPassword})
	e.call("PUT", "/token", api.AlarmToken{Token: alarmToken, Password: testPassword})
}

// A search that ends without a group doesn't look like one that found the group
// before: only a found one gives a new group_at.
func TestAlarmGroupFoundOrNot(t *testing.T) {
	e := newAlarmEnv(t, nil)
	e.connect()
	first := e.call("GET", "", nil).GroupAt
	if first == nil || !first.Equal(e.now()) {
		t.Fatalf("found at %v", first)
	}
	e.advance(time.Minute)
	same := func(when string) {
		t.Helper()
		if st := e.call("GET", "", nil); st.Setup != nil || st.GroupAt == nil || !st.GroupAt.Equal(*first) {
			t.Errorf("%s: %+v", when, st)
		}
	}
	e.code()
	e.srv.alarms.setup.Store(nil) // as after a restart
	same("restart")
	e.code()
	e.call("PUT", "/token", api.AlarmToken{Token: alarmToken + "1", Password: testPassword})
	same("a new token of the same bot")
	e.update("/start@fake_bot "+e.code(), "group")
	e.srv.findAlarmGroup(t.Context())
	if st := e.call("GET", "", nil); st.GroupAt == nil || !st.GroupAt.Equal(e.now()) {
		t.Errorf("found again: %+v", st)
	}
}

// A code that Telegram brings only after the link's end is not taken.
func TestAlarmCodeTooLate(t *testing.T) {
	e := newAlarmEnv(t, nil)
	e.connect()
	before := fmt.Sprint(e.settings())
	e.update("/start@fake_bot "+e.code(), "group")
	e.answers["getUpdates"] = strings.Replace(e.answers["getUpdates"], "-100", "-500", 1)
	e.during = func(*http.Request, string) { e.advance(alarmSetupFor) }
	if e.srv.findAlarmGroup(t.Context()) || fmt.Sprint(e.settings()) != before {
		t.Fatalf("taken: %+v", e.settings())
	}
	if x := e.call("GET", "", nil).Setup; x == nil || x.Problem != "expired" {
		t.Fatalf("%+v", x)
	}
}

// The status never shows a new group beside the link that found it.
func TestAlarmStatusIsWhole(t *testing.T) {
	e := newAlarmEnv(t, nil)
	e.connect()
	e.code()
	a := &e.srv.alarms
	set, st, token, _, err := e.srv.alarmConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	a.shown.Lock()
	set.Group = "NEW"
	if err := e.st.PutAlarmChannel(t.Context(), token, set, st, true); err != nil {
		t.Fatal(err)
	}
	got := make(chan api.AlarmStatus, 1)
	go func() {
		out, _ := e.srv.alarmStatus(t.Context())
		got <- out
	}()
	time.Sleep(50 * time.Millisecond)
	a.setup.Store(nil)
	a.shown.Unlock()
	if out := <-got; out.Group != "NEW" || out.Setup != nil {
		t.Fatalf("%q with %+v", out.Group, out.Setup)
	}
}

// Whoever began without a password, because there was no group, changes nothing
// once there is one.
func TestAlarmGroupSetMeanwhile(t *testing.T) {
	fresh := func(t *testing.T) (*alarmEnv, func()) {
		e := newAlarmEnv(t, nil)
		e.login()
		e.call("PUT", "/token", api.AlarmToken{Token: alarmToken})
		return e, func() {
			set, st, token, _, err := e.srv.alarmConfig(t.Context())
			set.Address, set.Group = "-100", "CI"
			if err = errors.Join(err, e.st.PutAlarmChannel(t.Context(), token, set, st, false)); err != nil {
				t.Error(err)
			}
		}
	}
	t.Run("token", func(t *testing.T) {
		e, group := fresh(t)
		e.during = func(*http.Request, string) { group() }
		e.answers["getMe"] = `{"ok":true,"result":{"id":6,"username":"other_bot","can_join_groups":true}}`
		e.mustStatus(http.StatusBadRequest, "PUT", "/api/ui/alarms/token", api.AlarmToken{Token: "99" + alarmToken})
		if set := e.settings(); set.Group != "CI" || set.BotID != 5 {
			t.Fatalf("%+v", set)
		}
	})
	t.Run("link", func(t *testing.T) {
		e, group := fresh(t)
		e.srv.alarms.mu.Lock()
		w, done := httptest.NewRecorder(), make(chan bool, 1)
		go func() {
			done <- e.srv.openAlarmSetup(w, httptest.NewRequest("POST", "/api/ui/alarms/group", strings.NewReader("{}")).WithContext(t.Context()))
		}()
		for waits := false; !waits; time.Sleep(time.Millisecond) { // past the password, before the change
			buf := make([]byte, 4<<20)
			for g := range strings.SplitSeq(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
				waits = waits || strings.Contains(g, ").openAlarmSetup") && strings.Contains(g, "sync.(*Mutex).Lock")
			}
		}
		group()
		e.srv.alarms.mu.Unlock()
		if <-done || w.Code != http.StatusBadRequest || e.srv.alarms.setup.Load() != nil {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})
}

// leftBody is a request's body whose browser leaves after it. As with a real
// connection, that is only noticed once the body was read to its end.
type leftBody struct {
	io.Reader
	leave func()
}

func (b leftBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		b.leave()
	}
	return n, err
}

// A test whose browser left while it waited its turn is not sent.
func TestAlarmTestLeftWhileWaiting(t *testing.T) {
	e := newAlarmEnv(t, nil)
	e.connect()
	ctx, leave := context.WithCancel(t.Context())
	r := httptest.NewRequest("POST", "/api/ui/alarms/test", leftBody{strings.NewReader("{}"), leave}).WithContext(ctx)
	if e.srv.testAlarms(httptest.NewRecorder(), r) || len(e.bodies) > 0 {
		t.Fatalf("sent %q", e.bodies)
	}
}
