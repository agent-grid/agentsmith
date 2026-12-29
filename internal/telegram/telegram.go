// Package telegram sends single messages through the Telegram Bot API and
// checks, without posting, whether they could be sent (SPEC.md §3.11). The
// request, its answer and the waiting time come from the sender of pull request
// #455 by @riazrahaman.
//
// The token is part of the request's address. So no error here holds an
// address, an error of net/http or anything that Telegram wrote.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	base        = "https://api.telegram.org/bot"
	timeout     = 10 * time.Second // of one request, with reading the answer
	maxAnswer   = 4 << 20
	portion     = 10               // updates in one answer: the largest messages fit
	portions    = 20               // in one search
	searchFor   = 10 * time.Second // one search: a test or a new token waits for its end
	maxText     = 4096
	defaultWait = 30 * time.Second // a 429 that doesn't say how long
)

// Problem is why a request did not work, as a fixed code.
type Problem string

const (
	Token       Problem = "token"       // the token is not valid
	NotInGroup  Problem = "group"       // the bot is not in the group, or may not write there
	Channel     Problem = "channel"     // the code was seen in a channel
	Seen        Problem = "seen"        // the code was seen elsewhere, and not as it should come
	NoWrite     Problem = "no_write"    // in the group, and members may not write
	Busy        Problem = "busy"        // another program reads this bot's updates
	Wait        Problem = "wait"        // too many requests: RetryAfter says how long
	Refused     Problem = "refused"     // a refusal of another kind
	Unreachable Problem = "unreachable" // no answer
	Unclear     Problem = "unclear"     // an answer that confirms nothing
)

// Error is a request that was not confirmed.
type Error struct {
	Problem    Problem
	RetryAfter time.Duration
	movedTo    int64
}

func (e *Error) Error() string { return "telegram: " + string(e.Problem) }

// ProblemOf is the code of err, "" for nil.
func ProblemOf(err error) Problem {
	var e *Error
	switch {
	case err == nil:
		return ""
	case errors.As(err, &e):
		return e.Problem
	}
	return Unclear
}

var tokenRE = regexp.MustCompile(`^[0-9]{5,20}:[A-Za-z0-9_-]{20,100}$`)

// ValidToken says whether s has the form of a bot token.
func ValidToken(s string) bool { return tokenRE.MatchString(s) }

// Client talks to one bot.
type Client struct {
	token string
	http  *http.Client
}

