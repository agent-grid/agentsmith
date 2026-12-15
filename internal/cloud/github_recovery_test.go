package cloud

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func watchedGitHub(t *testing.T) *ghFixture {
	t.Helper()
	f := newGHFixture(t)
	f.connect(f.owner, ghCallback, "connected")
	f.selectRepo()
	f.poll()
	return f
}

// A deferred foreign key fails at COMMIT, after every statement succeeded.
// Check both the pooled connection and a fresh one after restart.
func TestCloudGitHubControlRollback(t *testing.T) {
	for _, op := range []string{"replace", "disconnect", "denial", "prune"} {
		t.Run(op, func(t *testing.T) {
			f := watchedGitHub(t)
			version := f.selectionVersion(f.owner)
			event := "DELETE ON gh_links"
			if op == "replace" || op == "prune" {
				event = "UPDATE OF revision ON gh_links"
			}
			f.exec(`CREATE TABLE fail_commit(ref TEXT REFERENCES users(id) DEFERRABLE INITIALLY DEFERRED);
 CREATE TRIGGER fail_write AFTER ` + event + ` BEGIN INSERT INTO fail_commit VALUES('missing'); END`)
			switch op {
			case "replace":
				f.request(f.owner, "POST", "/repos", ghSelectionBody(version), 503)
			case "disconnect":
				f.request(f.owner, "DELETE", "", ghDisconnectBody(version), 503)
			case "denial":
				f.proofStatus = 403
				f.get(f.owner)
				f.proofStatus = 0
			case "prune":
				f.hideRepo = true
				_ = f.s.pollGitHub(t.Context())
				f.hideRepo = false
			}
			if v := f.get(f.owner); !v.Connected || v.SelectionVersion != version || len(v.Jobs) != 1 {
				t.Fatal("failed commit exposed uncommitted authority")
			}
			f.reopenGitHub()
			v := f.get(f.owner)
			if !v.Connected || v.SelectionVersion != version || len(v.Jobs) != 1 {
				t.Fatal("rollback lost history or changed authority")
			}
		})
	}
}

func (f *ghFixture) reopenGitHub() {
	f.t.Helper()
	if f.s.DB.Close() != nil {
		f.t.Fatal("cannot close control")
	}
	db, err := openControl(f.t.Context(), f.s.Config.DataDir)
	if err != nil {
		f.t.Fatal("cannot reopen control")
	}
	f.t.Cleanup(func() { _ = db.Close() })
	f.s.DB = db
}

func (f *ghFixture) fleetSQL(stmt string) {
	f.t.Helper()
	if err := f.s.fleet(f.t.Context(), f.wid, func(db *sql.DB) error {
		_, err := db.Exec(stmt)
		return err
	}); err != nil {
		f.t.Fatal("cannot prepare fleet")
	}
}

// Inspect the persisted state between restarts without invoking recovery.
func (f *ghFixture) checkGitHubState(links, changes, jobs int, repair string) {
	f.t.Helper()
	var l, c, j int
	if f.s.DB.QueryRow("SELECT (SELECT count(*) FROM gh_links),(SELECT count(*) FROM gh_changes)").Scan(&l, &c) != nil || l != links || c != changes {
		f.t.Fatal("unexpected control state")
	}
	db, err := f.s.openFleet(f.t.Context(), f.wid)
	if err != nil {
		f.t.Fatal("cannot inspect interrupted fleet")
	}
	defer db.Close()
	if db.QueryRow("SELECT count(*) FROM gh_jobs").Scan(&j) != nil || j != jobs {
		f.t.Fatal("unexpected persisted job count")
	}
	if repair != "" {
		if _, err := db.Exec(repair); err != nil {
			f.t.Fatal("cannot release fleet fault")
		}
	}
}

const ghBlockPurge = `CREATE TRIGGER block_purge AFTER DELETE ON gh_repos
 BEGIN SELECT RAISE(ABORT,'test'); END`

