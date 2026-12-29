package azurepower

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// Every value here is made up.
const (
	testTenant = "00000000-0000-0000-0000-000000000001"
	testClient = "00000000-0000-0000-0000-000000000002"
	testSub    = "00000000-0000-0000-0000-000000000003"
	testToken  = "FAKE-BEARER-TOKEN"
	testVM     = "/subscriptions/" + testSub + "/resourceGroups/example/providers/Microsoft.Compute/virtualMachines/build-1"
	tokenPath  = "/" + testTenant + "/oauth2/v2.0/token"
	readQuery  = "api-version=2025-04-01&$expand=instanceView"
	postQuery  = "api-version=2025-04-01"
)

var guid4RE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

var testNow = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

// testKeys makes the two RSA keys once: making one takes a while.
var testKeys = sync.OnceValue(func() [2]*rsa.PrivateKey {
	var keys [2]*rsa.PrivateKey
	for i := range keys {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		keys[i] = key
	}
	return keys
})

// certPEM is a self-signed certificate for public, valid for 90 days from a
// day before testNow.
func certPEM(t *testing.T, public crypto.PublicKey, signer crypto.Signer) []byte {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "agentsmith-power-test"},
		NotBefore: testNow.Add(-24 * time.Hour), NotAfter: testNow.Add(89 * 24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, public, signer)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func keyPEM(t *testing.T, key any) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

// testFiles writes a matching certificate and key the way an operator
// should: the key 0600 in a 0700 directory.
func testFiles(t *testing.T) Config {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("no key file is accepted on Windows")
	}
	key := testKeys()[0]
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{TenantID: testTenant, ClientID: testClient,
		CertFile: filepath.Join(dir, "cert.pem"), KeyFile: filepath.Join(dir, "key.pem")}
	write(t, cfg.CertFile, certPEM(t, &key.PublicKey, key), 0o644)
	write(t, cfg.KeyFile, keyPEM(t, key), 0o600)
	return cfg
}

// write makes a file with exactly this mode, whatever the umask.
func write(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

type request struct {
	Method, Path, Query, Auth, Body string
}

// fake stands in for both Azure hosts. A path without a handler fails the
// test, so a request nobody expected can't pass unseen.
//
// The server's goroutines and the test share everything below mu, so tests
// use the methods and never a field. Those a test calls between requests
// (on, setNow, sent, tokens, paused, tokenBodies) first wait until no
// handler runs any more: a cut-off answer returns to the client before its
// handler has ended.
type fake struct {
	t   *testing.T
	url string // set once, before the first request

	mu       sync.Mutex
	idle     *sync.Cond // signalled when running reaches 0
	running  int        // handlers at work
	requests []request
	handlers map[string]http.HandlerFunc // "METHOD path"
	now      time.Time
	pauses   []time.Duration
	jtis     map[string]bool
	issued   int    // tokens handed out
	scope    string // what a token must be asked for; set between requests
}

// newFake is a client whose two hosts are the fake. Its token endpoint
// checks every assertion and hands out FAKE-BEARER-TOKEN-1, -2, ...
func newFake(t *testing.T) (*fake, *Client) {
	t.Helper()
	f := &fake{t: t, handlers: map[string]http.HandlerFunc{}, now: testNow, jtis: map[string]bool{}}
	f.idle = sync.NewCond(&f.mu)
	f.scope = "https://management.azure.com/.default"
	f.handlers["POST "+tokenPath] = func(w http.ResponseWriter, r *http.Request) {
		f.checkAssertion(r)
		reply(200, tokenBody(f.nextToken(), 3600))(w, r)
	}
	srv := testutil.NewServer(t, f)
	f.url = srv.URL
	c, err := New(testFiles(t))
	if err != nil {
		t.Fatal(err)
	}
	c.login, c.management = srv.URL, srv.URL
	c.now = f.clock
	c.sleep = func(_ context.Context, d time.Duration) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.pauses = append(f.pauses, d)
		return true
	}
	return f, c
}

// quiet takes the lock once no handler runs. The caller unlocks.
func (f *fake) quiet() {
	f.mu.Lock()
	for f.running > 0 {
		f.idle.Wait()
	}
}

func (f *fake) on(method, path string, h http.HandlerFunc) {
	f.quiet()
	defer f.mu.Unlock()
	f.handlers[method+" "+path] = h
}

func (f *fake) setNow(now time.Time) {
	f.quiet()
	defer f.mu.Unlock()
	f.now = now
}

// clock is the client's clock. It does not wait: the client asks it while
// an earlier handler may still be ending.
func (f *fake) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fake) nextToken() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issued++
	return fmt.Sprintf("%s-%d", testToken, f.issued)
}

// firstUse marks a jti as used and reports whether it was new.
func (f *fake) firstUse(jti string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	used := f.jtis[jti]
	f.jtis[jti] = true
	return !used
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.running++
	f.requests = append(f.requests, request{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), string(body)})
	h := f.handlers[r.Method+" "+r.URL.Path]
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		if f.running--; f.running == 0 {
			f.idle.Broadcast()
		}
		f.mu.Unlock()
	}()
	// The handler runs without the lock: it may take it itself.
	if h == nil {
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
		return
	}
	r.Body = io.NopCloser(strings.NewReader(string(body)))
	h(w, r)
}

// sent is every request to the management host, in order.
func (f *fake) sent() (out []request) {
	f.quiet()
	defer f.mu.Unlock()
	for _, r := range f.requests {
		if r.Path != tokenPath {
			out = append(out, r)
		}
	}
	return out
}

