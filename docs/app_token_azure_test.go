package docs

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// The Azure Key Vault signer of github-app.md, run against a fake Azure
// sign-in, a fake vault and a fake GitHub. The fakes check every signature
// with real keys, so a signer that passes makes requests the real services
// would accept in form.

const (
	fakeAccess = "fake.vault-access_token"
	fakeToken  = "ghs_TESTTOKEN"
	fakeExpiry = "2026-01-02T17:00:00Z"
)

type azureFakes struct {
	t       *testing.T
	appKey  *rsa.PrivateKey // the App's key, which only the vault holds
	certKey *rsa.PrivateKey // the service principal's certificate key
	certDER []byte
	srv     *httptest.Server
	dir     string

	mu        sync.Mutex
	seen      []string // "METHOD path" of each request
	vaultCode int      // the vault's status, 200 unless a test sets it
}

func newAzureFakes(t *testing.T) *azureFakes {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the example is a POSIX shell script")
	}
	for _, tool := range []string{"sh", "curl", "openssl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	f := &azureFakes{t: t, dir: t.TempDir(), vaultCode: http.StatusOK}
	var err error
	if f.appKey, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
		t.Fatal(err)
	}
	if f.certKey, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "agentsmith-signer"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	if f.certDER, err = x509.CreateCertificate(rand.Reader, tmpl, tmpl, &f.certKey.PublicKey, f.certKey); err != nil {
		t.Fatal(err)
	}
	f.write("cert.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.certDER}), 0o644)
	keyDER, err := x509.MarshalPKCS8PrivateKey(f.certKey)
	if err != nil {
		t.Fatal(err)
	}
	f.write("cert.key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /tenant-1/oauth2/v2.0/token", f.signIn)
	mux.HandleFunc("POST /keys/app-key/sign", f.vaultSign)
	mux.HandleFunc("POST /app/installations/42/access_tokens", f.github)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.seen = append(f.seen, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *azureFakes) write(name string, data []byte, mode os.FileMode) string {
	f.t.Helper()
	p := filepath.Join(f.dir, name)
	if err := os.WriteFile(p, data, mode); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil { // the umask must not widen or narrow it
		f.t.Fatal(err)
	}
	return p
}

// config writes a config file; over replaces or adds lines.
func (f *azureFakes) config(over map[string]string) string {
	f.t.Helper()
	set := map[string]string{
		"APP_ID": "7", "INSTALLATION_ID": "42", "TENANT_ID": "tenant-1", "CLIENT_ID": "client-1",
		"CERT_FILE": filepath.Join(f.dir, "cert.pem"), "CERT_KEY_FILE": filepath.Join(f.dir, "cert.key"),
		"VAULT_URL": f.srv.URL, "KEY_NAME": "app-key", "LOGIN_URL": f.srv.URL, "GITHUB_API": f.srv.URL,
	}
	for k, v := range over {
		set[k] = v
	}
	var b strings.Builder
	b.WriteString("# a comment\n\n")
	for k, v := range set {
		if v != "" {
			fmt.Fprintf(&b, "%s=%s\n", k, v)
		}
	}
	return f.write("signer.conf", []byte(b.String()), 0o600)
}

func (f *azureFakes) run(cfg string) (stdout, stderr string, err error) {
	f.t.Helper()
	cmd := exec.Command("sh", "examples/app-token-azure.sh", cfg)
	// What the dashboard gives a token command: no secrets of its own.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + f.dir}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	return out.String(), errb.String(), err
}

func b64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Errorf("not unpadded base64url: %q", s)
	}
	return b
}

// verifyJWT checks an RS256 JWT against pub and returns its header and claims.
func verifyJWT(t *testing.T, jwt string, pub *rsa.PublicKey) (head, claims map[string]any, ok bool) {
	t.Helper()
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Errorf("JWT has %d parts", len(parts))
		return nil, nil, false
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], b64(t, parts[2])); err != nil {
		t.Errorf("JWT signature: %v", err)
		return nil, nil, false
	}
	if err := json.Unmarshal(b64(t, parts[0]), &head); err != nil {
		t.Errorf("JWT header: %v", err)
	}
	if err := json.Unmarshal(b64(t, parts[1]), &claims); err != nil {
		t.Errorf("JWT claims: %v", err)
	}
	if head["alg"] != "RS256" {
		t.Errorf("JWT alg = %v", head["alg"])
	}
	return head, claims, true
}

