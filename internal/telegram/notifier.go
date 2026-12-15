// Package telegram delivers outbound notifications through the Telegram Bot API.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/agent-grid/agentsmith/internal/redact"
)

const (
	// TelegramTextLimit is the maximum number of characters allowed in a
	// Telegram sendMessage text payload after entity parsing.
	TelegramTextLimit = 4096

	// TelegramCaptionLimit is the maximum number of characters allowed in a
	// Telegram sendDocument caption payload after entity parsing.
	TelegramCaptionLimit = 1024

	// TelegramFileLimit is the conservative maximum upload size (49 MiB) for
	// Telegram Bot API sendDocument uploads (API limit is 50 MB).
	TelegramFileLimit = 49 * 1024 * 1024

	defaultBaseURL         = "https://api.telegram.org"
	defaultTimeout         = 10 * time.Second
	defaultDocumentTimeout = 120 * time.Second
	defaultMinInterval     = time.Second
	defaultQueueSize       = 64
	maxRetryAfter          = 30 * time.Second
	maxResponseBody        = 1 << 20
	shortenedSuffix        = "\n… (message shortened)"
)

var (
	// ErrDisabled is returned by SendSync when Telegram notifications are disabled.
	ErrDisabled = errors.New("telegram notifications are disabled")
	// ErrNotConfigured is returned by SendSync when token or chat ID is missing.
	ErrNotConfigured = errors.New("telegram bot token and chat ID are required")
	// ErrClosed is returned by SendSync after the notifier has been closed.
	ErrClosed = errors.New("telegram notifier is closed")
)

var htmlEscaper = strings.NewReplacer(
	"&", "&amp;",
	"<", "&lt;",
	">", "&gt;",
	`"`, "&quot;",
)

// HTMLEscape escapes &, <, >, and " for Telegram's HTML parse_mode,
// including attribute values such as <a href="...">.
func HTMLEscape(s string) string {
	return htmlEscaper.Replace(s)
}

// Truncate shortens s to at most limit Unicode runes without splitting a rune.
func Truncate(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(s) <= limit || utf8.RuneCountInString(s) <= limit {
		return s
	}
	count := 0
	for i := range s {
		if count == limit {
			return s[:i]
		}
		count++
	}
	return s
}

// FitMessage ensures text fits within TelegramTextLimit characters without
// cutting inside an HTML <tag> or &entity;, closing any unclosed tags and
// appending "\n… (message shortened)" when truncation is required.
func FitMessage(text string) string {
	return fitHTML(text, TelegramTextLimit)
}

// FitCaption ensures caption fits within TelegramCaptionLimit characters
// without cutting inside an HTML <tag> or &entity;.
func FitCaption(caption string) string {
	return fitHTML(caption, TelegramCaptionLimit)
}

func fitHTML(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(text) <= limit || utf8.RuneCountInString(text) <= limit {
		return text
	}

	budget := limit - utf8.RuneCountInString(shortenedSuffix)
	if budget <= 0 {
		return Truncate(shortenedSuffix, limit)
	}

	prefix := trimIncompleteHTML(Truncate(text, budget))
	closers := closingTagsFor(prefix)

	for closers != "" {
		total := utf8.RuneCountInString(prefix) + utf8.RuneCountInString(closers)
		if total <= budget {
			break
		}
		nextBudget := budget - utf8.RuneCountInString(closers)
		if nextBudget <= 0 {
			return Truncate(shortenedSuffix, limit)
		}
		trimmed := trimIncompleteHTML(Truncate(prefix, nextBudget))
		if len(trimmed) == len(prefix) {
			// Force progress if trimIncompleteHTML did not shrink prefix.
			trimmed = trimIncompleteHTML(Truncate(prefix, utf8.RuneCountInString(prefix)-1))
		}
		prefix = trimmed
		closers = closingTagsFor(prefix)
	}

	return prefix + closers + shortenedSuffix
}

func trimIncompleteHTML(s string) string {
	return trimIncompleteEntity(trimIncompleteTag(s))
}

func trimIncompleteTag(s string) string {
	lastOpen := strings.LastIndexByte(s, '<')
	lastClose := strings.LastIndexByte(s, '>')
	if lastOpen >= 0 && lastOpen > lastClose {
		return s[:lastOpen]
	}
	return s
}

