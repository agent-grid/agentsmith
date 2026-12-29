package telegram

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const testToken = "1234567890:OBVIOUSLY-FAKE-TEST-TOKEN-0000"

// fake answers by method with a status and a body, and refuses any request that
// doesn't go to Telegram's own host over HTTPS.
type fake struct {
	t     *testing.T
	give  map[string][]string // method: answers, the last one stays
	calls []string
	in    []map[string]any
}

func (f *fake) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" || r.URL.Host != "api.telegram.org" || !strings.HasPrefix(r.URL.Path, "/bot"+testToken+"/") {
		f.t.Errorf("asked %s", r.URL)
	}
	method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		f.t.Error(err)
	}
	f.calls, f.in = append(f.calls, method), append(f.in, in)
	a := f.give[method]
	if len(a) == 0 {
		return nil, fmt.Errorf("Post %q: refused", r.URL)
	}
	if len(a) > 1 {
		f.give[method] = a[1:]
	}
	status := 200
	body := a[0]
	if n, err := fmt.Sscanf(body, "%d ", &status); n == 1 && err == nil {
		body = body[4:]
	}
	h := http.Header{"Location": {"https://example.com/" + testToken}}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

const sent = `{"ok":true,"result":{"message_id":7,"chat":{"id":-100}}}`

// Only Telegram's own confirmation counts as sent, and no error says more than
// its code: not the address, which holds the token, nor what Telegram wrote.
func TestSendIsConfirmedOrNot(t *testing.T) {
	says := `{"ok":false,"description":"` + testToken + ` in chat Secret","parameters":{"retry_after":120}}`
	for give, want := range map[string]Problem{
		sent:                          "",
		`{"result":{"message_id":7}}`: Unclear, // 200 without ok
		`{"ok":true}`:                 Unclear,
		`{"ok":true,"result":{}}`:     Unclear,
		`{"ok":true,"result":{"message_id":7,"chat":{"id":-5}}}`: Unclear, // another chat
		``: Unclear, `<html>`: Unclear, `[1]`: Unclear,
		"302 " + sent: Unclear, "500 " + says: Unclear, "201 " + sent: Unclear,
		"400 " + says: Refused, "401 " + says: Token, "404 " + says: Token, "403 " + says: NotInGroup, "409 " + says: Busy, "429 " + says: Wait,
	} {
		f := &fake{t: t, give: map[string][]string{"sendMessage": {give}}}
		err := New(testToken, f).Group(5, "-100").Send(t.Context(), "hi", true)
		if ProblemOf(err) != want || len(f.calls) != 1 {
			t.Errorf("%s: %v after %v, want %q", give, err, f.calls, want)
		}
		if err != nil && err.Error() != "telegram: "+string(want) {
			t.Errorf("the error says %q", err)
		}
		if f.in[0]["disable_notification"] != true || f.in[0]["parse_mode"] != nil {
			t.Errorf("sent %v", f.in[0])
		}
	}
	err := New(testToken, &fake{t: t}).Group(5, "-100").Send(t.Context(), "hi", false)
	if err == nil || err.Error() != "telegram: unreachable" || errors.Unwrap(err) != nil {
		t.Errorf("no answer: %v", err)
	}
	if err := New("../x", nil).Group(5, "-100").Send(t.Context(), "hi", false); ProblemOf(err) != Token {
		t.Errorf("a token of another form was used: %v", err)
	}
}

func TestWaitIsTelegramsOwn(t *testing.T) {
	for give, want := range map[string]time.Duration{
		`429 {"ok":false,"parameters":{"retry_after":3600}}`: time.Hour,
		`429 {"ok":false}`: defaultWait, `429 `: defaultWait,
		`429 {"ok":false,"parameters":{"retry_after":9223372036854775807}}`: 7 * 24 * time.Hour,
	} {
		_, err := New(testToken, &fake{t: t, give: map[string][]string{"getMe": {give}}}).Me(t.Context())
		var e *Error
		if !errors.As(err, &e) || e.RetryAfter != want {
			t.Errorf("%s: %+v", give, err)
		}
	}
}

type slow struct{}

func (slow) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func TestSlowAnswerEnds(t *testing.T) {
	c := New(testToken, slow{})
	if c.http.Timeout != timeout {
		t.Error("no time limit")
	}
	c.http.Timeout = 50 * time.Millisecond
	if _, err := c.Me(t.Context()); ProblemOf(err) != Unreachable {
		t.Error(err)
	}
	c.http.Timeout = time.Hour
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.Me(ctx); ProblemOf(err) != Unreachable {
		t.Error(err)
	}
}

// chat is a fake Telegram that holds updates as the real one does: it gives
// them from the offset on, at most limit, and forgets those before it.
type chat struct {
	updates []string // the id of each is its index
	largest int
}

func (c *chat) RoundTrip(r *http.Request) (*http.Response, error) {
	var in struct{ Offset, Limit int }
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		return nil, err
	}
	body := `{"ok":true,"result":[` + strings.Join(c.updates[in.Offset:min(len(c.updates), in.Offset+cmp.Or(in.Limit, 100))], ",") + `]}`
	c.largest = max(c.largest, len(body))
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