func (f *azureFakes) signIn(w http.ResponseWriter, r *http.Request) {
	t := f.t
	if err := r.ParseForm(); err != nil {
		t.Errorf("sign-in form: %v", err)
	}
	want := map[string]string{
		"grant_type":            "client_credentials",
		"client_id":             "client-1",
		"scope":                 "https://vault.azure.net/.default",
		"client_assertion_type": "urn:ietf:params:oauth:client-assertion-type:jwt-bearer",
	}
	for k, v := range want {
		if got := r.PostForm.Get(k); got != v {
			t.Errorf("sign-in %s = %q, want %q", k, got, v)
		}
	}
	if r.PostForm.Has("client_secret") {
		t.Error("sign-in sent a client secret")
	}
	head, claims, ok := verifyJWT(t, r.PostForm.Get("client_assertion"), &f.certKey.PublicKey)
	if !ok {
		http.Error(w, "bad assertion", http.StatusUnauthorized)
		return
	}
	thumb := sha1.Sum(f.certDER)
	if head["x5t"] != base64.RawURLEncoding.EncodeToString(thumb[:]) {
		t.Errorf("assertion x5t = %v, not the certificate's SHA-1 thumbprint", head["x5t"])
	}
	if aud := f.srv.URL + "/tenant-1/oauth2/v2.0/token"; claims["aud"] != aud {
		t.Errorf("assertion aud = %v, want %s", claims["aud"], aud)
	}
	if claims["iss"] != "client-1" || claims["sub"] != "client-1" {
		t.Errorf("assertion iss, sub = %v, %v", claims["iss"], claims["sub"])
	}
	if jti, _ := claims["jti"].(string); len(jti) < 16 {
		t.Errorf("assertion jti = %q", jti)
	}
	checkTimes(t, "assertion", claims, "nbf", 10*time.Minute)
	fmt.Fprintf(w, `{"token_type":"Bearer","expires_in":3599,"access_token":"%s"}`, fakeAccess)
}

// checkTimes: the claim from is not in the future, exp is, and they are at
// most life apart.
func checkTimes(t *testing.T, what string, claims map[string]any, from string, life time.Duration) {
	t.Helper()
	start, _ := claims[from].(float64)
	exp, _ := claims["exp"].(float64)
	now := float64(time.Now().Unix())
	if start == 0 || start > now || exp <= now || exp-start > life.Seconds() {
		t.Errorf("%s %s = %.0f, exp = %.0f, now = %.0f: want %s <= now < exp, at most %s apart", what, from, start, exp, now, from, life)
	}
}

func (f *azureFakes) vaultSign(w http.ResponseWriter, r *http.Request) {
	t := f.t
	if got := r.Header.Get("Authorization"); got != "Bearer "+fakeAccess {
		t.Errorf("vault Authorization = %q", got)
	}
	if got := r.URL.Query().Get("api-version"); got == "" {
		t.Error("vault request has no api-version")
	}
	if got := r.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("vault Content-Type = %q", got)
	}
	f.mu.Lock()
	code := f.vaultCode
	f.mu.Unlock()
	if code != http.StatusOK {
		http.Error(w, `{"error":{"code":"Forbidden","message":"no right to sign"}}`, code)
		return
	}
	var body struct{ Alg, Value string }
	raw, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Errorf("vault body %q: %v", raw, err)
	}
	digest := b64(t, body.Value)
	if body.Alg != "RS256" || len(digest) != sha256.Size {
		t.Errorf("vault body alg = %q, digest of %d bytes", body.Alg, len(digest))
	}
	sig, err := rsa.SignPKCS1v15(nil, f.appKey, crypto.SHA256, digest)
	if err != nil {
		t.Errorf("vault sign: %v", err)
	}
	fmt.Fprintf(w, "{\"kid\":\"%s/keys/app-key/0123\",\n \"value\": \"%s\"}", f.srv.URL, base64.RawURLEncoding.EncodeToString(sig))
}

func (f *azureFakes) github(w http.ResponseWriter, r *http.Request) {
	t := f.t
	jwt, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !found {
		t.Errorf("GitHub Authorization = %q", r.Header.Get("Authorization"))
	}
	_, claims, ok := verifyJWT(t, jwt, &f.appKey.PublicKey)
	if !ok {
		http.Error(w, `{"message":"A JSON web token could not be decoded"}`, http.StatusUnauthorized)
		return
	}
	if claims["iss"] != "7" {
		t.Errorf("App JWT iss = %v, want the App id", claims["iss"])
	}
	checkTimes(t, "App JWT", claims, "iat", 10*time.Minute)
	w.WriteHeader(http.StatusCreated)
	fmt.Fprintf(w, "{\n  \"token\": \"%s\",\n  \"expires_at\": \"%s\",\n  \"permissions\": {\"actions\": \"read\"},\n  \"repository_selection\": \"selected\"\n}", fakeToken, fakeExpiry)
}

