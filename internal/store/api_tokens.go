package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"
)

// API tokens (ask_) let an AI agent read the fleet over MCP (SPEC.md §5.5).
// Only the SHA-256 hex of a token is stored.

// API token scopes. Operate includes read.
const (
	APIScopeRead    = "read"
	APIScopeOperate = "operate"
)

// API token limits (SPEC.md §5.5).
const (
	MaxActiveAPITokens  = 20
	MaxAPITokensPerHour = 10
	// APITokenTouchEvery bounds last_used_at writes per token.
	APITokenTouchEvery = time.Minute
)

// Audit actions for API tokens.
const (
	AuditAPITokenCreate    = "api_token_create"
	AuditAPITokenRevoke    = "api_token_revoke"
	AuditMCPOperateChanged = "mcp_operate_changed"
)

var (
	// ErrTooManyAPITokens: MaxActiveAPITokens are active already.
	ErrTooManyAPITokens = errors.New("too many active API tokens")
	// ErrAPITokenRate: MaxAPITokensPerHour were created in the last hour.
	ErrAPITokenRate       = errors.New("too many API tokens created in the last hour")
	ErrMCPOperateDisabled = errors.New("MCP operate is disabled")
)

// APITokenRow is one api_tokens row, without its hash.
type APITokenRow struct {
	ID         string
	Name       string
	Scope      string
	Tools      []string
	CreatedAt  time.Time
	ExpiresAt  time.Time
	RevokedAt  *time.Time
	LastUsedAt *time.Time
	LastUsedIP string
}

// Active reports whether the token authenticates at now.
func (t APITokenRow) Active(now time.Time) bool {
	return t.RevokedAt == nil && now.Before(t.ExpiresAt)
}

type apiTokenAudit struct {
	TokenID   string   `json:"token_id"`
	Name      string   `json:"name,omitempty"`
	Scope     string   `json:"scope,omitempty"`
	Tools     []string `json:"tools,omitempty"`
	ExpiresAt int64    `json:"expires_at,omitempty"`
	Reason    string   `json:"reason,omitempty"` // password_reset when a reset revoked it
}

func auditMCPAccess(ctx context.Context, tx *sql.Tx, now time.Time, actor, action string, d any) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_log (at, actor, action, machine_id, detail_json) VALUES (?, ?, ?, '', ?)`,
		Unix(now), actor, action, string(raw))
	return err
}

// CreateAPIToken stores a token created by a trusted local caller.
func (s *Store) CreateAPIToken(ctx context.Context, row APITokenRow, hash, actor string) error {
	return s.CreateAPITokenWithPolicy(ctx, row, hash, actor, "", MaxActiveAPITokens)
}

// CreateAPITokenWithPolicy checks authorization and limits in the same
// transaction that inserts the token and its audit row. A nonempty
// passwordHash binds a browser confirmation to the current password.
func (s *Store) CreateAPITokenWithPolicy(ctx context.Context, row APITokenRow, hash, actor, passwordHash string, maxActive int) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if passwordHash != "" {
		if err := checkPasswordHashTx(ctx, tx, passwordHash); err != nil {
			return err
		}
	}
	if row.Scope == APIScopeOperate {
		enabled, err := mcpOperateEnabled(ctx, tx)
		if err != nil {
			return err
		}
		if !enabled {
			return ErrMCPOperateDisabled
		}
	}
	now := row.CreatedAt
	var active, recent int
	if err := tx.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(CASE WHEN revoked_at IS NULL AND expires_at > ? THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN created_at > ? THEN 1 ELSE 0 END), 0)
		FROM api_tokens`, Unix(now), Unix(now.Add(-time.Hour))).Scan(&active, &recent); err != nil {
		return err
	}
	if active >= maxActive {
		return ErrTooManyAPITokens
	}
	if recent >= MaxAPITokensPerHour {
		return ErrAPITokenRate
	}
	tools := []byte("[]")
	if len(row.Tools) > 0 {
		tools, err = json.Marshal(row.Tools)
		if err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO api_tokens (id, name, scope, token_hash, created_at, expires_at, tools) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		row.ID, row.Name, row.Scope, hash, Unix(now), Unix(row.ExpiresAt), string(tools)); err != nil {
		return err
	}
	if err := auditMCPAccess(ctx, tx, now, actor, AuditAPITokenCreate, apiTokenAudit{
		TokenID: row.ID, Name: row.Name, Scope: row.Scope, Tools: row.Tools, ExpiresAt: Unix(row.ExpiresAt),
	}); err != nil {
		return err
	}
	return tx.Commit()
}

const apiTokenCols = `id, name, scope, created_at, expires_at, revoked_at, last_used_at, last_used_ip, tools`

