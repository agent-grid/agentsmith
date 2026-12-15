package cloud

import (
	"bytes"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type ghFixture struct {
	t                                                                       *testing.T
	s                                                                       *Server
	h                                                                       http.Handler
	key                                                                     *rsa.PrivateKey
	now                                                                     time.Time
	wid, owner, viewer                                                      string
	browser                                                                 map[string]string
	admin, org, viewerAccess, saml, overprivileged, all, throttle, failPage bool
	status                                                                  string
	refreshLost, refreshUsed                                                bool
	hideRepo                                                                bool
	proofStatus                                                             int
	onProof                                                                 func()
	exchanges, refreshes, calls, jobCalls                                   int
}

func newGHFixture(t *testing.T) *ghFixture {
	t.Helper()
	f := &ghFixture{t: t, s: testServer(t), wid: randomID(), owner: randomID(), viewer: randomID(), now: time.Now().Truncate(time.Second),
		browser: map[string]string{}, admin: true, viewerAccess: true, status: "queued"}
	s := f.s
	s.Now = func() time.Time { return f.now }
	s.Client = &http.Client{Transport: f}
	var err error
	f.key, err = rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s.Config.AppPrivateKey = string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(f.key)}))
	s.Config.AppID = "123"
	s.Config.AppClientSecret = secret()
	s.Config.WebhookSecret = secret()
	f.h = s.Handler()
	f.workspace()
	return f
}

