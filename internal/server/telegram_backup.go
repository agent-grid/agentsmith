package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/telegram"
)

const (
	telegramBackupLastSlotKey   = "telegram_backup_last_slot"
	telegramBackupFailedSlotKey = "telegram_backup_failed_slot"
)

var errBackupTooLarge = errors.New("compressed backup exceeds Telegram's 49 MiB upload limit")

type telegramBackup struct {
	filename string
	rawBytes int64
	gzBytes  int64
	gz       []byte
}

func snapshotSQLiteURI(path string) string {
	slash := filepath.ToSlash(path)
	if runtime.GOOS == "windows" {
		slash = "/" + slash
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_txlock", "immediate")
	return (&url.URL{Scheme: "file", Path: slash}).String() + "?" + q.Encode()
}

// createTelegramBackup produces a consistent SQLite snapshot via VACUUM INTO,
// strips credential and session tables, vacuums to reclaim freed pages, and
// gzip-compresses the resulting database into memory.
func (s *Server) createTelegramBackup(ctx context.Context) (*telegramBackup, error) {
	if s.Store == nil || s.Store.DB == nil {
		return nil, errors.New("database store is not initialized")
	}

	dir, err := os.MkdirTemp("", "agentsmith-backup-*")
	if err != nil {
		return nil, fmt.Errorf("create backup temp dir: %w", err)
	}
	defer os.RemoveAll(dir)

	snapPath := filepath.Join(dir, "snapshot.db")
	if _, err := s.Store.DB.ExecContext(ctx, `VACUUM INTO ?`, snapPath); err != nil {
		return nil, fmt.Errorf("vacuum into snapshot: %w", err)
	}
	if err := os.Chmod(snapPath, 0o600); err != nil {
		return nil, fmt.Errorf("chmod snapshot: %w", err)
	}

	tmpDB, err := sql.Open("sqlite", snapshotSQLiteURI(snapPath))
	if err != nil {
		return nil, fmt.Errorf("open snapshot db: %w", err)
	}
	tmpDB.SetMaxOpenConns(1)

	var stripErr error
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{sql: `DELETE FROM secrets`},
		{sql: `DELETE FROM sessions`},
		{sql: `DELETE FROM join_tokens`},
		{sql: `DELETE FROM api_tokens`},
		{sql: `DELETE FROM settings WHERE key = ?`, args: []any{store.SettingAdminPassword}},
		{sql: `VACUUM`},
	} {
		if _, err := tmpDB.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			stripErr = fmt.Errorf("sanitize snapshot (%s): %w", stmt.sql, err)
			break
		}
	}
	closeErr := tmpDB.Close()
	if stripErr != nil {
		return nil, stripErr
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close snapshot db: %w", closeErr)
	}

	f, err := os.Open(snapPath)
	if err != nil {
		return nil, fmt.Errorf("read sanitized snapshot: %w", err)
	}
	defer f.Close()

	var buf bytes.Buffer
	gzw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, fmt.Errorf("init gzip writer: %w", err)
	}
	rawBytes, err := io.Copy(gzw, f)
	if err != nil {
		_ = gzw.Close()
		return nil, fmt.Errorf("compress snapshot: %w", err)
	}
	if err := gzw.Close(); err != nil {
		return nil, fmt.Errorf("finalize gzip snapshot: %w", err)
	}

	nowLocal := s.Now().In(time.Local)
	filename := fmt.Sprintf("agentsmith-backup-%s.db.gz", nowLocal.Format("2006-01-02-1504"))
	gzBytes := int64(buf.Len())
	res := &telegramBackup{
		filename: filename,
		rawBytes: rawBytes,
		gzBytes:  gzBytes,
		gz:       buf.Bytes(),
	}
	if gzBytes > int64(telegram.TelegramFileLimit) {
		return res, fmt.Errorf("%w (%s compressed, %s raw)", errBackupTooLarge, formatBackupBytes(gzBytes), formatBackupBytes(rawBytes))
	}
	return res, nil
}

