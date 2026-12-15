package cloud

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
)

const githubFleetSchema = `
CREATE TABLE IF NOT EXISTS gh_repos(
 id INTEGER PRIMARY KEY, name TEXT NOT NULL, synced INTEGER NOT NULL DEFAULT 0,
 attempted INTEGER NOT NULL DEFAULT 0, problem TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS gh_runs(
 repo INTEGER NOT NULL REFERENCES gh_repos(id) ON DELETE CASCADE,
 id INTEGER NOT NULL, updated INTEGER NOT NULL, attempt INTEGER NOT NULL, open INTEGER NOT NULL,
 PRIMARY KEY(repo,id)
);
CREATE TABLE IF NOT EXISTS gh_jobs(
 repo INTEGER NOT NULL, run INTEGER NOT NULL, id INTEGER NOT NULL, status TEXT NOT NULL,
 conclusion TEXT NOT NULL, queued INTEGER NOT NULL, started INTEGER NOT NULL,
 completed INTEGER NOT NULL, runner INTEGER NOT NULL,
 PRIMARY KEY(repo,id), FOREIGN KEY(repo,run) REFERENCES gh_runs(repo,id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS gh_run_jobs ON gh_jobs(repo,run);
CREATE INDEX IF NOT EXISTS gh_recent ON gh_jobs((status='completed'),queued DESC,id DESC);
`

type ghAccess struct {
	workspace, owner, member, revision, kind string
	installation, account, retry             int64
	ownerGrant, viewerGrant                  ghGrant
	needsReauth, refreshing                  bool
	allowed                                  map[int64]string
}

func (s *Server) ghLink(ctx context.Context, wid, member string) (ghAccess, error) {
	return ghLookup(ctx, s.DB, wid, member)
}

func ghLookup(ctx context.Context, q authQuerier, wid, member string) (ghAccess, error) {
	a := ghAccess{workspace: wid, member: member}
	var role string
	err := q.QueryRowContext(ctx, `SELECT l.owner,l.installation,l.account,l.kind,l.revision,l.retry,m.role,
 o.subject,o.generation,g.subject,g.generation,
 length(o.credentials)=0 OR length(g.credentials)=0,o.refreshing<>0 OR g.refreshing<>0 FROM gh_links l
 JOIN workspaces w ON w.id=l.workspace AND w.deleted_at IS NULL
 JOIN members m ON m.workspace_id=w.id AND m.user_id=?
 JOIN members admin ON admin.workspace_id=w.id AND admin.user_id=l.owner AND admin.role='owner'
 JOIN gh_grants o ON o.workspace=w.id AND o.member=l.owner
 JOIN gh_grants g ON g.workspace=w.id AND g.member=m.user_id
 WHERE w.id=?`, member, wid).Scan(&a.owner, &a.installation, &a.account, &a.kind, &a.revision, &a.retry, &role,
		&a.ownerGrant.subject, &a.ownerGrant.generation, &a.viewerGrant.subject, &a.viewerGrant.generation,
		&a.needsReauth, &a.refreshing)
	if err != nil {
		return a, err
	}
	if a.owner != member && role != "viewer" {
		return a, ghDenied
	}
	a.ownerGrant.workspace, a.ownerGrant.member, a.ownerGrant.install = wid, a.owner, a.installation
	a.viewerGrant.workspace, a.viewerGrant.member, a.viewerGrant.install = wid, member, a.installation
	return a, nil
}

// Recheck both grants and the selection revision inside the fleet lock. No
// remote request holds that lock. Late responses cannot recreate purged rows.
func (s *Server) ghCurrent(ctx context.Context, a ghAccess) bool {
	b, err := s.ghLink(ctx, a.workspace, a.member)
	return err == nil && !b.needsReauth && !b.refreshing && a.sameLink(b)
}

func (a ghAccess) sameLink(b ghAccess) bool {
	return a.revision == b.revision && a.account == b.account && a.kind == b.kind &&
		a.ownerGrant == b.ownerGrant && a.viewerGrant == b.viewerGrant
}

