package cloud

import (
	"context"
	"database/sql"
	"time"
)

const (
	pressureLogins   = 1024
	pressureReauths  = 256
	pressureSessions = 2
)

// Serialize expiry, replacement and issuance. Anonymous starts cannot use
// the reauthentication reserve. A claimed challenge is the revocation fence
// for an exchange already in progress and must survive until finalization.
func (s *Server) saveChallenge(ctx context.Context, now time.Time, provider, intent, session, stateHash, browserHash string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "DELETE FROM auth_challenges WHERE expires_at<=?", now.Unix()); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM sessions WHERE expires_at<=?", now.Unix()); err != nil {
		return err
	}
	if s.pressure.storageFull.Load() {
		if intent == "link" {
			return errCloudFull
		}
		limit := pressureLogins
		if intent == "reauth" {
			limit = pressureReauths
			if _, err = tx.ExecContext(ctx, `DELETE FROM auth_challenges
 WHERE session_id=? AND intent='reauth' AND consumed=0`, session); err != nil {
				return err
			}
		}
		// If pressure began with more outstanding requests than the
		// reserve, replace just one per start. The old cohort expires
		// within ten minutes without a large one-time journal write.
		if _, err = tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE rowid=(
 SELECT rowid FROM auth_challenges WHERE intent=? AND consumed=0
 ORDER BY expires_at,rowid LIMIT 1)
 AND EXISTS(SELECT 1 FROM auth_challenges WHERE intent=? AND consumed=0 LIMIT 1 OFFSET ?)`,
			intent, intent, limit-1); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO auth_challenges(state_hash,browser_hash,provider,intent,session_id,expires_at)
 VALUES(?,?,?,?,NULLIF(?,''),?)`, stateHash, browserHash, provider, intent, session, now.Add(authFlowLifetime).Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// Only a successful login for an existing identity may replace one of its
// own sessions. Reauthentication already rotates its initiating session.
// A failed insertion rolls the replacement back with the rest of login.
func makeSessionRoom(ctx context.Context, tx *sql.Tx, userID string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id=(
 SELECT id FROM sessions WHERE user_id=? ORDER BY created_at,rowid LIMIT 1)
 AND EXISTS(SELECT 1 FROM sessions WHERE user_id=? LIMIT 1 OFFSET ?)`,
		userID, userID, pressureSessions-1)
	return err
}
