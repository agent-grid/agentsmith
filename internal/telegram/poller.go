package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	defaultPollTimeout       = 25 * time.Second
	defaultPollClientTimeout = 35 * time.Second
	defaultPollMinBackoff    = time.Second
	defaultPollMaxBackoff    = 60 * time.Second
	defaultMaxMessageAge     = 5 * time.Minute
	maxPollResponseBody      = 4 << 20
)

// CommandHandler handles an authenticated inbound bot command and returns the
// HTML-formatted reply text (or an empty string to send no reply).
// cmd is normalized to lowercase with its leading '/' and any '@botname'
// suffix stripped (for example, "/status").
type CommandHandler func(ctx context.Context, cmd, args string) string

// BotCommand represents a Telegram Bot API BotCommand entry for setMyCommands.
type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

// DefaultBotCommands returns the AgentSmith bot commands registered with
// Telegram's setMyCommands menu when command polling is enabled.
func DefaultBotCommands() []BotCommand {
	return []BotCommand{
		{Command: "status", Description: "Fleet overview (machines, jobs, GitHub sync)"},
		{Command: "machines", Description: "Per-machine CPU, load, memory, and disk"},
		{Command: "load", Description: "Alias for /machines"},
		{Command: "runners", Description: "Managed and observed runners"},
		{Command: "ci", Description: "Active and recent CI runs and jobs"},
		{Command: "runs", Description: "Alias for /ci"},
		{Command: "alerts", Description: "Current offline and pressure alerts"},
		{Command: "help", Description: "List available commands"},
	}
}

// PollerOptions configures a Poller.
type PollerOptions struct {
	Token         string
	ChatID        string
	Enabled       bool
	BaseURL       string
	HTTPClient    *http.Client
	PollTimeout   time.Duration // <=0 defaults to 25s
	MinBackoff    time.Duration // <=0 defaults to 1s
	MaxBackoff    time.Duration // <=0 defaults to 60s
	MaxMessageAge time.Duration // 0 defaults to 5m; <0 disables stale-message filtering
	Commands      []BotCommand  // optional bot commands to register via setMyCommands
	Now           func() time.Time
	Logger        *slog.Logger
	Handler       CommandHandler
	Reply         func(ctx context.Context, text string) error
}

// Poller long-polls the Telegram Bot API getUpdates endpoint, strictly
// authenticates incoming messages against the configured ChatID, and
// dispatches parsed /command messages to a CommandHandler.
type Poller struct {
	baseURL       string
	httpClient    *http.Client
	pollTimeoutS  int
	minBackoff    time.Duration
	maxBackoff    time.Duration
	maxMessageAge time.Duration
	nowFn         func() time.Time
	logger        *slog.Logger
	handler       CommandHandler
	replyFn       func(ctx context.Context, text string) error
	sleepFn       func(context.Context, time.Duration) error
	commands      []BotCommand

	mu         sync.Mutex
	token      string
	chatID     string
	enabled    bool
	offset     int64
	startedAt  time.Time
	closed     bool
	cancelPoll context.CancelFunc

	notifyCh chan struct{}
	stopCtx  context.Context
	stopFunc context.CancelFunc
	doneCh   chan struct{}
}

// Update mirrors a Telegram Bot API Update carrying a Message.
type Update struct {
	UpdateID int64    `json:"update_id"`
	Message  *Message `json:"message,omitempty"`
}

// Message mirrors the fields of a Telegram Bot API Message needed for auth and commands.
type Message struct {
	MessageID int64  `json:"message_id"`
	Date      int64  `json:"date"`
	Chat      Chat   `json:"chat"`
	Text      string `json:"text"`
}

// Chat mirrors a Telegram Bot API Chat.
type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type,omitempty"`
}

type getUpdatesResponse struct {
	OK          *bool    `json:"ok"`
	ErrorCode   int      `json:"error_code"`
	Description string   `json:"description"`
	Result      []Update `json:"result"`
	Parameters  struct {
		RetryAfter *int `json:"retry_after"`
	} `json:"parameters"`
}

