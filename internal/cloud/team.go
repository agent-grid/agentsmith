package cloud

import (
	"context"
	"database/sql"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/redact"
)

const teamSchema = `
CREATE TABLE IF NOT EXISTS workspaces (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    deleted_at INTEGER
);
CREATE INDEX IF NOT EXISTS workspaces_deleted ON workspaces(deleted_at) WHERE deleted_at IS NOT NULL;
CREATE TABLE IF NOT EXISTS members (
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role TEXT NOT NULL CHECK (role IN ('owner','viewer')),
    PRIMARY KEY(workspace_id,user_id)
);
CREATE UNIQUE INDEX IF NOT EXISTS members_owner ON members(workspace_id) WHERE role='owner';
CREATE INDEX IF NOT EXISTS members_user ON members(user_id);
CREATE TABLE IF NOT EXISTS invites (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    code_hash TEXT NOT NULL UNIQUE,
    expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS invites_workspace ON invites(workspace_id,expires_at);
CREATE INDEX IF NOT EXISTS invites_expiry ON invites(expires_at);
CREATE TABLE IF NOT EXISTS team_audit (
    id INTEGER PRIMARY KEY,
    at INTEGER NOT NULL,
    action TEXT NOT NULL,
    workspace_id TEXT REFERENCES workspaces(id) ON DELETE SET NULL,
    actor_id TEXT REFERENCES users(id) ON DELETE SET NULL,
    member_id TEXT REFERENCES users(id) ON DELETE SET NULL,
    invite_id TEXT,
    expires_at INTEGER
);
CREATE INDEX IF NOT EXISTS team_audit_at ON team_audit(at);
CREATE INDEX IF NOT EXISTS team_audit_workspace ON team_audit(workspace_id);
CREATE INDEX IF NOT EXISTS team_audit_actor ON team_audit(actor_id);
CREATE INDEX IF NOT EXISTS team_audit_member ON team_audit(member_id);
`

const teamInviteLifetime = 24 * time.Hour

func (s *Server) teamRoutes(m *http.ServeMux) {
	const workspace = "/api/workspaces/{wid}"
	m.HandleFunc("GET /api/workspaces", s.teamWorkspaces)
	m.HandleFunc("POST /api/workspaces", s.teamCreate)
	m.HandleFunc("POST /api/invites/accept", s.teamAccept)
	m.HandleFunc("GET "+workspace+"/members", s.teamMembers)
	m.HandleFunc("POST "+workspace+"/invites", s.teamInvite)
	m.HandleFunc("DELETE "+workspace+"/invites/{id}", s.teamRevoke)
	m.HandleFunc("DELETE "+workspace+"/members/{id}", s.teamRemove)
	m.HandleFunc("DELETE "+workspace, s.teamDeleteWorkspace)
	m.HandleFunc("DELETE /api/account", s.teamDeleteAccount)
}

// Record only opaque handles. Removing a workspace or account also erases
// its references in the audit trail. Never record names or invitation codes.
type teamEvent struct {
	action, workspace, actor, member, invite string
	expiresAt                                int64
}

func teamAudit(ctx context.Context, tx *sql.Tx, now int64, e teamEvent) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO team_audit(at,action,workspace_id,actor_id,member_id,invite_id,expires_at)
		VALUES(?,?,NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),NULLIF(?,0))`,
		now, e.action, e.workspace, e.actor, e.member, e.invite, e.expiresAt)
	return err
}

// Called in the transaction creating the identity. A shared workspace must
// never become a user's default private workspace.
func ensureWorkspace(ctx context.Context, tx *sql.Tx, userID string, now int64) error {
	var exists bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM members m JOIN workspaces w ON w.id=m.workspace_id
		WHERE m.user_id=? AND m.role='owner' AND w.deleted_at IS NULL)`, userID).Scan(&exists)
	if err != nil || exists {
		return err
	}
	return createWorkspace(ctx, tx, randomID(), "My workspace", userID, now)
}

func createWorkspace(ctx context.Context, tx *sql.Tx, wid, name, userID string, now int64) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO workspaces(id,name,created_at) VALUES(?,?,?)`, wid, name, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO members(workspace_id,user_id,role) VALUES(?,?,'owner')`, wid, userID); err != nil {
		return err
	}
	return teamAudit(ctx, tx, now, teamEvent{action: "workspace_created", workspace: wid, actor: userID})
}

