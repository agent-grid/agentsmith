package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// ErrJoinToken is returned when a join token is unknown, expired or used up.
var ErrJoinToken = errors.New("invalid, expired or used-up join token")

// JoinToken is a stored join token (only its hash is kept).
type JoinToken struct {
	Hash           string
	CreatedAt      time.Time
	ExpiresAt      time.Time
	UsesLeft       int
	RunnerSpecJSON string // api.RunnerSpec as JSON, or ""
}

// CreateJoinToken stores a new join token.
func (s *Store) CreateJoinToken(ctx context.Context, t JoinToken) error {
	_, err := s.DB.ExecContext(ctx,
		`INSERT INTO join_tokens (hash, created_at, expires_at, uses_left, runner_spec_json) VALUES (?, ?, ?, ?, ?)`,
		t.Hash, Unix(t.CreatedAt), Unix(t.ExpiresAt), t.UsesLeft, t.RunnerSpecJSON)
	return err
}

// RunnerJoinPolicyKey is the state key holding when this server first
// required runner-spec join tokens to be single-use and short-lived.
const RunnerJoinPolicyKey = "runner_join_policy_v1_at"

// ApplyRunnerJoinPolicy returns when that policy took effect. The first call
// records now and deletes every runner-spec join token created before it:
// rows from earlier versions do not keep their original use limit, so a
// partly used multi-use token cannot be told apart from a single-use one.
// deleted is the number of tokens removed by this call.
func (s *Store) ApplyRunnerJoinPolicy(ctx context.Context, now time.Time) (since time.Time, deleted int64, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return since, 0, err
	}
	defer tx.Rollback()
	var at int64
	err = tx.QueryRowContext(ctx, `SELECT value_json FROM state WHERE key = ?`, RunnerJoinPolicyKey).Scan(&at)
	if err == nil {
		return Time(at), 0, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return since, 0, err
	}
	at = Unix(now)
	if _, err := tx.ExecContext(ctx, `INSERT INTO state (key, value_json, updated_at) VALUES (?, ?, ?)`, RunnerJoinPolicyKey, at, at); err != nil {
		return since, 0, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM join_tokens WHERE runner_spec_json <> '' AND created_at < ?`, at)
	if err != nil {
		return since, 0, err
	}
	if deleted, err = res.RowsAffected(); err != nil {
		return since, 0, err
	}
	return Time(at), deleted, tx.Commit()
}

// UsableJoinToken returns the join token with this hash when it exists, has
// not expired at now and has uses left; otherwise ErrJoinToken. It does not
// consume a use: EnrollMachine does that atomically.
func (s *Store) UsableJoinToken(ctx context.Context, hash string, now time.Time) (JoinToken, error) {
	var t JoinToken
	var created, expires int64
	err := s.DB.QueryRowContext(ctx,
		`SELECT hash, created_at, expires_at, uses_left, runner_spec_json FROM join_tokens WHERE hash = ?`, hash).
		Scan(&t.Hash, &created, &expires, &t.UsesLeft, &t.RunnerSpecJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrJoinToken
	}
	if err != nil {
		return t, err
	}
	t.CreatedAt, t.ExpiresAt = Time(created), Time(expires)
	if expires <= Unix(now) || t.UsesLeft <= 0 {
		return t, ErrJoinToken
	}
	return t, nil
}

// NewMachine is what enrollment inserts.
type NewMachine struct {
	ID          string
	DisplayName string
	TokenHash   string // sha256 hex of the asa_ credential
	Host        api.Host
}

// EnrollMachine consumes one use of the join token and creates the machine,
// in one transaction. Expiry is checked against clock() read after the write
// lock is held, so time spent waiting (or minting) cannot stretch a token's
// life. It returns ErrJoinToken when the token is unknown, expired or has no
// uses left at the moment of the write.
func (s *Store) EnrollMachine(ctx context.Context, joinHash string, clock func() time.Time, m NewMachine) error {
	tx, err := s.DB.BeginTx(ctx, nil) // _txlock=immediate: the write lock is held from here
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := clock()
	res, err := tx.ExecContext(ctx,
		`UPDATE join_tokens SET uses_left = uses_left - 1 WHERE hash = ? AND expires_at > ? AND uses_left > 0`,
		joinHash, Unix(now))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrJoinToken
	}
	h := m.Host
	_, err = tx.ExecContext(ctx,
		`INSERT INTO machines (id, display_name, token_hash, hostname, os, arch, cpu_model, cores, mem_total, kernel, uptime_s, agent_version, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.DisplayName, m.TokenHash, h.Hostname, h.OS, h.Arch, h.CPUModel, h.Cores,
		clampU64(h.MemTotal), h.Kernel, clampU64(h.UptimeS), h.AgentVersion, Unix(now))
	if err != nil {
		return err
	}
	return tx.Commit()
}

// clampU64 converts to the int64 SQLite stores.
func clampU64(v uint64) int64 {
	const maxInt64 = 1<<63 - 1
	if v > maxInt64 {
		return maxInt64
	}
	return int64(v)
}
