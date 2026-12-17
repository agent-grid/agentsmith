package cloud

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func exportFixture(t *testing.T) *ghFixture {
	t.Helper()
	f := newGHFixture(t)
	f.connect(f.owner, ghCallback, "connected")
	f.selectRepo()
	f.poll()
	return f
}

func exportDevice(t *testing.T, f *ghFixture, alias string) string {
	t.Helper()
	id := randomID()
	f.exec("INSERT INTO device_credentials VALUES(?,?,?)", id, f.wid, digest(secret()))
	if err := f.s.fleet(t.Context(), f.wid, func(db *sql.DB) error {
		now := f.now.Unix()
		if _, err := db.Exec(`INSERT INTO devices(id,alias,mode,os,arch,last_seen,discovery,runners)
 VALUES(?,?,'ci','linux','amd64',?,'known','[{"repo":"acme/web","id":123}]')`, id, alias, now); err != nil {
			return err
		}
		_, err := db.Exec("INSERT INTO device_samples(device_id,minute,at,cpu_pct) VALUES(?,?,?,21)", id, now/60, now)
		return err
	}); err != nil {
		t.Fatal("could not seed device history")
	}
	return id
}

func exportRemove(t *testing.T, f *ghFixture, path string) {
	t.Helper()
	r := httptest.NewRequest("DELETE", f.s.Config.Origin+"/api/workspaces/"+f.wid+path, nil)
	r.AddCookie(&http.Cookie{Name: authCookie, Value: f.owner})
	r.Header.Set("Origin", f.s.Config.Origin)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatal("revocation failed during verification")
	}
}

func TestExportDeviceWithdrawal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		problem string
	}{
		{"verified", 0, ""}, {"outage", 502, "github_unavailable"}, {"throttled", 429, "rate_limited"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := exportFixture(t)
			removed := exportDevice(t, f, "build-1")
			active := exportDevice(t, f, "build-2")
			restored := exportDevice(t, f, "build-3")
			f.exec("UPDATE device_credentials SET token_hash='disabled:'||device_id WHERE device_id=?", restored)
			f.proofStatus = tc.status
			// The fake provider cannot return until the real removal handler
			// has acquired the fleet lock and committed the revocation.
			f.onProof = func() {
				f.onProof = nil
				exportRemove(t, f, "/devices/"+removed)
				f.now = f.now.Add(time.Second)
			}
			h := f.export(f.owner, 200)
			if f.onProof != nil || len(h.Devices) != 2 || h.Devices[0].ID != active || h.Devices[1].ID != restored ||
				len(h.Devices[0].Samples) != 1 || len(h.Devices[1].Samples) != 1 || h.ExportedAt != f.now.Unix() {
				t.Fatal("export did not reflect post-verification history")
			}
			if tc.status == 0 {
				if !h.Connected || len(h.Jobs) != 1 || len(h.Repos) != 1 {
					t.Fatal("authorized history missing")
				}
			} else if h.Connected || !h.Stale || h.Problem != tc.problem {
				t.Fatal("unverified GitHub history was not marked unavailable")
			}
		})
	}
}

func TestExportDeviceAuthority(t *testing.T) {
	f := exportFixture(t)
	id := exportDevice(t, f, "build-1")
	f.onProof = func() {
		f.onProof = nil
		// A leftover fleet row alone cannot authorize its history.
		f.exec("DELETE FROM device_credentials WHERE device_id=?", id)
	}
	if h := f.export(f.owner, 200); f.onProof != nil || len(h.Devices) != 0 || len(h.Jobs) != 1 {
		t.Fatal("ungranted device included or authorized jobs lost")
	}
	f.onProof = func() {
		f.onProof = nil
		f.exec("ALTER TABLE device_credentials RENAME TO unavailable")
	}
	f.export(f.owner, 503)
}

