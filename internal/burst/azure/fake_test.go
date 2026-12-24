package azure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/burst"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// Every value here is made up.
const (
	testZero    = "00000000-0000-0000-0000-000000000000"
	testInstall = "0123456789"
	otherInst   = "9876543210"
	testRow     = "aaaaaaaaaaaa"
	testSecret  = "FAKE-CLIENT-SECRET"
	testToken   = "FAKE-BEARER-TOKEN"
	testJIT     = "FAKE-JIT-CONFIG"
	group       = "/subscriptions/" + testZero + "/resourceGroups/example"
	vmsPath     = group + "/providers/Microsoft.Compute/virtualMachines"
	disksPath   = group + "/providers/Microsoft.Compute/disks"
	nicsPath    = group + "/providers/Microsoft.Network/networkInterfaces"
	addrsPath   = group + "/providers/Microsoft.Network/publicIPAddresses"
	imagePath   = group + "/providers/Microsoft.Compute/galleries/ci/images/runner/versions/1.0.0"
	subnetPath  = group + "/providers/Microsoft.Network/virtualNetworks/burst/subnets/default"
	tokenPath   = "/" + testZero + "/oauth2/v2.0/token"
)

var (
	testName = burst.VMName(testInstall, testRow)
	testNow  = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	testSpec = burst.VMSpec{Name: testName, Expires: testNow.Add(3 * time.Hour), JITConfig: burst.NewSecret(testJIT)}
)

func testConfig() Config {
	return Config{InstallID: testInstall, SubscriptionID: testZero, TenantID: testZero, ClientID: testZero,
		ResourceGroup: "example", Region: "example", SubnetID: subnetPath, ImageID: imagePath}
}

type request struct {
	Method, Path, Query, Auth, IfNoneMatch, Body string
}

// fake stands in for both Azure hosts. A path without a handler fails the
// test, so a request nobody expected can't pass unseen.
type fake struct {
	t        *testing.T
	url      string
	mu       sync.Mutex
	requests []request
	handlers map[string]http.HandlerFunc // "METHOD path"
	now      time.Time
}

func newFake(t *testing.T) (*fake, *Provider) {
	t.Helper()
	f := &fake{t: t, handlers: map[string]http.HandlerFunc{}, now: testNow}
	srv := testutil.NewServer(t, f)
	t.Cleanup(srv.Close)
	f.url = srv.URL
	f.on("POST", tokenPath, reply(200, tokenBody(testToken, 3600)))
	p, err := New(testConfig(), testSecret)
	if err != nil {
		t.Fatal(err)
	}
	p.login, p.management = srv.URL, srv.URL
	p.now = func() time.Time { return f.now }
	return f, p
}

func (f *fake) on(method, path string, h http.HandlerFunc) { f.handlers[method+" "+path] = h }

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, request{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), r.Header.Get("If-None-Match"), string(body)})
	f.mu.Unlock()
	h := f.handlers[r.Method+" "+r.URL.Path]
	if h == nil {
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
		return
	}
	h(w, r)
}

// sent is every request with this method, tokens left out.
func (f *fake) sent(method string) (out []request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.requests {
		if r.Method == method && r.Path != tokenPath {
			out = append(out, r)
		}
	}
	return out
}

func (f *fake) tokens() (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.requests {
		if r.Path == tokenPath {
			n++
		}
	}
	return n
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// inTurn answers with each handler once, then repeats the last.
func inTurn(hs ...http.HandlerFunc) http.HandlerFunc {
	var mu sync.Mutex
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		h := hs[0]
		if len(hs) > 1 {
			hs = hs[1:]
		}
		mu.Unlock()
		h(w, r)
	}
}

// failure is an Azure error whose message repeats every secret, as an answer
// that echoes the request would.
func failure(status int, code string) http.HandlerFunc {
	return failureText(status, code, "refused")
}

func failureText(status int, code, message string) http.HandlerFunc {
	b, _ := json.Marshal(map[string]any{"error": map[string]string{"code": code,
		"message": strings.Join([]string{message, testSecret, testToken, testJIT}, " ")}})
	return reply(status, string(b))
}

// hangUp drops the connection after the request was read: the client can't
// know what became of it.
func hangUp(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

// cutOff sends the status and loses the rest of the body.
func cutOff(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "{")
	}
}

func redirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, testutil.FakeURL(r)+"/elsewhere", http.StatusTemporaryRedirect)
}

func oversized(w http.ResponseWriter, _ *http.Request) {
	_, _ = io.WriteString(w, `{"pad":"`)
	_, _ = io.WriteString(w, strings.Repeat("x", maxBody))
	_, _ = io.WriteString(w, `"}`)
}

func tokenBody(token string, seconds int) string {
	return fmt.Sprintf(`{"token_type":"Bearer","expires_in":%d,"access_token":%q}`, seconds, token)
}

func vmBody(name, state string) string {
	return fmt.Sprintf(`{"name":%q,"tags":{"agentsmith-burst":%q,"agentsmith-vm":%q,"agentsmith-expires":"2030-01-02T06:04:05Z"},"properties":{"provisioningState":%q}}`,
		name, testInstall, testRow, state)
}

func page(next string, items ...string) string {
	return fmt.Sprintf(`{"value":[%s],"nextLink":%q}`, strings.Join(items, ","), next)
}

// wantErr checks code ("" for no error) and Definite, and that the error is a
// *burst.CloudError that shows no secret.
func wantErr(t *testing.T, err error, code string, definite bool) {
	t.Helper()
	if code == "" {
		if err != nil {
			t.Fatalf("got %v, want no error", err)
		}
		return
	}
	var ce *burst.CloudError
	if !errors.As(err, &ce) {
		t.Fatalf("got %T %v, want a CloudError", err, err)
	}
	if ce.Code != code || ce.Definite != definite {
		t.Fatalf("got %s definite=%v, want %s definite=%v", ce.Code, ce.Definite, code, definite)
	}
	noSecret(t, err)
}

// noSecret formats v every way a log line could.
func noSecret(t *testing.T, v any) {
	t.Helper()
	for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
		text := fmt.Sprintf(format, v)
		for _, secret := range []string{testSecret, testToken, testJIT} {
			if strings.Contains(text, secret) || strings.Contains(text, fmt.Sprintf("%x", secret)) {
				t.Errorf("%s of %T shows %s", format, v, secret)
			}
		}
	}
}

// answers are the failures every management call shares.
type answer struct {
	name     string
	h        http.HandlerFunc
	code     string
	definite bool
}

var commonAnswers = []answer{
	{"400", failure(400, "InvalidParameter"), burst.CloudRefused, true},
	{"401 twice", failure(401, "ExpiredAuthenticationToken"), burst.CloudCredential, true},
	{"403", failure(403, "AuthorizationFailed"), burst.CloudCredential, true},
	{"409", failure(409, "Conflict"), burst.CloudRefused, true},
	{"404 group", failure(404, "ResourceGroupNotFound"), burst.CloudRefused, true},
	{"404 subscription", failure(404, "SubscriptionNotFound"), burst.CloudRefused, true},
	{"404 not from Azure", reply(404, "<html>no</html>"), burst.CloudUnavailable, false},
	{"408", failure(408, "RequestTimeout"), burst.CloudUnavailable, false},
	{"429", failure(429, "TooManyRequests"), burst.CloudRateLimited, true},
	{"500", failure(500, "InternalServerError"), burst.CloudUnavailable, false},
	{"503 naming a quota", failure(503, "QuotaExceeded"), burst.CloudUnavailable, false},
	{"redirect", redirect, burst.CloudUnavailable, false},
	{"connection lost", hangUp, burst.CloudUnavailable, false},
	{"timeout", nil, burst.CloudUnavailable, false},
}

// runAnswers runs call against each answer to method and path.
func runAnswers(t *testing.T, method, path string, rows []answer, call func(context.Context, *Provider) error) {
	t.Helper()
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			f, p := newFake(t)
			f.on(method, path, row.h)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if row.name == "timeout" {
				// The caller's time runs out once Azure has the request.
				f.on(method, path, func(_ http.ResponseWriter, r *http.Request) {
					cancel()
					<-r.Context().Done()
				})
			}
			wantErr(t, call(ctx, p), row.code, row.definite)
			want := 1
			if row.name == "401 twice" {
				want = 2
			}
			n := len(f.sent(method))
			if row.name == "connection lost" && method == "GET" {
				n = min(n, want) // net/http may repeat a read by itself, never a create or a delete
			}
			if n != want {
				t.Errorf("sent %d requests, want %d", n, want)
			}
		})
	}
}
