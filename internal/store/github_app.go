package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// SecretGitHubApp holds the GitHub App connection record (JSON: token pair,
// expiries, client ID, verified identity, connection id and token version).
// Never log it.
const SecretGitHubApp = "github_app_connection"

// SecretOp is what UpdateSecret does with fn's answer.
type SecretOp int

const (
	SecretKeep   SecretOp = iota // leave the row as it is
	SecretPut                    // write the returned value
	SecretDelete                 // delete the row
)

// UpdateSecret is an atomic read-modify-write of one secret: fn sees the
// current value (found false when absent) and decides. The transaction takes
// the write lock first (_txlock=immediate), so no other writer runs between
// the read and the write: this is what fences a late refresh against a
// disconnect or reconnect.
func (s *Store) UpdateSecret(ctx context.Context, key string, fn func(cur string, found bool) (string, SecretOp, error)) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var cur string
	err = tx.QueryRowContext(ctx, `SELECT value FROM secrets WHERE key = ?`, key).Scan(&cur)
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	next, op, err := fn(cur, found)
	if err != nil {
		return err
	}
	switch op {
	case SecretPut:
		_, err = tx.ExecContext(ctx,
			`INSERT INTO secrets (key, value, updated_at) VALUES (?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			key, next, time.Now().Unix())
	case SecretDelete:
		_, err = tx.ExecContext(ctx, `DELETE FROM secrets WHERE key = ?`, key)
	default:
		return nil
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}
