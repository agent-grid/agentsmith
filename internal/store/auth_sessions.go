package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// CreateSession stores the SHA-256 hex of a session id.
func (s *Store) CreateSession(ctx context.Context, hash string, now, expires time.Time) error {
	_, err := s.DB.ExecContext(ctx,
		`INSERT INTO sessions (hash, created_at, expires_at) VALUES (?, ?, ?)`,
		hash, Unix(now), Unix(expires))
	return err
}

// ErrPasswordChanged means the admin password hash changed after password
// verification.
var ErrPasswordChanged = errors.New("admin password changed during confirmation")

// CreateLoginSession stores a session for a login that verified the password
// against passwordHash. The bcrypt comparison stays outside the transaction;
// inside it, which holds the write lock from the start (_txlock=immediate),
// the stored hash is read again and the session is inserted only if it is
// still passwordHash. A reset replaces the hash and purges sessions in one
// transaction, so it either comes first and this login fails, or comes after
// and purges this session. Every reset stores a fresh salt, so the hash also
// changes when the password is set to the same value.
func (s *Store) CreateLoginSession(ctx context.Context, passwordHash, hash string, now, expires time.Time) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkPasswordHashTx(ctx, tx, passwordHash); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO sessions (hash, created_at, expires_at) VALUES (?, ?, ?)`,
		hash, Unix(now), Unix(expires)); err != nil {
		return err
	}
	return tx.Commit()
}

// checkPasswordHashTx ties a password-confirmed action to the verified hash.
func checkPasswordHashTx(ctx context.Context, tx *sql.Tx, passwordHash string) error {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value_json FROM settings WHERE key = ?`, SettingAdminPassword).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPasswordChanged
	}
	if err != nil {
		return err
	}
	var current string
	if err := json.Unmarshal([]byte(raw), &current); err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(current), []byte(passwordHash)) != 1 {
		return ErrPasswordChanged
	}
	return nil
}

// SessionValid reports whether a session with this hash exists and has not
// expired at now.
func (s *Store) SessionValid(ctx context.Context, hash string, now time.Time) (bool, error) {
	var stored string
	var expires int64
	err := s.DB.QueryRowContext(ctx,
		`SELECT hash, expires_at FROM sessions WHERE hash = ?`, hash).Scan(&stored, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if subtle.ConstantTimeCompare([]byte(stored), []byte(hash)) != 1 {
		return false, nil
	}
	return expires > Unix(now), nil
}

// DeleteSession removes one session.
func (s *Store) DeleteSession(ctx context.Context, hash string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE hash = ?`, hash)
	return err
}

// DeleteAllSessions logs everybody out (used after a password reset).
func (s *Store) DeleteAllSessions(ctx context.Context) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM sessions`)
	return err
}

// AdminPasswordHash returns the stored bcrypt hash of the admin password.
func (s *Store) AdminPasswordHash(ctx context.Context) (hash string, found bool, err error) {
	found, err = s.GetSetting(ctx, SettingAdminPassword, &hash)
	return hash, found, err
}

// SetAdminPasswordHash stores the bcrypt hash of the admin password, deletes
// every session and revokes every API token, in one transaction: either all
// happen or none. It returns how many API tokens it revoked.
func (s *Store) SetAdminPasswordHash(ctx context.Context, hash string) (revokedTokens int, err error) {
	raw, err := json.Marshal(hash)
	if err != nil {
		return 0, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := putSettingTx(ctx, tx, SettingAdminPassword, raw); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions`); err != nil {
		return 0, err
	}
	// A token outlives no password: whoever held the old one may have
	// minted it (SPEC.md §5.5).
	n, err := revokeAllAPITokensTx(ctx, tx, time.Now())
	if err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

// putSettingTx upserts one settings row inside tx (the same SQL as PutSetting).
func putSettingTx(ctx context.Context, tx *sql.Tx, key string, valueJSON []byte) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO settings (key, value_json, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
		key, string(valueJSON), time.Now().Unix())
	return err
}