// Caller uses authTransaction, so the session, role and live workspace are
// checked in the same database snapshot as the read or mutation.
func teamOwner(ctx context.Context, tx *sql.Tx, wid, userID string) error {
	var id string
	return tx.QueryRowContext(ctx, `SELECT w.id FROM workspaces w JOIN members m ON w.id=m.workspace_id
		WHERE w.id=? AND w.deleted_at IS NULL AND m.user_id=? AND m.role='owner'`, wid, userID).Scan(&id)
}

type teamWorkspace = api.CloudWorkspace

func teamMemberships(ctx context.Context, tx *sql.Tx, userID string) ([]teamWorkspace, error) {
	rows, err := tx.QueryContext(ctx, `SELECT w.id,w.name,m.role FROM members m JOIN workspaces w ON w.id=m.workspace_id
		WHERE m.user_id=? AND w.deleted_at IS NULL ORDER BY w.created_at,w.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []teamWorkspace{}
	for rows.Next() {
		var item teamWorkspace
		if err := rows.Scan(&item.ID, &item.Name, &item.Role); err != nil {
			return nil, err
		}
		list = append(list, item)
	}
	return list, rows.Err()
}

func (s *Server) teamWorkspaces(w http.ResponseWriter, r *http.Request) {
	var view api.CloudWorkspaces
	if s.authTransaction(w, r, false, func(tx *sql.Tx, a authSession) error {
		var err error
		view.Workspaces, err = teamMemberships(r.Context(), tx, a.userID)
		if err != nil {
			return err
		}
		view.DeletionVersion, err = deletionVersion(a.userID, view.Workspaces)
		return err
	}) {
		send(w, 200, view)
	}
}

// Keep in sync with the reporter's secretLike check on the pairing
// confirmation prompt. A match anywhere in the name prevents enrollment.
var workspaceSecretLike = regexp.MustCompile(`[a-zA-Z0-9_-]{43,}`)

func (s *Server) teamCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if !decode(w, r, &body) {
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" || utf8.RuneCountInString(name) > 80 || workspaceSecretLike.MatchString(name) ||
		redact.String(name) != name || strings.IndexFunc(name, func(c rune) bool {
		return !unicode.IsPrint(c)
	}) >= 0 {
		fail(w, 400, "invalid_name")
		return
	}
	wid := randomID()
	var retry int64
	if s.authTransaction(w, r, false, func(tx *sql.Tx, a authSession) error {
		now := s.Now().Unix()
		var err error
		retry, err = workspaceRetry(r.Context(), tx, a.userID, now)
		if err != nil || retry > 0 {
			return err
		}
		return createWorkspace(r.Context(), tx, wid, name, a.userID, now)
	}) {
		if retry > 0 {
			w.Header().Set("Retry-After", strconv.FormatInt(retry, 10))
			fail(w, http.StatusTooManyRequests, "rate_limited")
			return
		}
		send(w, 200, map[string]string{"id": wid})
	}
}

func (s *Server) teamMembers(w http.ResponseWriter, r *http.Request) {
	type member struct {
		ID   string `json:"id"`
		Role string `json:"role"`
	}
	type invitation struct {
		ID        string `json:"id"`
		ExpiresAt int64  `json:"expires_at"`
	}
	ctx, wid := r.Context(), r.PathValue("wid")
	members, invites := []member{}, []invitation{}
	if s.authTransaction(w, r, false, func(tx *sql.Tx, a authSession) error {
		if err := teamOwner(ctx, tx, wid, a.userID); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT user_id,role FROM members WHERE workspace_id=? ORDER BY role,user_id`, wid)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item member
			if err := rows.Scan(&item.ID, &item.Role); err != nil {
				return err
			}
			members = append(members, item)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows, err = tx.QueryContext(ctx, `SELECT id,expires_at FROM invites
			WHERE workspace_id=? AND expires_at>? ORDER BY expires_at,id`, wid, s.Now().Unix())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item invitation
			if err := rows.Scan(&item.ID, &item.ExpiresAt); err != nil {
				return err
			}
			invites = append(invites, item)
		}
		return rows.Err()
	}) {
		send(w, 200, map[string]any{"members": members, "invites": invites})
	}
}

