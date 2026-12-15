package cloud

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

type deviceFixture struct {
	t                *testing.T
	s                *Server
	h                http.Handler
	now              time.Time
	wid, uid, cookie string
}

func newDeviceFixture(t *testing.T) *deviceFixture {
	t.Helper()
	s := testServer(t)
	f := &deviceFixture{t: t, s: s, now: time.Now().Truncate(time.Minute)}
	s.Now = func() time.Time { return f.now }
	f.h = s.Handler()
	f.wid, f.uid, f.cookie = f.owner()
	return f
}

func (f *deviceFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.s.DB.Exec(q, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *deviceFixture) owner() (wid, uid, cookie string) {
	wid, uid, cookie = randomID(), randomID(), secret()
	at := f.now.Unix()
	f.exec("INSERT INTO users(id,created_at) VALUES(?,?)", uid, at)
	f.exec("INSERT INTO identities VALUES('google',?,?)", uid, uid)
	f.exec("INSERT INTO workspaces(id,name,created_at) VALUES(?,?,?)", wid, "Example", at)
	f.exec("INSERT INTO members(workspace_id,user_id,role) VALUES(?,?,'owner')", wid, uid)
	f.exec("INSERT INTO sessions(id,user_id,token_hash,created_at,expires_at,authenticated_at) VALUES(?,?,?,?,?,?)",
		randomID(), uid, digest(cookie), at, at+14*86400, at)
	return
}

func (f *deviceFixture) request(method, path, auth string, input any) *httptest.ResponseRecorder {
	body, err := json.Marshal(input)
	if err != nil {
		panic(err)
	}
	r := httptest.NewRequest(method, f.s.Config.Origin+path, bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if strings.HasPrefix(path, "/report/") {
		if auth != "" {
			r.Header.Set("Authorization", "Bearer "+auth)
		}
	} else {
		r.Header.Set("Origin", f.s.Config.Origin)
		if auth != "" {
			r.AddCookie(&http.Cookie{Name: authCookie, Value: auth})
		}
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, r)
	return rec
}

func (f *deviceFixture) check(rec *httptest.ResponseRecorder, want int, out any) {
	f.t.Helper()
	if rec.Code != want {
		f.t.Fatalf("status %d, want %d", rec.Code, want)
	}
	if out != nil && json.Unmarshal(rec.Body.Bytes(), out) != nil {
		f.t.Fatal("invalid response shape")
	}
}

func (f *deviceFixture) ws(path string) string { return "/api/workspaces/" + f.wid + path }

func (f *deviceFixture) post(path, auth string, in any, status int, out any) {
	f.t.Helper()
	f.check(f.request("POST", path, auth, in), status, out)
}

const (
	deviceStartPath   = "/report/v1/start"
	devicePollPath    = "/report/v1/poll"
	deviceConfirmPath = "/report/v1/confirm"
	deviceBeatPath    = "/report/v1/heartbeat"
)

func deviceStartBody(mode, proof string) api.ReportStart {
	return api.ReportStart{Alias: "build-1", Mode: mode, OS: "linux", Arch: "amd64", ProofHash: digest(proof)}
}

func (f *deviceFixture) start(mode string) (string, api.ReportStartResponse) {
	f.t.Helper()
	proof := secret()
	var start api.ReportStartResponse
	f.post(deviceStartPath, "", deviceStartBody(mode, proof), 200, &start)
	if !deviceCode.MatchString(start.Code) || len(start.Match) != 6 || start.ExpiresAt != f.now.Unix()+600 {
		f.t.Fatal("invalid start")
	}
	return proof, start
}

func deviceApproveBody(start api.ReportStartResponse) map[string]string {
	return map[string]string{"code": start.Code, "match": start.Match}
}

func (f *deviceFixture) approved(mode string) (string, api.ReportConfirm) {
	f.t.Helper()
	proof, start := f.start(mode)
	f.post(f.ws("/pair/approve"), f.cookie, deviceApproveBody(start), 200, nil)
	var poll api.ReportPollResponse
	f.post(devicePollPath, proof, api.ReportPoll{Code: start.Code}, 200, &poll)
	if poll.State != "approved" || poll.WorkspaceID != f.wid || poll.Workspace != "Example" || !validDeviceSecret(poll.Ticket) {
		f.t.Fatal("missing confirmation details")
	}
	return proof, api.ReportConfirm{Ticket: poll.Ticket}
}

func (f *deviceFixture) pair(mode string) api.ReportConfirmResponse {
	f.t.Helper()
	proof, req := f.approved(mode)
	var out api.ReportConfirmResponse
	f.post(deviceConfirmPath, proof, req, 200, &out)
	if !validDeviceSecret(out.Token) || !workspacePattern.MatchString(out.DeviceID) {
		f.t.Fatal("invalid credential")
	}
	return out
}

func TestDevicePendingDeniedAndExpired(t *testing.T) {
	f := newDeviceFixture(t)
	proof, start := f.start("personal")
	f.post(deviceStartPath, "", deviceStartBody("ci", proof), 409, nil)
	req := api.ReportPoll{Code: start.Code}
	f.post(devicePollPath, secret(), req, 401, nil)
	var poll api.ReportPollResponse
	f.post(devicePollPath, proof, req, 200, &poll)
	if poll != (api.ReportPollResponse{State: "pending"}) {
		t.Fatal("pending pairing exposed details")
	}
	var preview devicePreview
	f.post(f.ws("/pair/lookup"), f.cookie, req, 200, &preview)
	if preview.Match != start.Match || preview.Alias != "build-1" || preview.Mode != "personal" {
		t.Fatal("wrong preview")
	}
	bad := deviceApproveBody(start)
	bad["match"] = "invalid"
	f.post(f.ws("/pair/approve"), f.cookie, bad, 404, nil)
	f.post(f.ws("/pair/deny"), f.cookie, req, 200, nil)
	f.post(f.ws("/pair/lookup"), f.cookie, req, 404, nil)
	f.post(f.ws("/pair/approve"), f.cookie, deviceApproveBody(start), 404, nil)
	f.post(devicePollPath, proof, req, 200, &poll)
	if poll != (api.ReportPollResponse{State: "denied"}) {
		t.Fatal("denied pairing exposed details")
	}

	proof, confirm := f.approved("ci")
	pending, next := f.start("ci")
	f.now = f.now.Add(10 * time.Minute)
	f.post(deviceConfirmPath, proof, confirm, 410, nil)
	f.post(devicePollPath, pending, api.ReportPoll{Code: next.Code}, 410, nil)
	f.post(f.ws("/pair/approve"), f.cookie, deviceApproveBody(next), 403, nil)
	f.exec("UPDATE sessions SET authenticated_at=?", f.now.Unix())
	f.post(f.ws("/pair/approve"), f.cookie, deviceApproveBody(next), 404, nil)
	if err := f.s.purgeDevices(t.Context()); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := f.s.DB.QueryRow("SELECT count(*) FROM device_pairs").Scan(&count); err != nil || count != 0 {
		t.Fatal("expired pairings retained")
	}
}

func TestDevicePreviewBindsWorkspace(t *testing.T) {
	f := newDeviceFixture(t)
	other, _, cookie := f.owner()
	_, start := f.start("personal")
	req := api.ReportPoll{Code: start.Code}
	path := "/api/workspaces/" + other + "/pair/"
	f.post(path+"deny", cookie, req, 404, nil)
	f.post(f.ws("/pair/lookup"), f.cookie, req, 200, nil)
	f.post(f.ws("/pair/lookup"), f.cookie, req, 200, nil)
	f.post(path+"lookup", cookie, req, 404, nil)
	f.post(path+"deny", cookie, req, 404, nil)
	f.post(path+"approve", cookie, deviceApproveBody(start), 404, nil)
	f.post(f.ws("/pair/approve"), f.cookie, deviceApproveBody(start), 200, nil)
}

func TestDeviceCompetingWorkspacesAndSingleConfirmation(t *testing.T) {
	f := newDeviceFixture(t)
	other, _, cookie := f.owner()
	proof, start := f.start("ci")
	approve := deviceApproveBody(start)
	results := make(chan *httptest.ResponseRecorder, 2)
	go func() { results <- f.request("POST", f.ws("/pair/approve"), f.cookie, approve) }()
	go func() { results <- f.request("POST", "/api/workspaces/"+other+"/pair/approve", cookie, approve) }()
	a, b := (<-results).Code, (<-results).Code
	if !(a == 200 && b == 404 || b == 200 && a == 404) {
		t.Fatalf("approval race statuses %d and %d", a, b)
	}
	check := api.ReportPoll{Code: start.Code}
	var poll api.ReportPollResponse
	f.post(devicePollPath, proof, check, 200, &poll)
	if poll.WorkspaceID == other {
		f.wid, other = other, f.wid
		f.cookie, cookie = cookie, f.cookie
	}
	if poll.WorkspaceID != f.wid {
		t.Fatal("wrong workspace")
	}
	f.post("/api/workspaces/"+other+"/pair/deny", cookie, check, 404, nil)
	old := api.ReportConfirm{Ticket: poll.Ticket}
	f.post(devicePollPath, proof, check, 200, &poll)
	f.post(deviceConfirmPath, proof, old, 401, nil)
	req := api.ReportConfirm{Ticket: poll.Ticket}
	f.post(deviceConfirmPath, secret(), req, 401, nil)
	for range 2 {
		go func() { results <- f.request("POST", deviceConfirmPath, proof, req) }()
	}
	first, second := <-results, <-results
	if first.Code != 200 {
		first, second = second, first
	}
	var device api.ReportConfirmResponse
	f.check(first, 200, &device)
	if second.Code != 401 && second.Code != 410 {
		t.Fatalf("replayed confirmation status %d", second.Code)
	}
	f.post(devicePollPath, proof, check, 410, nil)
	f.post(deviceConfirmPath, proof, req, 401, nil)

	path := "/devices/" + device.DeviceID
	f.check(f.request("GET", f.ws(path), cookie, nil), 404, nil)
	f.check(f.request("GET", "/api/workspaces/"+other+path, cookie, nil), 404, nil)
	f.check(f.request("DELETE", "/api/workspaces/"+other+path, cookie, nil), 404, nil)
	f.check(f.request("GET", f.ws(path), f.cookie, nil), 200, nil)
	var count int
	if err := f.s.DB.QueryRow("SELECT count(*) FROM device_credentials").Scan(&count); err != nil || count != 1 {
		t.Fatal("credential count")
	}
}

func TestDeviceRequiresLiveOwner(t *testing.T) {
	f := newDeviceFixture(t)
	_, viewer, viewerCookie := f.owner()
	f.exec("INSERT INTO members(workspace_id,user_id,role) VALUES(?,?,'viewer')", f.wid, viewer)
	device := f.pair("ci")
	proof, start := f.start("ci")
	f.post(f.ws("/pair/lookup"), viewerCookie, api.ReportPoll{Code: start.Code}, 404, nil)
	for _, route := range []string{"approve", "deny"} {
		f.post(f.ws("/pair/"+route), viewerCookie, deviceApproveBody(start), 404, nil)
	}
	f.check(f.request("DELETE", f.ws("/devices/"+device.DeviceID), viewerCookie, nil), 404, nil)
	f.post(f.ws("/pair/approve"), f.cookie, deviceApproveBody(start), 200, nil)
	var poll api.ReportPollResponse
	f.post(devicePollPath, proof, api.ReportPoll{Code: start.Code}, 200, &poll)
	f.post(f.ws("/pair/deny"), f.cookie, api.ReportPoll{Code: start.Code}, 200, nil)
	f.post(deviceConfirmPath, proof, api.ReportConfirm{Ticket: poll.Ticket}, 401, nil)

	proof, confirm := f.approved("ci")
	f.exec("DELETE FROM members WHERE workspace_id=? AND user_id=?", f.wid, f.uid)
	f.post(deviceConfirmPath, proof, confirm, 410, nil)
	f.exec("UPDATE workspaces SET deleted_at=? WHERE id=?", f.now.Unix(), f.wid)
	f.post(deviceBeatPath, device.Token, api.ReportHeartbeat{SentAt: f.now.Unix(), Discovery: "unknown"}, 401, nil)
	f.check(f.request("GET", f.ws("/devices"), viewerCookie, nil), 404, nil)
}

type deviceDelayedBody struct {
	io.Reader
	beforeRead func()
}

func (b *deviceDelayedBody) Read(p []byte) (int, error) {
	if b.beforeRead != nil {
		b.beforeRead()
		b.beforeRead = nil
	}
	return b.Reader.Read(p)
}

func TestDeviceLookupSessionRevokedDuringRead(t *testing.T) {
	f := newDeviceFixture(t)
	_, start := f.start("personal")
	body, err := json.Marshal(api.ReportPoll{Code: start.Code})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", f.s.Config.Origin+f.ws("/pair/lookup"), &deviceDelayedBody{
		Reader:     bytes.NewReader(body),
		beforeRead: func() { f.exec("DELETE FROM sessions WHERE user_id=?", f.uid) },
	})
	r.AddCookie(&http.Cookie{Name: authCookie, Value: f.cookie})
	r.Header.Set("Origin", f.s.Config.Origin)
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, r)
	f.check(rec, 401, nil)
}

