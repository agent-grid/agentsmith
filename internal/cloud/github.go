package cloud

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const githubSchema = ghChangeSchema + `
CREATE TABLE IF NOT EXISTS gh_links (
 workspace TEXT PRIMARY KEY REFERENCES workspaces(id) ON DELETE CASCADE,
 owner TEXT NOT NULL, installation INTEGER UNIQUE NOT NULL,
 account INTEGER NOT NULL, kind TEXT NOT NULL, revision TEXT NOT NULL,
 retry INTEGER NOT NULL DEFAULT 0, failures INTEGER NOT NULL DEFAULT 0,
 FOREIGN KEY(workspace,owner) REFERENCES members(workspace_id,user_id) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS gh_grants (
 workspace TEXT NOT NULL REFERENCES gh_links(workspace) ON DELETE CASCADE,
 member TEXT NOT NULL, subject INTEGER NOT NULL, generation TEXT NOT NULL,
 credentials BLOB NOT NULL, refreshing INTEGER NOT NULL DEFAULT 0,
 retry INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(workspace,member),
 FOREIGN KEY(workspace,member) REFERENCES members(workspace_id,user_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS gh_subject ON gh_grants(subject);
CREATE TABLE IF NOT EXISTS gh_budget (
 workspace TEXT NOT NULL REFERENCES gh_links(workspace) ON DELETE CASCADE,
 minute INTEGER NOT NULL, spent INTEGER NOT NULL,
 PRIMARY KEY(workspace,minute)
);
CREATE TABLE IF NOT EXISTS gh_flows (
 state TEXT PRIMARY KEY, browser TEXT NOT NULL, session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 workspace TEXT NOT NULL, member TEXT NOT NULL, role TEXT NOT NULL,
 installation INTEGER NOT NULL, revision TEXT NOT NULL, step TEXT NOT NULL, expires INTEGER NOT NULL,
 UNIQUE(workspace,member),
 FOREIGN KEY(workspace,member) REFERENCES members(workspace_id,user_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS gh_flow_expiry ON gh_flows(expires);
CREATE TABLE IF NOT EXISTS gh_deliveries (
 delivery TEXT PRIMARY KEY, body TEXT UNIQUE NOT NULL, received INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS gh_delivered ON gh_deliveries(received);
-- teamTombstone deletes the live row, cascading both flows and links.
DROP TRIGGER IF EXISTS gh_tombstone;
`

func (s *Server) githubRoutes(m *http.ServeMux) {
	const base = "/api/workspaces/{wid}/github"
	m.HandleFunc("GET "+base, s.ghGet)
	m.HandleFunc("POST "+base+"/connect", s.ghConnect)
	m.HandleFunc("POST "+base+"/repos", s.ghSelect)
	m.HandleFunc("DELETE "+base, s.ghDisconnect)
	m.HandleFunc("GET "+ghCallback, s.ghReturn)
	m.HandleFunc("GET /connect/github/setup", s.ghReturn)
	m.HandleFunc("POST /connect/github/webhook", s.ghWebhook)
}

const ghCookie = "__Host-cloud_github"

func (s *Server) ghAuthorize(state, verifier string) string {
	hash := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"client_id": {s.Config.AppClientID}, "redirect_uri": {s.Config.Origin + ghCallback},
		"state": {state}, "code_challenge": {base64.RawURLEncoding.EncodeToString(hash[:])},
		"code_challenge_method": {"S256"}, "allow_signup": {"false"},
	}
	return ghOAuth + "/authorize?" + q.Encode()
}

type ghFlow struct {
	workspace, member, role, revision string
	install                           int64
}

