package cloud

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func (f *ghFixture) selectionVersion(member string) string {
	f.t.Helper()
	w := f.request(member, "GET", "", "", 200)
	var view struct {
		Version string `json:"selection_version"`
	}
	if json.Unmarshal(w.Body.Bytes(), &view) != nil {
		f.t.Fatal("invalid selection response")
	}
	return view.Version
}

func ghDisconnectBody(version string) string {
	b, _ := json.Marshal(struct {
		Version string `json:"selection_version,omitempty"`
	}{version})
	return string(b)
}

func ghSelectionBody(version string, ids ...int64) string {
	if ids == nil {
		ids = []int64{}
	}
	b, _ := json.Marshal(struct {
		IDs     []int64 `json:"ids"`
		Version string  `json:"selection_version,omitempty"`
	}{ids, version})
	return string(b)
}

func TestCloudGitHubStaleEdits(t *testing.T) {
	for _, method := range []string{"POST", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			f := newGHFixture(t)
			f.connect(f.owner, ghCallback, "connected")
			before := f.selectionVersion(f.owner)
			f.selectRepo()
			f.poll()
			path, body := "", ghDisconnectBody(before)
			if method == "POST" {
				path, body = "/repos", ghSelectionBody(before)
			}
			w := f.request(f.owner, method, path, body, 409)
			if strings.TrimSpace(w.Body.String()) != `{"error":"selection_changed"}` || len(f.get(f.owner).Jobs) != 1 {
				t.Fatal("stale edit failed to preserve newer history")
			}
		})
	}
}

// Hold the fleet lock until the request has finished its initial authorization.
// Disconnect decodes the body after capturing the initial grant. Signal
// that boundary while the fleet lock still excludes the commit.
func (f *ghFixture) queuedDisconnect(member string, revoke func()) int {
	f.t.Helper()
	body := ghDisconnectBody(f.selectionVersion(member))
	ready := make(chan struct{})
	r := httptest.NewRequest("DELETE", f.s.Config.Origin+"/api/workspaces/"+f.wid+"/github", &deviceDelayedBody{
		Reader: strings.NewReader(body), beforeRead: func() { close(ready) },
	})
	r.AddCookie(&http.Cookie{Name: authCookie, Value: member})
	r.Header.Set("Origin", f.s.Config.Origin)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	lock := &f.s.locks[sha256.Sum256([]byte(f.wid))[0]]
	done := make(chan struct{})
	func() {
		lock.Lock()
		defer lock.Unlock()
		go func() {
			defer close(done)
			f.h.ServeHTTP(w, r)
		}()
		select {
		case <-ready:
			revoke()
		case <-done:
			f.t.Fatal("disconnect returned before authorization")
		}
	}()
	<-done
	return w.Code
}

func TestCloudGitHubQueuedDisconnect(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"revoked", 403},
		{"expired", 403},
		{"session-expired", 403},
		{"demoted", 403},
		{"rebound", 409},
		{"viewer", 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGHFixture(t)
			f.connect(f.owner, ghCallback, "connected")
			f.selectRepo()
			f.poll()
			member := f.owner
			if tc.name == "viewer" {
				member = f.viewer
				f.connect(member, "", "connected")
			}
			status := f.queuedDisconnect(member, func() {
				switch tc.name {
				case "revoked":
					f.exec("DELETE FROM sessions WHERE user_id=?", member)
				case "session-expired":
					f.exec("UPDATE sessions SET expires_at=?", f.now.Unix())
				case "expired":
					f.exec("UPDATE sessions SET authenticated_at=?", f.now.Add(-authFreshness).Unix())
				case "demoted":
					f.exec("UPDATE members SET role='viewer' WHERE user_id=?", member)
				case "rebound", "viewer":
					f.connect(member, "", "connected")
				}
			})
			if status != tc.status {
				t.Fatalf("queued disconnect returned %d, want %d", status, tc.status)
			}
			if tc.name == "demoted" {
				f.exec("UPDATE members SET role='owner' WHERE user_id=?", member)
			}
			v, _, err := f.s.ghViewFor(t.Context(), member, f.wid, 250)
			if err != nil || !v.Connected || len(v.Jobs) != 1 {
				t.Fatal("queued disconnect removed grant or history")
			}
		})
	}
}