func (s *Server) ghProve(ctx context.Context, a ghAccess, g ghGrant) (map[int64]string, error) {
	token, err := s.ghTokenFor(ctx, g)
	if errors.Is(err, ghReauth) {
		// Missing, superseded or spent credentials cannot prove revocation.
		return nil, err
	}
	var proof ghIdentity
	if err == nil {
		proof, err = s.ghVerify(ctx, token, a.installation, g.member == a.owner)
		if err == nil && (proof.user != g.subject || proof.account != a.account || proof.kind != a.kind) {
			err = ghDenied
		}
	}
	if err != nil {
		reason := ghReason(err)
		if reason.retry != 0 {
			_, _ = s.DB.ExecContext(ctx, "UPDATE gh_grants SET retry=max(retry,?) WHERE generation=?", reason.retry, g.generation)
		}
		switch reason.code {
		case "admin_required", "reauth_required", "permission_denied", "selected_required", "installation_unavailable":
			if e := s.ghRevoke(ctx, a.workspace, g.member, g.generation); e != nil {
				return nil, e
			}
		}
		return nil, err
	}
	return proof.repos, nil
}

func (s *Server) ghCheck(ctx context.Context, a *ghAccess) error {
	if a.needsReauth {
		return ghReauth
	}
	// Check the viewer first. A revoked viewer can't consume the owner's quota.
	var viewer map[int64]string
	var err error
	if a.member != a.owner {
		viewer, err = s.ghProve(ctx, *a, a.viewerGrant)
		if err != nil {
			return err
		}
	}
	a.allowed, err = s.ghProve(ctx, *a, a.ownerGrant)
	if err != nil {
		return err
	}
	if viewer != nil {
		for id, name := range a.allowed {
			if viewer[id] != name {
				delete(a.allowed, id)
			}
		}
	}
	return nil
}