func TestDeviceSanitizationAndPersonalMode(t *testing.T) {
	f := newDeviceFixture(t)
	for _, alias := range []string{"", " build", "build\n", "/home/runner", "asa_TESTTOKEN", secret(), "<script>"} {
		body := deviceStartBody("ci", secret())
		body.Alias = alias
		f.post(deviceStartPath, "", body, 400, nil)
	}
	for _, platform := range []string{"linux", "windows", "darwin"} {
		for _, arch := range []string{"amd64", "arm64"} {
			body := deviceStartBody("ci", secret())
			body.OS, body.Arch = platform, arch
			f.post(deviceStartPath, "", body, 200, nil)
		}
	}
	device := f.pair("personal")
	now := f.now.Unix()
	value := 101.0
	runner := api.ReportRunner{ID: 42, Repo: "acme/web", Busy: true}
	for _, in := range []any{
		api.ReportHeartbeat{SentAt: now, Discovery: "known", Runners: []api.ReportRunner{runner}},
		api.ReportHeartbeat{SentAt: now, Discovery: "known"},
		api.ReportHeartbeat{SentAt: now, Discovery: "unknown", CPUPct: &value},
		api.ReportHeartbeat{SentAt: now, Discovery: "unknown", Runners: []api.ReportRunner{runner}},
		api.ReportHeartbeat{SentAt: now},
		map[string]any{"sent_at": now, "discovery": "unknown", "command": "unexpected"},
		map[string]any{"sent_at": now, "discovery": "unknown", "path": "/home/runner"},
	} {
		f.post(deviceBeatPath, device.Token, in, 400, nil)
	}
	report := api.ReportHeartbeat{SentAt: now, Discovery: "unknown"}
	f.post(deviceBeatPath, secret(), report, 401, nil)
	f.post(deviceBeatPath, device.Token, report, 200, nil)
	ci := f.pair("ci")
	f.post(deviceBeatPath, ci.Token, map[string]any{
		"sent_at": now, "discovery": "known",
		"runners": []map[string]any{{"repo": "acme/web", "id": 42}},
	}, 400, nil)
	for _, runners := range [][]api.ReportRunner{
		{{Repo: "acme/web", ID: 0}}, {{Repo: "acme/web", ID: 1 << 53}}, {{Repo: "acme/..", ID: 1}},
		{{Repo: "acme/asa_TESTTOKEN", ID: 1}}, {{Repo: "acme/a/b", ID: 1}},
		{runner, {Repo: "Acme/Web", ID: runner.ID}},
	} {
		f.post(deviceBeatPath, ci.Token, api.ReportHeartbeat{SentAt: now, Discovery: "known", Runners: runners}, 400, nil)
	}
}