func trimIncompleteEntity(s string) string {
	lastAmp := strings.LastIndexByte(s, '&')
	if lastAmp < 0 {
		return s
	}
	// Do not touch '&' inside an already-closed tag (e.g. a URL attribute).
	if lastClose := strings.LastIndexByte(s, '>'); lastAmp < lastClose {
		return s
	}
	if lastSemi := strings.LastIndexByte(s, ';'); lastSemi > lastAmp {
		return s
	}
	tail := s[lastAmp+1:]
	if len(tail) > 12 {
		return s
	}
	for i := 0; i < len(tail); i++ {
		c := tail[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && !(i == 0 && c == '#') {
			return s
		}
	}
	return s[:lastAmp]
}

func closingTagsFor(s string) string {
	var stack []string
	i := 0
	for i < len(s) {
		lt := strings.IndexByte(s[i:], '<')
		if lt < 0 {
			break
		}
		start := i + lt
		gt := strings.IndexByte(s[start:], '>')
		if gt < 0 {
			break
		}
		end := start + gt
		raw := s[start+1 : end]
		i = end + 1

		if raw == "" {
			continue
		}
		if raw[0] == '/' {
			name := parseTagName(raw[1:])
			if name == "" {
				continue
			}
			for j := len(stack) - 1; j >= 0; j-- {
				if strings.EqualFold(stack[j], name) {
					stack = stack[:j]
					break
				}
			}
			continue
		}
		if raw[len(raw)-1] == '/' {
			continue
		}
		if name := parseTagName(raw); name != "" {
			stack = append(stack, name)
		}
	}
	if len(stack) == 0 {
		return ""
	}
	var b strings.Builder
	for j := len(stack) - 1; j >= 0; j-- {
		b.WriteString("</")
		b.WriteString(stack[j])
		b.WriteByte('>')
	}
	return b.String()
}

func parseTagName(raw string) string {
	if raw == "" {
		return ""
	}
	first := raw[0]
	if !((first >= 'a' && first <= 'z') || (first >= 'A' && first <= 'Z')) {
		return ""
	}
	end := 1
	for end < len(raw) {
		c := raw[end]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' {
			end++
			continue
		}
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '/' {
			break
		}
		return ""
	}
	return raw[:end]
}

// ScrubToken replaces any occurrence of token (and its URL-escaped form) with
// "[redacted]" and also masks recognized credentials via internal/redact.
func ScrubToken(msg, token string) string {
	if msg == "" {
		return ""
	}
	if token != "" {
		msg = strings.ReplaceAll(msg, token, "[redacted]")
		if escaped := url.PathEscape(token); escaped != "" && escaped != token {
			msg = strings.ReplaceAll(msg, escaped, "[redacted]")
		}
	}
	return redact.String(msg)
}

// DeliveryResult records the outcome of the most recent Telegram delivery attempt.
type DeliveryResult struct {
	At    time.Time `json:"at"`
	OK    bool      `json:"ok"`
	Error string    `json:"error,omitempty"`
}

// Options configures a Notifier.
type Options struct {
	Token       string
	ChatID      string
	Enabled     bool
	BaseURL     string
	HTTPClient  *http.Client
	MinInterval time.Duration // 0 defaults to 1s; <0 disables rate-limit spacing
	QueueSize   int           // <=0 defaults to 64
	Logger      *slog.Logger
}

// Notifier delivers Telegram messages through a serialized, rate-limited
// outbound queue and supports synchronous test deliveries.
type Notifier struct {
	baseURL     string
	httpClient  *http.Client
	docClient   *http.Client
	minInterval time.Duration
	maxQueue    int
	logger      *slog.Logger

	mu         sync.Mutex
	token      string
	chatID     string
	enabled    bool
	lastResult *DeliveryResult
	queue      []string
	closed     bool

	notifyCh chan struct{}
	stopCtx  context.Context
	stopFunc context.CancelFunc
	doneCh   chan struct{}

	sendSem  chan struct{}
	lastSend time.Time
	sleepFn  func(context.Context, time.Duration) error
}

