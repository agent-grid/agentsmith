package cloud

import (
	"database/sql"
	"errors"
	"net/http"
	"testing"
)

func TestCloudGitHubPollPressure(t *testing.T) {
	for _, tc := range []struct {
		name, path, page string
		spent            int
		transfer         bool
	}{
		{"proof", "/user/installations", "1", 0, false},
		{"runs", "/repos/acme/web/actions/runs", "1", 2, true},
		{"first jobs", "/repos/acme/web/actions/runs/20/jobs", "1", 3, false},
		{"last jobs", "/repos/acme/web/actions/runs/20/jobs", "2", 4, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGHFixture(t)
			f.connect(f.owner, ghCallback, "connected")
			s, ctx := f.s, t.Context()
			if tc.transfer {
				s.Config.TXBudgetBytes = 60000000
			}
			armed, paused, late := false, false, 0
			s.Client.Transport = authTransport(func(r *http.Request) *http.Response {
				if paused {
					late++
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}
				}
				page := r.URL.Query().Get("page")
				if r.URL.Path == "/user/installations/42/repositories" && page == "2" {
					return authReply(`{"repositories":[
						{"id":7,"full_name":"acme/web","owner":{"id":11},"permissions":{"pull":true}},
						{"id":8,"full_name":"acme/app","owner":{"id":11},"permissions":{"pull":true}}]}`)
				}
				resp, err := f.RoundTrip(r)
				if err != nil {
					t.Fatal("fixture request failed")
				}
				if armed && r.URL.Path == tc.path && page == tc.page {
					paused = true
					if tc.transfer {
						s.accountTX(f.now, s.Config.TXBudgetBytes)
					} else {
						s.pressure.storageFull.Store(true)
					}
				}
				return resp
			})
			f.request(f.owner, "POST", "/repos", ghSelectionBody(f.selectionVersion(f.owner), 7, 8), 200)
			armed = true
			err := s.pollInstallation(ctx, f.wid, f.owner)
			if !paused || late != 0 {
				t.Errorf("pressure reached %t, requests after pressure %d", paused, late)
			}
			if !errors.Is(err, errCloudFull) {
				t.Error("poll did not report a capacity pause")
			}
			var spent, failures, retry int
			if s.DB.QueryRow(`SELECT (SELECT COALESCE(sum(spent),0) FROM gh_budget),failures,retry FROM gh_links`).Scan(&spent, &failures, &retry) != nil ||
				spent != tc.spent || failures != 0 || retry != 0 {
				t.Errorf("unexpected poll budget or backoff, spent %d, want %d", spent, tc.spent)
			}
			if err := s.fleet(ctx, f.wid, func(db *sql.DB) error {
				var changed int
				if err := db.QueryRow(`SELECT (SELECT count(*) FROM gh_runs) + count(*) FROM gh_repos
					WHERE attempted<>0 OR synced<>0 OR problem<>''`).Scan(&changed); err != nil {
					return err
				}
				if changed != 0 {
					t.Error("paused poll persisted data or advanced repository status")
				}
				return nil
			}); err != nil {
				t.Fatal("cannot inspect fleet")
			}
			s.pressure.storageFull.Store(false)
			s.Config.TXBudgetBytes = 0
			s.Client.Transport = f
			f.poll()
			if v := f.get(f.owner); v.Stale || len(v.Jobs) != 1 || len(v.Repos) != 1 {
				t.Fatal("poll did not resume with current repository selection")
			}
		})
	}
}

func TestCloudGitHubPressureWrites(t *testing.T) {
	f := newGHFixture(t)
	f.connect(f.owner, ghCallback, "connected")
	f.selectRepo()
	f.poll()
	s, ctx := f.s, t.Context()
	a, err := s.ghLink(ctx, f.wid, f.owner)
	if err != nil {
		t.Fatal("missing installation")
	}
	p := ghPoll{s: s, a: a, repo: ghRepo{ID: 7}}
	// Raise pressure after staging a change, before the commit boundary.
	err = s.ghPollWrite(ctx, s.DB, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE gh_links SET failures=1")
		s.pressure.storageFull.Store(true)
		return err
	})
	var failures int
	if !errors.Is(err, errCloudFull) || s.DB.QueryRow("SELECT failures FROM gh_links").Scan(&failures) != nil || failures != 0 {
		t.Fatal("in-flight write did not roll back")
	}
	if err := (&ghBudget{workspace: f.wid}).spend(ctx, s); !errors.Is(err, errCloudFull) {
		t.Error("charged a paused poll")
	}
	if err := p.store(ctx, ghRun{ID: 20}, []ghWork{}, false); !errors.Is(err, errCloudFull) {
		t.Error("replaced a run under pressure")
	}
	if len(f.get(f.owner).Jobs) != 1 {
		t.Error("lost prior jobs during pause")
	}
	if err := p.store(ctx, ghRun{ID: 20}, nil, false); err != nil || len(f.get(f.owner).Jobs) != 0 {
		t.Fatal("missing run cleanup blocked")
	}
	f.request(f.owner, "DELETE", "", ghDisconnectBody(f.selectionVersion(f.owner)), 200)
	f.empty()
}

func TestCloudGitHubPressureRevocation(t *testing.T) {
	f := newGHFixture(t)
	f.connect(f.owner, ghCallback, "connected")
	f.selectRepo()
	f.poll()
	f.onProof = func() { f.s.pressure.storageFull.Store(true) }
	f.proofStatus = http.StatusForbidden
	if err := f.s.pollInstallation(t.Context(), f.wid, f.owner); !errors.Is(err, ghDenied) {
		t.Fatal("lost provider denial during pause")
	}
	f.empty()
	if _, err := f.s.ghLink(t.Context(), f.wid, f.owner); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("denied installation still linked")
	}
}
