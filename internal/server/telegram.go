package server

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/telegram"
)

const (
	maxTelegramTokenLen    = 512
	maxTelegramChatIDLen   = 32
	telegramTestCooldown   = 10 * time.Second
	telegramTestTimeout    = 15 * time.Second
	telegramBackupCooldown = 60 * time.Second
	telegramBackupTimeout  = 130 * time.Second
)

type telegramState struct {
	syncMu       sync.Mutex // serializes Store reads -> Notifier/Poller UpdateConfig
	backupMu     sync.Mutex // serializes scheduled backup slot checks
	mu           sync.Mutex
	baseURL      string
	httpClient   *http.Client
	pollClient   *http.Client
	minInterval  time.Duration
	notifier     *telegram.Notifier
	poller       *telegram.Poller
	closed       bool
	lastTestAt   time.Time
	lastBackupAt time.Time
	settings     *api.TelegramSettings
	events       *telegramEventsState
}

func (s *Server) initTelegram() {
	ev := newTelegramEventsState()
	if s.Store != nil {
		if status, err := s.Store.JobGitHubStatus(context.Background()); err == nil {
			ev.lastPollerPause = status.PauseReason
		}
	}
	s.tg = &telegramState{events: ev}
}

func (s *Server) startTelegram(ctx context.Context) {
	if err := s.syncTelegramConfig(ctx); err != nil && ctx.Err() == nil {
		s.Log.Warn("telegram initial config sync failed", "err", err)
	}
	if !s.Cfg.Demo {
		s.goBackground(func() {
			s.runTelegramFleetMonitor(ctx)
		})
	}
	s.goBackground(func() {
		<-ctx.Done()
		s.closeTelegram()
	})
}

func (s *Server) closeTelegram() {
	if s.tg == nil {
		return
	}
	s.tg.mu.Lock()
	s.tg.closed = true
	n := s.tg.notifier
	p := s.tg.poller
	s.tg.notifier = nil
	s.tg.poller = nil
	s.tg.mu.Unlock()
	if p != nil {
		p.Close()
	}
	if n != nil {
		n.Close()
	}
}

func (ts *telegramState) notifierFor(log *slog.Logger) *telegram.Notifier {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.closed {
		return nil
	}
	if ts.notifier == nil {
		ts.notifier = telegram.NewNotifier(telegram.Options{
			BaseURL:     ts.baseURL,
			HTTPClient:  ts.httpClient,
			MinInterval: ts.minInterval,
			Logger:      log,
		})
	}
	return ts.notifier
}

func (ts *telegramState) pollerFor(s *Server, create bool) *telegram.Poller {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.closed {
		return nil
	}
	if ts.poller == nil {
		if !create {
			return nil
		}
		client := ts.pollClient
		if client == nil {
			client = ts.httpClient
		}
		ts.poller = telegram.NewPoller(telegram.PollerOptions{
			BaseURL:    ts.baseURL,
			HTTPClient: client,
			Now:        s.Now,
			Logger:     s.Log,
			Commands:   telegram.DefaultBotCommands(),
			Handler:    s.handleTelegramCommand,
			Reply: func(ctx context.Context, text string) error {
				n := ts.notifierFor(s.Log)
				if n == nil {
					return telegram.ErrClosed
				}
				return n.ReplySync(ctx, text)
			},
		})
	}
	return ts.poller
}

