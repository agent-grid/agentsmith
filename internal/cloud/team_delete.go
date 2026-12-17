package cloud

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// Delete the live row to cascade all grants, including device credentials,
// in the same transaction as the audit event. Leave only a scrubbed marker
// until the fleet store has drained and its files have been removed.
func teamTombstone(ctx context.Context, tx *sql.Tx, wid, owner string, now int64) error {
	if err := teamOwner(ctx, tx, wid, owner); err != nil {
		return err
	}
	if err := teamAudit(ctx, tx, now, teamEvent{action: "workspace_deleted", workspace: wid, actor: owner}); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM workspaces WHERE id=?", wid); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO workspaces(id,name,created_at,deleted_at) VALUES(?,'',?,?)`, wid, now, now)
	return err
}

func (s *Server) teamDeleteWorkspace(w http.ResponseWriter, r *http.Request) {
	wid := r.PathValue("wid")
	if s.authTransaction(w, r, true, func(tx *sql.Tx, a authSession) error {
		return teamTombstone(r.Context(), tx, wid, a.userID, s.Now().Unix())
	}) {
		s.teamFinishDeletion(w, r, []string{wid})
	}
}

var errDeletionScope = errors.New("account membership changed")

// Hash the ordered JSON inventory including names, stable IDs,
// roles and the current account. This is not a credential. Changing a role
// or replacing a workspace with another of the same name requires review.
func deletionVersion(userID string, list []teamWorkspace) (string, error) {
	data, err := json.Marshal(list)
	if err != nil {
		return "", err
	}
	return digest("delete-account/v1:" + userID + ":" + string(data)), nil
}

func (s *Server) teamDeleteAccount(w http.ResponseWriter, r *http.Request) {
	var confirmation api.CloudDeleteAccount
	if !decode(w, r, &confirmation) {
		return
	}
	ctx := r.Context()
	var owned []string
	if s.authTransaction(w, r, true, func(tx *sql.Tx, a authSession) error {
		memberships, err := teamMemberships(ctx, tx, a.userID)
		if err != nil {
			return err
		}
		version, err := deletionVersion(a.userID, memberships)
		if err != nil {
			return err
		}
		if confirmation.DeletionVersion != version {
			return errDeletionScope
		}
		now := s.Now().Unix()
		for _, m := range memberships {
			if m.Role == "owner" {
				if err := teamTombstone(ctx, tx, m.ID, a.userID, now); err != nil {
					return err
				}
				owned = append(owned, m.ID)
				continue
			}
			event := teamEvent{action: "member_left", workspace: m.ID, actor: a.userID, member: a.userID}
			if err := teamAudit(ctx, tx, now, event); err != nil {
				return err
			}
		}
		if err := teamAudit(ctx, tx, now, teamEvent{action: "account_deleted", actor: a.userID}); err != nil {
			return err
		}
		// Foreign keys also remove all viewer memberships, identities,
		// sessions, pending challenges and unused recovery codes.
		_, err = tx.ExecContext(ctx, "DELETE FROM users WHERE id=?", a.userID)
		return err
	}) {
		clearAuthCookie(w, authCookie)
		clearAuthCookie(w, authFlowCookie)
		s.teamFinishDeletion(w, r, owned)
	}
}

// A fleet callback can itself need the control connection. Never wait for
// that callback while holding a transaction or open rows on the control DB.
func (s *Server) teamDestroy(ctx context.Context, ids []string) error {
	var result error
	for _, wid := range ids {
		if err := ctx.Err(); err != nil {
			return errors.Join(result, err)
		}
		if err := s.destroyFleet(ctx, wid); err != nil {
			result = errors.Join(result, err)
			continue
		}
		if _, err := s.DB.ExecContext(ctx, "DELETE FROM workspaces WHERE id=? AND deleted_at IS NOT NULL", wid); err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}

func (s *Server) teamFinishDeletion(w http.ResponseWriter, r *http.Request, ids []string) {
	// Once committed, a client disconnect must not cancel physical cleanup.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Minute)
	defer cancel()
	if err := s.teamDestroy(ctx, ids); err != nil {
		fail(w, 500, "cleanup_pending")
		return
	}
	send(w, 200, struct{}{})
}

// purgeTeams records expiry exactly once and retries interrupted deletions.
// Neither access checks nor invite validity depend on maintenance running.
func (s *Server) purgeTeams(ctx context.Context) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	if _, err := tx.ExecContext(ctx, `INSERT INTO team_audit(at,action,workspace_id,invite_id)
		SELECT expires_at,'invite_expired',workspace_id,id FROM invites WHERE expires_at<=?`, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM invites WHERE expires_at<=?", now); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT id FROM workspaces WHERE deleted_at IS NOT NULL")
	if err != nil {
		return err
	}
	defer rows.Close()
	var pending []string
	for rows.Next() {
		var wid string
		if err := rows.Scan(&wid); err != nil {
			return err
		}
		pending = append(pending, wid)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.teamDestroy(ctx, pending)
}
