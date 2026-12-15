package cloud

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/provcmd"
	"github.com/agent-grid/agentsmith/internal/redact"
)

const (
	deviceSkew      = 120
	deviceRetention = 7 * 24 * 60 * 60
)

// sent_at is the device's replay watermark. last_seen and all sample times
// come from the server. Only the latest runner observations are retained.
const deviceFleetSchema = `
CREATE TABLE IF NOT EXISTS devices (
 id TEXT PRIMARY KEY,
 alias TEXT NOT NULL,
 mode TEXT NOT NULL,
 os TEXT NOT NULL,
 arch TEXT NOT NULL,
 sent_at INTEGER NOT NULL DEFAULT 0,
 last_seen INTEGER NOT NULL DEFAULT 0,
 cpu_pct REAL,
 mem_pct REAL,
 disk_pct REAL,
 discovery TEXT NOT NULL DEFAULT 'unknown',
 runners TEXT NOT NULL DEFAULT '[]'
);
CREATE TABLE IF NOT EXISTS device_samples (
 device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
 minute INTEGER NOT NULL,
 at INTEGER NOT NULL,
 cpu_pct REAL,
 mem_pct REAL,
 disk_pct REAL,
 PRIMARY KEY(device_id,minute)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS device_samples_age ON device_samples(at);
`

func validDeviceReport(h api.ReportHeartbeat) bool {
	for _, v := range []*float64{h.CPUPct, h.MemPct, h.DiskPct} {
		if v != nil && (*v < 0 || *v > 100 || math.IsNaN(*v)) {
			return false
		}
	}
	if h.Discovery == "unknown" {
		return len(h.Runners) == 0
	}
	if h.Discovery != "known" {
		return false
	}
	type registration struct {
		repo string
		id   int64
	}
	seen := make(map[registration]bool, len(h.Runners))
	for _, r := range h.Runners {
		key := registration{strings.ToLower(r.Repo), r.ID}
		if len(key.repo) != len(r.Repo) || !provcmd.ValidRepo(key.repo) || redact.String(r.Repo) != r.Repo ||
			deviceSecretLike.MatchString(r.Repo) || r.ID <= 0 || r.ID > 1<<53-1 || seen[key] {
			return false
		}
		seen[key] = true
	}
	return true
}

func (s *Server) deviceCredential(ctx context.Context, hash string) (wid, id string, err error) {
	err = s.DB.QueryRowContext(ctx, `SELECT c.workspace_id,c.device_id FROM device_credentials c
 JOIN workspaces w ON w.id=c.workspace_id WHERE c.token_hash=? AND w.deleted_at IS NULL`, hash).Scan(&wid, &id)
	if errors.Is(err, sql.ErrNoRows) {
		err = errDeviceAuth
	}
	return
}

