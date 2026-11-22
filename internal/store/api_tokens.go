package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// API tokens (ask_) let an AI agent read the fleet over MCP (SPEC.md §5.5).
// Only the SHA-256 hex of a token is stored.

// API token scopes. v1 issues read only; operate is reserved.
const (
	APIScopeRead = "read"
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
	AuditAPITokenCreate = "api_token_create"
	AuditAPITokenRevoke = "api_token_revoke"
)

var (
	// ErrTooManyAPITokens: MaxActiveAPITokens are active already.
	ErrTooManyAPITokens = errors.New("too many active API tokens")
	// ErrAPITokenRate: MaxAPITokensPerHour were created in the last hour.
	ErrAPITokenRate = errors.New("too many API tokens created in the last hour")
)

// APITokenRow is one api_tokens row, without its hash.
type APITokenRow struct {
	ID         string
	Name       string
	Scope      string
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
	TokenID   string `json:"token_id"`
	Name      string `json:"name,omitempty"`
	Scope     string `json:"scope,omitempty"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
	Reason    string `json:"reason,omitempty"` // password_reset when a reset revoked it
}

func auditAPIToken(ctx context.Context, tx *sql.Tx, now time.Time, actor, action string, d apiTokenAudit) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_log (at, actor, action, machine_id, detail_json) VALUES (?, ?, ?, '', ?)`,
		Unix(now), actor, action, string(raw))
	return err
}

// CreateAPIToken stores a new token by its hash, enforcing the active and
// hourly limits inside the transaction, and audits it.
func (s *Store) CreateAPIToken(ctx context.Context, row APITokenRow, hash, actor string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := row.CreatedAt
	var active, recent int
	if err := tx.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(CASE WHEN revoked_at IS NULL AND expires_at > ? THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN created_at > ? THEN 1 ELSE 0 END), 0)
		FROM api_tokens`, Unix(now), Unix(now.Add(-time.Hour))).Scan(&active, &recent); err != nil {
		return err
	}
	if active >= MaxActiveAPITokens {
		return ErrTooManyAPITokens
	}
	if recent >= MaxAPITokensPerHour {
		return ErrAPITokenRate
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO api_tokens (id, name, scope, token_hash, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
		row.ID, row.Name, row.Scope, hash, Unix(now), Unix(row.ExpiresAt)); err != nil {
		return err
	}
	if err := auditAPIToken(ctx, tx, now, actor, AuditAPITokenCreate, apiTokenAudit{
		TokenID: row.ID, Name: row.Name, Scope: row.Scope, ExpiresAt: Unix(row.ExpiresAt),
	}); err != nil {
		return err
	}
	return tx.Commit()
}

const apiTokenCols = `id, name, scope, created_at, expires_at, revoked_at, last_used_at, last_used_ip`

func scanAPIToken(sc interface{ Scan(...any) error }) (APITokenRow, error) {
	var t APITokenRow
	var created, expires int64
	var revoked, used sql.NullInt64
	if err := sc.Scan(&t.ID, &t.Name, &t.Scope, &created, &expires, &revoked, &used, &t.LastUsedIP); err != nil {
		return t, err
	}
	t.CreatedAt, t.ExpiresAt = Time(created), Time(expires)
	t.RevokedAt, t.LastUsedAt = NullTime(revoked), NullTime(used)
	return t, nil
}

// APITokenByHash returns the token with this hash when it is active at now;
// found is false for an unknown, revoked or expired token alike.
func (s *Store) APITokenByHash(ctx context.Context, hash string, now time.Time) (APITokenRow, bool, error) {
	var stored string
	row := s.DB.QueryRowContext(ctx, `SELECT token_hash, `+apiTokenCols+` FROM api_tokens WHERE token_hash = ?`, hash)
	var t APITokenRow
	var created, expires int64
	var revoked, used sql.NullInt64
	err := row.Scan(&stored, &t.ID, &t.Name, &t.Scope, &created, &expires, &revoked, &used, &t.LastUsedIP)
	if errors.Is(err, sql.ErrNoRows) {
		return t, false, nil
	}
	if err != nil {
		return t, false, err
	}
	if subtle.ConstantTimeCompare([]byte(stored), []byte(hash)) != 1 {
		return APITokenRow{}, false, nil
	}
	t.CreatedAt, t.ExpiresAt = Time(created), Time(expires)
	t.RevokedAt, t.LastUsedAt = NullTime(revoked), NullTime(used)
	if !t.Active(now) {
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
		if err := auditAPIToken(ctx, tx, now, actor, AuditAPITokenRevoke, apiTokenAudit{TokenID: id}); err != nil {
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
		if err := auditAPIToken(ctx, tx, now, ActorCLI, AuditAPITokenRevoke, apiTokenAudit{TokenID: id, Reason: "password_reset"}); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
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
