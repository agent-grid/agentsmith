package keeper

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

const (
	fakeToken     = "ghs_FAKEINSTALLATIONTOKEN"
	fakeAzure     = "FAKE-MANAGEMENT-BEARER"
	fakeVault     = "FAKE-VAULT-BEARER"
	fakeDashboard = "ask_FAKEDASHBOARDTOKEN0000000000000000"
)

var testKey = sync.OnceValue(func() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
})

// world is GitHub, the vault, the dashboard and the clock of one test. A
// request nobody expects fails the test.
type world struct {
	t *testing.T
	k *keeper
	f File

	mu      sync.Mutex
	now     time.Time
	runners []ghRunner
	holds   any // the dashboard's structuredContent; nil: HTTP 500
	power   map[string]string
	times   map[string]string // the shutdown schedule Azure has, by path
	azure   []string          // "METHOD path" of the schedules
	asked   []string          // "METHOD path" at GitHub
	fail    map[string]int    // status for "METHOD path", instead of an answer
	lose    map[string]bool   // done, but the answer is lost
	before  func(what string)
	pings   int               // at the outside alarm
	deaf    bool              // a write is answered with success and changes nothing
	granted string            // the right the token gets; "" is what was asked for
	more    map[string]string // and others that nobody asked for
	life    time.Duration     // of the token
	header  map[string]string // of an answer that fails
	cut     bool              // and its body is cut off
	link    string            // of the runner list
	loadErr error             // the list can't be used
	raw     string            // the dashboard's whole answer, instead of holds
	slow    map[string]bool   // by VM or "METHOD path": no answer until the asker gives up
	live    time.Time         // since then the real time passes, too
	log     strings.Builder
}

func (w *world) load() (File, error) { w.mu.Lock(); defer w.mu.Unlock(); return w.f, w.loadErr }

func (w *world) clock() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.live.IsZero() {
		return w.now
	}
	return w.now.Add(time.Since(w.live))
}

func (w *world) Write(p []byte) (int, error) { w.mu.Lock(); defer w.mu.Unlock(); return w.log.Write(p) }

func gh(r Runner) ghRunner {
	out := ghRunner{ID: r.GitHubID, Name: r.Name, Labels: ghLabels{}}
	return relabel(out, r.Labels)
}

func relabel(r ghRunner, labels []string) ghRunner {
	r.Labels = ghLabels{}
	for _, l := range labels {
		r.Labels = append(r.Labels, struct {
			Name string `json:"name"`
			Type string `json:"type"`
		}{l, "custom"})
	}
	return r
}

func newWorld(t *testing.T, act bool) *world {
	t.Helper()
	w := &world{t: t, f: testFile(t), now: t0, power: map[string]string{}, times: map[string]string{}, fail: map[string]int{}, lose: map[string]bool{}, life: time.Hour, slow: map[string]bool{}}
	w.f.Act = act
	for _, m := range w.f.Machines {
		w.setClock(m, "1400")
		for _, r := range m.Runners {
			w.runners = append(w.runners, gh(r))
		}
	}
	w.runners = append(w.runners, gh(Runner{GitHubID: 900, Name: "other", Labels: []string{"linux"}}))
	w.setHolds()
	srv := testutil.NewServer(t, w)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(fakeDashboard), 0o600); err != nil {
		t.Fatal(err)
	}
	address, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	key := &vault{keyID: w.f.GitHub.VaultKeyID, base: srv.URL, http: newHTTP(requestTimeout),
		token: func(context.Context, string) (string, error) { return fakeVault, nil }}
	server := &holdReader{url: address, tokenFile: tokenFile, http: newHTTP(requestTimeout)}
	w.k = &keeper{common: common{load: w.load, first: w.f, act: act, waits: &waits{}, holds: server.read, now: w.clock, limits: usual, log: slog.New(slog.NewTextHandler(w, nil))},
		power: func(ctx context.Context, id string) (string, error) {
			w.mu.Lock()
			slow := w.slow[id]
			w.mu.Unlock()
			if slow {
				<-ctx.Done()
			}
			w.mu.Lock()
			defer w.mu.Unlock()
			if p := w.power[id]; p != "" {
				return p, nil
			}
			return "", errGitHub
		},
		gh: &labelClient{base: srv.URL, org: "acme", app: "123", install: 456, write: act, sign: key.sign, http: newHTTP(requestTimeout), now: w.clock},
	}
	w.k.times = &renewer{shutdown: &shutdownClient{base: srv.URL, http: newHTTP(requestTimeout), token: func(context.Context, string) (string, error) { return fakeAzure, nil }}}
	w.share()
	alarmFile := filepath.Join(t.TempDir(), "alarm")
	if err := os.WriteFile(alarmFile, []byte("https://alarm.example.com/ping/FAKE-ID"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := newHTTP(requestTimeout) // as in the program, but for where it goes
	outside.Transport = toFake{address, outside.Transport}
	w.k.alarm = &alarm{file: alarmFile, http: outside}
	return w
}

// setHolds is what the dashboard answers from now on.
func (w *world) setHolds(holds ...Hold) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if holds == nil {
		holds = []Hold{}
	}
	w.holds = &Holds{AsOf: w.now, Complete: true, LastDecisionAt: w.now, HoldLabel: "stop-hold", Holds: holds}
}

