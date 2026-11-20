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

// SetAdminPasswordHash stores the bcrypt hash of the admin password and
// deletes every session, in one transaction: either both happen or neither.
func (s *Store) SetAdminPasswordHash(ctx context.Context, hash string) error {
	raw, err := json.Marshal(hash)
	if err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := putSettingTx(ctx, tx, SettingAdminPassword, raw); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions`); err != nil {
		return err
	}
	return tx.Commit()
}

// putSettingTx upserts one settings row inside tx (the same SQL as PutSetting).
func putSettingTx(ctx context.Context, tx *sql.Tx, key string, valueJSON []byte) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO settings (key, value_json, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
		key, string(valueJSON), time.Now().Unix())
	return err
}