// New returns a client. rt is for tests; nil is the real network. The host is
// fixed all the same.
func New(token string, rt http.RoundTripper) *Client {
	return &Client{token: token, http: &http.Client{Timeout: timeout, Transport: rt,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// call sends one request and reads its result into out. nil means that Telegram
// confirmed it.
func (c *Client) call(ctx context.Context, method string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil || !ValidToken(c.token) {
		return &Error{Problem: Token}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+c.token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return &Error{Problem: Token}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return &Error{Problem: Unreachable}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return &Error{Problem: Unreachable}
	}
	var a struct {
		OK         bool            `json:"ok"`
		Result     json.RawMessage `json:"result"`
		Parameters struct {
			RetryAfter int64 `json:"retry_after"`
			MovedTo    int64 `json:"migrate_to_chat_id"`
		} `json:"parameters"`
	}
	bad := json.Unmarshal(raw, &a)
	e := &Error{Problem: Unclear}
	switch resp.StatusCode {
	case http.StatusOK:
		if bad == nil && a.OK && len(a.Result) > 0 && json.Unmarshal(a.Result, out) == nil {
			return nil
		}
	case http.StatusUnauthorized, http.StatusNotFound:
		e.Problem = Token
	case http.StatusForbidden:
		e.Problem = NotInGroup
	case http.StatusConflict:
		e.Problem = Busy
	case http.StatusBadRequest:
		e.Problem, e.movedTo = Refused, a.Parameters.MovedTo
	case http.StatusTooManyRequests:
		secs := a.Parameters.RetryAfter
		if secs <= 0 {
			secs, _ = strconv.ParseInt(resp.Header.Get("Retry-After"), 10, 64)
		}
		e.Problem, e.RetryAfter = Wait, defaultWait
		if secs > 0 {
			e.RetryAfter = time.Duration(min(secs, 7*24*3600)) * time.Second
		}
	}
	return e
}

// Bot is who a token belongs to.
type Bot struct {
	ID            int64  `json:"id"`
	Username      string `json:"username"`
	CanJoinGroups bool   `json:"can_join_groups"`
}

var usernameRE = regexp.MustCompile(`^[A-Za-z0-9_]{3,64}$`)

// Me asks whose token it is.
func (c *Client) Me(ctx context.Context) (Bot, error) {
	var b Bot
	if err := c.call(ctx, "getMe", struct{}{}, &b); err != nil {
		return b, err
	}
	if b.ID == 0 || !usernameRE.MatchString(b.Username) {
		return b, &Error{Problem: Unclear}
	}
	return b, nil
}

// GroupLink opens Telegram's choice of a group and brings code back in it.
func GroupLink(username, code string) string {
	return "https://t.me/" + username + "?startgroup=" + code
}

// FindGroup looks through the updates from offset on for the message that
// GroupLink makes, and for nothing else. address is "" while there is none. The
// code in any other place gives Channel or Seen: others may know it then. next
// is past all that was read, also with an error, so that messages of strangers
// can't hold the search up. It takes at most searchFor and goes on from next.
func (c *Client) FindGroup(ctx context.Context, username, code string, offset int64) (address, title string, next int64, err error) {
	type message struct {
		Text    string `json:"text"`
		Caption string `json:"caption"`
		Chat    struct {
			ID    int64  `json:"id"`
			Type  string `json:"type"`
			Title string `json:"title"`
		} `json:"chat"`
	}
	var updates []struct {
		ID      int64   `json:"update_id"`
		Message message `json:"message"`
		Post    message `json:"channel_post"`
	}
	ctx, stop := context.WithTimeout(ctx, searchFor)
	defer stop()
	limit, start := portion, offset
	for range portions {
		updates = nil
		in := map[string]any{"offset": offset, "limit": limit, "allowed_updates": []string{"message", "channel_post"}}
		if err := c.call(ctx, "getUpdates", in, &updates); ProblemOf(err) == Unclear && limit > 1 {
			limit = 1 // too much for one answer after all
			continue
		} else if err != nil {
			if offset > start && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return "", "", offset, nil // Telegram answered, only not all in time
			}
			return "", "", offset, err
		}
		for _, u := range updates {
			offset = max(offset, u.ID+1)
			m, f := u.Message, strings.Fields(u.Message.Text)
			switch {
			case len(f) == 2 && f[1] == code && (f[0] == "/start" || strings.EqualFold(f[0], "/start@"+username)) &&
				(m.Chat.Type == "group" || m.Chat.Type == "supergroup") && m.Chat.ID != 0:
				return strconv.FormatInt(m.Chat.ID, 10), m.Chat.Title, offset, nil
			case strings.Contains(u.Post.Text+" "+u.Post.Caption, code):
				return "", "", offset, &Error{Problem: Channel}
			case strings.Contains(m.Text+" "+m.Caption, code):
				return "", "", offset, &Error{Problem: Seen}
			}
		}
		if len(updates) < limit {
			break
		}
	}
	return "", "", offset, nil
}

// Group is one group that a bot writes to.
type Group struct {
	c         *Client
	bot, chat int64
}

// Group returns the group at address (from FindGroup) for the bot.
func (c *Client) Group(bot int64, address string) *Group {
	chat, _ := strconv.ParseInt(address, 10, 64)
	return &Group{c, bot, chat}
}

// Address is where the group is now: Telegram gives a group a new one when it
// becomes a supergroup, and says so once it is written to.
func (g *Group) Address() string { return strconv.FormatInt(g.chat, 10) }

func (g *Group) call(ctx context.Context, method string, in map[string]any, out any) error {
	in["chat_id"] = g.chat
	err := g.c.call(ctx, method, in, out)
	var e *Error
	// Only the answer about this very group can move it, and only to a group.
	if errors.As(err, &e) && e.movedTo < 0 && e.movedTo != g.chat {
		g.chat = e.movedTo
		in["chat_id"] = g.chat
		err = g.c.call(ctx, method, in, out)
	}
	return err
}

// Send sends one message of plain text. nil: Telegram confirmed it. After any
// error it may have arrived all the same.
func (g *Group) Send(ctx context.Context, text string, silent bool) error {
	if utf8.RuneCountInString(text) > maxText {
		text = string([]rune(text)[:maxText])
	}
	var m struct {
		ID   int64 `json:"message_id"`
		Chat struct {
			ID int64 `json:"id"`
		} `json:"chat"`
	}
	in := map[string]any{"text": text, "disable_notification": silent, "link_preview_options": map[string]bool{"is_disabled": true}}
	if err := g.call(ctx, "sendMessage", in, &m); err != nil {
		return err
	}
	if m.ID == 0 || m.Chat.ID != g.chat {
		return &Error{Problem: Unclear}
	}
	return nil
}

// Check asks, without posting, whether the token is valid, the bot is in the
// group and may write there. What a plain member may do only the group's own
// permissions say. public: the group has a public name, so anyone can read it.
func (g *Group) Check(ctx context.Context) (public bool, err error) {
	if b, err := g.c.Me(ctx); err != nil {
		return false, err
	} else if b.ID != g.bot {
		return false, &Error{Problem: Token}
	}
	var m struct {
		Status   string `json:"status"`
		IsMember bool   `json:"is_member"`
		CanSend  bool   `json:"can_send_messages"`
	}
	if err := g.call(ctx, "getChatMember", map[string]any{"user_id": g.bot}, &m); err != nil {
		if ProblemOf(err) == Refused {
			return false, &Error{Problem: NotInGroup}
		}
		return false, err
	}
	admin := m.Status == "creator" || m.Status == "administrator"
	switch {
	case admin:
	case m.Status == "left" || m.Status == "kicked" || m.Status == "restricted" && !m.IsMember:
		return false, &Error{Problem: NotInGroup}
	case m.Status == "restricted" && !m.CanSend:
		return false, &Error{Problem: NoWrite}
	case m.Status != "member" && m.Status != "restricted":
		return false, &Error{Problem: Unclear}
	}
	var chat struct {
		Username    string `json:"username"`
		Permissions *struct {
			CanSend bool `json:"can_send_messages"`
		} `json:"permissions"`
	}
	if err := g.call(ctx, "getChat", map[string]any{}, &chat); err != nil {
		return false, err
	}
	public = chat.Username != ""
	switch {
	case admin:
		return public, nil
	case chat.Permissions == nil:
		return public, &Error{Problem: Unclear}
	case !chat.Permissions.CanSend:
		return public, &Error{Problem: NoWrite}
	}
	return public, nil
}
