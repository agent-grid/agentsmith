package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func TestHTMLEscape(t *testing.T) {
	in := `<b>a & b</b> <script> "quoted" 'single'`
	want := `&lt;b&gt;a &amp; b&lt;/b&gt; &lt;script&gt; &quot;quoted&quot; 'single'`
	if got := HTMLEscape(in); got != want {
		t.Fatalf("HTMLEscape(%q) = %q, want %q", in, got, want)
	}
}

func TestTruncate(t *testing.T) {
	if got := Truncate("hello", 0); got != "" {
		t.Fatalf("Truncate limit 0 = %q, want empty", got)
	}
	if got := Truncate("hello", 10); got != "hello" {
		t.Fatalf("Truncate limit 10 = %q, want hello", got)
	}
	// Multi-byte runes must not be split mid-sequence.
	s := "ab…cd"
	if got := Truncate(s, 3); got != "ab…" || !utf8.ValidString(got) {
		t.Fatalf("Truncate(%q, 3) = %q (valid=%v), want %q", s, got, utf8.ValidString(got), "ab…")
	}
}

func TestFitMessage(t *testing.T) {
	exact := strings.Repeat("a", TelegramTextLimit)
	if got := FitMessage(exact); got != exact {
		t.Fatalf("FitMessage changed exact-limit message (len=%d)", utf8.RuneCountInString(got))
	}

	plain := strings.Repeat("x", TelegramTextLimit+200)
	gotPlain := FitMessage(plain)
	if utf8.RuneCountInString(gotPlain) > TelegramTextLimit {
		t.Fatalf("plain FitMessage exceeded limit: %d", utf8.RuneCountInString(gotPlain))
	}
	if !strings.HasSuffix(gotPlain, shortenedSuffix) {
		t.Fatalf("plain FitMessage missing shortened suffix: %q", gotPlain[len(gotPlain)-40:])
	}

	// Cut inside an opening <a href="..."> tag near the truncation boundary.
	prefix := strings.Repeat("a", TelegramTextLimit-utf8.RuneCountInString(shortenedSuffix)-5)
	withCutTag := prefix + `<a href="https://example.com/very/long/path">link</a>` + strings.Repeat("z", 100)
	gotTag := FitMessage(withCutTag)
	if utf8.RuneCountInString(gotTag) > TelegramTextLimit {
		t.Fatalf("tag FitMessage exceeded limit: %d", utf8.RuneCountInString(gotTag))
	}
	if !strings.HasSuffix(gotTag, shortenedSuffix) {
		t.Fatalf("tag FitMessage missing suffix")
	}
	bodyBeforeSuffix := strings.TrimSuffix(gotTag, shortenedSuffix)
	if strings.Contains(bodyBeforeSuffix, "<a") {
		t.Fatalf("expected partial <a tag to be dropped, got tail %q", bodyBeforeSuffix[len(bodyBeforeSuffix)-20:])
	}

	// Unclosed paired HTML tags should be closed cleanly before the suffix.
	nested := "<pre><code>" + strings.Repeat("b", TelegramTextLimit+100) + "</code></pre>"
	gotNested := FitMessage(nested)
	if utf8.RuneCountInString(gotNested) > TelegramTextLimit {
		t.Fatalf("nested FitMessage exceeded limit: %d", utf8.RuneCountInString(gotNested))
	}
	if !strings.HasSuffix(gotNested, "</code></pre>"+shortenedSuffix) {
		t.Fatalf("expected closing tags before suffix, got tail %q", gotNested[len(gotNested)-50:])
	}

	// Cut inside closing tag </b at the boundary.
	cutClosePrefix := strings.Repeat("c", TelegramTextLimit-utf8.RuneCountInString(shortenedSuffix)-5)
	cutClose := "<b>" + cutClosePrefix + "</b>" + strings.Repeat("d", 100)
	gotCutClose := FitMessage(cutClose)
	if utf8.RuneCountInString(gotCutClose) > TelegramTextLimit {
		t.Fatalf("cutClose FitMessage exceeded limit: %d", utf8.RuneCountInString(gotCutClose))
	}
	if !strings.HasSuffix(gotCutClose, "</b>"+shortenedSuffix) {
		t.Fatalf("expected clean </b> before suffix, got tail %q", gotCutClose[len(gotCutClose)-40:])
	}
}

