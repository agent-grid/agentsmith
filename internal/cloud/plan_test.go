package cloud

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

func readAccountPlan(t *testing.T, f *deviceFixture, cookie string, refresh bool) accountPlan {
	t.Helper()
	method, path := "GET", "/api/plan"
	if refresh {
		method, path = "POST", "/api/plan/refresh"
	}
	w := f.request(method, path, cookie, struct{}{})
	var p accountPlan
	f.check(w, 200, &p)
	var obj map[string]json.RawMessage
	if json.Unmarshal(w.Body.Bytes(), &obj) != nil || len(obj) != 5 || p.UpgradeURL != f.s.upgradeURL() {
		t.Fatal("unexpected plan response")
	}
	for _, k := range []string{"plan", "used", "limit", "verified", "upgrade_url"} {
		if obj[k] == nil {
			t.Fatal("missing plan field")
		}
	}
	return p
}

func expectDeviceLimit(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != 409 || strings.TrimSpace(w.Body.String()) != `{"error":"device_limit"}` {
		t.Fatalf("expected device_limit, status %d", w.Code)
	}
}

func extraWorkspace(f *deviceFixture) string {
	wid := randomID()
	f.exec("INSERT INTO workspaces(id,name,created_at) VALUES(?,?,?)", wid, "Example", f.now.Unix())
	f.exec("INSERT INTO members(workspace_id,user_id,role) VALUES(?,?,'owner')", wid, f.uid)
	return wid
}

func TestPlanAdmissionBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
	}{{"free", 3}, {"pro", 25}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeviceFixture(t)
			var forced int
			f.s.planResolver = func(ctx context.Context, uid string, force bool) (bool, bool, bool) {
				if uid != f.uid {
					t.Fatal("wrong account")
				}
				if force {
					forced++
				}
				return tc.name == "pro", true, false
			}
			original, other := f.wid, extraWorkspace(f)
			proof, pending := f.approved("ci")
			first := f.pair("personal")
			f.wid = other
			for i := 1; i < tc.limit; i++ {
				f.pair("ci")
			}
			if forced != 1+2*tc.limit {
				t.Fatal("admissions did not refresh twice")
			}
			p := readAccountPlan(t, f, f.cookie, false)
			if p.Used != tc.limit || p.Limit != tc.limit || p.Plan != tc.name || !p.Verified {
				t.Fatal("incorrect account-wide count or limit")
			}
			_, next := f.start("personal")
			expectDeviceLimit(t, f.request("POST", f.ws("/pair/approve"), f.cookie, deviceApproveBody(next)))
			expectDeviceLimit(t, f.request("POST", deviceConfirmPath, proof, pending))
			if forced != 3+2*tc.limit {
				t.Fatal("limit checks did not force refresh")
			}
			f.wid = original
			f.check(f.request("DELETE", f.ws("/devices/"+first.DeviceID), f.cookie, nil), 200, nil)
			f.post(deviceConfirmPath, proof, pending, 401, nil)
			if readAccountPlan(t, f, f.cookie, false).Used != tc.limit-1 {
				t.Fatal("revocation did not release capacity")
			}
			f.wid = other
			f.pair("personal")
			if readAccountPlan(t, f, f.cookie, true).Used != tc.limit {
				t.Fatal("released slot unavailable")
			}
		})
	}
}

func TestPlanConcurrentLastSlot(t *testing.T) {
	f := newDeviceFixture(t)
	f.s.planResolver = func(context.Context, string, bool) (bool, bool, bool) { return false, true, false }
	f.pair("personal")
	f.pair("ci")
	first := f.wid
	p1, c1 := f.approved("ci")
	f.wid = extraWorkspace(f)
	p2, c2 := f.approved("personal")
	// Both confirmations finish their external lookup before either gets to
	// count. Neither may hold the control connection while waiting here.
	var entered atomic.Int32
	ready := make(chan struct{})
	f.s.planResolver = func(ctx context.Context, uid string, force bool) (bool, bool, bool) {
		if uid != f.uid || !force {
			t.Error("confirmation did not refresh the owner")
		}
		if entered.Add(1) == 2 {
			close(ready)
		}
		select {
		case <-ready:
		case <-time.After(2 * time.Second):
			t.Error("confirmation blocked a parallel lookup")
		}
		return false, true, false
	}
	results := make(chan *httptest.ResponseRecorder, 2)
	go func() { results <- f.request("POST", deviceConfirmPath, p1, c1) }()
	go func() { results <- f.request("POST", deviceConfirmPath, p2, c2) }()
	a, b := <-results, <-results
	if a.Code != 200 {
		a, b = b, a
	}
	f.check(a, 200, nil)
	expectDeviceLimit(t, b)
	f.post(deviceConfirmPath, p1, c1, 401, nil)
	f.post(deviceConfirmPath, p2, c2, 401, nil)
	if entered.Load() != 2 {
		t.Fatal("ticket replay reached resolver")
	}
	var total int
	for _, wid := range []string{first, f.wid} {
		if err := f.s.fleet(t.Context(), wid, func(db *sql.DB) error {
			var n int
			if err := db.QueryRow("SELECT count(*) FROM devices").Scan(&n); err != nil {
				return err
			}
			total += n
			return nil
		}); err != nil {
			t.Fatal("fleet count failed")
		}
	}
	if total != 3 {
		t.Fatal("wrong number of enrolled devices")
	}
}