func TestAzureSignerPrintsAToken(t *testing.T) {
	f := newAzureFakes(t)
	out, stderr, err := f.run(f.config(nil))
	if err != nil {
		t.Fatalf("signer failed: %v\nstderr: %s", err, stderr)
	}
	var got struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("stdout is not the JSON a token source reads: %q: %v", out, err)
	}
	if got.Token != fakeToken || got.ExpiresAt != fakeExpiry {
		t.Errorf("got %+v", got)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want nothing", stderr)
	}
	want := []string{
		"POST /tenant-1/oauth2/v2.0/token",
		"POST /keys/app-key/sign",
		"POST /app/installations/42/access_tokens",
	}
	if fmt.Sprint(f.seen) != fmt.Sprint(want) {
		t.Errorf("requests = %v, want %v", f.seen, want)
	}
}

func TestAzureSignerFailsWithoutLeaking(t *testing.T) {
	f := newAzureFakes(t)
	f.vaultCode = http.StatusForbidden
	out, stderr, err := f.run(f.config(nil))
	if err == nil {
		t.Fatal("signer succeeded though the vault refused")
	}
	if out != "" {
		t.Errorf("stdout = %q, want nothing", out)
	}
	if !strings.Contains(stderr, "key vault refused to sign") {
		t.Errorf("stderr does not name the vault: %q", stderr)
	}
	if strings.Contains(stderr, fakeAccess) || strings.Contains(out, fakeAccess) {
		t.Error("the vault access token is in the output")
	}
	for _, seen := range f.seen {
		if strings.Contains(seen, "/app/") {
			t.Error("GitHub was called though the vault refused")
		}
	}
}

func TestAzureSignerRefusesBadSetup(t *testing.T) {
	cases := []struct {
		name string
		over map[string]string
		prep func(f *azureFakes)
		want string
	}{
		{name: "key file readable by others", prep: func(f *azureFakes) {
			if err := os.Chmod(filepath.Join(f.dir, "cert.key"), 0o644); err != nil {
				f.t.Fatal(err)
			}
		}, want: "must be mode 0600"},
		{name: "plain http", over: map[string]string{"VAULT_URL": "http://vault.example.com"}, want: "must be https://"},
		{name: "missing setting", over: map[string]string{"KEY_NAME": ""}, want: "the config file needs"},
		{name: "unknown setting", over: map[string]string{"CLIENT_SECRET": "x"}, want: "unknown setting"},
		{name: "app id not a number", over: map[string]string{"APP_ID": "7; id"}, want: "must be numbers"},
		{name: "odd character in a URL", over: map[string]string{"GITHUB_API": "https://api.example.com/$(id)"}, want: "not allowed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newAzureFakes(t)
			f.t = t
			if c.prep != nil {
				c.prep(f)
			}
			out, stderr, err := f.run(f.config(c.over))
			if err == nil || out != "" {
				t.Fatalf("err = %v, stdout = %q: want a failure and no output", err, out)
			}
			if !strings.Contains(stderr, c.want) {
				t.Errorf("stderr = %q, want it to hold %q", stderr, c.want)
			}
			if len(f.seen) != 0 {
				t.Errorf("requests were made: %v", f.seen)
			}
		})
	}
}

func TestAzureSignerRefusesAnotherAppsKey(t *testing.T) {
	f := newAzureFakes(t)
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	vaultKey := f.appKey
	// GitHub knows another key than the one in the vault.
	f.appKey = other
	mux := http.NewServeMux()
	mux.HandleFunc("POST /tenant-1/oauth2/v2.0/token", f.signIn)
	mux.HandleFunc("POST /keys/app-key/sign", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Value string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		sig, _ := rsa.SignPKCS1v15(nil, vaultKey, crypto.SHA256, b64(t, body.Value))
		fmt.Fprintf(w, `{"value":"%s"}`, base64.RawURLEncoding.EncodeToString(sig))
	})
	mux.HandleFunc("POST /app/installations/42/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"A JSON web token could not be decoded"}`, http.StatusUnauthorized)
	})
	f.srv.Config.Handler = mux
	out, stderr, err := f.run(f.config(nil))
	if err == nil || out != "" {
		t.Fatalf("err = %v, stdout = %q: want a failure and no output", err, out)
	}
	if !strings.Contains(stderr, "GitHub refused") {
		t.Errorf("stderr = %q", stderr)
	}
}