func (f *ghFixture) exec(stmt string, args ...any) {
	f.t.Helper()
	if _, err := f.s.DB.Exec(stmt, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *ghFixture) workspace() {
	f.exec("INSERT INTO workspaces(id,name,created_at) VALUES(?,?,?)", f.wid, "example", f.now.Unix())
	for member, role := range map[string]string{f.owner: "owner", f.viewer: "viewer"} {
		f.exec("INSERT OR IGNORE INTO users(id,created_at) VALUES(?,?)", member, f.now.Unix())
		f.exec("INSERT INTO members(workspace_id,user_id,role) VALUES(?,?,?)", f.wid, member, role)
		f.exec(`INSERT OR IGNORE INTO sessions(id,user_id,token_hash,created_at,expires_at,authenticated_at) VALUES(?,?,?,?,?,?)`,
			randomID(), member, digest(member), f.now.Unix(), f.now.Unix()+86400, f.now.Unix())
	}
}

func (f *ghFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	t := f.t
	f.calls++
	if r.URL.Scheme != "https" || r.URL.Host != "api.github.com" && r.URL.Host != "github.com" {
		t.Fatal("followed untrusted URL")
	}
	res := &http.Response{StatusCode: 200, Header: make(http.Header)}
	body := ""
	auth := r.Header.Get("Authorization")
	viewer := auth == "Bearer TEST_VIEWER"
	second := r.URL.Query().Get("page") == "2"
	next := func() { res.Header.Set("Link", `<https://other.example.com/next>; rel="next"`) }
	switch r.URL.Path {
	case "/login/oauth/access_token":
		if r.Method != "POST" || r.ParseForm() != nil || r.PostForm.Get("client_secret") != f.s.Config.AppClientSecret {
			t.Fatal("invalid OAuth post")
		}
		f.exchanges++
		who := "OWNER"
		if r.PostForm.Get("code") == "viewer" {
			who = "VIEWER"
		}
		if r.PostForm.Get("grant_type") == "refresh_token" {
			switch r.PostForm.Get("refresh_token") {
			case "TEST_REFRESH_OWNER":
				who = "RENEWED"
			case "TEST_REFRESH_VIEWER":
				who = "VIEWER"
			default:
				t.Fatal("wrong refresh context")
			}
			f.refreshes++
			if f.refreshLost {
				f.refreshLost, f.refreshUsed = false, true
				return nil, io.ErrUnexpectedEOF
			}
			if f.refreshUsed {
				body = `{"error":"bad_refresh_token"}`
				break
			}
		} else if r.PostForm.Get("code_verifier") == "" || r.PostForm.Get("redirect_uri") != f.s.Config.Origin+ghCallback {
			t.Fatal("missing PKCE")
		}
		body = fmt.Sprintf(`{"access_token":"TEST_%s","expires_in":3600,"refresh_token":"TEST_REFRESH_%s"}`, who, who)
	case "/user":
		if f.onProof != nil {
			f.onProof()
		}
		if f.proofStatus != 0 {
			res.StatusCode = f.proofStatus
			body = `{"message":"TEST_PRIVATE"}`
			break
		}
		if viewer {
			body = `{"id":12,"type":"User"}`
		} else if auth == "Bearer TEST_OWNER" || auth == "Bearer TEST_RENEWED" {
			body = `{"id":11,"type":"User"}`
		} else {
			t.Fatal("unexpected user credential")
		}
	case "/user/installations":
		if f.saml {
			res.Header.Set("X-GitHub-SSO", "required")
			res.StatusCode = 403
		}
		body = `{"installations":[]}`
		if !second {
			next()
			break
		}
		kind, id := "User", 11
		if f.org {
			kind, id = "Organization", 22
		}
		permission, selection := "read", "selected"
		if f.overprivileged {
			permission = "write"
		}
		if f.all {
			selection = "all"
		}
		body = fmt.Sprintf(`{"installations":[{"id":42,"app_id":123,"target_id":%d,"target_type":"%s",
   "account":{"id":%d,"type":"%s","login":"acme"},"repository_selection":"%s",
   "permissions":{"actions":"%s","metadata":"read"}}]}`, id, kind, id, kind, selection, permission)
	case "/user/memberships/orgs":
		if viewer || r.URL.Query().Get("state") != "active" {
			t.Fatal("wrong membership check")
		}
		body = `[{"state":"active","role":"admin","organization":{"id":20}}]`
		if !second {
			next()
		} else if f.admin {
			body = `[{"state":"active","role":"admin","organization":{"id":22}}]`
		}
	case "/user/installations/42/repositories":
		body = `{"repositories":[]}`
		if !second {
			next()
			break
		}
		if f.hideRepo || viewer && !f.viewerAccess {
			break
		}
		id := 11
		if f.org {
			id = 22
		}
		body = fmt.Sprintf(`{"repositories":[{"id":7,"full_name":"acme/web","owner":{"id":%d},"permissions":{"pull":true}}]}`, id)
	case "/app/installations/42/access_tokens":
		parts := strings.Split(strings.TrimPrefix(auth, "Bearer "), ".")
		if len(parts) != 3 {
			t.Fatal("missing App JWT")
		}
		hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		sig, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil || rsa.VerifyPKCS1v15(&f.key.PublicKey, crypto.SHA256, hash[:], sig) != nil {
			t.Fatal("invalid App JWT")
		}
		var req struct {
			IDs         []int64 `json:"repository_ids"`
			Permissions map[string]string
		}
		if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&req) != nil || !ghReadOnly(req.Permissions) || len(req.IDs) != 1 || req.IDs[0] != 7 {
			t.Fatal("broad mint")
		}
		res.StatusCode = 201
		body = `{"token":"TEST_SCOPED","repositories":[{"id":7}],"permissions":{"actions":"read","metadata":"read"}}`
	case "/repos/acme/web/actions/runs":
		if auth != "Bearer TEST_SCOPED" || r.URL.Query().Get("created") == "" {
			t.Fatal("unscoped run list")
		}
		if f.throttle {
			res.StatusCode = 429
			res.Header.Set("Retry-After", "180")
			break
		}
		body = fmt.Sprintf(`{"workflow_runs":[{"id":20,"repository":{"id":7},"updated_at":"2026-01-02T10:00:00Z","run_attempt":1,"status":"%s"}]}`, f.status)
	case "/repos/acme/web/actions/runs/20/jobs":
		f.jobCalls++
		if auth != "Bearer TEST_SCOPED" || r.URL.Query().Get("filter") != "all" {
			t.Fatal("invalid jobs request")
		}
		if second {
			if f.failPage {
				res.StatusCode = 502
			}
			body = `{"jobs":[]}`
		} else {
			next()
			body = fmt.Sprintf(`{"jobs":[{"id":99,"run_id":20,"status":"%s","runner_id":123,"created_at":"2026-01-02T09:00:00Z",
    "started_at":"2026-01-02T09:01:00Z","completed_at":"2026-01-02T09:03:00Z","conclusion":"success","html_url":"https://other.example.com"}]}`, f.status)
		}
	default:
		t.Fatal("unexpected provider endpoint")
	}
	res.Body = io.NopCloser(strings.NewReader(body))
	return res, nil
}

