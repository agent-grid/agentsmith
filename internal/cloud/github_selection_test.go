package cloud

import (
	"database/sql"
	"testing"
)

func TestCloudGitHubHiddenSelection(t *testing.T) {
	f := newGHFixture(t)
	f.connect(f.owner, ghCallback, "connected")
	// The provider currently offers only 7. An older watch is invisible to
	// the owner and cannot be unchecked in the displayed list.
	if err := f.s.fleet(t.Context(), f.wid, func(db *sql.DB) error {
		_, err := db.Exec(`INSERT INTO gh_repos(id,name) VALUES(8,'acme/other');
 INSERT INTO gh_runs VALUES(8,21,1,1,1);
 INSERT INTO gh_jobs VALUES(8,21,100,'queued','',1,0,0,0)`)
		return err
	}); err != nil {
		t.Fatal("cannot seed hidden watch")
	}
	f.selectRepo()
	f.checkHiddenWatch(true)
	f.request(f.owner, "POST", "/repos", ghSelectionBody(f.selectionVersion(f.owner)), 200)
	f.checkHiddenWatch(false)
	f.request(f.owner, "DELETE", "", ghDisconnectBody(f.selectionVersion(f.owner)), 200)
	f.empty()
}

func (f *ghFixture) checkHiddenWatch(enabled bool) {
	f.t.Helper()
	v := f.get(f.owner)
	if len(v.Repos) != 1 || v.Repos[0].ID != 7 || v.Repos[0].Enabled != enabled || len(v.Jobs) != 0 {
		f.t.Fatal("wrong visible selection")
	}
	if err := f.s.fleet(f.t.Context(), f.wid, func(db *sql.DB) error {
		var n int
		if db.QueryRow("SELECT count(*) FROM gh_jobs WHERE repo=8").Scan(&n) != nil || n != 1 {
			f.t.Fatal("save destroyed hidden history")
		}
		return nil
	}); err != nil {
		f.t.Fatal("cannot check hidden history")
	}
}