type ghJob struct {
	ID         int64  `json:"id"`
	Repo       string `json:"repo"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Queued     int64  `json:"queued_at"`
	Started    int64  `json:"started_at"`
	Completed  int64  `json:"completed_at"`
	Runner     int64  `json:"runner_id"`
	URL        string `json:"url"`
}

type ghView struct {
	SelectionVersion string   `json:"selection_version,omitempty"`
	Connected        bool     `json:"connected"`
	Stale            bool     `json:"stale"`
	LastSync         int64    `json:"last_sync"`
	Error            string   `json:"error"`
	Repos            []ghRepo `json:"repos"`
	Jobs             []ghJob  `json:"jobs"`
}

func ghEmpty() ghView { return ghView{Repos: []ghRepo{}, Jobs: []ghJob{}} }

func ghUnproven(err error) ghView {
	v := ghEmpty()
	v.Stale = true
	v.Error = ghReason(err).code
	return v
}

// The first tag binds the options actually offered to the owner (nil for an
// unproven view). The second authenticates that tag and the complete local
// selection, including hidden repositories a poll may prune without rotating
// the link revision. Disconnect can verify this part without calling GitHub.
func (a ghAccess) selectionTag(value any) string {
	h := hmac.New(sha256.New, []byte(a.revision))
	_ = json.NewEncoder(h).Encode(value)
	return hex.EncodeToString(h.Sum(nil))
}

func (a ghAccess) selectionVersion(history []ghRepo, options string) string {
	return options + "." + a.selectionTag([]any{a.workspace, a.owner, a.installation, a.account,
		a.kind, a.ownerGrant.subject, a.ownerGrant.generation, history, options})
}

func (a ghAccess) selectionHistory(ctx context.Context, db *sql.DB, version string, selecting bool) ([]ghRepo, error) {
	options, _, ok := strings.Cut(version, ".")
	if !ok || len(options) != 2*sha256.Size {
		return nil, ghSelectionChanged
	}
	if selecting && (options == a.selectionTag(nil) || a.allowed != nil && options != a.selectionTag(a.allowed)) {
		return nil, ghSelectionChanged
	}
	_, history, err := ghReadRepos(ctx, db, nil)
	if err != nil {
		return nil, err
	}
	if !hmac.Equal([]byte(version), []byte(a.selectionVersion(history, options))) {
		return nil, ghSelectionChanged
	}
	return history, nil
}

func ghReadRepos(ctx context.Context, db *sql.DB, allowed map[int64]string) (ghView, []ghRepo, error) {
	view := ghEmpty()
	var history []ghRepo
	rows, err := db.QueryContext(ctx, "SELECT id,name,synced,problem FROM gh_repos ORDER BY name,id")
	if err != nil {
		return view, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		repo := ghRepo{Enabled: true}
		var synced int64
		var problem string
		if err := rows.Scan(&repo.ID, &repo.Name, &synced, &problem); err != nil {
			return view, nil, err
		}
		history = append(history, repo)
		if allowed != nil && allowed[repo.ID] != repo.Name {
			continue
		}
		if len(view.Repos) == 0 || synced < view.LastSync {
			view.LastSync = synced
		}
		if problem != "" {
			view.Error = problem
		}
		view.Repos = append(view.Repos, repo)
	}
	view.Stale = view.Error != "" || len(view.Repos) > 0 && view.LastSync == 0
	return view, history, rows.Err()
}

func ghReadJobs(ctx context.Context, db *sql.DB, v *ghView, limit int) error {
	names := map[int64]string{}
	for _, r := range v.Repos {
		if r.Enabled {
			names[r.ID] = r.Name
		}
	}
	if len(names) == 0 {
		return nil
	}
	rows, err := db.QueryContext(ctx, `SELECT repo,run,id,status,conclusion,queued,started,completed,runner
 FROM gh_jobs ORDER BY (status='completed'),queued DESC,id DESC`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, run int64
		var j ghJob
		if err := rows.Scan(&id, &run, &j.ID, &j.Status, &j.Conclusion, &j.Queued, &j.Started, &j.Completed, &j.Runner); err != nil {
			return err
		}
		j.Repo = names[id]
		if j.Repo == "" {
			continue
		}
		j.URL = ghJobURL(j.Repo, run, j.ID)
		v.Jobs = append(v.Jobs, j)
		if limit > 0 && len(v.Jobs) >= limit {
			break
		}
	}
	return rows.Err()
}

// Low-level fleet snapshot for callers that already established full access.
// The HTTP export uses githubExport to check current grants and filter by ID.
func githubSnapshot(ctx context.Context, db *sql.DB) (any, error) {
	v, _, err := ghReadRepos(ctx, db, nil)
	if err == nil {
		err = ghReadJobs(ctx, db, &v, 0)
	}
	v.Connected = len(v.Repos) > 0
	return v, err
}

func (s *Server) ghViewFor(ctx context.Context, userID, workspaceID string, limit int) (ghView, bool, error) {
	a, err := s.ghLink(ctx, workspaceID, userID)
	if errors.Is(err, sql.ErrNoRows) {
		return ghEmpty(), false, nil
	}
	if err != nil {
		return ghEmpty(), false, err
	}
	edit := a.member == a.owner && limit > 0
	proofErr := s.ghCheck(ctx, &a)
	if proofErr != nil && !edit {
		return ghEmpty(), false, proofErr
	}
	var v ghView
	var all bool
	err = s.fleet(ctx, workspaceID, func(db *sql.DB) error {
		current, e := s.ghLink(ctx, workspaceID, userID)
		if e != nil || !a.sameLink(current) || proofErr == nil && (current.needsReauth || current.refreshing) {
			if proofErr != nil {
				return proofErr
			}
			return ghDenied
		}
		var history []ghRepo
		v, history, e = ghReadRepos(ctx, db, a.allowed)
		if e != nil {
			return e
		}
		if proofErr != nil {
			v = ghUnproven(proofErr)
			v.SelectionVersion = a.selectionVersion(history, a.selectionTag(nil))
			return nil
		}
		if edit {
			v.SelectionVersion = a.selectionVersion(history, a.selectionTag(a.allowed))
		}
		all = len(v.Repos) == len(history)
		if limit >= 0 {
			e = ghReadJobs(ctx, db, &v, limit)
		}
		return e
	})
	if err != nil {
		return ghEmpty(), false, err
	}
	if proofErr != nil {
		return v, false, nil
	}
	v.Connected = true
	if len(v.Repos) > 0 && s.Now().Unix()-v.LastSync > 180 {
		v.Stale = true
	}
	if a.retry > s.Now().Unix() && len(v.Repos) > 0 {
		v.Stale = true
		if v.Error == "" {
			v.Error = "rate_limited"
		}
	}
	if edit {
		for _, r := range v.Repos {
			delete(a.allowed, r.ID)
		}
		for id, name := range a.allowed {
			v.Repos = append(v.Repos, ghRepo{ID: id, Name: name})
		}
		sort.Slice(v.Repos, func(i, j int) bool { return v.Repos[i].Name < v.Repos[j].Name })
	}
	return v, all, nil
}

func (s *Server) githubExport(ctx context.Context, userID, workspaceID string) (any, error) {
	v, _, err := s.ghViewFor(ctx, userID, workspaceID, 0)
	return v, err
}

func (s *Server) githubAuthorized(ctx context.Context, userID, workspaceID string) bool {
	v, all, err := s.ghViewFor(ctx, userID, workspaceID, -1)
	return err == nil && all && len(v.Repos) > 0
}

func (s *Server) githubRepos(ctx context.Context, userID, workspaceID string) map[string]bool {
	v, _, err := s.ghViewFor(ctx, userID, workspaceID, -1)
	if err != nil {
		return nil
	}
	names := map[string]bool{}
	for _, r := range v.Repos {
		names[strings.ToLower(r.Name)] = true
	}
	return names
}

func (s *Server) ghGet(w http.ResponseWriter, r *http.Request) {
	uid, wid, ok := s.access(r, false)
	if !ok {
		fail(w, 403, "forbidden")
		return
	}
	v, _, err := s.ghViewFor(r.Context(), uid, wid, 250)
	if err != nil {
		v = ghUnproven(err)
	}
	if u, id, ok := s.access(r, false); !ok || u != uid || id != wid {
		fail(w, 403, "forbidden")
		return
	}
	send(w, 200, v)
}

func (s *Server) ghSelect(w http.ResponseWriter, r *http.Request) {
	uid, wid, ok := s.access(r, true)
	if !ok {
		fail(w, 403, "forbidden")
		return
	}
	if !s.fresh(r) {
		fail(w, 403, "reauth_required")
		return
	}
	var req struct {
		IDs     []int64 `json:"ids"`
		Version string  `json:"selection_version"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.Version == "" {
		fail(w, 409, "selection_changed")
		return
	}
	if req.IDs == nil {
		fail(w, 400, "invalid_request")
		return
	}
	ctx := r.Context()
	a, err := s.ghLink(ctx, wid, uid)
	if err != nil || a.owner != uid {
		fail(w, 409, "selection_changed")
		return
	}
	// Reject stale and disconnect-only confirmations before using quota or
	// acting on a provider denial. Recheck after the proof too.
	err = s.fleet(ctx, wid, func(db *sql.DB) error {
		_, err := a.selectionHistory(ctx, db, req.Version, true)
		return err
	})
	if err != nil {
		ghEditResult(w, err)
		return
	}
	if err = s.ghCheck(ctx, &a); err != nil {
		fail(w, 403, ghReason(err).code)
		return
	}
	if options, _, _ := strings.Cut(req.Version, "."); options != a.selectionTag(a.allowed) {
		fail(w, 409, "selection_changed")
		return
	}
	selected := map[int64]string{}
	for _, id := range req.IDs {
		if a.allowed[id] == "" || selected[id] != "" {
			fail(w, 400, "invalid_repository")
			return
		}
		selected[id] = a.allowed[id]
	}
	s.ghCommitEdit(w, r, a, req.Version, selected)
}