func TestFitMessageEntityBoundary(t *testing.T) {
	budget := TelegramTextLimit - utf8.RuneCountInString(shortenedSuffix)
	entities := []string{"&amp;", "&lt;", "&gt;", "&quot;"}

	for _, ent := range entities {
		for offset := 0; offset <= len(ent)+1; offset++ {
			pad := strings.Repeat("a", budget-offset)
			msg := pad + strings.Repeat(ent, 10)
			got := FitMessage(msg)
			if utf8.RuneCountInString(got) > TelegramTextLimit {
				t.Fatalf("%s offset=%d exceeded limit: %d", ent, offset, utf8.RuneCountInString(got))
			}
			if !strings.HasSuffix(got, shortenedSuffix) {
				t.Fatalf("%s offset=%d missing shortened suffix", ent, offset)
			}
			body := strings.TrimSuffix(got, shortenedSuffix)
			if lastAmp := strings.LastIndexByte(body, '&'); lastAmp >= 0 {
				if lastSemi := strings.LastIndexByte(body, ';'); lastSemi < lastAmp {
					t.Fatalf("%s offset=%d left incomplete entity %q", ent, offset, body[lastAmp:])
				}
			}
		}
	}

	// Sweeping inside paired tags where closing-tag adjustment triggers a second truncation.
	for offset := 0; offset <= 10; offset++ {
		pad := strings.Repeat("b", budget-offset)
		msg := "<b>" + pad + HTMLEscape(`&<>""&<>`) + "</b>"
		got := FitMessage(msg)
		if utf8.RuneCountInString(got) > TelegramTextLimit {
			t.Fatalf("paired offset=%d exceeded limit: %d", offset, utf8.RuneCountInString(got))
		}
		if !strings.HasSuffix(got, "</b>"+shortenedSuffix) {
			t.Fatalf("paired offset=%d missing closing tag: %q", offset, got[len(got)-35:])
		}
		body := strings.TrimSuffix(got, "</b>"+shortenedSuffix)
		if lastAmp := strings.LastIndexByte(body, '&'); lastAmp >= 0 {
			if lastSemi := strings.LastIndexByte(body, ';'); lastSemi < lastAmp {
				t.Fatalf("paired offset=%d left incomplete entity %q", offset, body[lastAmp:])
			}
		}
	}

	// An '&' inside a closed <a href="..."> tag must not be stripped when cutting later text.
	linkPrefix := `<a href="https://example.com?a=1&b=2">ok</a> `
	withLink := linkPrefix + strings.Repeat("x", TelegramTextLimit)
	gotLink := FitMessage(withLink)
	if !strings.HasPrefix(gotLink, linkPrefix) {
		t.Fatalf("FitMessage altered valid link prefix: %q", gotLink[:len(linkPrefix)+10])
	}
}

func TestScrubToken(t *testing.T) {
	token := "123456:TESTTOKEN_fake_bot_secret"
	msg := `Post "https://api.telegram.org/bot123456:TESTTOKEN_fake_bot_secret/sendMessage": auth asa_TESTTOKEN0123456789 failed with 123456:TESTTOKEN_fake_bot_secret`
	got := ScrubToken(msg, token)
	if strings.Contains(got, token) {
		t.Fatalf("bot token leaked in %q", got)
	}
	if strings.Contains(got, "TESTTOKEN0123456789") {
		t.Fatalf("agentsmith token leaked in %q", got)
	}
	if !strings.Contains(got, "/bot[redacted]/sendMessage") {
		t.Fatalf("expected [redacted] in %q", got)
	}
	if !strings.Contains(got, "asa_[REDACTED]") {
		t.Fatalf("expected redact.String masking in %q", got)
	}
}