func (w *world) advance(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.now = w.now.Add(d)
	if h, ok := w.holds.(*Holds); ok {
		next := *h
		next.AsOf, next.LastDecisionAt = w.now, w.now
		w.holds = &next
	}
}

// round is one of each loop, first that for the shutdown times.
func (w *world) round() bool { w.t.Helper(); w.renew(); return w.k.round(context.Background()) }

// online is the check, with an Azure that knows all power states.
func (w *world) online() (found, error) {
	for _, m := range w.k.first.Machines {
		if w.power[m.AzureID] == "" {
			w.power[m.AzureID] = "running"
		}
	}
	return w.k.online(context.Background())
}

// renew is a round for the shutdown times.
func (w *world) renew() { w.share(); w.k.times.round(context.Background()) }

// share gives the renewer what a test changed in the keeper.
func (w *world) share() {
	own := w.k.common
	own.told, own.telling = w.k.times.told, nil
	w.k.times.common = own
}

// labels is what GitHub has for a runner now.
func (w *world) labels(id int64) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, l := range w.runners[w.at(id)].Labels {
		out = append(out, l.Name)
	}
	return out
}

func (w *world) at(id int64) int {
	return slices.IndexFunc(w.runners, func(r ghRunner) bool { return r.ID == id })
}

func (w *world) put(id int64, labels ...string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.runners[w.at(id)] = relabel(w.runners[w.at(id)], labels)
}

// puts is every label write that reached GitHub.
func (w *world) puts() (out []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, a := range w.asked {
		if strings.HasPrefix(a, "PUT ") {
			out = append(out, a)
		}
	}
	return out
}

