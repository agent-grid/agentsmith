package cloud

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"strings"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/redact"
)

// Control data never includes metrics or runner mappings. A pairing starts
// unbound. Only a single owner decision can bind it to a workspace.
const deviceSchema = `
CREATE TABLE IF NOT EXISTS device_pairs (
 code_hash TEXT PRIMARY KEY,
 proof_hash TEXT NOT NULL UNIQUE,
 match_code TEXT NOT NULL,
 alias TEXT NOT NULL,
 mode TEXT NOT NULL,
 os TEXT NOT NULL,
 arch TEXT NOT NULL,
 expires_at INTEGER NOT NULL,
 state TEXT NOT NULL DEFAULT 'pending',
 workspace_id TEXT REFERENCES workspaces(id) ON DELETE CASCADE,
 approved_by TEXT REFERENCES users(id) ON DELETE CASCADE,
 ticket_hash TEXT UNIQUE
);
CREATE INDEX IF NOT EXISTS device_pairs_expiry ON device_pairs(expires_at);
CREATE INDEX IF NOT EXISTS device_pairs_workspace ON device_pairs(workspace_id);
CREATE TABLE IF NOT EXISTS device_credentials (
 device_id TEXT PRIMARY KEY,
 workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
 token_hash TEXT NOT NULL UNIQUE
);
CREATE INDEX IF NOT EXISTS credentials_workspace ON device_credentials(workspace_id);
`

func (s *Server) deviceRoutes(m *http.ServeMux) {
	const ws = "/api/workspaces/{wid}"
	m.HandleFunc("POST /report/v1/start", s.deviceStart)
	m.HandleFunc("POST /report/v1/poll", s.devicePoll)
	m.HandleFunc("POST /report/v1/confirm", s.deviceConfirm)
	m.HandleFunc("POST /report/v1/heartbeat", s.deviceHeartbeat)
	m.HandleFunc("POST "+ws+"/pair/lookup", s.deviceLookup)
	m.HandleFunc("POST "+ws+"/pair/approve", s.deviceDecision(true))
	m.HandleFunc("POST "+ws+"/pair/deny", s.deviceDecision(false))
	m.HandleFunc("GET "+ws+"/devices", s.getDevices)
	m.HandleFunc("GET "+ws+"/devices/{id}", s.getDevices)
	m.HandleFunc("DELETE "+ws+"/devices/{id}", s.revokeDevice)
}

var (
	deviceAlias      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9 ._-]{0,63}$`)
	deviceProofHash  = regexp.MustCompile(`^[a-f0-9]{64}$`)
	deviceCode       = regexp.MustCompile(`^[A-Z2-7]{12}$`)
	deviceSecretLike = regexp.MustCompile(`(^|[ ./])([A-Za-z0-9_-]{43}|[a-fA-F0-9]{64})($|[ ./])`)
)

func validDeviceStart(v api.ReportStart) bool {
	return deviceAlias.MatchString(v.Alias) && strings.TrimSpace(v.Alias) == v.Alias &&
		redact.String(v.Alias) == v.Alias && !deviceSecretLike.MatchString(v.Alias) &&
		(v.Mode == "ci" || v.Mode == "personal") &&
		(v.OS == "darwin" || v.OS == "linux" || v.OS == "windows") &&
		(v.Arch == "amd64" || v.Arch == "arm64") && deviceProofHash.MatchString(v.ProofHash)
}

func validDeviceSecret(value string) bool {
	if len(value) != 43 {
		return false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return err == nil && len(b) == 32
}

func deviceBearer(w http.ResponseWriter, r *http.Request) (string, bool) {
	value, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || len(r.Header.Values("Authorization")) != 1 || !validDeviceSecret(value) {
		fail(w, 401, "unauthorized")
		return "", false
	}
	return digest(value), true
}

func (s *Server) deviceStart(w http.ResponseWriter, r *http.Request) {
	var req api.ReportStart
	if !decode(w, r, &req) {
		return
	}
	if !validDeviceStart(req) {
		fail(w, 400, "invalid_device")
		return
	}
	var b [8]byte
	rand.Read(b[:])
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		fail(w, 500, "internal")
		return
	}
	out := api.ReportStartResponse{
		Code:      base32.StdEncoding.EncodeToString(b[:])[:12],
		Match:     fmt.Sprintf("%06d", n),
		ExpiresAt: s.Now().Unix() + 600,
	}
	result, err := s.DB.ExecContext(r.Context(), `INSERT INTO device_pairs
 (code_hash,proof_hash,match_code,alias,mode,os,arch,expires_at)
 VALUES(?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`, digest(out.Code), req.ProofHash, out.Match, req.Alias, req.Mode, req.OS, req.Arch, out.ExpiresAt)
	if err != nil {
		fail(w, 500, "internal")
		return
	}
	if count, _ := result.RowsAffected(); count != 1 {
		fail(w, 409, "conflict")
		return
	}
	send(w, 200, out)
}

type devicePreview struct {
	Alias    string `json:"alias"`
	Mode     string `json:"mode"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Match    string `json:"match,omitempty"`
	Approved bool   `json:"approved,omitempty"`
}

