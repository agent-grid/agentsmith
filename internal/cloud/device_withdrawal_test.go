package cloud

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestDeviceApprovalWithdrawalAfterReauth(t *testing.T) {
	f := newDeviceFixture(t)
	f.now = f.now.Add(9 * time.Minute)
	proof, start := f.start("personal")
	req := api.ReportPoll{Code: start.Code}
	f.post(f.ws("/pair/approve"), f.cookie, deviceApproveBody(start), 200, nil)
	var poll api.ReportPollResponse
	f.post(devicePollPath, proof, req, 200, &poll)
	f.now = f.now.Add(time.Minute)
	f.post(f.ws("/pair/deny"), f.cookie, req, 403, nil)
	f.exec("DELETE FROM sessions WHERE user_id=?", f.uid)
	f.cookie = secret()
	now := f.now.Unix()
	f.exec("INSERT INTO sessions(id,user_id,token_hash,created_at,expires_at,authenticated_at) VALUES(?,?,?,?,?,?)",
		randomID(), f.uid, digest(f.cookie), now, now+86400, now)
	other := "/api/workspaces/" + extraWorkspace(f) + "/pair/"
	f.post(other+"lookup", f.cookie, req, 404, nil)
	f.post(other+"deny", f.cookie, req, 404, nil)
	var preview map[string]json.RawMessage
	f.post(f.ws("/pair/lookup"), f.cookie, req, 200, &preview)
	if len(preview) != 5 || string(preview["approved"]) != "true" || string(preview["alias"]) != `"build-1"` ||
		preview["mode"] == nil || preview["os"] == nil || preview["arch"] == nil {
		t.Fatal("unexpected withdrawal preview")
	}
	f.post(f.ws("/pair/approve"), f.cookie, deviceApproveBody(start), 404, nil)
	f.post(devicePollPath, proof, req, 410, nil)
	confirm := api.ReportConfirm{Ticket: poll.Ticket}
	f.post(deviceConfirmPath, proof, confirm, 410, nil)
	f.post(f.ws("/pair/deny"), f.cookie, req, 200, nil)
	f.post(f.ws("/pair/lookup"), f.cookie, req, 404, nil)
	f.post(deviceConfirmPath, proof, confirm, 401, nil)
}

func TestDeviceApprovedLookupScope(t *testing.T) {
	f := newDeviceFixture(t)
	_, other, cookie := f.owner()
	proof, start := f.start("ci")
	req := api.ReportPoll{Code: start.Code}
	var pending map[string]json.RawMessage
	f.post(f.ws("/pair/lookup"), f.cookie, req, 200, &pending)
	if pending["approved"] != nil || pending["match"] == nil {
		t.Fatal("pending preview changed")
	}
	f.post(f.ws("/pair/approve"), f.cookie, deviceApproveBody(start), 200, nil)
	f.post(f.ws("/pair/lookup"), f.cookie, req, 200, nil)
	var noTicket bool
	if err := f.s.DB.QueryRow("SELECT ticket_hash IS NULL FROM device_pairs").Scan(&noTicket); err != nil || !noTicket {
		t.Fatal("lookup issued a ticket")
	}
	var poll api.ReportPollResponse
	f.post(devicePollPath, proof, req, 200, &poll)
	f.post(f.ws("/pair/lookup"), f.cookie, req, 200, nil)
	f.exec("UPDATE members SET user_id=? WHERE workspace_id=? AND role='owner'", other, f.wid)
	for _, route := range []string{"lookup", "deny"} {
		f.post(f.ws("/pair/"+route), cookie, req, 404, nil)
	}
	f.exec("UPDATE members SET user_id=? WHERE workspace_id=? AND role='owner'", f.uid, f.wid)
	f.post(deviceConfirmPath, proof, api.ReportConfirm{Ticket: poll.Ticket}, 200, nil)
	f.post(f.ws("/pair/lookup"), f.cookie, req, 404, nil)
}

func TestDeviceWithdrawalRechecksAuthority(t *testing.T) {
	for _, change := range []string{"session", "owner", "freshness"} {
		t.Run(change, func(t *testing.T) {
			f := newDeviceFixture(t)
			_, start := f.start("ci")
			f.post(f.ws("/pair/approve"), f.cookie, deviceApproveBody(start), 200, nil)
			body, err := json.Marshal(api.ReportPoll{Code: start.Code})
			if err != nil {
				t.Fatal("could not encode request")
			}
			var want int
			r := httptest.NewRequest("POST", f.s.Config.Origin+f.ws("/pair/deny"), &deviceDelayedBody{
				Reader: bytes.NewReader(body),
				beforeRead: func() {
					switch change {
					case "session":
						f.exec("DELETE FROM sessions")
						want = 401
					case "owner":
						f.exec("DELETE FROM members")
						want = 404
					case "freshness":
						f.exec("UPDATE sessions SET authenticated_at=0")
						want = 403
					}
				},
			})
			r.AddCookie(&http.Cookie{Name: authCookie, Value: f.cookie})
			r.Header.Set("Origin", f.s.Config.Origin)
			r.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			f.h.ServeHTTP(rec, r)
			f.check(rec, want, nil)
			var state string
			if err := f.s.DB.QueryRow("SELECT state FROM device_pairs").Scan(&state); err != nil || state != "approved" {
				t.Fatal("unauthorized withdrawal changed approval")
			}
		})
	}
}