// NewNotifier starts a Notifier with a single background delivery worker.
// Call Close when shutting down to stop the worker and release resources.
func NewNotifier(opts Options) *Notifier {
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultBaseURL
	}

	client := opts.HTTPClient
	docClient := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultTimeout}
		docClient = &http.Client{Timeout: defaultDocumentTimeout}
	}

	minInterval := opts.MinInterval
	if minInterval == 0 {
		minInterval = defaultMinInterval
	} else if minInterval < 0 {
		minInterval = 0
	}

	maxQueue := opts.QueueSize
	if maxQueue <= 0 {
		maxQueue = defaultQueueSize
	}

	stopCtx, stopFunc := context.WithCancel(context.Background())

	n := &Notifier{
		baseURL:     baseURL,
		httpClient:  client,
		docClient:   docClient,
		minInterval: minInterval,
		maxQueue:    maxQueue,
		logger:      opts.Logger,
		token:       strings.TrimSpace(opts.Token),
		chatID:      strings.TrimSpace(opts.ChatID),
		enabled:     opts.Enabled,
		notifyCh:    make(chan struct{}, 1),
		stopCtx:     stopCtx,
		stopFunc:    stopFunc,
		doneCh:      make(chan struct{}),
		sendSem:     make(chan struct{}, 1),
		sleepFn:     sleepWithContext,
	}

	go n.worker()
	return n
}

// UpdateConfig updates the bot token, destination chat ID, and enabled state.
func (n *Notifier) UpdateConfig(token, chatID string, enabled bool) {
	token = strings.TrimSpace(token)
	chatID = strings.TrimSpace(chatID)

	n.mu.Lock()
	defer n.mu.Unlock()
	n.token = token
	n.chatID = chatID
	n.enabled = enabled
	if !enabled || token == "" || chatID == "" {
		n.queue = nil
	}
}

// Status returns whether notifications are enabled and a copy of the latest delivery result.
func (n *Notifier) Status() (enabled bool, last *DeliveryResult) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.lastResult != nil {
		cp := *n.lastResult
		last = &cp
	}
	return n.enabled, last
}

// LastResult returns a copy of the most recent delivery result, or nil if none.
func (n *Notifier) LastResult() *DeliveryResult {
	_, last := n.Status()
	return last
}

// Send enqueues text for asynchronous delivery without blocking the caller.
// It is a no-op when disabled, unconfigured, empty, or closed. If the bounded
// queue is full, the oldest queued message is dropped to make room.
func (n *Notifier) Send(text string) {
	if text == "" {
		return
	}

	n.mu.Lock()
	if n.closed || !n.enabled || n.token == "" || n.chatID == "" {
		n.mu.Unlock()
		return
	}
	if len(n.queue) >= n.maxQueue {
		copy(n.queue, n.queue[1:])
		n.queue[len(n.queue)-1] = text
	} else {
		n.queue = append(n.queue, text)
	}
	n.mu.Unlock()

	select {
	case n.notifyCh <- struct{}{}:
	default:
	}
}

// SendSync delivers text synchronously using ctx (for example, from a test-message
// endpoint) and returns a token-scrubbed error on failure.
func (n *Notifier) SendSync(ctx context.Context, text string) error {
	return n.sendSync(ctx, text, false)
}

// ReplySync delivers a bot command reply synchronously using ctx even when
// outbound notifications (enabled) are turned off, while preserving rate
// limiting, HTML fitting, and token scrubbing.
func (n *Notifier) ReplySync(ctx context.Context, text string) error {
	return n.sendSync(ctx, text, true)
}

// SendDocumentSync uploads a file synchronously via Telegram sendDocument using
// multipart/form-data. It requires a configured bot token and chat ID (and
// works even when outbound event notifications are disabled, for scheduled or
// manual backups), enforces TelegramFileLimit and TelegramCaptionLimit, uses a
// 120s timeout when ctx has no deadline, retries once on 429, and scrubs the
// bot token from any returned error.
func (n *Notifier) SendDocumentSync(ctx context.Context, filename string, data []byte, caption string) error {
	filename = strings.TrimSpace(filename)
	if filename == "" {
		return errors.New("telegram document filename is required")
	}
	if len(data) > TelegramFileLimit {
		return fmt.Errorf("telegram document size %d bytes exceeds %d byte limit", len(data), TelegramFileLimit)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultDocumentTimeout)
		defer cancel()
	}

	return n.runSync(ctx, true, func(reqCtx context.Context, token, chatID string) error {
		return n.postDocumentWithRetry(reqCtx, token, chatID, filename, data, FitCaption(caption))
	})
}

func (n *Notifier) sendSync(ctx context.Context, text string, allowWhenDisabled bool) error {
	return n.runSync(ctx, allowWhenDisabled, func(reqCtx context.Context, token, chatID string) error {
		return n.postWithRetry(reqCtx, token, chatID, FitMessage(text))
	})
}