func (f *ghFixture) request(member, method, path, body string, status int) *httptest.ResponseRecorder {
	f.t.Helper()
	if !strings.HasPrefix(path, "/connect/") {
		path = "/api/workspaces/" + f.wid + "/github" + path
	}
	r := httptest.NewRequest(method, f.s.Config.Origin+path, strings.NewReader(body))
	r.Header.Set("Origin", f.s.Config.Origin)
	r.Header.Set("Content-Type", "application/json")
	r.AddCookie(&http.Cookie{Name: authCookie, Value: member})
	if v := f.browser[member]; v != "" {
		r.AddCookie(&http.Cookie{Name: ghCookie, Value: v})
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != status {
		f.t.Fatalf("unexpected response %d, want %d", w.Code, status)
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == ghCookie {
			f.browser[member] = c.Value
		}
	}
	return w
}

func (f *ghFixture) start(member string) *url.URL {
	w := f.request(member, "POST", "/connect", "{}", 200)
	var response struct{ URL string }
	if json.Unmarshal(w.Body.Bytes(), &response) != nil {
		f.t.Fatal("invalid connect response")
	}
	u, err := url.Parse(response.URL)
	if err != nil || u.Host != "github.com" || u.Query().Get("state") == "" {
		f.t.Fatal("invalid GitHub URL")
	}
	return u
}

func (f *ghFixture) invalidReturn(member, path string) {
	f.t.Helper()
	before, cookie := f.exchanges, f.browser[member]
	w := f.request(member, "GET", path, "", 303)
	if w.Header().Get("Location") != "/?github=invalid_state" || f.exchanges != before || f.browser[member] != cookie {
		f.t.Fatal("invalid return was reflected, exchanged or disrupted the active flow")
	}
}

func (f *ghFixture) connect(member, via, want string) {
	f.t.Helper()
	u := f.start(member)
	if via != "" {
		before := f.exchanges
		path := via + "?installation_id=42&setup_action=install&state=" + u.Query().Get("state")
		if via == ghCallback {
			path += "&code=unsolicited"
		}
		w := f.request(member, "GET", path, "", 303)
		if f.exchanges != before {
			f.t.Fatal("trusted installation code")
		}
		next, err := w.Result().Location()
		if err != nil || next.Query().Get("state") == u.Query().Get("state") {
			f.t.Fatal("state not rotated")
		}
		u = next
		f.invalidReturn(member, path)
	}
	hash := sha256.Sum256([]byte(f.browser[member]))
	if u.Path != "/login/oauth/authorize" || u.Query().Get("code_challenge") != base64.RawURLEncoding.EncodeToString(hash[:]) {
		f.t.Fatal("invalid PKCE authorization")
	}
	code := "owner"
	if member == f.viewer {
		code = "viewer"
	}
	path := ghCallback + "?state=" + u.Query().Get("state") + "&code=" + code
	w := f.request(member, "GET", path, "", 303)
	if w.Header().Get("Location") != "/?github="+want {
		f.t.Fatalf("unexpected authorization outcome, expected %s", want)
	}
	f.invalidReturn(member, path)
}

func (f *ghFixture) get(member string) ghView {
	f.t.Helper()
	w := f.request(member, "GET", "", "", 200)
	var v ghView
	if json.Unmarshal(w.Body.Bytes(), &v) != nil {
		f.t.Fatal("invalid github response")
	}
	return v
}

func (f *ghFixture) selectRepo() {
	f.t.Helper()
	f.request(f.owner, "POST", "/repos", ghSelectionBody(f.selectionVersion(f.owner), 7), 200)
}

func (f *ghFixture) poll() {
	f.t.Helper()
	if err := f.s.pollGitHub(f.t.Context()); err != nil {
		f.t.Fatal("poll failed")
	}
}

func (f *ghFixture) empty() {
	f.t.Helper()
	err := f.s.fleet(f.t.Context(), f.wid, func(db *sql.DB) error {
		for _, table := range []string{"gh_repos", "gh_runs", "gh_jobs"} {
			var n int
			if db.QueryRow("SELECT count(*) FROM "+table).Scan(&n) != nil || n != 0 {
				f.t.Fatalf("not purged: %s", table)
			}
		}
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

func TestCloudGitHubInstallReturnAndBinding(t *testing.T) {
	f := newGHFixture(t)
	via := "/connect/github/setup"
	u := f.start(f.owner)
	path := via + "?state=" + u.Query().Get("state")
	f.browser[f.viewer] = f.browser[f.owner]
	f.invalidReturn(f.viewer, path+"&installation_id=42")
	pending := f.request(f.owner, "GET", path+"&setup_action=request", "", 303)
	if f.exchanges != 0 || pending.Header().Get("Location") != "/?github=approval_pending" {
		t.Fatal("exchanged pending request")
	}
	f.org = true
	f.admin = false
	f.connect(f.owner, via, "admin_required")
	f.admin = true
	f.all = true
	f.connect(f.owner, via, "selected_required")
	f.all = false
	f.overprivileged = true
	f.connect(f.owner, via, "permission_denied")
	f.overprivileged = false
	f.saml = true
	f.connect(f.owner, via, "saml_required")
	f.saml = false
	f.connect(f.owner, ghCallback, "connected")
	original := f.wid
	f.wid = randomID()
	f.workspace()
	f.connect(f.owner, via, "already_bound")
	if f.get(f.owner).Connected {
		t.Fatal("installation crossed workspaces")
	}
	f.wid = original
	f.selectRepo()
	f.poll()
	f.admin = false
	if v := f.get(f.owner); v.Connected || v.Error != "admin_required" {
		t.Fatal("org visibility granted control")
	}
	f.empty()
}

func TestCloudGitHubGrantsRefreshAndViewer(t *testing.T) {
	f := newGHFixture(t)
	ctx := t.Context()
	f.connect(f.owner, "/connect/github/setup", "connected")
	f.request(f.owner, "POST", "/repos", ghSelectionBody(f.selectionVersion(f.owner), 8), 400)
	f.selectRepo()
	f.poll()
	if v := f.get(f.viewer); v.Connected || len(v.Jobs)+len(v.Repos) != 0 {
		t.Fatal("implicit viewer grant")
	}
	f.request(f.viewer, "POST", "/repos", `{"ids":[]}`, 403)
	f.connect(f.viewer, "", "connected")
	if !f.s.githubAuthorized(ctx, f.viewer, f.wid) || !f.s.githubRepos(ctx, f.viewer, f.wid)["acme/web"] || len(f.get(f.viewer).Jobs) != 1 {
		t.Fatal("verified viewer denied")
	}
	f.viewerAccess = false
	if v := f.get(f.viewer); len(v.Jobs)+len(v.Repos) > 0 || f.s.githubAuthorized(ctx, f.viewer, f.wid) {
		t.Fatal("viewer saw removed repository")
	}
	f.request(f.viewer, "DELETE", "", "{}", 200)
	if !f.get(f.owner).Connected || f.get(f.viewer).Connected {
		t.Fatal("grant isolation")
	}
	f.now = f.now.Add(time.Hour)
	if !f.get(f.owner).Connected || f.refreshes != 1 || !f.get(f.owner).Connected || f.refreshes != 1 {
		t.Fatal("refresh rotation")
	}
	var blob []byte
	if f.s.DB.QueryRow("SELECT credentials FROM gh_grants").Scan(&blob) != nil || bytes.Contains(blob, []byte("TEST_")) {
		t.Fatal("grant not encrypted")
	}
	f.exec("UPDATE gh_grants SET subject=77")
	if v := f.get(f.owner); v.Connected || v.Error != "reauth_required" || len(v.Jobs)+len(v.Repos) != 0 {
		t.Fatal("rebound ciphertext accepted")
	}
	// A local proof failure only hides the history. Explicit owner
	// disconnection must still remove it without relying on that proof.
	f.exec("UPDATE sessions SET authenticated_at=?", f.now.Unix())
	f.request(f.owner, "DELETE", "", ghDisconnectBody(f.selectionVersion(f.owner)), 200)
	f.empty()
}

func TestCloudGitHubJobsAndThrottle(t *testing.T) {
	f := newGHFixture(t)
	f.connect(f.owner, ghCallback, "connected")
	f.selectRepo()
	f.poll()
	v := f.get(f.owner)
	if len(v.Jobs) != 1 || v.Stale || v.Jobs[0].Runner != 0 || v.Jobs[0].Started != 0 || v.Jobs[0].Completed != 0 || v.Jobs[0].Queued == 0 || v.Jobs[0].URL != "https://github.com/acme/web/actions/runs/20/job/99" {
		t.Fatal("queued timing or URL")
	}
	f.status = "in_progress"
	f.failPage = true
	if f.s.pollGitHub(t.Context()) == nil {
		t.Fatal("accepted partial jobs")
	}
	if v = f.get(f.owner); !v.Stale || len(v.Jobs) != 1 || v.Jobs[0].Status != "queued" {
		t.Fatal("partial page committed")
	}
	f.failPage = false
	f.now = f.now.Add(time.Minute)
	f.poll()
	if v = f.get(f.owner); v.Stale || v.Jobs[0].Runner != 123 || v.Jobs[0].Started-v.Jobs[0].Queued != 60 || v.Jobs[0].Completed != 0 {
		t.Fatal("job timing")
	}
	f.status = "completed"
	f.throttle = true
	if f.s.pollGitHub(t.Context()) == nil {
		t.Fatal("missing throttle")
	}
	before := f.calls
	f.now = f.now.Add(2 * time.Minute)
	f.poll()
	if f.calls != before {
		t.Fatal("ignored retry after")
	}
	f.throttle = false
	f.now = f.now.Add(time.Minute)
	f.poll()
	if v = f.get(f.owner); v.Stale || v.Jobs[0].Completed-v.Jobs[0].Started != 120 || v.Jobs[0].Conclusion != "success" {
		t.Fatal("completed timing")
	}
	f.request(f.owner, "DELETE", "", ghDisconnectBody(v.SelectionVersion), 200)
	f.empty()
	if f.get(f.owner).Connected {
		t.Fatal("still connected")
	}
}

func (f *ghFixture) hook(event, id, payload string, tamper bool) {
	f.t.Helper()
	mac := hmac.New(sha256.New, []byte(f.s.Config.WebhookSecret))
	mac.Write([]byte(payload))
	want := 200
	if tamper {
		payload += " "
		want = 401
	}
	r := httptest.NewRequest("POST", f.s.Config.Origin+"/connect/github/webhook", strings.NewReader(payload))
	r.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	r.Header.Set("X-GitHub-Delivery", id)
	r.Header.Set("X-GitHub-Event", event)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != want {
		f.t.Fatalf("hook status %d want %d", w.Code, want)
	}
}

func TestCloudGitHubWebhookLifecycle(t *testing.T) {
	f := newGHFixture(t)
	ctx := t.Context()
	f.connect(f.owner, ghCallback, "connected")
	f.connect(f.viewer, "", "connected")
	f.selectRepo()
	f.poll()
	f.hook("github_app_authorization", "viewer", `{"action":"revoked","sender":{"id":12}}`, false)
	if f.get(f.viewer).Connected || len(f.get(f.owner).Jobs) != 1 {
		t.Fatal("viewer revocation affected owner")
	}
	a, err := f.s.ghLink(ctx, f.wid, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	data := `{ "action":"removed", "installation":{"id":42,"app_id":123},"repositories_removed":[{"id":7}] }`
	f.hook("installation_repositories", "removed", data, true)
	if len(f.get(f.owner).Jobs) != 1 {
		t.Fatal("invalid signature changed fleet")
	}
	f.hook("installation_repositories", "removed", data, false)
	f.empty()
	f.selectRepo()
	f.poll()
	f.hook("installation_repositories", "removed", data, false)
	f.hook("installation_repositories", "new-id", data, false)
	if len(f.get(f.owner).Jobs) != 1 {
		t.Fatal("replayed removal")
	}
	late := ghPoll{s: f.s, a: a, repo: ghRepo{ID: 7}}
	if late.store(ctx, ghRun{ID: 20}, nil, false) == nil {
		t.Fatal("stale poll accepted")
	}
	f.hook("installation", "suspend", `{"action":"suspend","installation":{"id":42,"app_id":123}}`, false)
	f.empty()
	if f.get(f.owner).Connected {
		t.Fatal("suspension ignored")
	}
}
func TestCloudGitHubRejectsSpoofedOrInterruptedSetup(t *testing.T) {
	f := newGHFixture(t)
	f.invalidReturn(f.owner, ghCallback+"?code=TEST_UNTRUSTED")
	setup := "/connect/github/setup?installation_id=88&state="
	u := f.start(f.owner)
	w := f.request(f.owner, "GET", setup+u.Query().Get("state"), "", 303)
	next, err := w.Result().Location()
	if err != nil {
		t.Fatal("missing authorization redirect")
	}
	path := ghCallback + "?state=" + next.Query().Get("state") + "&code=owner"
	w = f.request(f.owner, "GET", path, "", 303)
	if w.Header().Get("Location") != "/?github=installation_unavailable" || f.get(f.owner).Connected {
		t.Fatal("trusted spoofed installation")
	}
	u = f.start(f.owner)
	f.request(f.owner, "DELETE", "", "{}", 200)
	f.invalidReturn(f.owner, setup+u.Query().Get("state"))
	u = f.start(f.owner)
	f.now = f.now.Add(11 * time.Minute)
	f.invalidReturn(f.owner, setup+u.Query().Get("state"))
}

func TestCloudGitHubMembershipAndExport(t *testing.T) {
	f := newGHFixture(t)
	ctx := t.Context()
	f.connect(f.owner, ghCallback, "connected")
	f.selectRepo()
	f.poll()
	f.connect(f.viewer, "", "connected")
	for _, access := range []bool{true, false} {
		f.viewerAccess = access
		value, err := f.s.githubExport(ctx, f.viewer, f.wid)
		if err != nil {
			t.Fatal(err)
		}
		v := value.(ghView)
		if (len(v.Repos) == 1) != access || (len(v.Jobs) == 1) != access {
			t.Fatal("export leaked or omitted enabled repository")
		}
		data, err := json.Marshal(v)
		if err != nil || bytes.Contains(data, []byte("TEST_")) || bytes.Contains(data, []byte("credentials")) {
			t.Fatal("unsafe export")
		}
	}
	f.exec("DELETE FROM members WHERE user_id=?", f.viewer)
	f.request(f.viewer, "GET", "", "", 403)
	f.exec("INSERT INTO members(workspace_id,user_id,role) VALUES(?,?,?)", f.wid, f.viewer, "viewer")
	if f.get(f.viewer).Connected {
		t.Fatal("grant survived membership removal")
	}
	f.request(f.owner, "POST", "/repos", ghSelectionBody(f.selectionVersion(f.owner)), 200)
	f.empty()
	f.start(f.owner) // An outstanding flow must also be removed.
	tx, err := f.s.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := teamTombstone(ctx, tx, f.wid, f.owner, f.now.Unix()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"gh_grants", "gh_links", "gh_budget", "gh_flows"} {
		var n int
		if err := f.s.DB.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != 0 {
			t.Fatal("workspace access survived deletion")
		}
	}
}

func TestCloudGitHubPollBudget(t *testing.T) {
	f := newGHFixture(t)
	f.connect(f.owner, ghCallback, "connected")
	f.selectRepo()
	f.exec("INSERT INTO gh_budget(workspace,minute,spent) VALUES(?,?,?)", f.wid, f.now.Unix()/60, 1200)
	if f.s.pollGitHub(t.Context()) == nil || f.jobCalls != 0 {
		t.Fatal("poll exceeded budget")
	}
	if v := f.get(f.owner); !v.Connected || !v.Stale || v.Error != "rate_limited" {
		t.Fatal("missing stale signal")
	}
	f.now = f.now.Add(62 * time.Minute)
	f.poll()
	if len(f.get(f.owner).Jobs) != 1 {
		t.Fatal("poll failed to resume after budget reset")
	}
}

func (f *ghFixture) export(member string, want int) historyExport {
	f.t.Helper()
	r := httptest.NewRequest("GET", f.s.Config.Origin+"/api/workspaces/"+f.wid+"/export", nil)
	r.AddCookie(&http.Cookie{Name: authCookie, Value: member})
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != want {
		f.t.Fatalf("export status %d, want %d", w.Code, want)
	}
	var h historyExport
	if want == 200 && !decodeHistory(w.Body.Bytes(), &h) {
		f.t.Fatal("export cannot be read offline")
	}
	if !h.Connected && (h.LastSync != 0 || len(h.Jobs)+len(h.Repos) != 0 ||
		strings.Contains(w.Body.String(), "acme/web") || strings.Contains(w.Body.String(), "TEST_")) {
		f.t.Fatal("export exposed private GitHub data")
	}
	return h
}

func TestCloudGitHubAmbiguousRefresh(t *testing.T) {
	f := newGHFixture(t)
	ctx := t.Context()
	f.connect(f.owner, ghCallback, "connected")
	f.selectRepo()
	f.poll()
	prior, err := f.s.ghLink(ctx, f.wid, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Hour)
	f.exec("UPDATE sessions SET authenticated_at=?", f.now.Unix())
	f.connect(f.viewer, "", "connected")
	f.refreshLost = true
	if v := f.get(f.owner); !v.Stale || v.Connected || v.Error != "github_unavailable" || len(v.Repos)+len(v.Jobs) != 0 {
		t.Fatal("lost response must hide private results")
	}
	if f.s.ghCurrent(ctx, prior) {
		t.Fatal("in-flight proof survived an ambiguous refresh")
	}
	f.now = f.now.Add(time.Minute)
	for _, member := range []string{f.owner, f.viewer} {
		v := f.get(member)
		if v.Connected || !v.Stale || v.Error != "reauth_required" || len(v.Repos)+len(v.Jobs) != 0 ||
			f.s.githubAuthorized(ctx, member, f.wid) || len(f.s.githubRepos(ctx, member, f.wid)) != 0 {
			t.Fatal("unproven owner grant exposed data")
		}
	}
	if f.s.ghCurrent(ctx, prior) {
		t.Fatal("stale proof still usable")
	}
	if h := f.export(f.owner, 200); h.Connected || !h.Stale || h.Problem != "reauth_required" {
		t.Fatal("unavailable GitHub history must be explicit")
	}
	before := f.calls
	f.poll()
	if f.calls != before || f.refreshes != 2 {
		t.Fatal("retried a rejected single-use credential")
	}
	f.refreshUsed = false
	f.connect(f.owner, "", "connected")
	if v := f.get(f.owner); !v.Connected || len(v.Repos) != 1 || !v.Repos[0].Enabled || len(v.Jobs) != 1 || v.Jobs[0].ID != 99 {
		t.Fatal("reauthorization lost selection or history")
	}
	if f.s.ghCurrent(ctx, prior) {
		t.Fatal("old proof revived after reauthorization")
	}
}

func TestCloudGitHubStaleViewer(t *testing.T) {
	f := newGHFixture(t)
	f.connect(f.owner, ghCallback, "connected")
	f.selectRepo()
	f.poll()
	f.connect(f.viewer, "", "connected")
	f.now = f.now.Add(time.Hour)
	f.exec("UPDATE sessions SET authenticated_at=?", f.now.Unix())
	f.refreshUsed = true
	if v := f.get(f.viewer); !v.Stale || v.Error != "reauth_required" || len(v.Repos)+len(v.Jobs) > 0 {
		t.Fatal("stale viewer saw private results")
	}
	f.refreshUsed = false
	if v := f.get(f.owner); !v.Connected || len(v.Jobs) != 1 {
		t.Fatal("viewer refresh failure affected the owner")
	}
	f.connect(f.viewer, "", "connected")
	if v := f.get(f.viewer); !v.Connected || len(v.Jobs) != 1 {
		t.Fatal("viewer could not reauthorize")
	}
}

func TestCloudGitHubRevocationWhileStale(t *testing.T) {
	for _, action := range []string{"disconnect", "revoked", "suspend", "deleted"} {
		t.Run(action, func(t *testing.T) {
			f := newGHFixture(t)
			f.connect(f.owner, ghCallback, "connected")
			f.selectRepo()
			f.poll()
			// The process stopped after exchanging the old refresh token.
			f.refreshUsed = true
			f.now = f.now.Add(time.Hour)
			f.exec("UPDATE sessions SET authenticated_at=?", f.now.Unix())
			if v := f.get(f.owner); !v.Stale || v.Error != "reauth_required" {
				t.Fatal("expected stale grant")
			}
			if _, err := f.s.ghLink(t.Context(), f.wid, f.owner); err != nil {
				t.Fatal("lost installation binding")
			}
			switch action {
			case "disconnect":
				f.request(f.owner, "DELETE", "", ghDisconnectBody(f.selectionVersion(f.owner)), 200)
			case "revoked":
				f.hook("github_app_authorization", action, `{"action":"revoked","sender":{"id":11}}`, false)
			default:
				f.hook("installation", action, fmt.Sprintf(`{"action":%q,"installation":{"id":42,"app_id":123}}`, action), false)
			}
			f.empty()
			if v := f.get(f.owner); v.Connected || v.Stale || v.Error != "" {
				t.Fatal("stale binding survived revocation")
			}
		})
	}
}

func TestCloudGitHubFleetOnlyExport(t *testing.T) {
	f := newGHFixture(t)
	ctx := t.Context()
	f.connect(f.owner, ghCallback, "connected")
	f.selectRepo()
	f.poll()
	if err := f.s.fleet(ctx, f.wid, func(db *sql.DB) error {
		id := randomID()
		now := f.now.Unix()
		if _, err := db.Exec(`INSERT INTO devices(id,alias,mode,os,arch,last_seen,discovery,runners)
 VALUES(?,'build-1','ci','linux','amd64',?,'known','[{"repo":"acme/web","id":123}]')`, id, now); err != nil {
			return err
		}
		_, err := db.Exec("INSERT INTO device_samples(device_id,minute,at,cpu_pct) VALUES(?,?,?,21)", id, now/60, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.export(f.viewer, 403)
	for _, tc := range []struct {
		status int
		code   string
	}{{502, "github_unavailable"}, {429, "rate_limited"}} {
		f.proofStatus = tc.status
		h := f.export(f.owner, 200)
		if h.Connected || !h.Stale || h.Problem != tc.code || len(h.Devices) != 1 ||
			h.Devices[0].Alias != "build-1" || len(h.Devices[0].Samples) != 1 {
			t.Fatal("missing fleet history or GitHub availability status")
		}
	}
	f.now = f.now.Add(2 * time.Minute)
	f.proofStatus = 0
	if h := f.export(f.owner, 200); !h.Connected || len(h.Repos) != 1 || len(h.Jobs) != 1 {
		t.Fatal("outage lost authorized history")
	}
	f.proofStatus = 502
	f.onProof = func() { f.now = f.now.Add(11 * time.Minute) }
	f.export(f.owner, 403)
	f.onProof = func() { f.exec("DELETE FROM sessions") }
	f.exec("UPDATE sessions SET authenticated_at=?", f.now.Unix())
	f.export(f.owner, 403)
}

func TestCloudGitHubRetentionDuringBackoff(t *testing.T) {
	f := newGHFixture(t)
	ctx := t.Context()
	f.connect(f.owner, "/connect/github/setup", "connected")
	f.selectRepo()
	f.poll()
	now := f.s.Now().Unix()
	if _, err := f.s.DB.Exec("UPDATE gh_links SET retry=?", now+86400); err != nil {
		t.Fatal(err)
	}
	if err := f.s.fleet(ctx, f.wid, func(db *sql.DB) error {
		if _, err := db.Exec("UPDATE gh_runs SET open=0,updated=?", now-31*86400); err != nil {
			return err
		}
		var count int
		if err := db.QueryRow("SELECT count(*) FROM gh_jobs").Scan(&count); err != nil || count == 0 {
			t.Fatal("missing fixture jobs")
		}
		_, err := db.Exec("INSERT INTO gh_runs VALUES(7,800,?,1,1),(7,801,?,1,0)", now-31*86400, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.s.pressure.storageFull.Store(true)
	if err := f.s.maintenance(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.s.fleet(ctx, f.wid, func(db *sql.DB) error {
		var jobs, runs int
		if err := db.QueryRow("SELECT (SELECT count(*) FROM gh_jobs),count(*) FROM gh_runs").Scan(&jobs, &runs); err != nil {
			return err
		}
		if jobs != 0 || runs != 2 {
			t.Fatal("expired jobs retained or active runs deleted")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCloudGitHubKeyChangePreservesHistory(t *testing.T) {
	f := newGHFixture(t)
	f.connect(f.owner, ghCallback, "connected")
	f.selectRepo()
	f.poll()
	f.connect(f.viewer, "", "connected")
	// A different serialized key makes prior ciphertext unreadable locally.
	// It says nothing about the provider's installation or user permissions.
	original := f.s.Config.AppPrivateKey
	f.s.Config.AppPrivateKey += "\n"
	before := f.calls
	if err := f.s.pollGitHub(t.Context()); !errors.Is(err, ghReauth) {
		t.Fatal("local key failure treated as permission denial")
	}
	for _, member := range []string{f.owner, f.viewer} {
		v := f.get(member)
		if v.Connected || !v.Stale || v.Error != "reauth_required" || len(v.Repos)+len(v.Jobs) != 0 {
			t.Fatal("local key change must preserve binding and hide results")
		}
	}
	if f.calls != before {
		t.Fatal("sent unverified credentials upstream")
	}
	f.s.Config.AppPrivateKey = original
	for _, member := range []string{f.owner, f.viewer} {
		if v := f.get(member); !v.Connected || len(v.Jobs) != 1 || len(v.Repos) != 1 || !v.Repos[0].Enabled {
			t.Fatal("local key change deleted repository selection or history")
		}
	}
}