func (s *Server) ghConnect(w http.ResponseWriter, r *http.Request) {
	member, wid, ok := s.access(r, false)
	if !ok {
		fail(w, 403, "forbidden")
		return
	}
	if !decode(w, r, &struct{}{}) {
		return
	}
	if !ghSlug.MatchString(s.Config.AppSlug) {
		fail(w, 503, "github_unavailable")
		return
	}
	ctx := r.Context()
	state, browser := secret(), secret()
	var target string
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		fail(w, 500, "internal")
		return
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	session, err := authLookup(tx, r, now)
	if err != nil || session.userID != member || !session.fresh(now) {
		fail(w, 403, "reauth_required")
		return
	}
	var f ghFlow
	err = tx.QueryRowContext(ctx, `SELECT role,COALESCE(l.installation,0),COALESCE(l.revision,'')
 FROM members m JOIN workspaces w ON m.workspace_id=w.id LEFT JOIN gh_links l ON l.workspace=w.id
 WHERE w.id=? AND w.deleted_at IS NULL AND m.user_id=?`, wid, member).Scan(&f.role, &f.install, &f.revision)
	if err != nil || f.role != "owner" && f.install == 0 {
		fail(w, 403, "installation_unavailable")
		return
	}
	step := "authorize"
	if f.install == 0 {
		step = "install"
		target = "https://github.com/apps/" + s.Config.AppSlug + "/installations/new?state=" + state
	} else {
		target = s.ghAuthorize(state, browser)
	}
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO gh_flows(state,browser,session,workspace,member,role,installation,revision,step,expires)
 VALUES(?,?,?,?,?,?,?,?,?,?)`, digest(state), digest(browser), session.ID, wid, member, f.role, f.install, f.revision, step, now+600)
	if err != nil || tx.Commit() != nil {
		fail(w, 500, "internal")
		return
	}
	setAuthCookie(w, ghCookie, browser, 10*time.Minute)
	send(w, 200, map[string]string{"url": target})
}

func ghRedirect(w http.ResponseWriter, r *http.Request, reason string) {
	clearAuthCookie(w, ghCookie)
	http.Redirect(w, r, "/?github="+reason, http.StatusSeeOther)
}

// Claim a single step before touching GitHub. State is bound to this browser,
// cloud session, member, role, workspace and the exact link being renewed.
func (s *Server) ghReturn(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	query := r.URL.Query()
	state, browser := query.Get("state"), authCookieValue(r, ghCookie)
	// An invalid or replayed return must not clear a newer flow's cookie.
	invalid := func() { http.Redirect(w, r, "/?github=invalid_state", http.StatusSeeOther) }
	now := s.Now().Unix()
	session, err := authLookup(s.DB, r, now)
	if err != nil || !session.fresh(now) || browser == "" || state == "" || len(query["state"]) != 1 {
		invalid()
		return
	}
	var f ghFlow
	var step string
	err = s.DB.QueryRowContext(ctx, `UPDATE gh_flows SET step='claimed' || step
 WHERE state=? AND browser=? AND session=? AND member=? AND expires>? AND step IN ('install','authorize')
 RETURNING workspace,member,role,installation,revision,step`, digest(state), digest(browser), session.ID, session.userID, now).
		Scan(&f.workspace, &f.member, &f.role, &f.install, &f.revision, &step)
	if err != nil {
		invalid()
		return
	}
	if query.Get("error") != "" {
		ghRedirect(w, r, "reauth_required")
		return
	}
	if step == "claimedinstall" {
		// GitHub can return via setup OR the OAuth callback during installation.
		// Neither its ID nor an unsolicited code is proof. Rotate state and perform
		// our own explicit PKCE exchange on both paths.
		if query.Get("setup_action") == "request" {
			ghRedirect(w, r, "approval_pending")
			return
		}
		id, e := strconv.ParseInt(query.Get("installation_id"), 10, 64)
		if e != nil || id <= 0 || len(query["installation_id"]) != 1 || f.role != "owner" {
			ghRedirect(w, r, "installation_unavailable")
			return
		}
		next := secret()
		result, e := s.DB.ExecContext(ctx, `UPDATE gh_flows SET installation=?,state=?,step='authorize' WHERE state=? AND step='claimedinstall'`, id, digest(next), digest(state))
		if !ghChanged(result, e) {
			invalid()
			return
		}
		http.Redirect(w, r, s.ghAuthorize(next, browser), http.StatusSeeOther)
		return
	}
	if r.URL.Path != ghCallback || query.Get("code") == "" || len(query["code"]) != 1 ||
		query.Has("installation_id") && query.Get("installation_id") != strconv.FormatInt(f.install, 10) {
		ghRedirect(w, r, "invalid_state")
		return
	}
	t, err := s.ghExchange(ctx, url.Values{"code": {query.Get("code")}, "redirect_uri": {s.Config.Origin + ghCallback}, "code_verifier": {browser}})
	if err == nil {
		var p ghIdentity
		p, err = s.ghVerify(ctx, t.Access, f.install, f.role == "owner")
		if err == nil {
			err = s.ghBind(r, f, state, t, p)
		}
	}
	if err != nil {
		ghRedirect(w, r, ghReason(err).code)
		return
	}
	ghRedirect(w, r, "connected")
}

func ghChanged(result sql.Result, err error) bool {
	if err != nil {
		return false
	}
	n, err := result.RowsAffected()
	return err == nil && n == 1
}

func (s *Server) ghBind(r *http.Request, f ghFlow, state string, t ghToken, p ghIdentity) error {
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	a, err := authLookup(tx, r, now)
	if err != nil || !a.fresh(now) || a.userID != f.member {
		return ghReauth
	}
	if !ghChanged(tx.ExecContext(ctx, `DELETE FROM gh_flows WHERE state=? AND session=? AND expires>? AND step='claimedauthorize'
 AND EXISTS (SELECT 1 FROM members m JOIN workspaces w ON w.id=m.workspace_id
 WHERE w.id=? AND m.user_id=? AND m.role=? AND w.deleted_at IS NULL)`, digest(state), a.ID, now, f.workspace, f.member, f.role)) {
		return ghDenied
	}
	if f.revision == "" {
		if f.role != "owner" {
			return ghDenied
		}
		result, e := tx.ExecContext(ctx, `INSERT INTO gh_links(workspace,owner,installation,account,kind,revision)
  VALUES(?,?,?,?,?,?) ON CONFLICT DO NOTHING`, f.workspace, f.member, f.install, p.account, p.kind, randomID())
		if e != nil {
			return e
		}
		if !ghChanged(result, nil) {
			return ghError{code: "already_bound"}
		}
	} else {
		var owner string
		if tx.QueryRowContext(ctx, `SELECT owner FROM gh_links WHERE workspace=? AND installation=? AND revision=? AND account=? AND kind=?`,
			f.workspace, f.install, f.revision, p.account, p.kind).Scan(&owner) != nil || (owner == f.member) != (f.role == "owner") {
			return ghDenied
		}
		if owner == f.member {
			if _, err = tx.ExecContext(ctx, "UPDATE gh_links SET revision=?,retry=0,failures=0 WHERE workspace=?", randomID(), f.workspace); err != nil {
				return err
			}
		}
	}
	g := ghGrant{workspace: f.workspace, member: f.member, subject: p.user, generation: randomID(), install: f.install}
	blob, err := s.ghSeal(g, t)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO gh_grants(workspace,member,subject,generation,credentials) VALUES(?,?,?,?,?)`,
		g.workspace, g.member, g.subject, g.generation, blob)
	if err != nil {
		return err
	}
	return tx.Commit()
}