func (n *Notifier) runSync(ctx context.Context, allowWhenDisabled bool, sendFn func(context.Context, string, string) error) error {
	if ctx == nil {
		ctx = context.Background()
	}

	n.mu.Lock()
	closed := n.closed
	n.mu.Unlock()
	if closed || n.stopCtx.Err() != nil {
		return ErrClosed
	}

	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(n.stopCtx, cancel)
	defer stop()

	return n.deliver(reqCtx, false, allowWhenDisabled, sendFn)
}

// Close stops the background worker, cancels any in-flight sleeps or requests,
// and waits for the worker goroutine to exit. Calling Close multiple times is safe.
func (n *Notifier) Close() {
	n.mu.Lock()
	if !n.closed {
		n.closed = true
		n.queue = nil
		n.stopFunc()
	}
	n.mu.Unlock()

	<-n.doneCh
}

func (n *Notifier) worker() {
	defer close(n.doneCh)
	for {
		text, ok := n.popNext()
		if ok {
			if err := n.deliver(n.stopCtx, true, false, func(reqCtx context.Context, token, chatID string) error {
				return n.postWithRetry(reqCtx, token, chatID, FitMessage(text))
			}); err != nil && n.logger != nil {
				n.logger.Warn("telegram notification failed", "error", err.Error())
			}
			continue
		}

		select {
		case <-n.stopCtx.Done():
			return
		case <-n.notifyCh:
		}
	}
}

func (n *Notifier) popNext() (string, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed || len(n.queue) == 0 {
		return "", false
	}
	text := n.queue[0]
	copy(n.queue, n.queue[1:])
	n.queue[len(n.queue)-1] = ""
	n.queue = n.queue[:len(n.queue)-1]
	return text, true
}

func (n *Notifier) configSnapshot() (token, chatID string, enabled, closed bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.token, n.chatID, n.enabled, n.closed
}

func (n *Notifier) deliver(ctx context.Context, failSilent, allowWhenDisabled bool, sendFn func(context.Context, string, string) error) error {
	if err := ctx.Err(); err != nil {
		if n.stopCtx.Err() != nil {
			return ErrClosed
		}
		return err
	}
	select {
	case n.sendSem <- struct{}{}:
		defer func() { <-n.sendSem }()
	case <-ctx.Done():
		if n.stopCtx.Err() != nil {
			return ErrClosed
		}
		return ctx.Err()
	case <-n.stopCtx.Done():
		return ErrClosed
	}

	token, chatID, enabled, closed := n.configSnapshot()
	if closed {
		return ErrClosed
	}
	if !enabled && !allowWhenDisabled {
		if failSilent {
			return nil
		}
		return ErrDisabled
	}
	if token == "" || chatID == "" {
		if failSilent {
			return nil
		}
		return ErrNotConfigured
	}

	if n.minInterval > 0 && !n.lastSend.IsZero() {
		if wait := n.minInterval - time.Since(n.lastSend); wait > 0 {
			if err := n.sleepFn(ctx, wait); err != nil {
				if n.stopCtx.Err() != nil {
					return ErrClosed
				}
				return err
			}
		}
	}

	// Re-check after sleeping in case config changed or Close was called.
	token, chatID, enabled, closed = n.configSnapshot()
	if closed {
		return ErrClosed
	}
	if !enabled && !allowWhenDisabled {
		if failSilent {
			return nil
		}
		return ErrDisabled
	}
	if token == "" || chatID == "" {
		if failSilent {
			return nil
		}
		return ErrNotConfigured
	}

	err := sendFn(ctx, token, chatID)
	n.lastSend = time.Now()

	// Do not record shutdown or caller cancellation as a failed delivery attempt.
	if err != nil && n.stopCtx.Err() != nil {
		return ErrClosed
	}
	if err != nil && errors.Is(ctx.Err(), context.Canceled) {
		scrubbedMsg := ScrubToken(err.Error(), token)
		return fmt.Errorf("%s: %w", scrubbedMsg, ctx.Err())
	}

	res := &DeliveryResult{
		At: time.Now().UTC(),
		OK: err == nil,
	}
	var scrubbedErr error
	if err != nil {
		scrubbedMsg := ScrubToken(err.Error(), token)
		res.Error = scrubbedMsg
		if ctxErr := ctx.Err(); ctxErr != nil {
			scrubbedErr = fmt.Errorf("%s: %w", scrubbedMsg, ctxErr)
		} else {
			scrubbedErr = errors.New(scrubbedMsg)
		}
	}

	n.mu.Lock()
	n.lastResult = res
	n.mu.Unlock()

	return scrubbedErr
}

type sendMessageRequest struct {
	ChatID                string `json:"chat_id"`
	Text                  string `json:"text"`
	ParseMode             string `json:"parse_mode"`
	DisableWebPagePreview bool   `json:"disable_web_page_preview"`
}