func pairCodeHash(raw string) string {
	code := strings.ToUpper(strings.TrimSpace(raw))
	if !deviceCode.MatchString(code) {
		return ""
	}
	return digest(code)
}

func (s *Server) deviceLookup(w http.ResponseWriter, r *http.Request) {
	s.lookupDevice(w, r, s.pressure.storageFull.Load())
}

func (s *Server) lookupDevice(w http.ResponseWriter, r *http.Request, withdrawalOnly bool) {
	var req api.ReportPoll
	if !decode(w, r, &req) {
		return
	}
	var out devicePreview
	var unavailable bool
	ok := s.authTransaction(w, r, false, func(tx *sql.Tx, a authSession) error {
		ctx, wid := r.Context(), r.PathValue("wid")
		if err := deviceOwner(ctx, tx, a.userID, wid); err != nil {
			return err
		}
		code, now := pairCodeHash(req.Code), s.Now().Unix()
		// Never bind a pending code or expose its match digits under pressure.
		withdrawalOnly = withdrawalOnly || s.pressure.storageFull.Load()
		if !withdrawalOnly {
			// Bind at first preview so no other workspace can use this code.
			err := tx.QueryRowContext(ctx, `UPDATE device_pairs SET workspace_id=?
			WHERE code_hash=? AND state='pending' AND expires_at>?
			AND (workspace_id IS NULL OR workspace_id=?)
			RETURNING alias,mode,os,arch,match_code`, wid, code, now, wid).
				Scan(&out.Alias, &out.Mode, &out.OS, &out.Arch, &out.Match)
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		// Reauthentication rotates sessions. Only the original owner can
		// rediscover an approval to withdraw it. Never return match_code
		// (now a session handle) or rebind the reporter's authority.
		out.Approved = true
		err := tx.QueryRowContext(ctx, `SELECT alias,mode,os,arch FROM device_pairs
 WHERE code_hash=? AND state='approved' AND expires_at>? AND workspace_id=? AND approved_by=?`,
			code, now, wid, a.userID).Scan(&out.Alias, &out.Mode, &out.OS, &out.Arch)
		if withdrawalOnly && errors.Is(err, sql.ErrNoRows) {
			unavailable = true
			return nil
		}
		return err
	})
	if ok && unavailable {
		removalUnavailable(w)
	} else if ok {
		send(w, 200, out)
	}
}

// Recheck membership within the same transaction as the mutation, even
// when an earlier check authorized entry into a workspace.
func deviceOwner(ctx context.Context, q authQuerier, uid, wid string) error {
	var one int
	return q.QueryRowContext(ctx, `SELECT 1 FROM members m JOIN workspaces w ON w.id=m.workspace_id
 WHERE w.id=? AND w.deleted_at IS NULL AND m.user_id=? AND m.role='owner'`, wid, uid).Scan(&one)
}

func (s *Server) deviceDecision(approve bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Code  string `json:"code"`
			Match string `json:"match"`
		}
		if !decode(w, r, &req) {
			return
		}
		ctx, wid := r.Context(), r.PathValue("wid")
		if approve {
			s.approveDevice(w, r, wid, pairCodeHash(req.Code), req.Match)
			return
		}
		ok := s.authTransaction(w, r, true, func(tx *sql.Tx, a authSession) error {
			if err := deviceOwner(ctx, tx, a.userID, wid); err != nil {
				return err
			}
			// An approval can be withdrawn until confirmation, only by its tenant.
			res, err := tx.ExecContext(ctx, `UPDATE device_pairs SET state='denied',ticket_hash=NULL,
     alias='',mode='',os='',arch='',match_code=''
     WHERE (state='pending' OR (state='approved' AND approved_by=?)) AND workspace_id=?
     AND code_hash=? AND expires_at>?`, a.userID, wid, pairCodeHash(req.Code), s.Now().Unix())
			if err != nil {
				return err
			}
			if count, _ := res.RowsAffected(); count != 1 {
				return sql.ErrNoRows
			}
			return nil
		})
		if ok {
			send(w, 200, struct{}{})
		}
	}
}