// NewPoller starts a Poller with a background long-polling worker.
// Call Close when shutting down to cancel any in-flight poll and wait for exit.
func NewPoller(opts PollerOptions) *Poller {
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultBaseURL
	}

	pollTimeout := opts.PollTimeout
	if pollTimeout <= 0 {
		pollTimeout = defaultPollTimeout
	}
	pollTimeoutS := max(1, int(pollTimeout.Round(time.Second)/time.Second))

	client := opts.HTTPClient
	if client == nil {
		clientTimeout := defaultPollClientTimeout
		if minNeed := time.Duration(pollTimeoutS)*time.Second + 10*time.Second; minNeed > clientTimeout {
			clientTimeout = minNeed
		}
		client = &http.Client{Timeout: clientTimeout}
	}

	minBackoff := opts.MinBackoff
	if minBackoff <= 0 {
		minBackoff = defaultPollMinBackoff
	}
	maxBackoff := opts.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultPollMaxBackoff
	}
	if maxBackoff < minBackoff {
		maxBackoff = minBackoff
	}

	maxAge := opts.MaxMessageAge
	if maxAge == 0 {
		maxAge = defaultMaxMessageAge
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	stopCtx, stopFunc := context.WithCancel(context.Background())

	commands := append([]BotCommand(nil), opts.Commands...)

	p := &Poller{
		baseURL:       baseURL,
		httpClient:    client,
		pollTimeoutS:  pollTimeoutS,
		minBackoff:    minBackoff,
		maxBackoff:    maxBackoff,
		maxMessageAge: maxAge,
		nowFn:         nowFn,
		logger:        opts.Logger,
		handler:       opts.Handler,
		replyFn:       opts.Reply,
		sleepFn:       sleepWithContext,
		commands:      commands,
		token:         strings.TrimSpace(opts.Token),
		chatID:        strings.TrimSpace(opts.ChatID),
		enabled:       opts.Enabled,
		startedAt:     nowFn(),
		notifyCh:      make(chan struct{}, 1),
		stopCtx:       stopCtx,
		stopFunc:      stopFunc,
		doneCh:        make(chan struct{}),
	}

	go p.worker()
	return p
}

// UpdateConfig updates the bot token, authorized chat ID, and polling state.
// Changing the token resets the update offset; any in-flight poll or backoff
// sleep is cancelled so the new configuration takes effect immediately.
func (p *Poller) UpdateConfig(token, chatID string, enabled bool) {
	token = strings.TrimSpace(token)
	chatID = strings.TrimSpace(chatID)

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	changed := token != p.token || chatID != p.chatID || enabled != p.enabled
	if !changed {
		p.mu.Unlock()
		return
	}
	if token != p.token {
		p.offset = 0
		p.startedAt = p.nowFn()
	} else if enabled && !p.enabled {
		p.startedAt = p.nowFn()
	}
	p.token = token
	p.chatID = chatID
	p.enabled = enabled
	cancel := p.cancelPoll
	p.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	select {
	case p.notifyCh <- struct{}{}:
	default:
	}
}

// Close stops the polling worker, cancels any in-flight HTTP request or sleep,
// and waits for the worker goroutine to exit. Calling Close multiple times is safe.
func (p *Poller) Close() {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		p.stopFunc()
	}
	p.mu.Unlock()

	<-p.doneCh
}

func (p *Poller) worker() {
	defer close(p.doneCh)
	failures := 0
	commandsSyncedForToken := ""

	for {
		token, chatID, enabled, offset, closed := p.snapshot()
		if closed || p.stopCtx.Err() != nil {
			return
		}
		if !enabled || token == "" || chatID == "" {
			failures = 0
			select {
			case <-p.stopCtx.Done():
				return
			case <-p.notifyCh:
			}
			continue
		}

		pollCtx, ok := p.beginPoll(token, chatID)
		if !ok {
			continue
		}

		if len(p.commands) > 0 && commandsSyncedForToken != token {
			if err := p.syncBotCommands(pollCtx, token); err != nil {
				if pollCtx.Err() == nil && p.logger != nil {
					p.logger.Warn("telegram setMyCommands failed", "error", ScrubToken(err.Error(), token))
				}
			} else {
				commandsSyncedForToken = token
			}
		}

		updates, retryAfter, err := p.fetchUpdates(pollCtx, token, offset)
		if pollCtx.Err() != nil {
			p.endPoll()
			if p.stopCtx.Err() != nil {
				return
			}
			failures = 0
			continue
		}

		if err != nil {
			failures++
			scrubbed := ScrubToken(err.Error(), token)
			if p.logger != nil {
				p.logger.Warn("telegram getUpdates failed", "error", scrubbed)
			}
			delay := p.backoffDelay(failures, retryAfter)
			_ = p.sleepFn(pollCtx, delay)
			p.endPoll()
			if p.stopCtx.Err() != nil {
				return
			}
			continue
		}

		p.endPoll()
		failures = 0

		for _, upd := range updates {
			p.processUpdate(token, upd)
		}
	}
}

func (p *Poller) snapshot() (token, chatID string, enabled bool, offset int64, closed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.token, p.chatID, p.enabled, p.offset, p.closed
}

func (p *Poller) beginPoll(token, chatID string) (context.Context, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || !p.enabled || p.token != token || p.chatID != chatID {
		return nil, false
	}
	pollCtx, cancel := context.WithCancel(p.stopCtx)
	p.cancelPoll = cancel
	return pollCtx, true
}