func (w *world) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	what := r.Method + " " + r.URL.Path
	reply := func(v any) {
		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(v)
	}
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	want := func(token string) {
		if bearer != token {
			w.t.Errorf("%s with another credential", what)
		}
	}
	switch {
	case r.URL.Path == "/mcp":
		want(fakeDashboard)
		if !strings.Contains(string(body), `"scaler_holds"`) {
			w.t.Errorf("asked the dashboard %s", body)
		}
		if w.before != nil {
			w.before(what)
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.holds == nil {
			http.Error(rw, fakeDashboard, 500)
			return
		}
		if w.raw != "" {
			fmt.Fprint(rw, w.raw)
			return
		}
		reply(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"isError": false, "structuredContent": w.holds}})
		return
	case r.URL.Path == "/ping/FAKE-ID":
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" || len(body) != 0 {
			w.t.Errorf("a ping by %s, signed in: %t, %d bytes", r.Method, r.Header.Get("Authorization") != "", len(body))
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		w.pings++
		if status := w.fail[what]; status != 0 {
			rw.Header().Set("Location", testutil.FakeURL(r)+"/elsewhere")
			rw.WriteHeader(status)
		}
		return
	case strings.HasPrefix(r.URL.Path, "/subscriptions/"):
		want(fakeAzure)
		w.schedule(rw, r, what, body)
		return
	case strings.HasPrefix(r.URL.Path, "/keys/"):
		want(fakeVault)
		if status := w.fail["POST /keys"]; status != 0 {
			http.Error(rw, "the body says "+fakeVault, status)
			return
		}
		w.sign(what, r, body, reply)
		return
	}
	if w.before != nil {
		w.before(what)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.asked = append(w.asked, what)
	if w.slow[what] {
		w.mu.Unlock()
		<-r.Context().Done()
		w.mu.Lock()
		return
	}
	if status := w.fail[what]; status != 0 {
		for k, v := range w.header {
			rw.Header().Set(k, v)
		}
		if w.cut {
			rw.Header().Set("Content-Length", "100000")
			rw.WriteHeader(status)
			return
		}
		http.Error(rw, "the body says "+fakeToken, status)
		return
	}
	lost := func() bool {
		if w.lose[what] {
			rw.Header().Set("Content-Length", "100000")
			fmt.Fprint(rw, "{")
		}
		return w.lose[what]
	}
	if what == "POST /app/installations/456/access_tokens" {
		w.checkJWT(bearer)
		var ask struct {
			Permissions map[string]string `json:"permissions"`
		}
		_ = json.Unmarshal(body, &ask)
		right := map[bool]string{true: "write", false: "read"}[w.k.act]
		if len(ask.Permissions) != 1 || ask.Permissions["organization_self_hosted_runners"] != right {
			w.t.Errorf("asked for the rights %v, want only %q on runners", ask.Permissions, right)
		}
		if w.granted != "" {
			right = w.granted
		}
		rw.WriteHeader(http.StatusCreated)
		rights := map[string]string{"organization_self_hosted_runners": right, "metadata": "read"}
		maps.Copy(rights, w.more)
		reply(map[string]any{"token": fakeToken, "expires_at": w.now.Add(w.life), "permissions": rights})
		return
	}
	want(fakeToken)
	path, ours := strings.CutPrefix(r.URL.Path, "/orgs/acme/actions/runners")
	if !ours {
		w.t.Errorf("unexpected request %s", what)
		rw.WriteHeader(http.StatusTeapot)
		return
	}
	if path == "" && r.Method == http.MethodGet {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		size, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		from := min((page-1)*size, len(w.runners))
		if !lost() {
			rw.Header().Set("Link", w.link)
			reply(map[string]any{"total_count": len(w.runners), "runners": w.runners[from:min(from+size, len(w.runners))]})
		}
		return
	}
	id, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/labels"), 10, 64)
	i := w.at(id)
	switch {
	case i < 0:
		http.NotFound(rw, r)
	case r.Method == http.MethodGet && !strings.HasSuffix(path, "/labels"):
		reply(w.runners[i])
	case r.Method == http.MethodPut && strings.HasSuffix(path, "/labels"):
		var set struct {
			Labels []string `json:"labels"`
		}
		_ = json.Unmarshal(body, &set)
		if !w.deaf {
			w.runners[i] = relabel(w.runners[i], set.Labels)
		}
		if !lost() {
			reply(map[string]any{"total_count": len(set.Labels), "labels": w.runners[i].Labels})
		}
	default:
		w.t.Errorf("unexpected request %s", what)
		rw.WriteHeader(http.StatusTeapot)
	}
}

func schedulePath(m Machine) string { p, _, _ := strings.Cut(scheduleURL(m.AzureID), "?"); return p }

// setClock gives a machine a whole schedule, with fields the keeper doesn't know.
func (w *world) setClock(m Machine, clock string) {
	w.times[schedulePath(m)] = `{"id":"` + schedulePath(m) + `","name":"x","type":"microsoft.devtestlab/schedules","location":"westus2","tags":{"a":"b"},` +
		`"properties":{"status":"Enabled","taskType":"ComputeVmShutdownTask","dailyRecurrence":{"time":"` + clock + `"},"timeZoneId":"UTC",` +
		`"notificationSettings":{"status":"Disabled","timeInMinutes":30},"targetResourceId":"` + m.AzureID + `","newField":[1,2],` +
		`"createdDate":"2026-12-01T00:00:00Z","provisioningState":"Succeeded","uniqueIdentifier":"u"}}`
}