func TestCloudGitHubRestartBoundaries(t *testing.T) {
	for _, op := range []string{"replace", "disconnect", "denial", "prune"} {
		t.Run(op, func(t *testing.T) {
			f := watchedGitHub(t)
			ctx := t.Context()
			before, _, err := f.s.ghViewFor(ctx, f.owner, f.wid, 0)
			if err != nil || !f.s.ghViewCurrent(ctx, before) {
				t.Fatal("missing current proof")
			}
			version := f.selectionVersion(f.owner)
			f.fleetSQL(ghBlockPurge)
			links := 1
			switch op {
			case "replace":
				f.request(f.owner, "POST", "/repos", ghSelectionBody(version), 503)
			case "disconnect":
				links = 0
				f.request(f.owner, "DELETE", "", ghDisconnectBody(version), 503)
			case "denial":
				links = 0
				f.proofStatus = 403
				f.get(f.owner)
				f.proofStatus = 0
			case "prune":
				f.hideRepo = true
				if f.s.pollGitHub(ctx) == nil {
					t.Fatal("ignored fleet failure")
				}
				f.hideRepo = false
			}
			f.reopenGitHub()
			if f.s.reconcileDevices(ctx) == nil {
				t.Fatal("served despite pending purge")
			}
			f.checkGitHubState(links, 1, 1, "")
			if f.s.ghViewCurrent(ctx, before) {
				t.Fatal("stale export still authorized")
			}
			v := f.get(f.owner)
			if len(v.Jobs)+len(v.Repos) != 0 || v.SelectionVersion != "" || len(f.s.githubRepos(ctx, f.owner, f.wid)) != 0 {
				t.Fatal("interrupted purge exposed history")
			}
			if export, _, _ := f.s.ghViewFor(ctx, f.owner, f.wid, 0); len(export.Jobs)+len(export.Repos) != 0 {
				t.Fatal("export exposed history")
			}
			f.checkGitHubState(links, 1, 1, "DROP TRIGGER block_purge")
			// Fail after the fleet commit and before retiring the control row.
			f.exec(`CREATE TRIGGER block_retire BEFORE DELETE ON gh_changes BEGIN SELECT RAISE(ABORT,'test'); END`)
			f.reopenGitHub()
			if f.s.reconcileDevices(ctx) == nil {
				t.Fatal("ignored retirement failure")
			}
			f.checkGitHubState(links, 1, 0, "")
			f.exec("DROP TRIGGER block_retire")
			for range 2 {
				f.reopenGitHub()
				if f.s.reconcileDevices(ctx) != nil {
					t.Fatal("restart failed")
				}
				f.checkGitHubState(links, 0, 0, "")
				f.empty()
			}
			if links == 0 {
				f.connect(f.owner, ghCallback, "connected")
			}
			f.request(f.owner, "POST", "/repos", ghSelectionBody(version, 7), 409)
			f.selectRepo()
			// A failed prune retains the poll backoff on the new revision.
			f.now = f.now.Add(time.Minute)
			f.poll()
			f.reopenGitHub()
			if f.s.reconcileDevices(ctx) != nil || len(f.get(f.owner).Jobs) != 1 {
				t.Fatal("old cleanup touched new history")
			}
		})
	}
}

func TestCloudGitHubLegacyControl(t *testing.T) {
	f := watchedGitHub(t)
	f.exec("DROP TABLE gh_changes")
	f.reopenGitHub()
	f.checkGitHubState(1, 0, 1, "")
	f.request(f.owner, "DELETE", "", ghDisconnectBody(f.selectionVersion(f.owner)), 200)
	f.empty()
}

func TestCloudGitHubViewProof(t *testing.T) {
	f := watchedGitHub(t)
	ctx := t.Context()
	f.connect(f.viewer, "", "connected")
	read := func(member string) ghView {
		v, _, err := f.s.ghViewFor(ctx, member, f.wid, 0)
		if err != nil || len(v.Jobs) != 1 || !f.s.ghViewCurrent(ctx, v) {
			t.Fatal("cannot prove export")
		}
		return v
	}
	owner, viewer := read(f.owner), read(f.viewer)
	f.connect(f.viewer, "", "connected")
	if f.s.ghViewCurrent(ctx, viewer) || !f.s.ghViewCurrent(ctx, owner) {
		t.Fatal("viewer generation not isolated")
	}
	viewer = read(f.viewer)
	f.connect(f.owner, "", "connected")
	if f.s.ghViewCurrent(ctx, viewer) || f.s.ghViewCurrent(ctx, owner) {
		t.Fatal("old grants accepted")
	}
	owner = read(f.owner)
	f.exec("UPDATE gh_grants SET refreshing=1 WHERE member=?", f.owner)
	if f.s.ghViewCurrent(ctx, owner) {
		t.Fatal("refreshing grant accepted")
	}
}

func TestCloudGitHubExpiryAtCommit(t *testing.T) {
	for _, op := range []string{"replace", "disconnect"} {
		t.Run(op, func(t *testing.T) {
			f := watchedGitHub(t)
			ctx := t.Context()
			version := f.selectionVersion(f.owner)
			a, err := f.s.ghLink(ctx, f.wid, f.owner)
			if err != nil {
				t.Fatal("missing owner link")
			}
			var selected map[int64]string
			if op == "replace" {
				if err := f.s.ghCheck(ctx, &a); err != nil {
					t.Fatal("proof failed")
				}
				selected = map[int64]string{}
			}
			req := httptest.NewRequest("POST", f.s.Config.Origin, nil).WithContext(ctx)
			req.AddCookie(&http.Cookie{Name: authCookie, Value: f.owner})
			rec := httptest.NewRecorder()
			// The existing fleet needs no lazy creation. The first time check
			// authorizes staging, the next observes the exact freshness boundary.
			now := f.s.Now
			f.s.Now = func() time.Time {
				f.s.Now = func() time.Time { return f.now.Add(authFreshness) }
				return f.now
			}
			f.s.ghCommitEdit(rec, req, a, version, selected)
			f.s.Now = now
			if rec.Code != 403 {
				t.Fatal("expired edit committed")
			}
			f.checkGitHubState(1, 0, 1, "")
			if f.selectionVersion(f.owner) != version {
				t.Fatal("expired edit changed version")
			}
		})
	}
}

func TestCloudGitHubAmbiguousIntent(t *testing.T) {
	f := watchedGitHub(t)
	for _, raw := range []string{
		`{"Replace":{"1":"acme/web"},"Replace":{},"Remove":null}`,
		`{"Replace":{},"Remove":null,"unexpected":true}`,
		`{"replace":{},"Remove":null}`,
	} {
		f.exec("INSERT OR REPLACE INTO gh_changes VALUES(?,?)", f.wid, []byte(raw))
		for range 2 {
			f.reopenGitHub()
			if err := f.s.reconcileGitHub(t.Context()); err == nil {
				t.Fatal("ambiguous authority was applied")
			}
			f.checkGitHubState(1, 1, 1, "")
		}
	}
}