func (s *Server) teamInvite(w http.ResponseWriter, r *http.Request) {
	if !decode(w, r, &struct{}{}) {
		return
	}
	ctx, wid := r.Context(), r.PathValue("wid")
	var code string
	var expires int64
	if s.authTransaction(w, r, true, func(tx *sql.Tx, a authSession) error {
		if err := teamOwner(ctx, tx, wid, a.userID); err != nil {
			return err
		}
		id, now := randomID(), s.Now()
		code, expires = secret(), now.Add(teamInviteLifetime).Unix()
		_, err := tx.ExecContext(ctx, `INSERT INTO invites(id,workspace_id,code_hash,expires_at) VALUES(?,?,?,?)`,
			id, wid, digest(code), expires)
		if err != nil {
			return err
		}
		return teamAudit(ctx, tx, now.Unix(), teamEvent{
			action: "invite_created", workspace: wid, actor: a.userID, invite: id, expiresAt: expires,
		})
	}) {
		w.Header().Set("Cache-Control", "no-store")
		send(w, 200, map[string]any{"code": code, "expires_at": expires})
	}
}

func (s *Server) teamAccept(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code string `json:"code"`
	}
	if !decode(w, r, &body) {
		return
	}
	ctx := r.Context()
	var wid string
	if s.authTransaction(w, r, false, func(tx *sql.Tx, a authSession) error {
		var id string
		now := s.Now().Unix()
		// Claim exactly once. An existing member cannot burn an invitation
		// or replace a role, even if they are the owner.
		err := tx.QueryRowContext(ctx, `DELETE FROM invites WHERE code_hash=? AND expires_at>?
			AND EXISTS (SELECT 1 FROM workspaces w WHERE w.id=invites.workspace_id AND w.deleted_at IS NULL)
			AND NOT EXISTS (SELECT 1 FROM members m WHERE m.workspace_id=invites.workspace_id AND m.user_id=?)
			RETURNING id,workspace_id`, digest(body.Code), now, a.userID).Scan(&id, &wid)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO members(workspace_id,user_id,role) VALUES(?,?,'viewer')`, wid, a.userID); err != nil {
			return err
		}
		return teamAudit(ctx, tx, now, teamEvent{action: "invite_accepted", workspace: wid, actor: a.userID, invite: id})
	}) {
		send(w, 200, map[string]string{"id": wid})
	}
}

func (s *Server) teamRevoke(w http.ResponseWriter, r *http.Request) {
	ctx, wid := r.Context(), r.PathValue("wid")
	if s.authTransaction(w, r, true, func(tx *sql.Tx, a authSession) error {
		if err := teamOwner(ctx, tx, wid, a.userID); err != nil {
			return err
		}
		var id string
		now := s.Now().Unix()
		err := tx.QueryRowContext(ctx, `DELETE FROM invites WHERE workspace_id=? AND id=? AND expires_at>? RETURNING id`,
			wid, r.PathValue("id"), now).Scan(&id)
		if err != nil {
			return err
		}
		return teamAudit(ctx, tx, now, teamEvent{action: "invite_revoked", workspace: wid, actor: a.userID, invite: id})
	}) {
		send(w, 200, struct{}{})
	}
}

func (s *Server) teamRemove(w http.ResponseWriter, r *http.Request) {
	ctx, wid, target := r.Context(), r.PathValue("wid"), r.PathValue("id")
	if s.authTransaction(w, r, true, func(tx *sql.Tx, a authSession) error {
		action := "member_left"
		if target != a.userID {
			if err := teamOwner(ctx, tx, wid, a.userID); err != nil {
				return err
			}
			action = "member_removed"
		}
		var id string
		err := tx.QueryRowContext(ctx, `DELETE FROM members WHERE workspace_id=? AND user_id=? AND role='viewer'
			AND EXISTS (SELECT 1 FROM workspaces WHERE id=? AND deleted_at IS NULL) RETURNING user_id`,
			wid, target, wid).Scan(&id)
		if err != nil {
			return err
		}
		return teamAudit(ctx, tx, s.Now().Unix(), teamEvent{action: action, workspace: wid, actor: a.userID, member: id})
	}) {
		send(w, 200, struct{}{})
	}
}