// Preserve history only for IDs and names retained by this replacement.
func ghReplace(ctx context.Context, db *sql.DB, selected map[int64]string) error {
	_, history, err := ghReadRepos(ctx, db, nil)
	if err != nil {
		return err
	}
	return ghReplaceRepos(ctx, db, history, selected)
}

func ghReplaceRepos(ctx context.Context, db *sql.DB, history []ghRepo, selected map[int64]string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range history {
		if selected[r.ID] != r.Name {
			if _, err = tx.ExecContext(ctx, "DELETE FROM gh_repos WHERE id=?", r.ID); err != nil {
				return err
			}
		}
	}
	for id, name := range selected {
		if _, err = tx.ExecContext(ctx, "INSERT INTO gh_repos(id,name) VALUES(?,?) ON CONFLICT DO NOTHING", id, name); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Server) ghDisconnect(w http.ResponseWriter, r *http.Request) {
	uid, wid, ok := s.access(r, false)
	if !ok {
		fail(w, 403, "forbidden")
		return
	}
	if !s.fresh(r) {
		fail(w, 403, "reauth_required")
		return
	}
	a, err := s.ghLink(r.Context(), wid, uid)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		fail(w, 503, "github_unavailable")
		return
	}
	var req struct {
		Version string `json:"selection_version"`
	}
	if !decode(w, r, &req) {
		return
	}
	s.ghCommitEdit(w, r, a, req.Version, nil)
}