// syncTelegramConfig reads the stored Telegram settings and bot token, caches
// the settings snapshot in memory, and pushes them to the active Notifier and Poller.
func (s *Server) syncTelegramConfig(ctx context.Context) error {
	if s.tg == nil || s.Store == nil {
		return nil
	}
	s.tg.syncMu.Lock()
	defer s.tg.syncMu.Unlock()

	st, err := s.Store.Settings(ctx)
	if err != nil {
		return err
	}
	tok, found, err := s.Store.GetSecret(ctx, store.SecretTelegramToken)
	if err != nil {
		return err
	}
	if !found {
		tok = ""
	}
	var tg api.TelegramSettings
	if st.Telegram != nil {
		tg = *st.Telegram
	}

	s.tg.mu.Lock()
	if st.Telegram != nil {
		cp := *st.Telegram
		s.tg.settings = &cp
	} else {
		s.tg.settings = nil
	}
	closed := s.tg.closed
	n := s.tg.notifier
	if !closed && n == nil && st.Telegram != nil && (tg.Enabled || tg.CommandsEnabled || tg.BackupEnabled) && tok != "" {
		n = telegram.NewNotifier(telegram.Options{
			BaseURL:     s.tg.baseURL,
			HTTPClient:  s.tg.httpClient,
			MinInterval: s.tg.minInterval,
			Logger:      s.Log,
		})
		s.tg.notifier = n
	}
	s.tg.mu.Unlock()

	if n != nil && st.Telegram != nil {
		n.UpdateConfig(tok, tg.ChatID, tg.Enabled)
	}
	pollEnabled := tg.CommandsEnabled && tok != "" && strings.TrimSpace(tg.ChatID) != ""
	if p := s.tg.pollerFor(s, pollEnabled); p != nil {
		p.UpdateConfig(tok, tg.ChatID, pollEnabled)
	}
	return nil
}

// telegramSettingsSnapshot returns the cached Telegram settings without hitting SQLite
// once syncTelegramConfig has run.
func (s *Server) telegramSettingsSnapshot(ctx context.Context) (api.TelegramSettings, bool) {
	if s.tg == nil || s.Cfg.Demo {
		return api.TelegramSettings{}, false
	}
	s.tg.mu.Lock()
	st := s.tg.settings
	closed := s.tg.closed
	s.tg.mu.Unlock()
	if closed {
		return api.TelegramSettings{}, false
	}
	if st == nil {
		if err := s.syncTelegramConfig(ctx); err != nil {
			return api.TelegramSettings{}, false
		}
		s.tg.mu.Lock()
		st = s.tg.settings
		s.tg.mu.Unlock()
	}
	if st == nil {
		return api.TelegramSettings{}, false
	}
	return *st, true
}

// cleanTelegram validates and normalizes TelegramSettings for PATCH /api/ui/settings.
func cleanTelegram(tg api.TelegramSettings) (api.TelegramSettings, error) {
	tg.TokenSet = false
	tg.ChatID = strings.TrimSpace(tg.ChatID)
	tg.CIGranularity = strings.TrimSpace(tg.CIGranularity)
	if tg.CIGranularity == "" {
		tg.CIGranularity = api.TelegramCIGranularityRun
	}
	switch tg.CIGranularity {
	case api.TelegramCIGranularityRun, api.TelegramCIGranularityJob, api.TelegramCIGranularityBoth:
	default:
		return tg, inputErrorf("ci_granularity must be run, job, or both")
	}
	if tg.BackupHour < 0 || tg.BackupHour > 23 {
		return tg, inputErrorf("backup_hour must be 0–23")
	}
	if tg.Enabled || tg.CommandsEnabled || tg.BackupEnabled {
		if tg.ChatID == "" {
			return tg, inputErrorf("chat_id is required when Telegram notifications, commands, or daily backups are enabled")
		}
		if err := validateTelegramChatID(tg.ChatID); err != nil {
			return tg, err
		}
	} else if tg.ChatID != "" {
		if err := validateTelegramChatID(tg.ChatID); err != nil {
			return tg, err
		}
	}
	return tg, nil
}

func validateTelegramChatID(chatID string) error {
	if len(chatID) > maxTelegramChatIDLen {
		return inputErrorf("chat_id is longer than %d bytes", maxTelegramChatIDLen)
	}
	if _, err := strconv.ParseInt(chatID, 10, 64); err != nil {
		return inputErrorf("chat_id must be a signed integer (e.g. 123456789 or -1001234567890)")
	}
	return nil
}

func cleanTelegramToken(tok string) (string, error) {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return "", inputErrorf("token is empty")
	}
	if len(tok) > maxTelegramTokenLen {
		return "", inputErrorf("token is longer than %d bytes", maxTelegramTokenLen)
	}
	if strings.IndexFunc(tok, func(c rune) bool { return unicode.IsSpace(c) || unicode.IsControl(c) }) >= 0 {
		return "", inputErrorf("token must not contain whitespace or control characters")
	}
	return tok, nil
}