func (p *Poller) endPoll() {
	p.mu.Lock()
	cancel := p.cancelPoll
	p.cancelPoll = nil
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (p *Poller) backoffDelay(failures int, retryAfter time.Duration) time.Duration {
	delay := p.minBackoff
	for i := 1; i < failures; i++ {
		if delay >= p.maxBackoff/2 {
			delay = p.maxBackoff
			break
		}
		delay *= 2
	}
	if delay > p.maxBackoff {
		delay = p.maxBackoff
	}
	if retryAfter > delay {
		delay = min(retryAfter, p.maxBackoff)
	}
	return delay
}

func (p *Poller) fetchUpdates(ctx context.Context, token string, offset int64) ([]Update, time.Duration, error) {
	q := url.Values{}
	q.Set("offset", strconv.FormatInt(offset, 10))
	q.Set("timeout", strconv.Itoa(p.pollTimeoutS))
	q.Set("allowed_updates", `["message"]`)

	endpoint := p.baseURL + "/bot" + url.PathEscape(token) + "/getUpdates?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, err
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPollResponseBody))
	if err != nil {
		return nil, 0, fmt.Errorf("read telegram getUpdates response (HTTP %d): %w", resp.StatusCode, err)
	}

	var parsed getUpdatesResponse
	if len(body) > 0 {
		if err := json.Unmarshal(body, &parsed); err != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil, 0, fmt.Errorf("decode telegram getUpdates response: %w", err)
		}
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		delay := retryDelay(parsed.Parameters.RetryAfter, resp.Header.Get("Retry-After"))
		return nil, delay, formatAPIError(resp.StatusCode, parsed.Description)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 || (parsed.OK != nil && !*parsed.OK) {
		return nil, 0, formatAPIError(resp.StatusCode, parsed.Description)
	}

	return parsed.Result, 0, nil
}

func formatAPIError(status int, description string) error {
	if description != "" {
		if status != 0 {
			return fmt.Errorf("telegram API HTTP %d: %s", status, description)
		}
		return fmt.Errorf("telegram API error: %s", description)
	}
	return fmt.Errorf("telegram API returned HTTP %d", status)
}

func (p *Poller) processUpdate(pollToken string, upd Update) {
	p.mu.Lock()
	if p.closed || p.token != pollToken {
		p.mu.Unlock()
		return
	}
	if upd.UpdateID >= p.offset {
		p.offset = upd.UpdateID + 1
	}
	enabled := p.enabled
	chatID := p.chatID
	startedAt := p.startedAt
	p.mu.Unlock()

	if !enabled || chatID == "" || upd.Message == nil {
		return
	}
	// Strict chat authentication: drop updates from any other chat silently.
	if strconv.FormatInt(upd.Message.Chat.ID, 10) != chatID {
		return
	}
	if p.maxMessageAge >= 0 && upd.Message.Date > 0 {
		msgTime := time.Unix(upd.Message.Date, 0)
		if startedAt.Sub(msgTime) > p.maxMessageAge {
			return
		}
	}

	cmd, args, ok := ParseCommand(upd.Message.Text)
	if !ok || p.handler == nil {
		return
	}

	cmdCtx, cancel := context.WithTimeout(p.stopCtx, 15*time.Second)
	defer cancel()

	reply := p.handler(cmdCtx, cmd, args)
	if reply == "" || p.replyFn == nil || p.stopCtx.Err() != nil {
		return
	}

	replyCtx, replyCancel := context.WithTimeout(p.stopCtx, 15*time.Second)
	defer replyCancel()

	if err := p.replyFn(replyCtx, reply); err != nil && !errors.Is(err, context.Canceled) && p.logger != nil {
		p.logger.Warn("telegram command reply failed", "cmd", cmd, "error", ScrubToken(err.Error(), pollToken))
	}
}

// ParseCommand parses a Telegram bot command of the form
// "/command[@botname] [args...]".
// It returns the normalized lowercase command including its leading slash
// (e.g. "/status"), trimmed arguments, and whether text was a valid command.
func ParseCommand(text string) (cmd, args string, ok bool) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "/") {
		return "", "", false
	}

	rest := text[1:]
	firstWord := rest
	if idx := strings.IndexFunc(rest, unicode.IsSpace); idx >= 0 {
		firstWord = rest[:idx]
		args = strings.TrimSpace(rest[idx+1:])
	}

	if at := strings.IndexByte(firstWord, '@'); at >= 0 {
		firstWord = firstWord[:at]
	}
	if firstWord == "" {
		return "", "", false
	}

	for i := 0; i < len(firstWord); i++ {
		c := firstWord[i]
		isValid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
		if !isValid {
			return "", "", false
		}
	}

	return "/" + strings.ToLower(firstWord), args, true
}

func (p *Poller) syncBotCommands(ctx context.Context, token string) error {
	body, err := json.Marshal(struct {
		Commands []BotCommand `json:"commands"`
	}{Commands: p.commands})
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	endpoint := fmt.Sprintf("%s/bot%s/setMyCommands", p.baseURL, url.PathEscape(token))
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("telegram setMyCommands HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}