func TestPlanDowngradeAndRestore(t *testing.T) {
	f := newDeviceFixture(t)
	pro, verified := true, true
	f.s.planResolver = func(context.Context, string, bool) (bool, bool, bool) { return pro, verified, false }
	first := f.pair("personal")
	for range 3 {
		f.pair("ci")
	}
	proof, pending := f.approved("personal")
	outageProof, outagePending := f.approved("personal")
	pro = false
	expectDeviceLimit(t, f.request("POST", deviceConfirmPath, proof, pending))
	if p := readAccountPlan(t, f, f.cookie, true); p.Plan != "free" || p.Limit != 3 || p.Used != 4 || !p.Verified {
		t.Fatal("downgrade lost devices")
	}
	f.post(deviceBeatPath, first.Token, api.ReportHeartbeat{SentAt: f.now.Unix(), Discovery: "unknown"}, 200, nil)
	pro, verified = true, false
	expectDeviceLimit(t, f.request("POST", deviceConfirmPath, outageProof, outagePending))
	if p := readAccountPlan(t, f, f.cookie, false); p.Plan != "free" || p.Limit != 3 || p.Verified {
		t.Fatal("used stale Pro")
	}
	// A transient lookup failure cannot revoke a reporting credential.
	f.now = f.now.Add(time.Minute)
	f.post(deviceBeatPath, first.Token, api.ReportHeartbeat{SentAt: f.now.Unix(), Discovery: "unknown"}, 200, nil)
	var history struct {
		Device  deviceView
		Samples []deviceSample
	}
	f.check(f.request("GET", f.ws("/devices/"+first.DeviceID), f.cookie, nil), 200, &history)
	if history.Device.LastSeen != f.now.Unix() || len(history.Samples) != 2 {
		t.Fatal("lookup error interrupted existing reports")
	}
	_, next := f.start("personal")
	expectDeviceLimit(t, f.request("POST", f.ws("/pair/approve"), f.cookie, deviceApproveBody(next)))
	f.exec("UPDATE device_credentials SET token_hash='disabled:' || device_id")
	if readAccountPlan(t, f, f.cookie, false).Used != 0 {
		t.Fatal("disabled restore credentials charged")
	}
	f.post(deviceBeatPath, first.Token, api.ReportHeartbeat{SentAt: f.now.Unix(), Discovery: "unknown"}, 401, nil)
	f.pair("ci")
	deletePlanWorkspace(t, f)
	if readAccountPlan(t, f, f.cookie, false).Used != 0 {
		t.Fatal("deleted workspace charged")
	}
}

func TestPlanInvalidAccount(t *testing.T) {
	for _, step := range []string{"status", "approval", "confirmation"} {
		t.Run(step, func(t *testing.T) {
			f := newDeviceFixture(t)
			f.s.planResolver = func(context.Context, string, bool) (bool, bool, bool) { return true, true, false }
			proof, confirm := f.approved("personal")
			_, start := f.start("personal")
			f.s.planResolver = func(ctx context.Context, uid string, force bool) (bool, bool, bool) {
				if uid != f.uid || force != (step != "status") {
					t.Fatal("unexpected resolver call")
				}
				// A definitive provider not_found revokes local sessions.
				f.exec("DELETE FROM sessions WHERE user_id=?", uid)
				return false, false, true
			}
			switch step {
			case "status":
				f.check(f.request("GET", "/api/plan", f.cookie, nil), 403, nil)
			case "approval":
				f.post(f.ws("/pair/approve"), f.cookie, deviceApproveBody(start), 403, nil)
			case "confirmation":
				f.post(deviceConfirmPath, proof, confirm, 403, nil)
			}
			f.check(f.request("GET", "/api/plan", f.cookie, nil), 401, nil)
			f.post(deviceConfirmPath, proof, confirm, 410, nil)
			var count int
			if err := f.s.DB.QueryRow("SELECT count(*) FROM device_credentials").Scan(&count); err != nil || count != 0 {
				t.Fatal("invalid account activated a device")
			}
		})
	}
}

func TestPlanRecheckAfterLookup(t *testing.T) {
	for _, stage := range []string{"approval", "confirmation"} {
		for _, change := range []string{"session", "owner", "workspace"} {
			t.Run(stage+"-"+change, func(t *testing.T) {
				f := newDeviceFixture(t)
				_, other, _ := f.owner()
				f.s.planResolver = func(context.Context, string, bool) (bool, bool, bool) { return true, true, false }
				proof, confirm := f.approved("ci")
				_, start := f.start("ci")
				f.s.planResolver = func(ctx context.Context, uid string, force bool) (bool, bool, bool) {
					if uid != f.uid || !force {
						t.Fatal("approval used a stale grant")
					}
					switch change {
					case "session":
						f.exec("DELETE FROM sessions WHERE user_id=?", uid)
					case "owner":
						f.exec("UPDATE members SET user_id=? WHERE workspace_id=? AND role='owner'", other, f.wid)
					case "workspace":
						deletePlanWorkspace(t, f)
					}
					return true, true, false
				}
				if stage == "approval" {
					want := 404
					if change == "session" {
						want = 401
					}
					f.post(f.ws("/pair/approve"), f.cookie, deviceApproveBody(start), want, nil)
				} else {
					want := 410
					if change == "workspace" {
						want = 404
					}
					f.post(deviceConfirmPath, proof, confirm, want, nil)
				}
				var n int
				if err := f.s.DB.QueryRow("SELECT count(*) FROM device_credentials").Scan(&n); err != nil || n != 0 {
					t.Fatal("lost grant created a credential")
				}
			})
		}
	}
}