func TestExportProofChanged(t *testing.T) {
	for _, tc := range []struct {
		name, change string
	}{
		{"revision", "UPDATE gh_links SET revision='changed'"},
		{"grant", "UPDATE gh_grants SET generation='changed'"},
		{"account", "UPDATE gh_links SET account=account+1"},
		{"refreshing", "UPDATE gh_grants SET refreshing=1"},
		{"spent", "UPDATE gh_grants SET credentials=X''"},
		{"disconnected", "DELETE FROM gh_links"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := exportFixture(t)
			id := exportDevice(t, f, "build-1")
			changed := false
			f.onProof = func() {
				f.onProof = nil
				// Successful proof pages do not read the clock. At the next
				// local time check the provider has returned its old decision.
				clock := f.s.Now
				f.s.Now = func() time.Time {
					f.s.Now = clock
					ctx, cancel := context.WithTimeout(t.Context(), time.Second)
					defer cancel()
					if _, err := f.s.DB.ExecContext(ctx, tc.change); err != nil {
						t.Fatal("could not change authority after proof")
					}
					changed = true
					return clock()
				}
			}
			h := f.export(f.owner, 200)
			if !changed || h.Connected || !h.Stale || h.Problem == "" ||
				len(h.Devices) != 1 || h.Devices[0].ID != id {
				t.Fatal("superseded proof exposed GitHub data or lost fleet history")
			}
		})
	}
}

func TestExportOwnerChanged(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*ghFixture)
	}{
		{"viewer", func(f *ghFixture) {
			f.exec("UPDATE members SET role='viewer' WHERE user_id=?", f.owner)
		}},
		{"removed", func(f *ghFixture) {
			f.exec("DELETE FROM members WHERE user_id=?", f.owner)
		}},
		{"account", func(f *ghFixture) {
			f.exec("UPDATE sessions SET user_id=? WHERE user_id=?", f.viewer, f.owner)
		}},
		{"replaced", func(f *ghFixture) {
			f.exec("UPDATE sessions SET id=? WHERE user_id=?", randomID(), f.owner)
		}},
		{"revoked", func(f *ghFixture) {
			f.exec("DELETE FROM sessions WHERE user_id=?", f.owner)
		}},
		{"stale", func(f *ghFixture) {
			f.now = f.now.Add(authFreshness)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := exportFixture(t)
			exportDevice(t, f, "build-1")
			f.onProof = func() {
				f.onProof = nil
				tc.change(f)
			}
			r := httptest.NewRequest("GET", f.s.Config.Origin+"/api/workspaces/"+f.wid+"/export", nil)
			r.AddCookie(&http.Cookie{Name: authCookie, Value: f.owner})
			r.Header.Set("X-Cloud-Account", f.owner)
			w := httptest.NewRecorder()
			f.h.ServeHTTP(w, r)
			if f.onProof != nil || w.Code != 403 || w.Header().Get("Content-Disposition") != "" ||
				strings.TrimSpace(w.Body.String()) != `{"error":"access_denied"}` {
				t.Fatal("changed owner authority did not deny the entire download")
			}
		})
	}
}

type exportWriter struct {
	*httptest.ResponseRecorder
	check func()
}

func (w exportWriter) WriteHeader(status int) {
	w.check()
	w.ResponseRecorder.WriteHeader(status)
}

func (w exportWriter) Write(body []byte) (int, error) {
	w.check()
	return w.ResponseRecorder.Write(body)
}

func TestExportViewerRemoval(t *testing.T) {
	f := exportFixture(t)
	f.connect(f.viewer, "", "connected")
	f.export(f.viewer, 403)
	f.onProof = func() {
		f.onProof = nil
		exportRemove(t, f, "/members/"+f.viewer)
	}
	r := httptest.NewRequest("GET", f.s.Config.Origin+"/api/workspaces/"+f.wid+"/export", nil)
	r.AddCookie(&http.Cookie{Name: authCookie, Value: f.owner})
	w := exportWriter{httptest.NewRecorder(), func() {
		lock := &f.s.locks[sha256.Sum256([]byte(f.wid))[0]]
		if !lock.TryLock() {
			t.Fatal("response holds fleet lock")
		}
		lock.Unlock()
		if f.s.DB.Stats().InUse != 0 {
			t.Fatal("response holds control connection")
		}
	}}
	f.h.ServeHTTP(w, r)
	var h historyExport
	if f.onProof != nil || w.Code != 200 || !decodeHistory(w.Body.Bytes(), &h) ||
		!h.Connected || len(h.Jobs) != 1 || len(h.Repos) != 1 {
		t.Fatal("viewer removal interrupted the owner's export")
	}
	f.export(f.viewer, 403)
}