var ghSelectionChanged = ghError{code: "selection_changed"}

func (s *Server) ghEditAuthority(r *http.Request, tx *sql.Tx, a ghAccess) error {
	now := s.Now().Unix()
	session, err := s.authLookup(tx, r, now)
	if err != nil || session.userID != a.member {
		return ghDenied
	}
	if !session.fresh(now) {
		return ghReauth
	}
	// A viewer without a grant or an owner with setup pending can cancel
	// their own flow. Even in that case membership must still be live.
	var role string
	err = tx.QueryRowContext(r.Context(), `SELECT m.role FROM members m JOIN workspaces w ON w.id=m.workspace_id
 WHERE w.id=? AND w.deleted_at IS NULL AND m.user_id=?`, a.workspace, a.member).Scan(&role)
	if err != nil || role != "owner" && role != "viewer" || a.owner == a.member && role != "owner" {
		return ghDenied
	}
	current, err := ghLookup(r.Context(), tx, a.workspace, a.member)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !a.sameLink(current) || a.allowed != nil && (current.needsReauth || current.refreshing) {
		return ghSelectionChanged
	}
	return nil
}

// A nil selection disconnects. An empty map keeps the installation but
// removes every watched repository. Take the control transaction only after
// entering the fleet, and hold it through the local write so a new grant,
// membership change or session revocation cannot slip between check and use.
func (s *Server) ghCommitEdit(w http.ResponseWriter, r *http.Request, a ghAccess, version string, selected map[int64]string) {
	ctx, wid, uid := r.Context(), a.workspace, a.member
	err := s.fleet(ctx, wid, func(db *sql.DB) error {
		var history []ghRepo
		if a.owner == uid {
			var err error
			history, err = a.selectionHistory(ctx, db, version, selected != nil)
			if err != nil {
				return err
			}
		} else if version != "" {
			// A stale owner action must not cancel a new setup or viewer flow.
			return ghSelectionChanged
		}
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := s.ghEditAuthority(r, tx, a); err != nil {
			return err
		}
		if selected != nil {
			if a.owner != uid || a.allowed == nil {
				return ghSelectionChanged
			}
			result, err := tx.ExecContext(ctx, "UPDATE gh_links SET revision=? WHERE workspace=? AND revision=?", randomID(), wid, a.revision)
			if err != nil {
				return err
			}
			if !ghChanged(result, nil) {
				return ghSelectionChanged
			}
			if err := ghReplaceRepos(ctx, db, history, selected); err != nil {
				return err
			}
		} else {
			if err := ghRemove(ctx, tx, db, wid, uid, a.owner == uid); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	ghEditResult(w, err)
}

func ghEditResult(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		send(w, 200, struct{}{})
	case errors.Is(err, ghDenied), errors.Is(err, errWorkspace):
		fail(w, 403, "forbidden")
	case errors.Is(err, ghReauth):
		fail(w, 403, "reauth_required")
	case errors.Is(err, ghSelectionChanged):
		fail(w, 409, "selection_changed")
	default:
		fail(w, 503, "github_unavailable")
	}
}

// A provider response can only revoke the generation actually checked.
func (s *Server) ghRevoke(ctx context.Context, wid, uid, generation string) error {
	return s.fleet(ctx, wid, func(db *sql.DB) error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var owner string
		err = tx.QueryRowContext(ctx, `SELECT l.owner FROM gh_links l JOIN gh_grants g ON l.workspace=g.workspace
   WHERE l.workspace=? AND g.member=? AND generation=?`, wid, uid, generation).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := ghRemove(ctx, tx, db, wid, uid, owner == uid); err != nil {
			return err
		}
		return tx.Commit()
	})
}

func ghRemove(ctx context.Context, tx *sql.Tx, db *sql.DB, wid, uid string, owner bool) error {
	if owner {
		if _, err := tx.ExecContext(ctx, "DELETE FROM gh_links WHERE workspace=?", wid); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM gh_flows WHERE workspace=?", wid); err != nil {
			return err
		}
		_, err := db.ExecContext(ctx, "DELETE FROM gh_repos")
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM gh_grants WHERE workspace=? AND member=?", wid, uid); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM gh_flows WHERE workspace=? AND member=?", wid, uid)
	return err
}
