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

// Join token kinds (join_tokens.kind).
const (
	JoinKindLong  = "long"  // asj_: CLI, files, multi-use
	JoinKindShort = "short" // asc_: the pasted /join/<code> link; single use, ≤ 60 min
)

// JoinToken is a stored join token (only its hash is kept).
type JoinToken struct {
	ID             int64 // permanent invitation id shown on the dashboard
	Hash           string
	Kind           string // JoinKindLong (default) | JoinKindShort
	CreatedAt      time.Time
	ExpiresAt      time.Time
	UsesLeft       int
	RunnerSpecJSON string // api.RunnerSpec as JSON, or ""
}

const (
	MCPUnusedJoinLimit = 3
	MCPJoinsPerDay     = 10
	ActionJoinCreate   = "join_token_create"
	ActionJoinRevoke   = "join_token_revoke"
)

var (
	ErrJoinUnusedLimit = errors.New("too many unused MCP join codes")
	ErrJoinDailyLimit  = errors.New("daily MCP join code limit reached")
)

type joinAudit struct {
	ID         int64  `json:"join_token_id"`
	TokenID    string `json:"token_id,omitempty"`
	Kind       string `json:"kind,omitempty"`
	TTLMinutes int    `json:"ttl_minutes,omitempty"`
}

// CreateJoinToken stores a token from a trusted host caller.
func (s *Store) CreateJoinToken(ctx context.Context, t JoinToken) (int64, error) {
	issued, err := s.CreateJoinTokenAs(ctx, t, ActorCLI)
	return issued.ID, err
}