func TestDisabledNoOp(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	n := NewNotifier(Options{
		Token:       "123456:TESTTOKEN_fake_bot_secret",
		ChatID:      "-100123456",
		Enabled:     false,
		BaseURL:     srv.URL,
		MinInterval: -1,
	})
	defer n.Close()

	n.Send("should not send")
	if err := n.SendSync(context.Background(), "should fail disabled"); !errors.Is(err, ErrDisabled) {
		t.Fatalf("SendSync disabled err = %v, want ErrDisabled", err)
	}
	time.Sleep(30 * time.Millisecond)

	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests when disabled, got %d", hits.Load())
	}
	enabled, last := n.Status()
	if enabled || last != nil {
		t.Fatalf("Status() = (%v, %+v), want (false, nil)", enabled, last)
	}

	// Enabled without chat ID/token is also a no-op for Send and ErrNotConfigured for SendSync.
	n.UpdateConfig("123456:TESTTOKEN_fake_bot_secret", "", true)
	n.Send("missing chat id")
	if err := n.SendSync(context.Background(), "missing chat id"); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("SendSync unconfigured err = %v, want ErrNotConfigured", err)
	}
	if err := n.ReplySync(context.Background(), "missing chat id"); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("ReplySync unconfigured err = %v, want ErrNotConfigured", err)
	}
	time.Sleep(30 * time.Millisecond)
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests when unconfigured, got %d", hits.Load())
	}

	// ReplySync succeeds even when Enabled is false, provided token and chatID are configured.
	n.UpdateConfig("123456:TESTTOKEN_fake_bot_secret", "-100123456", false)
	if err := n.SendSync(context.Background(), "still disabled"); !errors.Is(err, ErrDisabled) {
		t.Fatalf("SendSync disabled err = %v, want ErrDisabled", err)
	}
	if err := n.ReplySync(context.Background(), "command reply"); err != nil {
		t.Fatalf("ReplySync while disabled returned error: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 HTTP request from ReplySync, got %d", hits.Load())
	}
}

func TestSendAndSendSync(t *testing.T) {
	const token = "123456:TESTTOKEN_fake_bot_secret"
	const chatID = "-100999888"

	type captured struct {
		path string
		ct   string
		body sendMessageRequest
	}
	var mu sync.Mutex
	var got []captured
	delivered := make(chan struct{}, 4)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		var req sendMessageRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("unmarshal body: %v", err)
		}
		mu.Lock()
		got = append(got, captured{
			path: r.URL.Path,
			ct:   r.Header.Get("Content-Type"),
			body: req,
		})
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
		delivered <- struct{}{}
	}))
	defer srv.Close()

	n := NewNotifier(Options{
		Token:       token,
		ChatID:      chatID,
		Enabled:     true,
		BaseURL:     srv.URL,
		MinInterval: 20 * time.Millisecond,
	})
	defer n.Close()

	n.Send("<b>Build passed</b>")
	n.Send("<b>Deploy finished</b>")

	for i := 0; i < 2; i++ {
		select {
		case <-delivered:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for async delivery %d", i)
		}
	}

	if err := n.SendSync(context.Background(), "<b>Test ping</b>"); err != nil {
		t.Fatalf("SendSync returned unexpected error: %v", err)
	}
	select {
	case <-delivered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for sync delivery")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("captured %d requests, want 3", len(got))
	}
	wantTexts := []string{"<b>Build passed</b>", "<b>Deploy finished</b>", "<b>Test ping</b>"}
	for i, c := range got {
		if c.path != "/bot"+token+"/sendMessage" {
			t.Fatalf("req[%d] path = %q, want %q", i, c.path, "/bot"+token+"/sendMessage")
		}
		if c.ct != "application/json" {
			t.Fatalf("req[%d] Content-Type = %q, want application/json", i, c.ct)
		}
		if c.body.ChatID != chatID || c.body.Text != wantTexts[i] || c.body.ParseMode != "HTML" || !c.body.DisableWebPagePreview {
			t.Fatalf("req[%d] body = %+v", i, c.body)
		}
	}

	enabled, last := n.Status()
	if !enabled || last == nil || !last.OK || last.Error != "" || last.At.IsZero() {
		t.Fatalf("unexpected Status(): enabled=%v, last=%+v", enabled, last)
	}
}