func (w *world) schedule(rw http.ResponseWriter, r *http.Request, what string, body []byte) {
	if w.before != nil {
		w.before(what)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.azure = append(w.azure, what)
	if r.URL.RawQuery != "api-version=2018-09-15" || r.Method != http.MethodGet && r.Method != http.MethodPut {
		w.t.Errorf("unexpected request %s?%s", what, r.URL.RawQuery)
	}
	if w.slow[what] {
		w.mu.Unlock()
		<-r.Context().Done()
		w.mu.Lock()
		return
	}
	if status := w.fail[what]; status != 0 {
		http.Error(rw, "the body says "+fakeAzure, status)
		return
	}
	if w.times[r.URL.Path] == "" {
		http.Error(rw, `{"error":{"code":"ResourceNotFound"}}`, http.StatusNotFound)
		return
	}
	if r.Method == http.MethodPut {
		var doc struct {
			Properties struct {
				Daily struct{ Time string } `json:"dailyRecurrence"`
			} `json:"properties"`
		}
		_ = json.Unmarshal(body, &doc)
		for _, m := range w.f.Machines {
			if schedulePath(m) != r.URL.Path {
				continue
			}
			// All of the schedule but the time and what Azure sets itself.
			old := w.times[r.URL.Path]
			w.setClock(m, doc.Properties.Daily.Time)
			var sent, want map[string]any
			_ = json.Unmarshal(body, &sent)
			_ = json.Unmarshal([]byte(w.times[r.URL.Path]), &want)
			for _, k := range []string{"id", "name", "type"} {
				delete(want, k)
			}
			for _, k := range []string{"createdDate", "provisioningState", "uniqueIdentifier"} {
				delete(want["properties"].(map[string]any), k)
			}
			if !reflect.DeepEqual(sent, want) {
				w.t.Errorf("sent %s", body)
			}
			if w.deaf {
				w.times[r.URL.Path] = old
			}
		}
		if w.lose[what] {
			rw.Header().Set("Content-Length", "100000")
		}
	}
	fmt.Fprint(rw, w.times[r.URL.Path])
}

// moves is every write of a shutdown time.
func (w *world) moves() (n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, a := range w.azure {
		if strings.HasPrefix(a, "PUT ") {
			n++
		}
	}
	return n
}

func (w *world) sign(what string, r *http.Request, body []byte, reply func(any)) {
	keyID := w.f.GitHub.VaultKeyID
	if !strings.HasSuffix(keyID+"/sign", r.URL.Path) || r.Method != http.MethodPost || r.URL.RawQuery != "api-version="+vaultVersion {
		w.t.Errorf("unexpected request %s", what)
	}
	var ask struct{ Alg, Value string }
	_ = json.Unmarshal(body, &ask)
	digest, _ := base64.RawURLEncoding.DecodeString(ask.Value)
	signature, err := rsa.SignPKCS1v15(rand.Reader, testKey(), crypto.SHA256, digest)
	if err != nil || ask.Alg != "RS256" {
		w.t.Errorf("sign %q: %v", ask.Alg, err)
	}
	reply(map[string]string{"kid": keyID, "value": base64.RawURLEncoding.EncodeToString(signature)})
}

func (w *world) checkJWT(jwt string) {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		w.t.Errorf("a JWT of %d parts", len(parts))
		return
	}
	signature, _ := base64.RawURLEncoding.DecodeString(parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&testKey().PublicKey, crypto.SHA256, digest[:], signature); err != nil {
		w.t.Error("the JWT is not signed by the App's key")
	}
	raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		Iat, Exp int64
		Iss      string
	}
	if json.Unmarshal(raw, &claims) != nil || claims.Iss != "123" || claims.Exp-claims.Iat > 600 || claims.Iat >= w.now.Unix() {
		w.t.Errorf("claims %s", raw)
	}
}

// toFake sends what is meant for another host to the fake.
type toFake struct {
	to  *url.URL
	via http.RoundTripper
}

func (f toFake) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host, r.URL.Path = f.to.Scheme, f.to.Host, f.to.Path+r.URL.Path
	return f.via.RoundTrip(r)
}