func TestCloudGitHubSelectionScope(t *testing.T) {
	f := newGHFixture(t)
	f.connect(f.owner, ghCallback, "connected")
	f.selectRepo()
	version := f.selectionVersion(f.owner)
	f.poll()
	if version == "" || version != f.selectionVersion(f.owner) {
		t.Fatal("normal job ingestion changed the selection")
	}
	f.connect(f.viewer, "", "connected")
	if f.selectionVersion(f.viewer) != "" {
		t.Fatal("viewer received owner version")
	}
	export, err := f.s.githubExport(t.Context(), f.owner, f.wid)
	if err != nil || export.(ghView).SelectionVersion != "" {
		t.Fatal("export included edit version")
	}
	for _, invalid := range []string{"", version + "x"} {
		f.request(f.owner, "POST", "/repos", ghSelectionBody(invalid, 7), 409)
		f.request(f.owner, "DELETE", "", ghDisconnectBody(invalid), 409)
	}
	// The authorized options changed without a webhook or link revision.
	f.hideRepo = true
	f.request(f.owner, "POST", "/repos", ghSelectionBody(version, 7), 409)
	hidden := f.get(f.owner)
	if hidden.SelectionVersion == version || hidden.SelectionVersion == "" || len(hidden.Jobs)+len(hidden.Repos) != 0 {
		t.Fatal("owner snapshot did not reflect lost access")
	}
	// A concurrent poll prunes the hidden history during provider proof.
	// Neither the installation nor the displayed options change.
	f.onProof = func() {
		f.onProof = nil
		f.poll()
	}
	f.request(f.owner, "POST", "/repos", ghSelectionBody(hidden.SelectionVersion), 409)
	f.empty()
	f.request(f.owner, "DELETE", "", ghDisconnectBody(hidden.SelectionVersion), 409)
	if f.selectionVersion(f.owner) == hidden.SelectionVersion {
		t.Fatal("poll pruning did not invalidate confirmation")
	}
}

func TestCloudGitHubUnavailableDisconnect(t *testing.T) {
	f := newGHFixture(t)
	f.connect(f.owner, ghCallback, "connected")
	f.selectRepo()
	f.poll()
	f.connect(f.viewer, "", "connected")
	version := f.selectionVersion(f.owner)
	f.proofStatus = 502
	stale := f.get(f.owner)
	if stale.Connected || !stale.Stale || stale.Error != "github_unavailable" ||
		stale.SelectionVersion == "" || len(stale.Repos)+len(stale.Jobs) != 0 || f.selectionVersion(f.viewer) != "" {
		t.Fatal("outage did not isolate owner disconnect from private results")
	}
	before := f.calls
	f.request(f.owner, "POST", "/repos", ghSelectionBody(stale.SelectionVersion, 7), 409)
	f.request(f.owner, "POST", "/repos", ghSelectionBody(version+"x", 7), 409)
	if f.calls != before {
		t.Fatal("invalid confirmation triggered provider work")
	}
	f.proofStatus = 0
	f.request(f.owner, "POST", "/repos", ghSelectionBody(stale.SelectionVersion), 409)
	// A failed control write must leave the same confirmation retryable.
	f.exec(`CREATE TRIGGER stop_disconnect BEFORE DELETE ON gh_links BEGIN SELECT RAISE(ABORT,'test'); END`)
	f.request(f.owner, "DELETE", "", ghDisconnectBody(version), 503)
	f.exec("DROP TRIGGER stop_disconnect")
	if v := f.get(f.owner); len(v.Jobs) != 1 || v.SelectionVersion != version {
		t.Fatal("failed disconnect changed history or invalidated retry")
	}
	f.proofStatus = 502
	calls := f.calls
	f.request(f.owner, "DELETE", "", ghDisconnectBody(stale.SelectionVersion), 200)
	if f.calls != calls {
		t.Fatal("disconnect required remote proof")
	}
	f.empty()
	f.request(f.owner, "DELETE", "", ghDisconnectBody(version), 409)
}

func TestCloudGitHubSelectionDuringProof(t *testing.T) {
	f := newGHFixture(t)
	f.connect(f.owner, ghCallback, "connected")
	f.selectRepo()
	f.poll()
	prior, err := f.s.ghLink(t.Context(), f.wid, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	version := f.selectionVersion(f.owner)
	f.onProof = func() {
		f.onProof = nil
		f.connect(f.owner, "", "connected")
	}
	f.request(f.owner, "POST", "/repos", ghSelectionBody(version), 409)
	if err := f.s.ghRevoke(t.Context(), f.wid, f.owner, prior.ownerGrant.generation); err != nil {
		t.Fatal(err)
	}
	f.request(f.owner, "DELETE", "", ghDisconnectBody(version), 409)
	if v := f.get(f.owner); len(v.Jobs) != 1 || v.SelectionVersion == version {
		t.Fatal("old proof affected replacement grant")
	}
	f.onProof = func() {
		f.onProof = nil
		f.connect(f.owner, "", "connected")
	}
	if v := f.get(f.owner); v.SelectionVersion != "" || len(v.Jobs)+len(v.Repos) != 0 {
		t.Fatal("raced read returned a version for the wrong snapshot")
	}
	version = f.selectionVersion(f.owner)
	f.onProof = func() { f.exec("DELETE FROM sessions") }
	f.request(f.owner, "POST", "/repos", ghSelectionBody(version), 403)
}