// Messages of strangers before the right one, however many and long, don't
// hold the search up.
func TestFindGroupPastStrangers(t *testing.T) {
	for name, c := range map[string]struct{ messages, chars int }{
		"long ones":                  {190, 4096}, // 4.5 MB
		"more than one search reads": {450, 10},
		"too large for one answer":   {25, 100_000},
	} {
		tg := &chat{}
		for i := range c.messages {
			tg.updates = append(tg.updates, fmt.Sprintf(`{"update_id":%d,"message":{"text":"%s","chat":{"id":9,"type":"private"}}}`, i, strings.Repeat(`\u0449`, c.chars)))
		}
		tg.updates = append(tg.updates, fmt.Sprintf(`{"update_id":%d,"message":{"text":"/start@fake_bot CODE","chat":{"id":-100,"type":"group"}}}`, c.messages))
		var addr string
		var next int64
		for range 3 {
			var err error
			if addr, _, next, err = New(testToken, tg).FindGroup(t.Context(), "fake_bot", "CODE", next); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if addr != "" {
				break
			}
		}
		if addr != "-100" {
			t.Errorf("%s: not found, at %d of %d", name, next, c.messages)
		}
	}
}

func TestMovedGroup(t *testing.T) {
	f := &fake{t: t, give: map[string][]string{"sendMessage": {`400 {"ok":false,"parameters":{"migrate_to_chat_id":-200}}`, `{"ok":true,"result":{"message_id":7,"chat":{"id":-200}}}`}}}
	g := New(testToken, f).Group(5, "-100")
	if err := g.Send(t.Context(), "hi", false); err != nil || g.Address() != "-200" || len(f.calls) != 2 {
		t.Fatalf("%v, %s, %v", err, g.Address(), f.calls)
	}
}

// Only Telegram's answer about this very group gives it a new address: not one
// about the bot, not a message in a chat, and not a second one after the first.
func TestMovedOnlyByItsOwnAnswer(t *testing.T) {
	moved := `400 {"ok":false,"parameters":{"migrate_to_chat_id":%d}}`
	me := `{"ok":true,"result":{"id":5,"username":"fake_bot"}}`
	for name, c := range map[string]struct {
		give  map[string][]string
		want  string
		calls int
	}{
		"about the bot": {map[string][]string{"getMe": {fmt.Sprintf(moved, -200)}}, "-100", 1},
		"to a person":   {map[string][]string{"getMe": {me}, "getChatMember": {fmt.Sprintf(moved, 200)}}, "-100", 2},
		"twice":         {map[string][]string{"getMe": {me}, "getChatMember": {fmt.Sprintf(moved, -200), fmt.Sprintf(moved, -300)}}, "-200", 3},
	} {
		f := &fake{t: t, give: c.give}
		g := New(testToken, f).Group(5, "-100")
		if _, err := g.Check(t.Context()); err == nil || g.Address() != c.want || len(f.calls) != c.calls {
			t.Errorf("%s: %s, %v after %v; want %s", name, g.Address(), err, f.calls, c.want)
		}
	}
	f := &fake{t: t, give: map[string][]string{"getUpdates": {`{"ok":true,"result":[{"update_id":1,"message":{"migrate_to_chat_id":-200,"chat":{"id":-100,"type":"group"}}}]}`}}}
	if addr, _, _, err := New(testToken, f).FindGroup(t.Context(), "fake_bot", "CODE", 0); addr != "" || err != nil {
		t.Errorf("a message moved the group: %q %v", addr, err)
	}
}

// A channel is never taken; the code in one is told apart from no code.
func TestFindGroupChannel(t *testing.T) {
	post := func(text string) string {
		return fmt.Sprintf(`{"update_id":8,"channel_post":{"text":%q,"chat":{"id":-100,"type":"channel","title":"News"}}}`, text)
	}
	caption := func(kind, chat string) string {
		return fmt.Sprintf(`{"update_id":8,%q:{"caption":"see CODE","chat":{"id":-100,"type":%q}}}`, kind, chat)
	}
	for update, want := range map[string]Problem{post("/start@fake_bot CODE"): Channel, post("/start@fake_bot OTHER"): "", post("see CODE"): Channel,
		caption("channel_post", "channel"): Channel, caption("message", "group"): Seen} {
		f := &fake{t: t, give: map[string][]string{"getUpdates": {`{"ok":true,"result":[` + update + `]}`}}}
		if addr, _, next, err := New(testToken, f).FindGroup(t.Context(), "fake_bot", "CODE", 0); addr != "" || next != 9 || ProblemOf(err) != want {
			t.Errorf("%s: %q %d %v, want %q", update, addr, next, err, want)
		}
	}
}

// later answers each request after a while.
type later struct {
	http.RoundTripper
	after time.Duration
}

func (l later) RoundTrip(r *http.Request) (*http.Response, error) {
	select {
	case <-r.Context().Done():
		return nil, r.Context().Err()
	case <-time.After(l.after):
		return l.RoundTripper.RoundTrip(r)
	}
}