type ghGrant struct {
	workspace, member, generation string
	install, subject              int64
}

func (g ghGrant) aad() []byte {
	return []byte(fmt.Sprintf("%s/%s/%d/%d/%s", g.workspace, g.member, g.install, g.subject, g.generation))
}

// The App key lives only in the protected configuration. A database backup
// alone cannot authenticate, and moving a ciphertext between grants fails.
func (s *Server) ghCipher() (cipher.AEAD, error) {
	if s.Config.AppPrivateKey == "" {
		return nil, ghUnavailable
	}
	key := sha256.Sum256([]byte("cloud/github/grant/v1\x00" + s.Config.AppPrivateKey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (s *Server) ghSeal(g ghGrant, t ghToken) ([]byte, error) {
	a, err := s.ghCipher()
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	return a.Seal(nil, nil, b, g.aad()), nil
}

func (s *Server) ghTokenFor(ctx context.Context, g ghGrant) (string, error) {
	var blob []byte
	var retry int64
	err := s.DB.QueryRowContext(ctx, `SELECT credentials,retry FROM gh_grants WHERE workspace=? AND member=? AND generation=?`,
		g.workspace, g.member, g.generation).Scan(&blob, &retry)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ghReauth
	}
	if err != nil {
		return "", err
	}
	if len(blob) == 0 {
		return "", ghReauth
	}
	now := s.Now().Unix()
	if retry > now {
		return "", ghError{"rate_limited", retry}
	}
	a, err := s.ghCipher()
	if err != nil {
		return "", err
	}
	data, err := a.Open(nil, nil, blob, g.aad())
	var t ghToken
	if err != nil || json.Unmarshal(data, &t) != nil || t.Access == "" {
		// Key rotation or unreadable local state cannot establish a remote
		// revocation. Hide results until a valid grant is available again.
		return "", ghReauth
	}
	if t.Expires > now+60 {
		return t.Access, nil
	}
	// Refresh tokens are single use. Lease without holding SQLite across HTTP.
	// Fence both success and rejection against any subsequent lease.
	lease := now + 30
	if !ghChanged(s.DB.ExecContext(ctx, `UPDATE gh_grants SET refreshing=? WHERE generation=? AND workspace=? AND member=? AND credentials=? AND refreshing<=?`,
		lease, g.generation, g.workspace, g.member, blob, now)) {
		return "", ghUnavailable
	}
	next, err := s.ghExchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {t.Refresh}})
	if err != nil {
		// A lost response or crash may already have spent the single-use
		// token. A refusal by the token endpoint says nothing about the
		// installation. Retain the subject and generation for revocation,
		// but retire this credential until a new authorization replaces it.
		if errors.Is(err, ghReauth) || errors.Is(err, ghDenied) || errors.Is(err, ghMissing) {
			_, e := s.DB.ExecContext(ctx, `UPDATE gh_grants SET credentials=X'',refreshing=0
 WHERE workspace=? AND member=? AND generation=? AND credentials=? AND refreshing=?`,
				g.workspace, g.member, g.generation, blob, lease)
			if e != nil {
				return "", e
			}
			return "", ghReauth
		}
		return "", err
	}
	sealed, err := s.ghSeal(g, next)
	if err != nil {
		return "", err
	}
	if !ghChanged(s.DB.ExecContext(ctx, `UPDATE gh_grants SET credentials=?,refreshing=0 WHERE workspace=? AND member=? AND generation=? AND credentials=? AND refreshing=?`,
		sealed, g.workspace, g.member, g.generation, blob, lease)) {
		return "", ghReauth
	}
	return next.Access, nil
}