func scanAPIToken(sc interface{ Scan(...any) error }, prefix ...any) (APITokenRow, error) {
	var t APITokenRow
	var created, expires int64
	var revoked, used sql.NullInt64
	var tools string
	if err := sc.Scan(append(prefix, &t.ID, &t.Name, &t.Scope, &created, &expires, &revoked, &used, &t.LastUsedIP, &tools)...); err != nil {
		return t, err
	}
	t.CreatedAt, t.ExpiresAt = Time(created), Time(expires)
	t.RevokedAt, t.LastUsedAt = NullTime(revoked), NullTime(used)
	return t, json.Unmarshal([]byte(tools), &t.Tools)
}

// APITokenByHash returns the token with this hash when it is active at now;
// found is false for an unknown, revoked or expired token alike.
func (s *Store) APITokenByHash(ctx context.Context, hash string, now time.Time) (APITokenRow, bool, error) {
	var stored string
	row := s.DB.QueryRowContext(ctx, `SELECT token_hash, `+apiTokenCols+` FROM api_tokens WHERE token_hash = ?`, hash)
	t, err := scanAPIToken(row, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return t, false, nil
	}
	if err != nil {
		return t, false, err
	}
	if subtle.ConstantTimeCompare([]byte(stored), []byte(hash)) != 1 || !t.Active(now) {
		return APITokenRow{}, false, nil
	}
	return t, true, nil
}

// ListAPITokens returns every token, newest first.
func (s *Store) ListAPITokens(ctx context.Context) ([]APITokenRow, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+apiTokenCols+` FROM api_tokens ORDER BY created_at DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []APITokenRow{}
	for rows.Next() {
		t, err := scanAPIToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// RevokeAPIToken revokes one token at once. Idempotent: an unknown or
// already revoked id changes nothing and is not audited again.
func (s *Store) RevokeAPIToken(ctx context.Context, id string, now time.Time, actor string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE api_tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, Unix(now), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		if err := auditMCPAccess(ctx, tx, now, actor, AuditAPITokenRevoke, apiTokenAudit{TokenID: id}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// TouchAPIToken records a use, at most once per APITokenTouchEvery.
func (s *Store) TouchAPIToken(ctx context.Context, id string, now time.Time, ip string) error {
	_, err := s.DB.ExecContext(ctx,
		`UPDATE api_tokens SET last_used_at = ?, last_used_ip = ? WHERE id = ? AND (last_used_at IS NULL OR last_used_at <= ?)`,
		Unix(now), ip, id, Unix(now.Add(-APITokenTouchEvery)))
	return err
}

// revokeAllAPITokensTx revokes every unrevoked token inside tx (a password
// reset) and audits each. It returns how many it revoked.
func revokeAllAPITokensTx(ctx context.Context, tx *sql.Tx, now time.Time) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM api_tokens WHERE revoked_at IS NULL`)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE api_tokens SET revoked_at = ? WHERE id = ?`, Unix(now), id); err != nil {
			return 0, err
		}
		if err := auditMCPAccess(ctx, tx, now, ActorCLI, AuditAPITokenRevoke, apiTokenAudit{TokenID: id, Reason: "password_reset"}); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// MCPOperateEnabled reads the current opt-in, including changes from the CLI.
func (s *Store) MCPOperateEnabled(ctx context.Context) (bool, error) {
	return mcpOperateEnabled(ctx, s.DB)
}

func mcpOperateEnabled(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (bool, error) {
	var enabled bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM settings WHERE key = ? AND value_json = 'true')`,
		SettingMCPOperate).Scan(&enabled)
	return enabled, err
}

// SetMCPOperate persists and audits an opt-in change. Browser callers pass
// the password hash they verified. The local CLI has direct database access.
func (s *Store) SetMCPOperate(ctx context.Context, enabled bool, actor, passwordHash string, now time.Time) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if passwordHash != "" {
		if err := checkPasswordHashTx(ctx, tx, passwordHash); err != nil {
			return err
		}
	}
	current, err := mcpOperateEnabled(ctx, tx)
	if err != nil || current == enabled {
		return err
	}
	if err := putSettingTx(ctx, tx, SettingMCPOperate, []byte(strconv.FormatBool(enabled))); err != nil {
		return err
	}
	if err := auditMCPAccess(ctx, tx, now, actor, AuditMCPOperateChanged, map[string]bool{"enabled": enabled}); err != nil {
		return err
	}
	return tx.Commit()
}

// APITokenAudit returns the API token rows of audit_log, oldest first.
func (s *Store) APITokenAudit(ctx context.Context) ([]AuditRow, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT at, actor, action, machine_id, detail_json FROM audit_log
		WHERE action IN (?, ?) ORDER BY id`, AuditAPITokenCreate, AuditAPITokenRevoke)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditRow
	for rows.Next() {
		var a AuditRow
		var at int64
		if err := rows.Scan(&at, &a.Actor, &a.Action, &a.MachineID, &a.Detail); err != nil {
			return nil, err
		}
		a.At = Time(at)
		out = append(out, a)
	}
	return out, rows.Err()
}