// One search takes 10 seconds at most, however slow Telegram is, and the next
// goes on where it stopped.
func TestFindGroupIsShort(t *testing.T) {
	tg := &chat{}
	for i := range 25 {
		tg.updates = append(tg.updates, fmt.Sprintf(`{"update_id":%d,"message":{"text":"hello","chat":{"id":9,"type":"private"}}}`, i))
	}
	tg.updates = append(tg.updates, `{"update_id":25,"message":{"text":"/start@fake_bot CODE","chat":{"id":-100,"type":"group"}}}`)
	synctest.Test(t, func(t *testing.T) {
		search := func(after time.Duration, offset int64) (string, int64, error, time.Duration) {
			began := time.Now()
			addr, _, next, err := New(testToken, later{tg, after}).FindGroup(t.Context(), "fake_bot", "CODE", offset)
			return addr, next, err, time.Since(began)
		}
		if addr, next, err, took := search(4*time.Second, 0); addr != "" || next != 20 || err != nil || took != searchFor {
			t.Errorf("first: %q %d %v after %v", addr, next, err, took)
		}
		if addr, _, err, _ := search(4*time.Second, 20); addr != "-100" || err != nil {
			t.Errorf("second: %q %v", addr, err)
		}
		if _, next, err, took := search(time.Minute, 0); next != 0 || ProblemOf(err) != Unreachable || took != searchFor {
			t.Errorf("no answer: %d %v after %v", next, err, took)
		}
	})
}

func TestCheckPostsNothing(t *testing.T) {
	me := `{"ok":true,"result":{"id":5,"username":"fake_bot"}}`
	may, mayNot := `{"ok":true,"result":{"permissions":{"can_send_messages":true}}}`, `{"ok":true,"result":{"permissions":{}}}`
	member := func(s string) string { return `{"ok":true,"result":{` + s + `}}` }
	for name, c := range map[string]struct {
		me, member, chat string
		want             Problem
	}{
		"member":                  {me, member(`"status":"member"`), may, ""},
		"administrator":           {me, member(`"status":"administrator"`), mayNot, ""},
		"public":                  {me, member(`"status":"administrator"`), `{"ok":true,"result":{"username":"ci_alarms"}}`, ""},
		"members may not write":   {me, member(`"status":"member"`), mayNot, NoWrite},
		"the group doesn't say":   {me, member(`"status":"member"`), `{"ok":true,"result":{}}`, Unclear},
		"muted":                   {me, member(`"status":"restricted","is_member":true`), may, NoWrite},
		"restricted, may write":   {me, member(`"status":"restricted","is_member":true,"can_send_messages":true`), may, ""},
		"restricted and gone":     {me, member(`"status":"restricted","can_send_messages":true`), may, NotInGroup},
		"left":                    {me, member(`"status":"left"`), may, NotInGroup},
		"kicked":                  {me, member(`"status":"kicked"`), may, NotInGroup},
		"a status nobody knows":   {me, member(`"status":"new"`), may, Unclear},
		"chat not found":          {me, `400 {"ok":false}`, may, NotInGroup},
		"another bot":             {`{"ok":true,"result":{"id":6,"username":"fake_bot"}}`, "", "", Token},
		"token revoked":           {`401 {"ok":false}`, "", "", Token},
		"Telegram has a problem":  {`502 bad`, "", "", Unclear},
		"no answer in the middle": {me, "", "", Unclear},
	} {
		f := &fake{t: t, give: map[string][]string{"getMe": {c.me}, "getChatMember": {c.member}, "getChat": {c.chat}}}
		if public, err := New(testToken, f).Group(5, "-100").Check(t.Context()); ProblemOf(err) != c.want || public != (name == "public") {
			t.Errorf("%s: public %v, %v, want %q", name, public, err, c.want)
		}
		if strings.Contains(strings.Join(f.calls, " "), "send") {
			t.Errorf("%s: posted: %v", name, f.calls)
		}
	}
}

func TestFindGroup(t *testing.T) {
	up := func(id int, text, kind string) string {
		return fmt.Sprintf(`{"update_id":%d,"message":{"text":%q,"chat":{"id":-100,"type":%q,"title":"CI"}}}`, id, text, kind)
	}
	for name, c := range map[string]struct {
		update string
		found  bool
	}{
		"the link":     {up(8, "/start@fake_bot CODE", "supergroup"), true},
		"another code": {up(8, "/start@fake_bot code", "group"), false},
		"no message":   {`{"update_id":8}`, false},
	} {
		f := &fake{t: t, give: map[string][]string{"getUpdates": {`{"ok":true,"result":[` + up(7, "hello", "group") + "," + c.update + `]}`}}}
		addr, title, next, err := New(testToken, f).FindGroup(t.Context(), "fake_bot", "CODE", 3)
		if err != nil || (addr == "-100" && title == "CI") != c.found || next != 9 || f.in[0]["offset"] != 3.0 {
			t.Errorf("%s: %q %q %d %v", name, addr, title, next, err)
		}
	}
}
