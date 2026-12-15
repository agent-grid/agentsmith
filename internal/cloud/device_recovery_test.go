package cloud

import (
	"database/sql"
	"os"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

func deviceFleetExec(t *testing.T, f *deviceFixture, stmt string, args ...any) {
	t.Helper()
	if err := f.s.fleet(t.Context(), f.wid, func(db *sql.DB) error {
		_, err := db.ExecContext(t.Context(), stmt, args...)
		return err
	}); err != nil {
		t.Fatal("fleet fixture failed")
	}
}

func checkDeviceAbsent(t *testing.T, f *deviceFixture, id string) {
	t.Helper()
	var list deviceList
	f.check(f.request("GET", f.ws("/devices"), f.cookie, nil), 200, &list)
	if len(list.Devices) != 0 {
		t.Error("uncredentialed device listed")
	}
	f.check(f.request("GET", f.ws("/devices/"+id), f.cookie, nil), 404, nil)
	var snapshot struct{ Fleet deviceList }
	f.check(f.request("GET", f.ws("/export"), f.cookie, nil), 200, &snapshot)
	if len(snapshot.Fleet.Devices) != 0 {
		t.Error("uncredentialed device exported")
	}
}

func TestDeviceRestartReconcilesBothDatabases(t *testing.T) {
	f := newDeviceFixture(t)
	valid := f.pair("personal")
	history := f.pair("personal")
	removed := f.pair("personal")
	// Simulate an interrupted publication or rolled-back revocation,
	// a disabled restore, and a committed revocation before cleanup.
	deviceFleetExec(t, f, "INSERT INTO device_changes VALUES(?)", valid.DeviceID)
	f.exec("UPDATE device_credentials SET token_hash='disabled:'||device_id WHERE device_id=?", history.DeviceID)
	deviceFleetExec(t, f, "INSERT INTO device_changes VALUES(?)", removed.DeviceID)
	f.exec("DELETE FROM device_credentials WHERE device_id=?", removed.DeviceID)
	// Place an unlinked legacy fleet after the first page of empty workspaces.
	empty := extraWorkspace(f)
	for range 64 {
		extraWorkspace(f)
	}
	legacy := strings.Repeat("f", 32)
	f.exec("INSERT INTO workspaces(id,name,created_at) VALUES(?,?,?)", legacy, "Example", f.now.Unix())
	f.exec("INSERT INTO members(workspace_id,user_id,role) VALUES(?,?,'owner')", legacy, f.uid)
	seedStoredFleet(t, f.s, legacy)
	main := f.wid
	f.wid = legacy
	orphan := randomID()
	deviceFleetExec(t, f, "INSERT INTO devices(id,alias,mode,os,arch) VALUES(?,'build-1','ci','linux','amd64')", orphan)
	deviceFleetExec(t, f, "CREATE TABLE device_changes(device_id TEXT PRIMARY KEY REFERENCES devices(id) ON DELETE CASCADE); INSERT INTO device_changes VALUES(?)", orphan)
	for range 2 {
		if err := f.s.reconcileDevices(t.Context()); err != nil {
			t.Fatal("restart reconciliation failed")
		}
	}
	if _, err := os.Lstat(fleetDBPath(f.s.Config.DataDir, empty)); !os.IsNotExist(err) {
		t.Fatal("empty workspace allocated storage")
	}
	checkDeviceAbsent(t, f, orphan)
	f.wid = main
	if readAccountPlan(t, f, f.cookie, false).Used != 1 {
		t.Fatal("incorrect quota after recovery")
	}
	for _, d := range []api.ReportConfirmResponse{history, valid} {
		f.check(f.request("GET", f.ws("/devices/"+d.DeviceID), f.cookie, nil), 200, nil)
	}
	beat := api.ReportHeartbeat{SentAt: f.now.Unix(), Discovery: "unknown"}
	f.post(deviceBeatPath, valid.Token, beat, 200, nil)
	f.post(deviceBeatPath, history.Token, beat, 401, nil)
	f.post(deviceBeatPath, removed.Token, beat, 401, nil)
	f.check(f.request("DELETE", f.ws("/devices/"+history.DeviceID), f.cookie, nil), 200, nil)
	f.check(f.request("DELETE", f.ws("/devices/"+valid.DeviceID), f.cookie, nil), 200, nil)
	if readAccountPlan(t, f, f.cookie, false).Used != 0 {
		t.Fatal("revocation failed to release slot")
	}
}

func TestDeviceRecoveryUnknownAuthority(t *testing.T) {
	f := newDeviceFixture(t)
	d := f.pair("personal")
	deviceFleetExec(t, f, "INSERT INTO device_changes VALUES(?)", d.DeviceID)
	f.exec("ALTER TABLE device_credentials RENAME TO unavailable")
	if err := f.s.fleet(t.Context(), f.wid, func(db *sql.DB) error {
		if f.s.finishDeviceChange(t.Context(), db, f.wid, d.DeviceID) == nil ||
			f.s.reconcileDeviceFleet(t.Context(), db, f.wid) == nil {
			t.Error("accepted failed authority read")
		}
		var n int
		err := db.QueryRow("SELECT count(*) FROM devices JOIN device_changes ON device_id=id").Scan(&n)
		if n != 1 {
			t.Error("unknown authority deleted or published history")
		}
		return err
	}); err != nil {
		t.Fatal("could not verify journal")
	}
	f.exec("ALTER TABLE unavailable RENAME TO device_credentials")
	if err := f.s.reconcileDevices(t.Context()); err != nil {
		t.Fatal("recovery failed")
	}
	f.check(f.request("GET", f.ws("/devices/"+d.DeviceID), f.cookie, nil), 200, nil)
}

func TestDeviceRecoveryMissingFleet(t *testing.T) {
	f := newDeviceFixture(t)
	f.exec("INSERT INTO device_credentials VALUES(?,?,?)", randomID(), f.wid, digest(secret()))
	if f.s.reconcileDevices(t.Context()) == nil {
		t.Fatal("missing fleet accepted")
	}
	if _, err := os.Lstat(fleetDBPath(f.s.Config.DataDir, f.wid)); !os.IsNotExist(err) {
		t.Fatal("recreated missing fleet")
	}
	var n int
	if err := f.s.DB.QueryRow("SELECT count(*) FROM device_credentials").Scan(&n); err != nil || n != 1 {
		t.Fatal("missing fleet erased authority")
	}
}

func TestDeviceGrantRevalidatesAfterStaging(t *testing.T) {
	for _, change := range []string{"session", "owner", "expired"} {
		t.Run(change, func(t *testing.T) {
			f := newDeviceFixture(t)
			proof, confirm := f.approved("personal")
			ctx := t.Context()
			out := api.ReportConfirmResponse{DeviceID: randomID(), Token: secret()}
			if err := f.s.fleet(ctx, f.wid, func(db *sql.DB) error {
				var info devicePreview
				if err := f.s.consumeDeviceTicket(ctx, f.wid, f.uid, digest(proof), digest(confirm.Ticket), &info); err != nil {
					return err
				}
				return stageDevice(ctx, db, out.DeviceID, &info)
			}); err != nil {
				t.Fatal("could not stage device")
			}
			checkDeviceAbsent(t, f, out.DeviceID)
			switch change {
			case "session":
				f.exec("DELETE FROM sessions")
			case "owner":
				f.exec("DELETE FROM members")
			case "expired":
				f.exec("UPDATE device_pairs SET expires_at=?", f.now.Unix())
			}
			if err := f.s.fleet(ctx, f.wid, func(*sql.DB) error {
				return f.s.grantDevice(ctx, f.wid, f.uid, digest(proof), freeDeviceLimit, out)
			}); err != errDeviceExpired {
				t.Fatal("stale approval activated")
			}
			f.post(deviceConfirmPath, proof, confirm, 401, nil)
			if change == "owner" {
				if f.s.reconcileDevices(ctx) == nil {
					t.Fatal("reconciled ownerless workspace")
				}
				f.exec("INSERT INTO members VALUES(?,?,'owner')", f.wid, f.uid)
			}
			if err := f.s.reconcileDevices(ctx); err != nil {
				t.Fatal("restart reconciliation failed")
			}
			var n int
			if err := f.s.DB.QueryRow("SELECT count(*) FROM device_credentials").Scan(&n); err != nil || n != 0 {
				t.Fatal("interrupted activation left a credential")
			}
		})
	}
}

func TestDeviceFailedPublicationReleasesSlot(t *testing.T) {
	f := newDeviceFixture(t)
	// Install the journal, then block the last step before token delivery.
	other := f.pair("personal")
	proof, confirm := f.approved("personal")
	deviceFleetExec(t, f, `CREATE TRIGGER interrupt BEFORE DELETE ON device_changes
 BEGIN SELECT RAISE(ABORT,'publication interrupted'); END`)
	f.post(deviceConfirmPath, proof, confirm, 500, nil)
	f.post(deviceConfirmPath, proof, confirm, 401, nil)
	if readAccountPlan(t, f, f.cookie, false).Used != 1 {
		t.Error("undelivered credential occupied a slot")
	}
	deviceFleetExec(t, f, "DROP TRIGGER interrupt")
	if err := f.s.reconcileDevices(t.Context()); err != nil {
		t.Fatal("recovery failed")
	}
	var list deviceList
	f.check(f.request("GET", f.ws("/devices"), f.cookie, nil), 200, &list)
	if len(list.Devices) != 1 || list.Devices[0].ID != other.DeviceID {
		t.Fatal("unpublished device survived recovery")
	}
}

func TestDeviceFailedActivationCleanup(t *testing.T) {
	f := newDeviceFixture(t)
	proof, confirm := f.approved("ci")
	deviceFleetExec(t, f, `CREATE TRIGGER interrupt BEFORE DELETE ON devices
 BEGIN SELECT RAISE(ABORT,'cleanup interrupted'); END`)
	f.exec(`CREATE TABLE deferred_failure (
 unknown TEXT REFERENCES users(id) DEFERRABLE INITIALLY DEFERRED
 );
 CREATE TRIGGER interrupt AFTER INSERT ON device_credentials BEGIN
 INSERT INTO deferred_failure VALUES('absent');
 END`)
	f.post(deviceConfirmPath, proof, confirm, 500, nil)
	var id string
	if err := f.s.fleet(t.Context(), f.wid, func(db *sql.DB) error {
		return db.QueryRow("SELECT id FROM devices").Scan(&id)
	}); err != nil {
		t.Fatal("missing staged device")
	}
	checkDeviceAbsent(t, f, id)
	if readAccountPlan(t, f, f.cookie, false).Used != 0 {
		t.Fatal("failed activation occupied a slot")
	}
	f.post(deviceConfirmPath, proof, confirm, 401, nil)
	deviceFleetExec(t, f, "DROP TRIGGER interrupt")
	if err := f.s.purgeDevices(t.Context()); err != nil {
		t.Fatal("activation recovery failed")
	}
	checkDeviceAbsent(t, f, id)
}

func TestDeviceInterruptedLastRemoval(t *testing.T) {
	f := newDeviceFixture(t)
	device := f.pair("personal")
	f.post(deviceBeatPath, device.Token, api.ReportHeartbeat{SentAt: f.now.Unix(), Discovery: "unknown"}, 200, nil)
	// Simulate a crash after the control commit and before physical removal.
	deviceFleetExec(t, f, "INSERT INTO device_changes VALUES(?)", device.DeviceID)
	f.exec("DELETE FROM device_credentials")
	f.exec("DELETE FROM device_pairs")
	var list deviceList
	f.check(f.request("GET", f.ws("/devices"), f.cookie, nil), 200, &list)
	if len(list.Devices) != 0 {
		t.Error("uncredentialed device listed")
	}
	f.check(f.request("GET", f.ws("/devices/"+device.DeviceID), f.cookie, nil), 404, nil)
	for range 2 {
		if err := f.s.purgeDevices(t.Context()); err != nil {
			t.Fatal("recovery failed")
		}
	}
	if err := f.s.fleet(t.Context(), f.wid, func(db *sql.DB) error {
		var n int
		err := db.QueryRow("SELECT (SELECT count(*) FROM devices)+(SELECT count(*) FROM device_samples)").Scan(&n)
		if n != 0 {
			t.Error("sweep skipped an unlinked fleet")
		}
		return err
	}); err != nil {
		t.Fatal("could not verify recovery")
	}
	checkDeviceAbsent(t, f, device.DeviceID)
}

func TestDeviceRevocationSurvivesCleanupFailure(t *testing.T) {
	f := newDeviceFixture(t)
	device := f.pair("personal")
	deviceFleetExec(t, f, `CREATE TRIGGER interrupt BEFORE DELETE ON devices
 BEGIN SELECT RAISE(ABORT,'cleanup interrupted'); END`)
	f.check(f.request("DELETE", f.ws("/devices/"+device.DeviceID), f.cookie, nil), 500, nil)
	if readAccountPlan(t, f, f.cookie, false).Used != 0 {
		t.Error("cleanup failure kept a revoked slot")
	}
	f.post(deviceBeatPath, device.Token, api.ReportHeartbeat{SentAt: f.now.Unix(), Discovery: "unknown"}, 401, nil)
	checkDeviceAbsent(t, f, device.DeviceID)
	deviceFleetExec(t, f, "DROP TRIGGER interrupt")
	if err := f.s.purgeDevices(t.Context()); err != nil {
		t.Fatal("cleanup retry failed")
	}
	checkDeviceAbsent(t, f, device.DeviceID)
}

func TestDeviceFailedRevocationPreservesHistory(t *testing.T) {
	f := newDeviceFixture(t)
	device := f.pair("ci")
	f.exec(`CREATE TABLE deferred_failure (
 unknown TEXT REFERENCES users(id) DEFERRABLE INITIALLY DEFERRED
 );
 CREATE TRIGGER interrupt AFTER DELETE ON device_credentials BEGIN
 INSERT INTO deferred_failure VALUES('absent');
 END`)
	f.check(f.request("DELETE", f.ws("/devices/"+device.DeviceID), f.cookie, nil), 500, nil)
	if readAccountPlan(t, f, f.cookie, false).Used != 1 {
		t.Fatal("failed revocation lost credential")
	}
	f.post(deviceBeatPath, device.Token, api.ReportHeartbeat{SentAt: f.now.Unix(), Discovery: "unknown"}, 200, nil)
}