func (s *Server) deviceHeartbeat(w http.ResponseWriter, r *http.Request) {
	hash, ok := deviceBearer(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	wid, id, err := s.deviceCredential(ctx, hash)
	if err != nil {
		deviceError(w, err)
		return
	}
	// Distinguish an explicitly idle runner from an incomplete observation.
	// The outbound contract uses bool, whose zero value alone cannot do so.
	var body struct {
		api.ReportHeartbeat
		Runners []struct {
			api.ReportRunner
			Busy *bool `json:"busy"`
		} `json:"runners"`
	}
	if !decode(w, r, &body) {
		return
	}
	h := body.ReportHeartbeat
	for _, observation := range body.Runners {
		if observation.Busy == nil {
			fail(w, 400, "invalid_report")
			return
		}
		runner := observation.ReportRunner
		runner.Busy = *observation.Busy
		h.Runners = append(h.Runners, runner)
	}
	if !validDeviceReport(h) {
		fail(w, 400, "invalid_report")
		return
	}
	err = s.fleet(ctx, wid, func(db *sql.DB) error {
		// Don't authorize a queued report with a pre-revocation lookup.
		current, device, err := s.deviceCredential(ctx, hash)
		if err != nil {
			return err
		}
		if current != wid || device != id {
			return errDeviceAuth
		}
		return saveDeviceReport(ctx, db, id, h, s.Now().Unix())
	})
	if errors.Is(err, errWorkspace) {
		err = errDeviceAuth
	}
	if err != nil {
		deviceError(w, err)
		return
	}
	send(w, 200, struct{}{})
}

func saveDeviceReport(ctx context.Context, db *sql.DB, id string, h api.ReportHeartbeat, now int64) error {
	if h.SentAt < now-deviceSkew || h.SentAt > now+deviceSkew {
		return errDeviceReplay
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var mode string
	var sent int64
	err = tx.QueryRowContext(ctx, "SELECT mode,sent_at FROM devices WHERE id=?", id).Scan(&mode, &sent)
	if errors.Is(err, sql.ErrNoRows) {
		return errDeviceAuth
	}
	if err != nil {
		return err
	}
	if h.SentAt <= sent {
		return errDeviceReplay
	}
	if mode != "ci" && h.Discovery != "unknown" {
		return errDeviceInput
	}
	runners := "[]"
	if len(h.Runners) > 0 {
		b, err := json.Marshal(h.Runners)
		if err != nil {
			return err
		}
		runners = string(b)
	}
	_, err = tx.ExecContext(ctx, `UPDATE devices SET sent_at=?,last_seen=?,cpu_pct=?,mem_pct=?,disk_pct=?,
 discovery=?,runners=? WHERE id=?`, h.SentAt, now, h.CPUPct, h.MemPct, h.DiskPct, h.Discovery, runners, id)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO device_samples(device_id,minute,at,cpu_pct,mem_pct,disk_pct)
 VALUES(?,?,?,?,?,?) ON CONFLICT(device_id,minute) DO UPDATE SET
 at=excluded.at,cpu_pct=excluded.cpu_pct,mem_pct=excluded.mem_pct,disk_pct=excluded.disk_pct`,
		id, now/60, now, h.CPUPct, h.MemPct, h.DiskPct)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) revokeDevice(w http.ResponseWriter, r *http.Request) {
	_, wid, ok := s.access(r, true)
	if !ok {
		fail(w, 404, "not_found")
		return
	}
	ctx, id := r.Context(), r.PathValue("id")
	var revoked bool
	err := s.fleet(ctx, wid, func(db *sql.DB) error {
		revoked = s.authTransaction(w, r, true, func(tx *sql.Tx, a authSession) error {
			if err := deviceOwner(ctx, tx, a.userID, wid); err != nil {
				return err
			}
			res, err := tx.ExecContext(ctx, "DELETE FROM device_credentials WHERE device_id=? AND workspace_id=?", id, wid)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return sql.ErrNoRows
			}
			// Delete the device and its history before committing the control
			// change. Even if commit fails, an orphaned hash cannot report.
			_, err = db.ExecContext(ctx, "DELETE FROM devices WHERE id=?", id)
			return err
		})
		return nil
	})
	if err != nil {
		deviceError(w, err)
		return
	}
	if revoked {
		send(w, 200, struct{}{})
	}
}

func (s *Server) purgeDevices(ctx context.Context) error {
	now := s.Now().Unix()
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM device_pairs WHERE expires_at<=?
  OR workspace_id IN (SELECT id FROM workspaces WHERE deleted_at IS NOT NULL)`, now); err != nil {
		return err
	}
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM device_credentials WHERE workspace_id IN
  (SELECT id FROM workspaces WHERE deleted_at IS NOT NULL)`); err != nil {
		return err
	}
	// Close the cursor before entering fleet: control uses one connection.
	rows, err := s.DB.QueryContext(ctx, `SELECT workspace_id FROM device_credentials
 UNION SELECT workspace FROM gh_links`)
	if err != nil {
		return err
	}
	ids, err := deviceIDs(rows)
	if err != nil {
		return err
	}
	var first error
	for _, wid := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := s.fleet(ctx, wid, func(db *sql.DB) error {
			// Retention must also run when repository polling is suspended.
			_, purgeErr := db.ExecContext(ctx, "DELETE FROM gh_runs WHERE open=0 AND updated<?", now-30*86400)
			return errors.Join(purgeErr, s.purgeDeviceFleet(ctx, db, wid, now-deviceRetention))
		})
		if err != nil && !errors.Is(err, errWorkspace) && first == nil {
			first = err
		}
	}
	return first
}

func deviceIDs(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Server) purgeDeviceFleet(ctx context.Context, db *sql.DB, wid string, cutoff int64) error {
	if _, err := db.ExecContext(ctx, "DELETE FROM device_samples WHERE at<=?", cutoff); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `UPDATE devices SET cpu_pct=NULL,mem_pct=NULL,disk_pct=NULL,
 discovery='unknown',runners='[]' WHERE last_seen<=?`, cutoff); err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, "SELECT id FROM devices")
	if err != nil {
		return err
	}
	ids, err := deviceIDs(rows)
	if err != nil {
		return err
	}
	present := make(map[string]bool, len(ids))
	for _, id := range ids {
		present[id] = true
	}
	rows, err = s.DB.QueryContext(ctx, "SELECT device_id FROM device_credentials WHERE workspace_id=?", wid)
	if err != nil {
		return err
	}
	creds, err := deviceIDs(rows)
	if err != nil {
		return err
	}
	for _, id := range creds {
		if !present[id] {
			if _, err := s.DB.ExecContext(ctx, "DELETE FROM device_credentials WHERE workspace_id=? AND device_id=?", wid, id); err != nil {
				return err
			}
		}
	}
	return nil
}