func TestDeviceReplayAndRevocationRace(t *testing.T) {
	f := newDeviceFixture(t)
	device := f.pair("ci")
	stamp := f.now.Unix()
	beat := api.ReportHeartbeat{SentAt: stamp, Discovery: "known"}
	for _, offset := range []int64{-121, 121} {
		stale := beat
		stale.SentAt += offset
		f.post(deviceBeatPath, device.Token, stale, 409, nil)
	}
	results := make(chan int, 2)
	for range 2 {
		go func() { results <- f.request("POST", deviceBeatPath, device.Token, beat).Code }()
	}
	a, b := <-results, <-results
	if !(a == 200 && b == 409 || b == 200 && a == 409) {
		t.Fatalf("replay race statuses %d and %d", a, b)
	}
	beat.SentAt--
	f.post(deviceBeatPath, device.Token, beat, 409, nil)
	beat.SentAt = stamp + 1
	path := f.ws("/devices/" + device.DeviceID)
	go func() { results <- f.request("POST", deviceBeatPath, device.Token, beat).Code }()
	f.check(f.request("DELETE", path, f.cookie, nil), 200, nil)
	if code := <-results; code != 401 && code != 200 {
		t.Fatalf("concurrent heartbeat status %d", code)
	}
	f.check(f.request("GET", path, f.cookie, nil), 404, nil)
	f.post(deviceBeatPath, device.Token, beat, 401, nil)
	err := f.s.fleet(t.Context(), f.wid, func(db *sql.DB) error {
		var n int
		if err := db.QueryRow("SELECT (SELECT count(*) FROM devices)+(SELECT count(*) FROM device_samples)").Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			t.Error("revocation left fleet data")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	fresh := f.pair("ci")
	if fresh.DeviceID == device.DeviceID || fresh.Token == device.Token {
		t.Fatal("re-pair reused credential")
	}
	f.post(deviceBeatPath, device.Token, beat, 401, nil)
	f.post(deviceBeatPath, fresh.Token, beat, 200, nil)
}

func TestDeviceFilteredMappings(t *testing.T) {
	d := deviceView{Discovery: "known"}
	if err := d.setRunners(`[{"repo":"Acme/Web","id":42,"busy":false},{"repo":"acme/service","id":56,"busy":true}]`); err != nil {
		t.Fatal(err)
	}
	d.filterRunners(map[string]bool{"acme/web": true, "acme/service": false})
	if len(d.Runners) != 1 || d.Runners[0].ID != 42 || *d.RunnerCount != 2 || *d.BusyCount != 1 || !*d.Busy {
		t.Fatal("wrong partial grant or counts")
	}
}

func TestDeviceHistoryAndPrivacy(t *testing.T) {
	f := newDeviceFixture(t)
	_, viewer, cookie := f.owner()
	f.exec("INSERT INTO members(workspace_id,user_id,role) VALUES(?,?,'viewer')", f.wid, viewer)
	device := f.pair("ci")
	path := f.ws("/devices/" + device.DeviceID)
	var detail struct {
		Device  deviceView
		Samples []deviceSample
	}
	f.check(f.request("GET", path, f.cookie, nil), 200, &detail)
	if detail.Device.Online || detail.Device.LastSeen != 0 || detail.Device.Busy != nil {
		t.Fatal("invented first report")
	}
	pct := 10.0
	beat := api.ReportHeartbeat{Discovery: "known", CPUPct: &pct, Runners: []api.ReportRunner{{Repo: "acme/web", ID: 42, Busy: true}}}
	for _, delay := range []time.Duration{0, 10 * time.Second, time.Minute} {
		f.now = f.now.Add(delay)
		pct++
		beat.SentAt = f.now.Unix()
		f.post(deviceBeatPath, device.Token, beat, 200, nil)
	}
	for _, session := range []string{f.cookie, cookie} {
		for _, endpoint := range []string{path, f.ws("/devices")} {
			rec := f.request("GET", endpoint, session, nil)
			f.check(rec, 200, nil)
			if strings.Contains(rec.Body.String(), "acme/") || !strings.Contains(rec.Body.String(), `"runners":[]`) {
				t.Fatal("ungranted mapping exposed")
			}
		}
	}
	f.check(f.request("GET", path, f.cookie, nil), 200, &detail)
	if !detail.Device.Online || *detail.Device.BusyCount != 1 || len(detail.Samples) != 2 ||
		*detail.Samples[0].CPUPct != 12 || *detail.Samples[1].CPUPct != 13 || detail.Samples[0].MemPct != nil {
		t.Fatal("expected latest per minute and aggregate")
	}
	err := f.s.fleet(t.Context(), f.wid, func(db *sql.DB) error {
		out, err := deviceSnapshot(t.Context(), db, f.s.Now().Unix())
		if err != nil {
			return err
		}
		b, err := json.Marshal(out)
		if err != nil {
			return err
		}
		var export struct{ Devices []deviceHistory }
		if json.Unmarshal(b, &export) != nil || len(export.Devices) != 1 || len(export.Devices[0].Samples) != 2 ||
			len(export.Devices[0].Runners) != 0 || *export.Devices[0].BusyCount != 1 {
			t.Fatal("incorrect export")
		}
		for _, term := range []string{"acme/web", device.Token, digest(device.Token), "ticket", "proof", "token_hash"} {
			if bytes.Contains(b, []byte(term)) {
				t.Fatal("sensitive export")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(2 * time.Minute)
	f.check(f.request("GET", path, f.cookie, nil), 200, &detail)
	if detail.Device.Online {
		t.Fatal("offline device shown online")
	}
	f.post(deviceBeatPath, device.Token, api.ReportHeartbeat{SentAt: f.now.Unix(), Discovery: "unknown"}, 200, nil)
	f.check(f.request("GET", path, f.cookie, nil), 200, &detail)
	if detail.Device.Busy != nil || detail.Device.RunnerCount != nil || detail.Device.Discovery != "unknown" || detail.Device.CPUPct != nil {
		t.Fatal("unknown scan retained obsolete observations")
	}
	f.now = f.now.Add(7*24*time.Hour - time.Minute)
	f.check(f.request("GET", path, f.cookie, nil), 200, &detail)
	if len(detail.Samples) != 1 {
		t.Fatal("read outside rolling window")
	}
	f.now = f.now.Add(time.Minute)
	if err := f.s.purgeDevices(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.check(f.request("GET", path, f.cookie, nil), 200, &detail)
	if len(detail.Samples) != 0 {
		t.Fatal("retained old samples")
	}
	err = f.s.fleet(t.Context(), f.wid, func(db *sql.DB) error {
		var n int
		if err := db.QueryRow("SELECT count(*) FROM device_samples").Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			t.Error("expired samples still on disk")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDeviceInterruptedActivation(t *testing.T) {
	f := newDeviceFixture(t)
	proof, confirm := f.approved("personal")
	err := f.s.fleet(t.Context(), f.wid, func(db *sql.DB) error {
		_, err := db.Exec(`CREATE TRIGGER fail_activation BEFORE INSERT ON devices
   BEGIN SELECT RAISE(ABORT,'activation interrupted'); END`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	f.post(deviceConfirmPath, proof, confirm, 500, nil)
	f.post(deviceConfirmPath, proof, confirm, 401, nil)
	var id string
	if err := f.s.DB.QueryRow("SELECT device_id FROM device_credentials").Scan(&id); err != nil {
		t.Fatal(err)
	}
	err = f.s.fleet(t.Context(), f.wid, func(db *sql.DB) error {
		now := f.now.Unix()
		if err := saveDeviceReport(t.Context(), db, id, api.ReportHeartbeat{SentAt: now, Discovery: "unknown"}, now); err != errDeviceAuth {
			t.Error("heartbeat created a missing device")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.purgeDevices(t.Context()); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := f.s.DB.QueryRow("SELECT count(*) FROM device_credentials").Scan(&count); err != nil || count != 0 {
		t.Fatal("orphan credential retained")
	}
}

func TestDeviceControlErrorIsNotRevocation(t *testing.T) {
	f := newDeviceFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := f.s.fleet(ctx, f.wid, func(*sql.DB) error { t.Fatal("entered fleet on failed check"); return nil })
	if !errors.Is(err, context.Canceled) || errors.Is(err, errWorkspace) {
		t.Fatal("control lookup failure treated as workspace removal")
	}
}
