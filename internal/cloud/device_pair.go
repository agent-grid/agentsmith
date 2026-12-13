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
	Alias string `json:"alias"`
	Mode  string `json:"mode"`
	OS    string `json:"os"`
	Arch  string `json:"arch"`
	Match string `json:"match"`
}

func pairCodeHash(raw string) string {
	code := strings.ToUpper(strings.TrimSpace(raw))
	if !deviceCode.MatchString(code) {
		return ""
	}
	return digest(code)
}

func (s *Server) deviceLookup(w http.ResponseWriter, r *http.Request) {
	var req api.ReportPoll
	if !decode(w, r, &req) {
		return
	}
	var out devicePreview
	ok := s.authTransaction(w, r, false, func(tx *sql.Tx, a authSession) error {
		if err := deviceOwner(r.Context(), tx, a.userID, r.PathValue("wid")); err != nil {
			return err
		}
		return tx.QueryRowContext(r.Context(), `SELECT alias,mode,os,arch,match_code FROM device_pairs
			WHERE code_hash=? AND state='pending' AND expires_at>?`, pairCodeHash(req.Code), s.Now().Unix()).
			Scan(&out.Alias, &out.Mode, &out.OS, &out.Arch, &out.Match)
	})
	if ok {
		send(w, 200, out)
	}
}

// Recheck membership within the same transaction as the mutation, even
// when an earlier check authorized entry into a workspace.
func deviceOwner(ctx context.Context, tx *sql.Tx, uid, wid string) error {
	var one int
	return tx.QueryRowContext(ctx, `SELECT 1 FROM members m JOIN workspaces w ON w.id=m.workspace_id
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
		ok := s.authTransaction(w, r, true, func(tx *sql.Tx, a authSession) error {
			if err := deviceOwner(ctx, tx, a.userID, wid); err != nil {
				return err
			}
			var res sql.Result
			var err error
			if approve {
				res, err = tx.ExecContext(ctx, `UPDATE device_pairs SET state='approved',workspace_id=?,approved_by=?
     WHERE state='pending' AND code_hash=? AND match_code=? AND expires_at>?`,
					wid, a.userID, pairCodeHash(req.Code), req.Match, s.Now().Unix())
			} else {
				// An approval can be withdrawn until confirmation, only by its tenant.
				res, err = tx.ExecContext(ctx, `UPDATE device_pairs SET state='denied',ticket_hash=NULL,
     alias='',mode='',os='',arch='',match_code=''
     WHERE (state='pending' OR (state='approved' AND workspace_id=?))
     AND code_hash=? AND expires_at>?`, wid, pairCodeHash(req.Code), s.Now().Unix())
			}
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

var (
	errDeviceAuth    = errors.New("invalid device credential")
	errDeviceExpired = errors.New("pairing unavailable")
	errDeviceReplay  = errors.New("stale report")
	errDeviceInput   = errors.New("invalid report")
)

func deviceError(w http.ResponseWriter, err error) {
	switch {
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
   JOIN members m ON m.workspace_id=w.id AND m.user_id=p.approved_by
   WHERE p.code_hash=? AND w.deleted_at IS NULL AND m.role='owner'`, code).Scan(&out.WorkspaceID, &out.Workspace)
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
	var wid string
	err := s.DB.QueryRowContext(ctx, `SELECT workspace_id FROM device_pairs
 WHERE state='approved' AND proof_hash=? AND ticket_hash=?`, proof, ticket).Scan(&wid)
	if errors.Is(err, sql.ErrNoRows) {
		err = errDeviceAuth
	}
	if err != nil {
		deviceError(w, err)
		return
	}

	out := api.ReportConfirmResponse{DeviceID: randomID(), Token: secret()}
	err = s.fleet(ctx, wid, func(db *sql.DB) error {
		return s.activateDevice(ctx, db, wid, proof, ticket, out)
	})
	if err != nil {
		deviceError(w, err)
		return
	}
	send(w, 200, out)
}

// Consume the ticket and persist the credential in one control transaction.
// The fleet lock spans both stores. A crash between commits can only leave
// an undelivered hash. A heartbeat must also find an existing fleet device
// and can never create one. Daily cleanup removes orphaned hashes.
func (s *Server) activateDevice(ctx context.Context, db *sql.DB, wid, proof, ticket string, out api.ReportConfirmResponse) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var info devicePreview
	err = tx.QueryRowContext(ctx, `UPDATE device_pairs SET state='consumed',ticket_hash=NULL
 WHERE state='approved' AND workspace_id=? AND proof_hash=? AND ticket_hash=? AND expires_at>?
 AND EXISTS(SELECT 1 FROM members m JOIN workspaces w ON m.workspace_id=w.id
 WHERE w.id=? AND w.deleted_at IS NULL AND m.user_id=device_pairs.approved_by AND m.role='owner')
 RETURNING alias,mode,os,arch`, wid, proof, ticket, s.Now().Unix(), wid).Scan(&info.Alias, &info.Mode, &info.OS, &info.Arch)
	if errors.Is(err, sql.ErrNoRows) {
		return errDeviceExpired
	}
	if err != nil {
		return err
	}
	// Retain only the receipt needed to reject replay until expiry. The
	// device identity belongs to the fleet and must disappear on revocation.
	if _, err = tx.ExecContext(ctx, `UPDATE device_pairs SET alias='',mode='',os='',arch='',match_code=''
		WHERE proof_hash=?`, proof); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO device_credentials(device_id,workspace_id,token_hash)
 VALUES(?,?,?)`, out.DeviceID, wid, digest(out.Token)); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO devices(id,alias,mode,os,arch) VALUES(?,?,?,?,?)`,
		out.DeviceID, info.Alias, info.Mode, info.OS, info.Arch)
	return err
}