func TestRateLimit429RetryAfter(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 99","parameters":{"retry_after":99}}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	n := NewNotifier(Options{
		Token:       "123456:TESTTOKEN_fake_bot_secret",
		ChatID:      "-1001",
		Enabled:     true,
		BaseURL:     srv.URL,
		MinInterval: -1,
	})
	defer n.Close()

	var slept []time.Duration
	n.sleepFn = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}

	if err := n.SendSync(context.Background(), "hello"); err != nil {
		t.Fatalf("SendSync after 429 failed: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
	if len(slept) != 1 || slept[0] != maxRetryAfter {
		t.Fatalf("sleep durations = %v, want [%v] (capped at 30s)", slept, maxRetryAfter)
	}
	if last := n.LastResult(); last == nil || !last.OK {
		t.Fatalf("LastResult = %+v, want OK=true", last)
	}
}

func TestRateLimit429RetriesOnlyOnce(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":0}}`))
	}))
	defer srv.Close()

	n := NewNotifier(Options{
		Token:       "123456:TESTTOKEN_fake_bot_secret",
		ChatID:      "-1001",
		Enabled:     true,
		BaseURL:     srv.URL,
		MinInterval: -1,
	})
	defer n.Close()

	err := n.SendSync(context.Background(), "hello")
	if err == nil {
		t.Fatal("expected error when retry also returns 429")
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2 (initial + 1 retry)", attempts.Load())
	}
	last := n.LastResult()
	if last == nil || last.OK || !strings.Contains(last.Error, "429") {
		t.Fatalf("LastResult = %+v, want error containing 429", last)
	}
}

func TestTokenScrubbedOnTransportAndAPIErrors(t *testing.T) {
	const token = "123456:TESTTOKEN_fake_bot_secret"

	// Transport failure: http.Client returns *url.Error containing /bot<token>/sendMessage.
	n := NewNotifier(Options{
		Token:   token,
		ChatID:  "-1001",
		Enabled: true,
		BaseURL: "http://127.0.0.1:1",
		HTTPClient: &http.Client{
			Timeout: 200 * time.Millisecond,
		},
		MinInterval: -1,
	})
	defer n.Close()

	err := n.SendSync(context.Background(), "ping")
	if err == nil {
		t.Fatal("expected transport error")
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("SendSync error leaked token: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("SendSync error missing [redacted]: %q", err.Error())
	}
	last := n.LastResult()
	if last == nil || last.OK {
		t.Fatalf("LastResult = %+v, want failure", last)
	}
	if strings.Contains(last.Error, token) {
		t.Fatalf("LastResult.Error leaked token: %q", last.Error)
	}

	// API error whose description echoes the token and an AgentSmith token.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"bad token ` + token + ` and asa_TESTTOKEN0123456789"}`))
	}))
	defer srv.Close()

	n2 := NewNotifier(Options{
		Token:       token,
		ChatID:      "-1001",
		Enabled:     true,
		BaseURL:     srv.URL,
		MinInterval: -1,
	})
	defer n2.Close()

	err = n2.SendSync(context.Background(), "ping")
	if err == nil {
		t.Fatal("expected 401 error")
	}
	if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "TESTTOKEN0123456789") {
		t.Fatalf("API error leaked secret: %q", err.Error())
	}
}