// tokenBodies is what every token request held: the assertions.
func (f *fake) tokenBodies() (out []string) {
	f.quiet()
	defer f.mu.Unlock()
	for _, r := range f.requests {
		if r.Path == tokenPath {
			out = append(out, r.Body)
		}
	}
	return out
}

// tokens is how often a token was asked for.
func (f *fake) tokens() int { return len(f.tokenBodies()) }

// paused is every wait the client asked for.
func (f *fake) paused() []time.Duration {
	f.quiet()
	defer f.mu.Unlock()
	return slices.Clone(f.pauses)
}

// checkAssertion fails the test unless the token request is the certificate
// grant, signed by the test key and good for this endpoint only.
func (f *fake) checkAssertion(r *http.Request) {
	t := f.t
	t.Helper()
	body, _ := io.ReadAll(r.Body)
	form, err := url.ParseQuery(string(body))
	if err != nil {
		t.Errorf("token request: %v", err)
		return
	}
	for name, want := range map[string]string{
		"grant_type":            "client_credentials",
		"client_id":             testClient,
		"client_assertion_type": "urn:ietf:params:oauth:client-assertion-type:jwt-bearer",
		"scope":                 f.scope,
	} {
		if got := form.Get(name); got != want {
			t.Errorf("token request %s = %q, want %q", name, got, want)
		}
	}
	if len(form) != 5 {
		t.Errorf("token request has %d fields, want 5", len(form))
	}
	parts := strings.Split(form.Get("client_assertion"), ".")
	if len(parts) != 3 {
		t.Errorf("assertion has %d parts", len(parts))
		return
	}
	var header map[string]string
	var claims struct {
		Aud, Iss, Sub, Jti string
		Iat, Nbf, Exp      int64
	}
	decode := func(s string, dst any) {
		raw, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil || json.Unmarshal(raw, dst) != nil {
			t.Errorf("assertion part is not base64url JSON")
		}
	}
	decode(parts[0], &header)
	decode(parts[1], &claims)
	key := testKeys()[0]
	if header["alg"] != "PS256" || header["typ"] != "JWT" || len(header) != 3 {
		t.Errorf("assertion header = %v", header)
	}
	// The thumbprint is 32 bytes; which certificate it names is checked in
	// TestAssertionNamesTheCertificate.
	if raw, err := base64.RawURLEncoding.DecodeString(header["x5t#S256"]); err != nil || len(raw) != sha256.Size {
		t.Errorf("x5t#S256 is not a SHA-256 in base64url")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	signature, _ := base64.RawURLEncoding.DecodeString(parts[2])
	if rsa.VerifyPSS(&key.PublicKey, crypto.SHA256, digest[:], signature,
		&rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash}) != nil {
		t.Errorf("assertion signature does not verify as PS256")
	}
	now := f.clock().Unix()
	switch {
	case claims.Aud != f.url+tokenPath:
		t.Errorf("assertion aud is not the token endpoint")
	case claims.Iss != testClient || claims.Sub != testClient:
		t.Errorf("assertion iss/sub = %q/%q", claims.Iss, claims.Sub)
	case claims.Nbf > now || claims.Iat > now || claims.Exp <= now || claims.Exp > now+600:
		t.Errorf("assertion times: nbf %d iat %d exp %d at %d", claims.Nbf, claims.Iat, claims.Exp, now)
	case !guid4RE.MatchString(claims.Jti) || !f.firstUse(claims.Jti):
		t.Errorf("assertion jti is no version 4 GUID, or used twice")
	}
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// inTurn answers the nth request with the nth handler, the last one forever.
func inTurn(hs ...http.HandlerFunc) http.HandlerFunc {
	var mu sync.Mutex
	n := 0
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		h := hs[min(n, len(hs)-1)]
		n++
		mu.Unlock()
		h(w, r)
	}
}

// cut drops the connection without an answer.
func cut(w http.ResponseWriter, _ *http.Request) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		conn.Close()
	}
}

func tokenBody(tok string, seconds int) string {
	return fmt.Sprintf(`{"token_type":"Bearer","expires_in":%d,"access_token":%q}`, seconds, tok)
}

func azureError(code string) string {
	return fmt.Sprintf(`{"error":{"code":%q,"message":"FAKE-AZURE-MESSAGE about build-1"}}`, code)
}

// vmBody is a VM as Azure answers a read with its instance view.
func vmBody(id, tags string, statuses ...string) string {
	codes := []string{`{"code":"ProvisioningState/succeeded"}`}
	for _, s := range statuses {
		codes = append(codes, fmt.Sprintf(`{"code":%q}`, s))
	}
	return fmt.Sprintf(`{"id":%q,"name":"build-1","tags":%s,"properties":{"vmId":"FAKE","instanceView":{"statuses":[%s]}}}`,
		id, tags, strings.Join(codes, ","))
}

// wantError fails the test unless err is an *Error with this code.
func wantError(t *testing.T, err error, code string, definite bool) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("error = %v, want code %s", err, code)
	}
	if e.Code != code || e.Definite != definite {
		t.Fatalf("error = %+v, want code %s definite %v", *e, code, definite)
	}
}

// wantSent fails the test unless exactly these went to the management host,
// each "METHOD path?query", with a bearer token and no body.
func (f *fake) wantSent(want ...string) {
	f.t.Helper()
	var got []string
	for _, r := range f.sent() {
		got = append(got, r.Method+" "+r.Path+"?"+r.Query)
		if !strings.HasPrefix(r.Auth, "Bearer "+testToken) || r.Body != "" {
			f.t.Errorf("%s %s: auth or body is wrong", r.Method, r.Path)
		}
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		f.t.Fatalf("sent\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
