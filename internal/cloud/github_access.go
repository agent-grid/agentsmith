package cloud

import (
	"context"
	"database/sql"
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
	a := ghAccess{workspace: wid, member: member}
	var role string
	err := s.DB.QueryRowContext(ctx, `SELECT l.owner,l.installation,l.account,l.kind,l.revision,l.retry,m.role,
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
	return err == nil && !b.needsReauth && !b.refreshing && b.revision == a.revision &&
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
	Connected bool     `json:"connected"`
	Stale     bool     `json:"stale"`
	LastSync  int64    `json:"last_sync"`
	Error     string   `json:"error"`
	Repos     []ghRepo `json:"repos"`
	Jobs      []ghJob  `json:"jobs"`
}

func ghEmpty() ghView { return ghView{Repos: []ghRepo{}, Jobs: []ghJob{}} }

func ghUnproven(err error) ghView {
	v := ghEmpty()
	v.Stale = true
	v.Error = ghReason(err).code
	return v
}

func ghReadRepos(ctx context.Context, db *sql.DB, allowed map[int64]string) (ghView, bool, error) {
	view := ghEmpty()
	all := true
	rows, err := db.QueryContext(ctx, "SELECT id,name,synced,problem FROM gh_repos ORDER BY name")
	if err != nil {
		return view, false, err
	}
	defer rows.Close()
	for rows.Next() {
		repo := ghRepo{Enabled: true}
		var synced int64
		var problem string
		if err := rows.Scan(&repo.ID, &repo.Name, &synced, &problem); err != nil {
			return view, false, err
		}
		if allowed != nil && allowed[repo.ID] != repo.Name {
			all = false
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
	return view, all, rows.Err()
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
	if err = s.ghCheck(ctx, &a); err != nil {
		return ghEmpty(), false, err
	}
	var v ghView
	var all bool
	err = s.fleet(ctx, workspaceID, func(db *sql.DB) error {
		if !s.ghCurrent(ctx, a) {
			return ghDenied
		}
		var e error
		v, all, e = ghReadRepos(ctx, db, a.allowed)
		if e == nil && limit >= 0 {
			e = ghReadJobs(ctx, db, &v, limit)
		}
		return e
	})
	if err != nil {
		return ghEmpty(), false, err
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
	if a.member == a.owner && limit > 0 {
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
		IDs []int64 `json:"ids"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.IDs == nil {
		fail(w, 400, "invalid_request")
		return
	}
	ctx := r.Context()
	a, err := s.ghLink(ctx, wid, uid)
	if err != nil || a.owner != uid {
		fail(w, 403, "installation_unavailable")
		return
	}
	if err = s.ghCheck(ctx, &a); err != nil {
		fail(w, 403, ghReason(err).code)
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
	err = s.fleet(ctx, wid, func(db *sql.DB) error {
		if !s.ghCurrent(ctx, a) || !s.fresh(r) {
			return ghDenied
		}
		if !ghChanged(s.DB.ExecContext(ctx, "UPDATE gh_links SET revision=? WHERE workspace=? AND revision=?", randomID(), wid, a.revision)) {
			return ghDenied
		}
		return ghReplace(ctx, db, selected)
	})
	if err != nil {
		fail(w, 409, "selection_changed")
		return
	}
	send(w, 200, struct{}{})
}

// Preserve history only for IDs and names retained by this replacement.
func ghReplace(ctx context.Context, db *sql.DB, selected map[int64]string) error {
	v, _, err := ghReadRepos(ctx, db, nil)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range v.Repos {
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
	if err := s.ghRevoke(r.Context(), wid, uid, ""); err != nil {
		fail(w, 503, "github_unavailable")
		return
	}
	send(w, 200, struct{}{})
}

// Empty generation means an explicit local disconnect. A provider response
// can only revoke the generation that was actually checked.
func (s *Server) ghRevoke(ctx context.Context, wid, uid, generation string) error {
	return s.fleet(ctx, wid, func(db *sql.DB) error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var owner string
		err = tx.QueryRowContext(ctx, `SELECT l.owner FROM gh_links l JOIN gh_grants g ON l.workspace=g.workspace
   WHERE l.workspace=? AND g.member=? AND (?='' OR generation=?)`, wid, uid, generation, generation).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) && generation != "" {
			return nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if owner == uid {
			if _, err = db.ExecContext(ctx, "DELETE FROM gh_repos"); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "DELETE FROM gh_links WHERE workspace=?", wid); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, "DELETE FROM gh_flows WHERE workspace=?", wid)
		} else {
			if _, err = tx.ExecContext(ctx, "DELETE FROM gh_grants WHERE workspace=? AND member=?", wid, uid); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, "DELETE FROM gh_flows WHERE workspace=? AND member=?", wid, uid)
		}
		if err != nil {
			return err
		}
		return tx.Commit()
	})
}