func TestBoundedQueueNonBlockingAndDropsOldest(t *testing.T) {
	gate := make(chan struct{})
	firstStarted := make(chan struct{})
	var mu sync.Mutex
	var texts []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req sendMessageRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		first := len(texts) == 0
		texts = append(texts, req.Text)
		mu.Unlock()
		if first {
			close(firstStarted)
			<-gate
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	n := NewNotifier(Options{
		Token:       "123456:TESTTOKEN_fake_bot_secret",
		ChatID:      "-1001",
		Enabled:     true,
		BaseURL:     srv.URL,
		MinInterval: -1,
		QueueSize:   2,
	})
	defer n.Close()

	n.Send("m0")
	<-firstStarted

	// While worker is blocked on m0, enqueue 3 items into QueueSize=2 -> m1 dropped, m2 & m3 kept.
	n.Send("m1")
	n.Send("m2")
	n.Send("m3")
	close(gate)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		count := len(texts)
		mu.Unlock()
		if count == 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(texts) != 3 || texts[0] != "m0" || texts[1] != "m2" || texts[2] != "m3" {
		t.Fatalf("delivered texts = %v, want [m0 m2 m3]", texts)
	}
}

func TestGracefulClose(t *testing.T) {
	requestStarted := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-requestStarted:
		default:
			close(requestStarted)
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)

	n := NewNotifier(Options{
		Token:       "123456:TESTTOKEN_fake_bot_secret",
		ChatID:      "-1001",
		Enabled:     true,
		BaseURL:     srv.URL,
		MinInterval: 5 * time.Second,
	})

	n.Send("in-flight")
	n.Send("queued-behind-min-interval")

	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not start first request")
	}

	start := time.Now()
	n.Close()
	n.Close() // idempotent
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Close took %v, expected prompt cancellation", elapsed)
	}

	// Post-close Send is a safe no-op and SendSync returns ErrClosed.
	n.Send("after-close")
	if err := n.SendSync(context.Background(), "after-close"); !errors.Is(err, ErrClosed) {
		t.Fatalf("SendSync after Close = %v, want ErrClosed", err)
	}
}

func TestSendSyncRespectsContext(t *testing.T) {
	requestStarted := make(chan struct{})
	release := make(chan struct{})
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-requestStarted:
		default:
			close(requestStarted)
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	defer close(release)

	n := NewNotifier(Options{
		Token:       "123456:TESTTOKEN_fake_bot_secret",
		ChatID:      "-1001",
		Enabled:     true,
		BaseURL:     srv.URL,
		MinInterval: -1,
	})
	defer n.Close()

	// Pre-cancelled caller context returns context.Canceled immediately without sending or updating LastResult.
	preCanceled, cancelPre := context.WithCancel(context.Background())
	cancelPre()
	if err := n.SendSync(preCanceled, "never-sent"); !errors.Is(err, context.Canceled) {
		t.Fatalf("SendSync(preCanceled) = %v, want context.Canceled", err)
	}
	if hits.Load() != 0 || n.LastResult() != nil {
		t.Fatalf("pre-cancelled SendSync sent request or recorded LastResult: hits=%d last=%+v", hits.Load(), n.LastResult())
	}

	// Block the worker inside an in-flight HTTP request so sendSem is held.
	n.Send("blocking-worker-request")
	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not start blocking request")
	}

	// SendSync with a short deadline must return context.DeadlineExceeded promptly
	// instead of waiting for the worker's delivery to finish.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := n.SendSync(ctx, "waiting-for-sem")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("SendSync(timeout) = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("SendSync(timeout) took %v, expected prompt return", elapsed)
	}
	if last := n.LastResult(); last != nil {
		t.Fatalf("timed-out SendSync waiting on semaphore recorded LastResult: %+v", last)
	}

	// Close while another SendSync is waiting on sendSem must return ErrClosed promptly.
	errCh := make(chan error, 1)
	go func() {
		errCh <- n.SendSync(context.Background(), "waiting-on-close")
	}()
	time.Sleep(30 * time.Millisecond)
	n.Close()
	select {
	case err := <-errCh:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("SendSync during Close = %v, want ErrClosed", err)
		}
	case <-time.After(time.Second):
		t.Fatal("SendSync did not unblock on Close")
	}
}

