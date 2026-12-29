package cloud

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

// Exercise one production router and both stores without inserting accounts,
// memberships or devices directly. Only the external identity providers are
// simulated. Two independent browser sessions exercise the same object IDs.
func TestCloudSelfServiceJourney(t *testing.T) {
	f := setupAuth(t)
	owner := f.authorize("google", "login", nil)
	other := f.authorize("github", "login", nil)
	checkSelfServiceJourney(t, f, owner, other)
}

func TestCloudAgentGridJourney(t *testing.T) {
	f := setupOIDC(t)
	subject := f.sub
	owner := f.login()
	f.sub = "second-owner"
	other := f.login()
	calls := 0
	f.mockPlans(subject, func() (int, string) {
		calls++
		return 200, authTestJSON(t, map[string]any{"plan": "free", "checkedAt": f.now.Unix()})
	})
	checkSelfServiceJourney(t, f.authFixture, owner, other)
	if calls != 2 {
		t.Fatal("approval and confirmation require independent live plan checks")
	}
}

func checkSelfServiceJourney(t *testing.T, f *authFixture, owner, other *http.Cookie) {
	t.Helper()
	workspace := func(session *http.Cookie) string {
		t.Helper()
		res := f.request(200, "GET", "/api/workspaces", "", session)
		var list struct{ Workspaces []teamWorkspace }
		if json.Unmarshal(res.Body.Bytes(), &list) != nil || len(list.Workspaces) != 1 || list.Workspaces[0].Role != "owner" {
			t.Fatal("first login did not create a private workspace")
		}
		return list.Workspaces[0].ID
	}
	wid, second := workspace(owner), workspace(other)
	if wid == second {
		t.Fatal("shared a workspace on sign-up")
	}
	d := &deviceFixture{t: t, s: f.s, h: f.mux, now: f.now, wid: wid, uid: f.account(owner).ID, cookie: owner.Value}
	proof, start := d.start("personal")
	var preview devicePreview
	d.post(d.ws("/pair/lookup"), d.cookie, api.ReportPoll{Code: start.Code}, 200, &preview)
	if preview.Match != start.Match || preview.Mode != "personal" {
		t.Fatal("approval details differ")
	}
	d.post(d.ws("/pair/approve"), d.cookie, deviceApproveBody(start), 200, nil)
	var poll api.ReportPollResponse
	d.post(devicePollPath, proof, api.ReportPoll{Code: start.Code}, 200, &poll)
	if poll.State != "approved" || poll.WorkspaceID != wid || poll.Workspace != "My workspace" {
		t.Fatal("mismatched workspace")
	}
	var paired api.ReportConfirmResponse
	d.post(deviceConfirmPath, proof, api.ReportConfirm{Ticket: poll.Ticket}, 200, &paired)
	pct := 18.5
	beat := api.ReportHeartbeat{SentAt: f.now.Unix(), Discovery: "unknown", CPUPct: &pct}
	d.post(deviceBeatPath, paired.Token, beat, 200, nil)
	path := d.ws("/devices/" + paired.DeviceID)
	f.request(404, "GET", path, "", other)
	f.request(404, "GET", "/api/workspaces/"+second+"/devices/"+paired.DeviceID, "", other)
	var invitation struct{ Code string }
	invite := f.request(200, "POST", d.ws("/invites"), "{}", owner)
	if json.Unmarshal(invite.Body.Bytes(), &invitation) != nil || invitation.Code == "" {
		t.Fatal("no invitation")
	}
	f.request(200, "POST", "/api/invites/accept", authTestJSON(t, invitation), other)
	var detail struct{ Device deviceView }
	res := f.request(200, "GET", path, "", other)
	if json.Unmarshal(res.Body.Bytes(), &detail) != nil || detail.Device.CPUPct == nil || *detail.Device.CPUPct != pct || !detail.Device.Online {
		t.Fatal("viewer did not receive the first live result")
	}
	f.request(403, "GET", d.ws("/export"), "", other)
	f.request(200, "DELETE", d.ws("/members/"+f.account(other).ID), "{}", owner)
	f.request(404, "GET", path, "", other)
	f.request(200, "DELETE", "/api/account", f.deletion(owner), owner)
	f.request(401, "GET", "/api/account", "", owner)
	beat.SentAt++
	d.post(deviceBeatPath, paired.Token, beat, 401, nil)
	if workspace(other) != second {
		t.Fatal("deleting the owner disturbed an unrelated account")
	}
}