func formatBackupBytes(b int64) string {
	switch {
	case b >= 1024*1024:
		return fmt.Sprintf("%.1f MiB", float64(b)/(1024*1024))
	case b >= 1024:
		return fmt.Sprintf("%.1f KiB", float64(b)/1024)
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func (s *Server) telegramBackupCaption(b *telegramBackup) string {
	var out strings.Builder
	out.WriteString("<b>AgentSmith database backup</b>\n")
	if host := strings.TrimSpace(s.Cfg.PublicURL); host != "" {
		out.WriteString("Server: ")
		out.WriteString(telegram.HTMLEscape(host))
		out.WriteByte('\n')
	}
	out.WriteString("File: <code>")
	out.WriteString(telegram.HTMLEscape(b.filename))
	out.WriteString("</code>\nSize: ")
	out.WriteString(formatBackupBytes(b.gzBytes))
	out.WriteString(" compressed (")
	out.WriteString(formatBackupBytes(b.rawBytes))
	out.WriteString(" raw)\nNote: <code>secrets</code>, <code>sessions</code>, <code>join_tokens</code>, <code>api_tokens</code>, and <code>admin_password_bcrypt</code> stripped; archive is unencrypted.")
	return out.String()
}

// latestBackupSlot returns the YYYY-MM-DD slot of the most recent scheduled
// daily backup occurrence at backupHour in local time.
func latestBackupSlot(nowLocal time.Time, backupHour int) string {
	if nowLocal.Hour() >= backupHour {
		return nowLocal.Format("2006-01-02")
	}
	return nowLocal.AddDate(0, 0, -1).Format("2006-01-02")
}

// handleTelegramBackup: POST /api/ui/settings/telegram-backup.
func (s *Server) handleTelegramBackup(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.Demo {
		writeError(w, http.StatusForbidden, "forbidden", "Telegram backup is disabled in demo mode")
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
	if !found || strings.TrimSpace(tok) == "" {
		writeError(w, http.StatusConflict, "conflict", "Telegram bot token is not set")
		return
	}
	if st.Telegram == nil || strings.TrimSpace(st.Telegram.ChatID) == "" {
		badRequest(w, "Telegram chat ID is required")
		return
	}

	now := s.Now()
	s.tg.mu.Lock()
	if s.tg.closed {
		s.tg.mu.Unlock()
		writeError(w, http.StatusConflict, "conflict", "Telegram notifier is closed")
		return
	}
	if !s.tg.lastBackupAt.IsZero() {
		if rem := telegramBackupCooldown - now.Sub(s.tg.lastBackupAt); rem > 0 {
			s.tg.mu.Unlock()
			secs := max(1, int(math.Ceil(rem.Seconds())))
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeError(w, http.StatusTooManyRequests, "rate_limited", fmt.Sprintf("Try again in %d seconds.", secs))
			return
		}
	}
	s.tg.lastBackupAt = now
	s.tg.mu.Unlock()

	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(135 * time.Second))

	if err := s.syncTelegramConfig(ctx); err != nil {
		s.internalError(w, r, err)
		return
	}
	n := s.tg.notifierFor(s.Log)
	if n == nil {
		writeError(w, http.StatusConflict, "conflict", "Telegram notifier is closed")
		return
	}
	n.UpdateConfig(tok, st.Telegram.ChatID, st.Telegram.Enabled)

	backupCtx, cancel := context.WithTimeout(ctx, telegramBackupTimeout)
	defer cancel()

	b, err := s.createTelegramBackup(backupCtx)
	if err != nil {
		resp := api.TelegramBackupResponse{
			OK:    false,
			Error: telegram.ScrubToken(err.Error(), tok),
		}
		if b != nil {
			resp.Filename = b.filename
			resp.RawBytes = b.rawBytes
			resp.GzBytes = b.gzBytes
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	if err := n.SendDocumentSync(backupCtx, b.filename, b.gz, s.telegramBackupCaption(b)); err != nil {
		writeJSON(w, http.StatusOK, api.TelegramBackupResponse{
			OK:       false,
			Filename: b.filename,
			RawBytes: b.rawBytes,
			GzBytes:  b.gzBytes,
			Error:    telegram.ScrubToken(err.Error(), tok),
		})
		return
	}

	writeJSON(w, http.StatusOK, api.TelegramBackupResponse{
		OK:       true,
		Filename: b.filename,
		RawBytes: b.rawBytes,
		GzBytes:  b.gzBytes,
	})
}

// checkTelegramBackupDue checks whether a scheduled daily DB backup is due
// for the current local date/hour and uploads it to Telegram once per slot
// (with at most one retry on transient failure).
func (s *Server) checkTelegramBackupDue(ctx context.Context) {
	if s.tg == nil || s.Store == nil || s.Cfg.Demo || ctx.Err() != nil {
		return
	}
	s.tg.backupMu.Lock()
	defer s.tg.backupMu.Unlock()

	st, err := s.Store.Settings(ctx)
	if err != nil || st.Telegram == nil || !st.Telegram.BackupEnabled {
		return
	}
	chatID := strings.TrimSpace(st.Telegram.ChatID)
	if chatID == "" {
		return
	}
	tok, found, err := s.Store.GetSecret(ctx, store.SecretTelegramToken)
	if err != nil || !found || strings.TrimSpace(tok) == "" {
		return
	}

	nowLocal := s.Now().In(time.Local)
	dueSlot := latestBackupSlot(nowLocal, st.Telegram.BackupHour)

	var lastSlot string
	lastFound, err := s.Store.GetState(ctx, telegramBackupLastSlotKey, &lastSlot)
	if err != nil {
		s.Log.Warn("telegram backup read last slot failed", "err", err)
		return
	}
	if !lastFound || lastSlot == "" {
		if err := s.Store.PutState(ctx, telegramBackupLastSlotKey, dueSlot); err != nil {
			s.Log.Warn("telegram backup baseline slot failed", "err", err)
		}
		return
	}
	if lastSlot >= dueSlot {
		return
	}

	n := s.tg.notifierFor(s.Log)
	if n == nil {
		return
	}
	n.UpdateConfig(tok, chatID, st.Telegram.Enabled)

	backupCtx, cancel := context.WithTimeout(ctx, telegramBackupTimeout)
	defer cancel()

	b, err := s.createTelegramBackup(backupCtx)
	if errors.Is(err, errBackupTooLarge) {
		s.Log.Warn("telegram scheduled backup skipped: file too large", "err", telegram.ScrubToken(err.Error(), tok))
		if putErr := s.Store.PutState(ctx, telegramBackupLastSlotKey, dueSlot); putErr != nil {
			s.Log.Warn("telegram backup update last slot failed", "err", putErr)
		}
		warnCtx, warnCancel := context.WithTimeout(ctx, telegramTestTimeout)
		defer warnCancel()
		warnMsg := fmt.Sprintf(
			"<b>AgentSmith database backup skipped</b>\n%s",
			telegram.HTMLEscape(err.Error()),
		)
		if sendErr := n.ReplySync(warnCtx, warnMsg); sendErr != nil {
			s.Log.Warn("telegram backup size warning failed", "err", telegram.ScrubToken(sendErr.Error(), tok))
		}
		return
	}
	if err == nil {
		err = n.SendDocumentSync(backupCtx, b.filename, b.gz, s.telegramBackupCaption(b))
	}
	if err == nil {
		if putErr := s.Store.PutState(ctx, telegramBackupLastSlotKey, dueSlot); putErr != nil {
			s.Log.Warn("telegram backup update last slot failed", "err", putErr)
		}
		return
	}

	s.Log.Warn("telegram scheduled backup failed", "slot", dueSlot, "err", telegram.ScrubToken(err.Error(), tok))
	var failedSlot string
	if _, readErr := s.Store.GetState(ctx, telegramBackupFailedSlotKey, &failedSlot); readErr == nil && failedSlot == dueSlot {
		if putErr := s.Store.PutState(ctx, telegramBackupLastSlotKey, dueSlot); putErr != nil {
			s.Log.Warn("telegram backup update last slot failed", "err", putErr)
		}
		return
	}
	if putErr := s.Store.PutState(ctx, telegramBackupFailedSlotKey, dueSlot); putErr != nil {
		s.Log.Warn("telegram backup update failed slot failed", "err", putErr)
	}
}