// CreateJoinTokenAs serializes admission, insertion and attribution with
// other writers, including enrollment and revocation in another process.
func (s *Store) CreateJoinTokenAs(ctx context.Context, t JoinToken, actor string) (JoinToken, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return JoinToken{}, err
	}
	defer tx.Rollback()
	now := s.now()
	if t.Kind == "" {
		t.Kind = JoinKindLong
	}
	tokenID := mcpTokenID(actor)
	if tokenID != "" {
		ttl := t.ExpiresAt.Sub(t.CreatedAt)
		if t.Kind != JoinKindShort || t.UsesLeft != 1 || t.RunnerSpecJSON != "" ||
			ttl < time.Minute || ttl > time.Hour || ttl%time.Minute != 0 {
			return JoinToken{}, ErrJoinToken
		}
		// The lifetime and rolling window both start under the write lock.
		t.CreatedAt, t.ExpiresAt = now, now.Add(ttl)
		// Short rows are retained until 24 hours after expiry. Even a
		// consumed or revoked code counts for the whole rolling day.
		var unused, daily int
		err := tx.QueryRowContext(ctx, `SELECT
			COUNT(CASE WHEN revoked=0 AND used_by='' AND uses_left>0 AND expires_at>? THEN 1 END),
			COUNT(CASE WHEN mcp_token_id=? AND created_at>? THEN 1 END)
			FROM join_tokens WHERE mcp_token_id<>''`, Unix(now), tokenID, Unix(now.Add(-24*time.Hour))).Scan(&unused, &daily)
		switch {
		case err != nil:
			return JoinToken{}, err
		case unused >= MCPUnusedJoinLimit:
			return JoinToken{}, ErrJoinUnusedLimit
		case daily >= MCPJoinsPerDay:
			return JoinToken{}, ErrJoinDailyLimit
		}
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO join_tokens (hash, kind, created_at, expires_at, uses_left, runner_spec_json, mcp_token_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		t.Hash, t.Kind, Unix(t.CreatedAt), Unix(t.ExpiresAt), t.UsesLeft, t.RunnerSpecJSON, tokenID)
	if err != nil {
		return JoinToken{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return JoinToken{}, err
	}
	detail := joinAudit{ID: id, TokenID: tokenID, Kind: t.Kind, TTLMinutes: int(t.ExpiresAt.Sub(t.CreatedAt) / time.Minute)}
	if err := auditMCPAccess(ctx, tx, now, actor, ActionJoinCreate, detail); err != nil {
		return JoinToken{}, err
	}
	if err := tx.Commit(); err != nil {
		return JoinToken{}, err
	}
	t.ID = id
	return t, nil
}

// JoinCodeStatus is what the dashboard shows for one short code.
type JoinCodeStatus struct {
	ID        int64
	Kind      string
	ExpiresAt time.Time
	UsesLeft  int
	Revoked   bool
	UsedBy    string // machine id
	UsedIP    string
	UsedAt    *time.Time
}

// State is shared by the dashboard and MCP. Consumption wins over expiry.
func (st JoinCodeStatus) State(now time.Time) string {
	switch {
	case st.UsedBy != "":
		return "used"
	case st.Revoked:
		return "revoked"
	case !now.Before(st.ExpiresAt) || st.UsesLeft <= 0:
		return "expired"
	}
	return "unused"
}

func (s *Store) JoinCodeStatus(ctx context.Context, id int64, actor string) (JoinCodeStatus, error) {
	return joinCodeStatus(ctx, s.DB, id, actor)
}

func joinCodeStatus(ctx context.Context, q queryer, id int64, actor string) (JoinCodeStatus, error) {
	var st JoinCodeStatus
	var expires int64
	var usedAt sql.NullInt64
	query := `SELECT id, kind, expires_at, uses_left, revoked, used_by, used_ip, used_at FROM join_tokens WHERE id=?`
	if mcpTokenID(actor) != "" {
		// Neither disclose nor revoke a long token or a runner invitation.
		query += ` AND kind='short' AND runner_spec_json='' AND expires_at-created_at BETWEEN 60 AND 3600
			AND ((used_by='' AND uses_left=1) OR (used_by<>'' AND uses_left=0))`
	}
	err := q.QueryRowContext(ctx, query, id).Scan(&st.ID, &st.Kind, &expires, &st.UsesLeft, &st.Revoked, &st.UsedBy, &st.UsedIP, &usedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return st, ErrNotFound
	}
	if err != nil {
		return st, err
	}
	st.ExpiresAt, st.UsedAt = Time(expires), NullTime(usedAt)
	return st, nil
}

// RevokeJoinCode returns the state observed under the write lock, including
// when a concurrent enrollment or revoke won. Only a real change is audited.
func (s *Store) RevokeJoinCode(ctx context.Context, id int64, actor string) (JoinCodeStatus, bool, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return JoinCodeStatus{}, false, err
	}
	defer tx.Rollback()
	st, err := joinCodeStatus(ctx, tx, id, actor)
	if err != nil || st.Revoked || st.UsedBy != "" {
		return st, false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE join_tokens SET revoked=1 WHERE id=?`, id); err != nil {
		return st, false, err
	}
	detail := joinAudit{ID: id, TokenID: mcpTokenID(actor)}
	if err := auditMCPAccess(ctx, tx, s.now(), actor, ActionJoinRevoke, detail); err != nil {
		return st, false, err
	}
	if err := tx.Commit(); err != nil {
		return st, false, err
	}
	st.Revoked = true
	return st, true, nil
}

// DeleteRunnerJoinTokensNotIssuedUnder deletes every runner-spec join token
// whose runner_spec_json lacks "issued_under": policy (the server writes that
// tag; rows from earlier versions have none). It returns how many it deleted.
func (s *Store) DeleteRunnerJoinTokensNotIssuedUnder(ctx context.Context, policy int) (int64, error) {
	res, err := s.DB.ExecContext(ctx,
		`DELETE FROM join_tokens WHERE runner_spec_json <> ''
		 AND (CASE WHEN json_valid(runner_spec_json) THEN json_extract(runner_spec_json, '$.issued_under') END) IS NOT ?`, policy)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// UsableJoinToken returns the join token with this hash when it exists, has
// not expired at now and has uses left; otherwise ErrJoinToken. It does not
// consume a use: EnrollMachine does that atomically.
func (s *Store) UsableJoinToken(ctx context.Context, hash string, now time.Time) (JoinToken, error) {
	var t JoinToken
	var created, expires int64
	var revoked int
	err := s.DB.QueryRowContext(ctx,
		`SELECT id, hash, kind, created_at, expires_at, uses_left, runner_spec_json, revoked FROM join_tokens WHERE hash = ?`, hash).
		Scan(&t.ID, &t.Hash, &t.Kind, &created, &expires, &t.UsesLeft, &t.RunnerSpecJSON, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrJoinToken
	}
	if err != nil {
		return t, err
	}
	t.CreatedAt, t.ExpiresAt = Time(created), Time(expires)
	if expires <= Unix(now) || t.UsesLeft <= 0 || revoked != 0 {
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
	FromIP      string // client IP of the enroll, kept on the join token row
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
		`UPDATE join_tokens SET uses_left = uses_left - 1, used_by = ?, used_ip = ?, used_at = ?
		 WHERE hash = ? AND expires_at > ? AND uses_left > 0 AND revoked = 0`,
		m.ID, m.FromIP, Unix(now), joinHash, Unix(now))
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
		`INSERT INTO machines (id, display_name, token_hash, hostname, os, arch, cpu_model, cores, mem_total, kernel, uptime_s, agent_version, created_at, runs_as_root, swap_total)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.DisplayName, m.TokenHash, h.Hostname, h.OS, h.Arch, h.CPUModel, h.Cores,
		clampU64(h.MemTotal), h.Kernel, clampU64(h.UptimeS), h.AgentVersion, Unix(now), boolInt(h.RunsAsRoot), nullU64(h.SwapTotal))
	if err != nil {
		return err
	}
	return tx.Commit()
}

// nullU64 is clampU64, or NULL.
func nullU64(v *uint64) any {
	if v == nil {
		return nil
	}
	return clampU64(*v)
}

// clampU64 converts to the int64 SQLite stores.
func clampU64(v uint64) int64 {
	const maxInt64 = 1<<63 - 1
	if v > maxInt64 {
		return maxInt64
	}
	return int64(v)
}
