package cloud

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"testing"
)

var ghWithdrawals = []struct {
	event, body string
	links       int
}{
	{"installation_repositories", `{"action":"removed","installation":{"id":42},"repositories_removed":[{"id":7}]}`, 1},
	{"installation", `{"action":"deleted","installation":{"id":42}}`, 0},
	{"github_app_authorization", `{"action":"revoked","sender":{"id":11}}`, 0},
}

func TestCloudGitHubReceiptRollback(t *testing.T) {
	for _, tc := range ghWithdrawals {
		t.Run(tc.event, func(t *testing.T) {
			f := watchedGitHub(t)
			prior := f.selectionVersion(f.owner)
			f.exec(`CREATE TRIGGER fail_receipt BEFORE INSERT ON gh_deliveries BEGIN SELECT RAISE(ABORT,'test'); END`)
			f.hookStatus(tc.event, "withdraw", tc.body, 503)
			f.reopenGitHub()
			if v := f.get(f.owner); v.SelectionVersion != prior || len(v.Jobs) != 1 {
				t.Fatal("failed receipt changed history or grant")
			}
			f.exec("DROP TRIGGER fail_receipt")
			f.hook(tc.event, "withdraw", tc.body, false)
			f.empty()
		})
	}
}

func TestCloudGitHubWebhookRestart(t *testing.T) {
	for _, tc := range ghWithdrawals {
		t.Run(tc.event, func(t *testing.T) {
			f := watchedGitHub(t)
			f.fleetSQL(ghBlockPurge)
			f.hookStatus(tc.event, "withdraw", tc.body, 503)
			f.reopenGitHub()
			var n int
			if f.s.DB.QueryRow("SELECT count(*) FROM gh_deliveries").Scan(&n) != nil || n != 1 {
				t.Fatal("lost committed receipt")
			}
			f.checkGitHubState(tc.links, 1, 1, "")
			if v := f.get(f.owner); len(v.Jobs)+len(v.Repos) != 0 {
				t.Fatal("revoked history visible")
			}
			f.checkGitHubState(tc.links, 1, 1, "DROP TRIGGER block_purge")
			for range 2 {
				f.reopenGitHub()
				if f.s.reconcileDevices(t.Context()) != nil {
					t.Fatal("webhook restart failed")
				}
				f.checkGitHubState(tc.links, 0, 0, "")
			}
			if tc.links == 0 {
				f.connect(f.owner, ghCallback, "connected")
			}
			f.selectRepo()
			f.poll()
			f.hook(tc.event, "retry", tc.body, false)
			if len(f.get(f.owner).Jobs) != 1 {
				t.Fatal("redelivery purged replacement history")
			}
		})
	}
}

func TestCloudGitHubOverlappingRemovals(t *testing.T) {
	for _, first := range []string{"replace", "remove"} {
		t.Run(first, func(t *testing.T) {
			f := watchedGitHub(t)
			if first == "replace" {
				f.s.Client.Transport = authTransport(func(r *http.Request) *http.Response {
					if r.URL.Path == "/user/installations/42/repositories" && r.URL.Query().Get("page") == "2" {
						return authReply(`{"repositories":[
 {"id":7,"full_name":"acme/web","owner":{"id":11},"permissions":{"pull":true}},
 {"id":8,"full_name":"acme/app","owner":{"id":11},"permissions":{"pull":true}}]}`)
					}
					resp, err := f.RoundTrip(r)
					if err != nil {
						t.Fatal("fixture failed")
					}
					return resp
				})
				f.fleetSQL(`CREATE TRIGGER blocked AFTER INSERT ON gh_repos BEGIN SELECT RAISE(ABORT,'test'); END`)
				f.request(f.owner, "POST", "/repos", ghSelectionBody(f.selectionVersion(f.owner), 7, 8), 503)
			} else {
				f.fleetSQL(`INSERT INTO gh_repos(id,name) VALUES(8,'acme/app'),(9,'acme/other');
 CREATE TRIGGER blocked AFTER DELETE ON gh_repos BEGIN SELECT RAISE(ABORT,'test'); END`)
				f.hookStatus("installation_repositories", "first", `{"action":"removed","installation":{"id":42},"repositories_removed":[{"id":9}]}`, 503)
			}
			f.reopenGitHub()
			f.hookStatus("installation_repositories", "second", ghWithdrawals[0].body, 503)
			f.checkGitHubState(1, 1, 1, "DROP TRIGGER blocked")
			for range 2 {
				f.reopenGitHub()
				if f.s.reconcileDevices(t.Context()) != nil {
					t.Fatal("failed overlapping recovery")
				}
				f.checkGitHubState(1, 0, 0, "")
				if f.s.fleet(t.Context(), f.wid, func(db *sql.DB) error {
					var count, id int
					if db.QueryRow("SELECT count(*),min(id) FROM gh_repos").Scan(&count, &id) != nil || count != 1 || id != 8 {
						t.Fatal("wrong remaining watch")
					}
					return nil
				}) != nil {
					t.Fatal("could not read repaired watches")
				}
			}
		})
	}
}