func TestSendDocumentSync(t *testing.T) {
	const token = "123456:TESTTOKEN_fake_doc_secret"
	const chatID = "-100444555"

	type capturedDoc struct {
		path      string
		chatID    string
		parseMode string
		caption   string
		filename  string
		fileBytes []byte
	}

	var attempts atomic.Int32
	var mu sync.Mutex
	var got capturedDoc

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "multipart/form-data" {
			t.Fatalf("Content-Type = %q (err=%v), want multipart/form-data", r.Header.Get("Content-Type"), err)
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		rec := capturedDoc{path: r.URL.Path}
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("NextPart: %v", err)
			}
			data, err := io.ReadAll(part)
			if err != nil {
				t.Fatalf("ReadAll part %q: %v", part.FormName(), err)
			}
			switch part.FormName() {
			case "chat_id":
				rec.chatID = string(data)
			case "parse_mode":
				rec.parseMode = string(data)
			case "caption":
				rec.caption = string(data)
			case "document":
				rec.filename = part.FileName()
				rec.fileBytes = data
			}
		}
		mu.Lock()
		got = rec
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":1}}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	// Works even when Enabled is false, as long as token and chatID are configured.
	n := NewNotifier(Options{
		Token:       token,
		ChatID:      chatID,
		Enabled:     false,
		BaseURL:     srv.URL,
		MinInterval: -1,
	})
	defer n.Close()

	var slept []time.Duration
	n.sleepFn = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}

	longCaption := "<b>Backup</b> " + strings.Repeat("x", TelegramCaptionLimit+200)
	payload := []byte("gzip-backup-bytes")
	if err := n.SendDocumentSync(context.Background(), "agentsmith-backup-2026-12-15-0300.db.gz", payload, longCaption); err != nil {
		t.Fatalf("SendDocumentSync failed: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2 (with 429 retry)", attempts.Load())
	}
	if len(slept) != 1 || slept[0] != time.Second {
		t.Fatalf("slept = %v, want [1s]", slept)
	}

	mu.Lock()
	defer mu.Unlock()
	if got.path != "/bot"+token+"/sendDocument" {
		t.Fatalf("path = %q, want %q", got.path, "/bot"+token+"/sendDocument")
	}
	if got.chatID != chatID || got.parseMode != "HTML" {
		t.Fatalf("chatID=%q parseMode=%q", got.chatID, got.parseMode)
	}
	if got.filename != "agentsmith-backup-2026-12-15-0300.db.gz" || !bytes.Equal(got.fileBytes, payload) {
		t.Fatalf("document = (%q, %q), want (%q, %q)", got.filename, got.fileBytes, "agentsmith-backup-2026-12-15-0300.db.gz", payload)
	}
	if utf8.RuneCountInString(got.caption) > TelegramCaptionLimit || !strings.HasSuffix(got.caption, shortenedSuffix) {
		t.Fatalf("caption len=%d, tail=%q", utf8.RuneCountInString(got.caption), got.caption[max(0, len(got.caption)-30):])
	}

	// Oversized file is rejected before making any HTTP call.
	oversize := make([]byte, TelegramFileLimit+1)
	if err := n.SendDocumentSync(context.Background(), "too-big.db.gz", oversize, "cap"); err == nil {
		t.Fatal("expected error for oversized document")
	}
	if attempts.Load() != 2 {
		t.Fatalf("oversized upload made unexpected HTTP call (attempts=%d)", attempts.Load())
	}

	// Missing chatID returns ErrNotConfigured; error on API failure scrubs token.
	n.UpdateConfig(token, "", false)
	if err := n.SendDocumentSync(context.Background(), "a.db.gz", payload, ""); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("missing chatID err = %v, want ErrNotConfigured", err)
	}

	srvErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"bad token ` + token + `"}`))
	}))
	defer srvErr.Close()
	nErr := NewNotifier(Options{
		Token:       token,
		ChatID:      chatID,
		BaseURL:     srvErr.URL,
		MinInterval: -1,
	})
	defer nErr.Close()
	err := nErr.SendDocumentSync(context.Background(), "a.db.gz", payload, "")
	if err == nil || strings.Contains(err.Error(), token) {
		t.Fatalf("expected scrubbed error, got %v", err)
	}
}