func TestPlanFailedActivationDoesNotCharge(t *testing.T) {
	f := newDeviceFixture(t)
	f.s.planResolver = func(context.Context, string, bool) (bool, bool, bool) { return false, true, false }
	proof, confirm := f.approved("personal")
	if err := f.s.fleet(t.Context(), f.wid, func(db *sql.DB) error {
		_, err := db.Exec(`CREATE TRIGGER interrupt BEFORE INSERT ON devices
 BEGIN SELECT RAISE(ABORT,'activation interrupted'); END`)
		return err
	}); err != nil {
		t.Fatal("could not simulate activation failure")
	}
	f.post(deviceConfirmPath, proof, confirm, 500, nil)
	f.post(deviceConfirmPath, proof, confirm, 401, nil)
	if p := readAccountPlan(t, f, f.cookie, false); p.Used != 0 {
		t.Fatal("failed activation consumed capacity")
	}
}

func TestPlanFailedControlCommitRemovesFleetRow(t *testing.T) {
	f := newDeviceFixture(t)
	f.s.planResolver = func(context.Context, string, bool) (bool, bool, bool) { return false, true, false }
	proof, confirm := f.approved("personal")
	// Defer the constraint check until commit, after the fleet insert.
	f.exec(`CREATE TABLE deferred_failure (
		unknown TEXT REFERENCES users(id) DEFERRABLE INITIALLY DEFERRED
	);
	CREATE TRIGGER interrupt AFTER INSERT ON device_credentials BEGIN
		INSERT INTO deferred_failure VALUES('absent');
	END`)
	f.post(deviceConfirmPath, proof, confirm, 500, nil)
	if err := f.s.fleet(t.Context(), f.wid, func(db *sql.DB) error {
		var count int
		err := db.QueryRow("SELECT count(*) FROM devices").Scan(&count)
		if count != 0 {
			t.Error("failed control commit left a visible device")
		}
		return err
	}); err != nil {
		t.Fatal("could not verify activation rollback")
	}
	if readAccountPlan(t, f, f.cookie, false).Used != 0 {
		t.Fatal("failed control commit charged a device")
	}
}

func TestPlanAccountIsolation(t *testing.T) {
	f := newDeviceFixture(t)
	_, viewer, cookie := f.owner()
	f.exec("INSERT INTO members(workspace_id,user_id,role) VALUES(?,?,'viewer')", f.wid, viewer)
	var calls int
	var lastUser string
	var forced bool
	f.s.planResolver = func(ctx context.Context, uid string, force bool) (bool, bool, bool) {
		calls++
		lastUser, forced = uid, force
		return uid == f.uid, true, false
	}
	f.check(f.request("GET", "/api/plan", "", nil), 401, nil)
	f.check(f.request("POST", "/api/plan/refresh", "", struct{}{}), 401, nil)
	f.check(f.request("POST", "/api/plan/refresh", cookie, map[string]string{"user_id": f.uid}), 400, nil)
	_, next := f.start("ci")
	f.post(f.ws("/pair/approve"), cookie, deviceApproveBody(next), 404, nil)
	body := deviceApproveBody(next)
	body["owner"] = viewer
	f.post(f.ws("/pair/approve"), f.cookie, body, 400, nil)
	if calls != 0 {
		t.Fatal("unauthorized lookup")
	}
	f.pair("personal")
	if p := readAccountPlan(t, f, cookie, false); p.Used != 0 || p.Plan != "free" || lastUser != viewer || forced {
		t.Fatal("viewer inherited unrelated data")
	}
	if p := readAccountPlan(t, f, f.cookie, true); p.Used != 1 || p.Plan != "pro" || lastUser != f.uid || !forced {
		t.Fatal("refresh returned wrong account")
	}
	f.s.planResolver = func(context.Context, string, bool) (bool, bool, bool) {
		f.exec("DELETE FROM sessions WHERE user_id=?", viewer)
		return true, true, false
	}
	f.check(f.request("GET", "/api/plan", cookie, nil), 401, nil)
}

func deletePlanWorkspace(t *testing.T, f *deviceFixture) {
	t.Helper()
	tx, err := f.s.DB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal("start deletion")
	}
	defer tx.Rollback()
	if teamTombstone(t.Context(), tx, f.wid, f.uid, f.now.Unix()) != nil || tx.Commit() != nil {
		t.Fatal("delete workspace")
	}
}