// The six-digit match is consumed on approval. Reuse that field for the
// non-secret session handle, tagged so pre-upgrade approvals fail closed
// without a schema change. Revoking the approving session cancels the grant.
func (s *Server) approvalPrefix() string {
	return "session:" + s.Config.authPrefix()
}

func (s *Server) approveDevice(w http.ResponseWriter, r *http.Request, wid, code, match string) {
	ctx := r.Context()
	check := func(tx *sql.Tx, a authSession) error {
		if err := deviceOwner(ctx, tx, a.userID, wid); err != nil {
			return err
		}
		var one int
		return tx.QueryRowContext(ctx, `SELECT 1 FROM device_pairs
 WHERE state='pending' AND code_hash=? AND match_code=? AND expires_at>?
 AND (workspace_id IS NULL OR workspace_id=?)`,
			code, match, s.Now().Unix(), wid).Scan(&one)
	}
	var before authSession
	if !s.authTransaction(w, r, true, func(tx *sql.Tx, a authSession) error {
		before = a
		return check(tx, a)
	}) {
		return
	}
	admission, done := s.plans.watch(before.userID)
	defer done()
	plan, err := s.currentPlan(ctx, before.userID, true)
	if err != nil {
		deviceError(w, err)
		return
	}
	admission.limit = plan.Limit
	var ok bool
	err = admission.commit(func(limit int) error {
		var full bool
		ok = s.authTransaction(w, r, true, func(tx *sql.Tx, a authSession) error {
			if a.ID != before.ID || a.userID != before.userID {
				return sql.ErrNoRows
			}
			if err := check(tx, a); err != nil {
				return err
			}
			used, err := planUsage(ctx, tx, a.userID)
			if err != nil {
				return err
			}
			if used >= limit {
				full = true
				return nil
			}
			_, err = tx.ExecContext(ctx, `UPDATE device_pairs SET state='approved',
 workspace_id=?,approved_by=?,match_code=? WHERE code_hash=?`,
				wid, a.userID, s.approvalPrefix()+a.ID, code)
			return err
		})
		if full && ok {
			return errDeviceLimit
		}
		return nil
	})
	if err != nil {
		deviceError(w, err)
		return
	}
	if ok {
		send(w, 200, struct{}{})
	}
}

var (
	errDeviceAuth    = errors.New("invalid device credential")
	errDeviceExpired = errors.New("pairing unavailable")
	errDeviceReplay  = errors.New("stale report")
	errDeviceInput   = errors.New("invalid report")
)

func deviceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errDeviceLimit):
		fail(w, 409, "device_limit")
	case errors.Is(err, errPlanDenied):
		fail(w, 403, "account_denied")
	case errors.Is(err, errDeviceAuth):
		fail(w, 401, "unauthorized")
	case errors.Is(err, errDeviceExpired):
		fail(w, 410, "expired")
	case errors.Is(err, errDeviceReplay):
		fail(w, 409, "stale_report")
	case errors.Is(err, errDeviceInput):
		fail(w, 400, "invalid_report")
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, errWorkspace):
		fail(w, 404, "not_found")
	default:
		fail(w, 500, "internal")
	}
}

func (s *Server) devicePoll(w http.ResponseWriter, r *http.Request) {
	proof, ok := deviceBearer(w, r)
	if !ok {
		return
	}
	var req api.ReportPoll
	if !decode(w, r, &req) {
		return
	}
	out, err := s.pollPair(r.Context(), pairCodeHash(req.Code), proof)
	if err != nil {
		deviceError(w, err)
		return
	}
	send(w, 200, out)
}

func (s *Server) pollPair(ctx context.Context, code, proof string) (out api.ReportPollResponse, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	var expires int64
	err = tx.QueryRowContext(ctx, `SELECT state,expires_at FROM device_pairs WHERE code_hash=? AND proof_hash=?`, code, proof).
		Scan(&out.State, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return out, errDeviceAuth
	}
	if err != nil {
		return out, err
	}
	if expires <= s.Now().Unix() || out.State == "consumed" {
		return out, errDeviceExpired
	}
	if out.State == "approved" {
		err = tx.QueryRowContext(ctx, `SELECT w.id,w.name FROM device_pairs p
   JOIN workspaces w ON w.id=p.workspace_id
   WHERE p.code_hash=? AND `+liveApproval, code, s.approvalPrefix(), s.Now().Unix()).Scan(&out.WorkspaceID, &out.Workspace)
		if errors.Is(err, sql.ErrNoRows) {
			return out, errDeviceExpired
		}
		if err != nil {
			return out, err
		}
		// A retry after a lost response invalidates the previous ticket.
		out.Ticket = secret()
		if _, err = tx.ExecContext(ctx, "UPDATE device_pairs SET ticket_hash=? WHERE code_hash=?", digest(out.Ticket), code); err != nil {
			return out, err
		}
	}
	return out, tx.Commit()
}

// The approver must still own the live workspace and the exact session
// that made the decision must still exist, including after plan resolution.
const liveApproval = `EXISTS (
 SELECT 1 FROM members m JOIN workspaces live ON live.id=m.workspace_id
 JOIN sessions a ON a.user_id=m.user_id
 WHERE m.workspace_id=p.workspace_id AND live.deleted_at IS NULL
 AND m.user_id=p.approved_by AND m.role='owner'
 AND p.match_code=?||a.id AND a.expires_at>?)`

func (s *Server) deviceConfirm(w http.ResponseWriter, r *http.Request) {
	proof, ok := deviceBearer(w, r)
	if !ok {
		return
	}
	var req api.ReportConfirm
	if !decode(w, r, &req) {
		return
	}
	if !validDeviceSecret(req.Ticket) {
		fail(w, 401, "unauthorized")
		return
	}
	ctx, ticket := r.Context(), digest(req.Ticket)
	var wid, owner string
	var live bool
	now := s.Now().Unix()
	err := s.DB.QueryRowContext(ctx, `SELECT workspace_id,approved_by,expires_at>? AND `+liveApproval+`
 FROM device_pairs p WHERE state='approved' AND proof_hash=? AND ticket_hash=?`,
		now, s.approvalPrefix(), now, proof, ticket).Scan(&wid, &owner, &live)
	if errors.Is(err, sql.ErrNoRows) {
		err = errDeviceAuth
	} else if err == nil && !live {
		err = errDeviceExpired
	}
	if err != nil {
		deviceError(w, err)
		return
	}

	admission, done := s.plans.watch(owner)
	defer done()
	plan, err := s.currentPlan(ctx, owner, true)
	if err != nil {
		deviceError(w, err)
		return
	}
	admission.limit = plan.Limit
	out := api.ReportConfirmResponse{DeviceID: randomID(), Token: secret()}
	err = s.fleet(ctx, wid, func(db *sql.DB) error {
		return s.activateDevice(ctx, db, wid, owner, proof, ticket, admission, out)
	})
	if err != nil {
		deviceError(w, err)
		return
	}
	send(w, 200, out)
}