// handleTelegramTokenPut: PUT /api/ui/settings/telegram-token.
// The token is never echoed or logged.
func (s *Server) handleTelegramTokenPut(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.Demo {
		writeError(w, http.StatusForbidden, "forbidden", "Telegram tokens are disabled in demo mode")
		return
	}
	var req api.SetTokenRequest
	if !readObject(w, r, &req, maxJSONBody) {
		return
	}
	tok, err := cleanTelegramToken(req.Token)
	if err != nil {
		s.writeInputOrInternal(w, r, err)
		return
	}
	ctx := r.Context()
	if err := s.Store.PutSecret(ctx, store.SecretTelegramToken, tok); err != nil {
		s.internalError(w, r, err)
		return
	}
	s.Log.Info("telegram token set")
	if err := s.syncTelegramConfig(ctx); err != nil {
		s.internalError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleTelegramTokenDelete: DELETE /api/ui/settings/telegram-token.
func (s *Server) handleTelegramTokenDelete(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.Demo {
		writeError(w, http.StatusForbidden, "forbidden", "Telegram tokens are disabled in demo mode")
		return
	}
	var req api.ClearTokenRequest
	if !s.passwordConfirmed(w, r, &req, func() string { return req.Password }, "telegram token remove") {
		return
	}
	ctx := r.Context()
	if err := s.Store.DeleteSecret(ctx, store.SecretTelegramToken); err != nil {
		s.internalError(w, r, err)
		return
	}
	s.Log.Info("telegram token removed")
	if err := s.syncTelegramConfig(ctx); err != nil {
		s.internalError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleTelegramTest: POST /api/ui/settings/telegram-test.
func (s *Server) handleTelegramTest(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.Demo {
		writeError(w, http.StatusForbidden, "forbidden", "Telegram test is disabled in demo mode")
		return
	}
	ctx := r.Context()
	st, err := s.Store.Settings(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	tok, found, err := s.Store.GetSecret(ctx, store.SecretTelegramToken)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if st.Telegram == nil || !st.Telegram.Enabled {
		writeError(w, http.StatusConflict, "conflict", "Telegram notifications are disabled")
		return
	}
	if !found || strings.TrimSpace(tok) == "" {
		writeError(w, http.StatusConflict, "conflict", "Telegram bot token is not set")
		return
	}
	if strings.TrimSpace(st.Telegram.ChatID) == "" {
		badRequest(w, "Telegram chat ID is required")
		return
	}

	now := s.Now()
	s.tg.mu.Lock()
	if !s.tg.lastTestAt.IsZero() {
		if rem := telegramTestCooldown - now.Sub(s.tg.lastTestAt); rem > 0 {
			s.tg.mu.Unlock()
			secs := max(1, int(math.Ceil(rem.Seconds())))
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeError(w, http.StatusTooManyRequests, "rate_limited", fmt.Sprintf("Try again in %d seconds.", secs))
			return
		}
	}
	s.tg.lastTestAt = now
	s.tg.mu.Unlock()

	if err := s.syncTelegramConfig(ctx); err != nil {
		s.internalError(w, r, err)
		return
	}
	n := s.tg.notifierFor(s.Log)
	if n == nil {
		writeError(w, http.StatusConflict, "conflict", "Telegram notifier is closed")
		return
	}

	testCtx, cancel := context.WithTimeout(ctx, telegramTestTimeout)
	defer cancel()

	host := strings.TrimSpace(s.Cfg.PublicURL)
	msg := "<b>AgentSmith</b>\nTest notification"
	if host != "" {
		msg = "<b>AgentSmith</b>\nTest notification from " + telegram.HTMLEscape(host)
	}
	if err := n.SendSync(testCtx, msg); err != nil {
		writeJSON(w, http.StatusOK, api.TelegramTestResponse{
			OK:    false,
			Error: telegram.ScrubToken(err.Error(), tok),
		})
		return
	}
	writeJSON(w, http.StatusOK, api.TelegramTestResponse{OK: true})
}