func TestCloudGitHubSubjectWithdrawal(t *testing.T) {
	f := watchedGitHub(t)
	first := f.wid
	f.fleetSQL(ghBlockPurge)
	f.wid = randomID()
	f.workspace()
	f.exec(`INSERT INTO gh_links(workspace,owner,installation,account,kind,revision) VALUES(?,?,43,11,'User',?)`, f.wid, f.owner, randomID())
	f.exec(`INSERT INTO gh_grants(workspace,member,subject,generation,credentials) VALUES(?,?,11,?,X'')`, f.wid, f.owner, randomID())
	lazy := fleetDBPath(f.s.Config.DataDir, f.wid)
	f.wid = first
	tc := ghWithdrawals[2]
	f.hookStatus(tc.event, "both", tc.body, 503)
	f.reopenGitHub()
	f.checkGitHubState(0, 1, 1, "DROP TRIGGER block_purge")
	if f.s.reconcileDevices(t.Context()) != nil {
		t.Fatal("cannot finalize subject withdrawal")
	}
	f.checkGitHubState(0, 0, 0, "")
	if _, err := os.Stat(lazy); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("withdrawal materialized an unused fleet")
	}
}

func TestCloudGitHubQueuedDenial(t *testing.T) {
	f := watchedGitHub(t)
	ctx := t.Context()
	// Pause a real proof at the last provider response. Keep the workspace
	// locked until a new generation has been bound through the normal flow.
	denied := make(chan struct{})
	result := make(chan error, 1)
	lock := &f.s.locks[sha256.Sum256([]byte(f.wid))[0]]
	f.s.Client.Transport = authTransport(func(r *http.Request) *http.Response {
		close(denied)
		return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody}
	})
	func() {
		lock.Lock()
		defer lock.Unlock()
		go func() {
			_, _, err := f.s.ghViewFor(ctx, f.owner, f.wid, 0)
			result <- err
		}()
		select {
		case <-denied:
		case <-result:
			t.Fatal("no denial received")
		}
		f.s.Client.Transport = f
		f.connect(f.owner, "", "connected")
	}()
	if !errors.Is(<-result, ghDenied) {
		t.Fatal("prior generation did not receive denial")
	}
	if v := f.get(f.owner); len(v.Jobs) != 1 {
		t.Fatal("stale denial destroyed replacement grant")
	}
}

func TestCloudGitHubLazyRestart(t *testing.T) {
	f := newGHFixture(t)
	f.connect(f.owner, ghCallback, "connected")
	// No selection, device or dashboard read has materialized this fleet.
	f.exec(`CREATE TRIGGER block_retire BEFORE DELETE ON gh_changes BEGIN SELECT RAISE(ABORT,'test'); END`)
	tc := ghWithdrawals[1]
	f.hookStatus(tc.event, "unused", tc.body, 503)
	f.checkGitHubState(0, 1, 0, "")
	f.exec("DROP TRIGGER block_retire")
	for range 2 {
		f.reopenGitHub()
		if f.s.reconcileDevices(t.Context()) != nil {
			t.Fatal("device recovery failed")
		}
		if f.s.reconcileGitHub(t.Context()) != nil {
			t.Fatal("pending withdrawal recovery failed")
		}
		f.checkGitHubState(0, 0, 0, "")
		if _, err := os.Stat(fleetDBPath(f.s.Config.DataDir, f.wid)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("restart created unused fleet")
		}
	}
}