type apiResponse struct {
	OK          *bool  `json:"ok"`
	ErrorCode   int    `json:"error_code"`
	Description string `json:"description"`
	Parameters  struct {
		RetryAfter *int `json:"retry_after"`
	} `json:"parameters"`
}

func (n *Notifier) postWithRetry(ctx context.Context, token, chatID, text string) error {
	payload, err := json.Marshal(sendMessageRequest{
		ChatID:                chatID,
		Text:                  text,
		ParseMode:             "HTML",
		DisableWebPagePreview: true,
	})
	if err != nil {
		return fmt.Errorf("encode telegram payload: %w", err)
	}
	endpoint := n.baseURL + "/bot" + url.PathEscape(token) + "/sendMessage"
	return n.postBytesWithRetry(ctx, n.httpClient, endpoint, "application/json", payload)
}

func (n *Notifier) postDocumentWithRetry(ctx context.Context, token, chatID, filename string, data []byte, caption string) error {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("chat_id", chatID); err != nil {
		return fmt.Errorf("encode multipart chat_id: %w", err)
	}
	if caption != "" {
		if err := mw.WriteField("caption", caption); err != nil {
			return fmt.Errorf("encode multipart caption: %w", err)
		}
		if err := mw.WriteField("parse_mode", "HTML"); err != nil {
			return fmt.Errorf("encode multipart parse_mode: %w", err)
		}
	}
	fw, err := mw.CreateFormFile("document", filename)
	if err != nil {
		return fmt.Errorf("create multipart document: %w", err)
	}
	if _, err := fw.Write(data); err != nil {
		return fmt.Errorf("write multipart document: %w", err)
	}
	if err := mw.Close(); err != nil {
		return fmt.Errorf("finalize multipart payload: %w", err)
	}
	endpoint := n.baseURL + "/bot" + url.PathEscape(token) + "/sendDocument"
	return n.postBytesWithRetry(ctx, n.docClient, endpoint, mw.FormDataContentType(), body.Bytes())
}

func (n *Notifier) postBytesWithRetry(ctx context.Context, client *http.Client, endpoint, contentType string, payload []byte) error {
	status, apiResp, retryAfterHeader, err := n.postOnce(ctx, client, endpoint, contentType, payload)
	if err != nil {
		return err
	}
	if status == http.StatusTooManyRequests {
		delay := retryDelay(apiResp.Parameters.RetryAfter, retryAfterHeader)
		if delay > 0 {
			if err := n.sleepFn(ctx, delay); err != nil {
				return err
			}
		}
		status, apiResp, _, err = n.postOnce(ctx, client, endpoint, contentType, payload)
		if err != nil {
			return err
		}
	}

	if status >= 200 && status < 300 && (apiResp.OK == nil || *apiResp.OK) {
		return nil
	}
	if apiResp.Description != "" {
		if status != 0 {
			return fmt.Errorf("telegram API HTTP %d: %s", status, apiResp.Description)
		}
		return fmt.Errorf("telegram API error: %s", apiResp.Description)
	}
	return fmt.Errorf("telegram API returned HTTP %d", status)
}

func (n *Notifier) postOnce(ctx context.Context, client *http.Client, endpoint, contentType string, payload []byte) (int, apiResponse, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, apiResponse{}, "", err
	}
	req.Header.Set("Content-Type", contentType)

	resp, err := client.Do(req)
	if err != nil {
		return 0, apiResponse{}, "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	if err != nil {
		return resp.StatusCode, apiResponse{}, resp.Header.Get("Retry-After"), fmt.Errorf("read telegram response (HTTP %d): %w", resp.StatusCode, err)
	}

	var parsed apiResponse
	if len(body) > 0 {
		_ = json.Unmarshal(body, &parsed)
	}
	return resp.StatusCode, parsed, resp.Header.Get("Retry-After"), nil
}

func retryDelay(retryAfter *int, header string) time.Duration {
	if retryAfter != nil {
		if *retryAfter <= 0 {
			return 0
		}
		d := time.Duration(*retryAfter) * time.Second
		if d > maxRetryAfter {
			return maxRetryAfter
		}
		return d
	}
	if header != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(header)); err == nil {
			if secs <= 0 {
				return 0
			}
			d := time.Duration(secs) * time.Second
			if d > maxRetryAfter {
				return maxRetryAfter
			}
			return d
		}
	}
	return time.Second
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