// Consume the ticket before any fleet write. A crash at any later point
// cannot replay the proof. Only the session binding is still needed for
// final authorization. The device identity belongs to the fleet.
func (s *Server) consumeDeviceTicket(ctx context.Context, wid, owner, proof, ticket string, info *devicePreview) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	err = tx.QueryRowContext(ctx, `UPDATE device_pairs AS p SET state='consumed',ticket_hash=NULL
 WHERE state='approved' AND workspace_id=? AND approved_by=? AND proof_hash=? AND ticket_hash=? AND expires_at>?
 AND `+liveApproval+` RETURNING alias,mode,os,arch`, wid, owner, proof, ticket, now, s.approvalPrefix(), now).
		Scan(&info.Alias, &info.Mode, &info.OS, &info.Arch)
	if errors.Is(err, sql.ErrNoRows) {
		return errDeviceExpired
	}
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE device_pairs SET alias='',mode='',os='',arch=''
		WHERE proof_hash=?`, proof); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) activateDevice(ctx context.Context, db *sql.DB, wid, owner, proof, ticket string, admission deviceAdmission, out api.ReportConfirmResponse) error {
	var info devicePreview
	if err := s.consumeDeviceTicket(ctx, wid, owner, proof, ticket, &info); err != nil {
		return err
	}
	if err := stageDevice(ctx, db, out.DeviceID, &info); err != nil {
		// Preserve the disabled failure receipt only for a known missing
		// row. An uncertain fleet commit must never look like a restore.
		var present bool
		if check := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM devices WHERE id=?)", out.DeviceID).Scan(&present); check != nil || present {
			return errors.Join(err, check)
		}
		_, receiptErr := s.DB.ExecContext(ctx, `INSERT INTO device_credentials(device_id,workspace_id,token_hash)
 VALUES(?,?,?)`, out.DeviceID, wid, "disabled:"+out.DeviceID)
		return errors.Join(err, receiptErr)
	}
	err := admission.commit(func(limit int) error {
		return s.grantDevice(ctx, wid, owner, proof, limit, out)
	})
	if err != nil {
		// A commit error alone cannot establish which side survived.
		return errors.Join(err, s.finishDeviceChange(ctx, db, wid, out.DeviceID))
	}
	return s.publishDevice(ctx, db, wid, out.DeviceID, digest(out.Token))
}

// The fleet lock is per workspace. Only this immediate control transaction
// serializes admission across different workspaces owned by this account.
func (s *Server) grantDevice(ctx context.Context, wid, owner, proof string, limit int, out api.ReportConfirmResponse) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	var one int
	err = tx.QueryRowContext(ctx, `UPDATE device_pairs AS p SET match_code=''
 WHERE state='consumed' AND workspace_id=? AND approved_by=? AND proof_hash=? AND expires_at>?
 AND `+liveApproval+` RETURNING 1`, wid, owner, proof, now, s.approvalPrefix(), now).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return errDeviceExpired
	}
	if err != nil {
		return err
	}
	used, err := planUsage(ctx, tx, owner)
	if err != nil {
		return err
	}
	if used >= limit {
		return errDeviceLimit
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO device_credentials(device_id,workspace_id,token_hash)
 VALUES(?,?,?)`, out.DeviceID, wid, digest(out.Token)); err != nil {
		return err
	}
	return tx.Commit()
}
