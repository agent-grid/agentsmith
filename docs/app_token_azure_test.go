package docs

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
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

	"github.com/agent-grid/agentsmith/internal/testutil"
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
	path    string // put before PATH, for a stand-in tool
	wd      string // the script's working directory, this one if empty
	crlf    bool   // answers have CRLF line ends, also inside the signature

	mu        sync.Mutex
	seen      []string // "METHOD path" of each request
	vaultCode int      // the vault's status, 200 unless a test sets it
	ghAnswer  string   // GitHub's answer, a token unless a test sets it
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
	mux.HandleFunc("POST /keys/app-key/0123abcd/sign", f.vaultSign)
	mux.HandleFunc("POST /app/installations/42/access_tokens", f.github)
	f.srv = testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

// link makes name a symlink to name.target, which later writes go to.
func (f *azureFakes) link(name string) {
	f.t.Helper()
	p := filepath.Join(f.dir, name)
	if err := os.Rename(p, p+".target"); err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	if err := os.Symlink(p+".target", p); err != nil {
		f.t.Fatal(err)
	}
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
	script, err := filepath.Abs("examples/app-token-azure.sh")
	if err != nil {
		f.t.Fatal(err)
	}
	cmd := exec.Command("sh", script, cfg)
	cmd.Dir = f.wd
	// What the dashboard gives a token command: no secrets of its own.
	cmd.Env = []string{"PATH=" + f.path + os.Getenv("PATH"), "HOME=" + f.dir}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	return out.String(), errb.String(), err
}

// answer sends body, with CRLF line ends when the test asks for them.
func (f *azureFakes) answer(w io.Writer, body string) {
	if f.crlf {
		body = strings.ReplaceAll(body, "\n", "\r\n")
	}
	_, _ = io.WriteString(w, body)
}

// tool puts a stand-in for a program before the real one: a shell script that
// runs body, then the real program with the same arguments.
func (f *azureFakes) tool(name, body string) {
	f.t.Helper()
	real, err := exec.LookPath(name)
	if err != nil {
		f.t.Fatal(err)
	}
	bin := filepath.Join(f.dir, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		f.t.Fatal(err)
	}
	f.write("bin/"+name, []byte("#!/bin/sh\n"+body+"\nexec '"+real+"' \"$@\"\n"), 0o700)
	f.path = bin + string(os.PathListSeparator)
}

func b64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Errorf("not unpadded base64url: %q", s)
	}
	return b
}

// verifyJWT checks a JWT signed with alg (RS256 or PS256) against pub and
// returns its header and claims.
func verifyJWT(t *testing.T, jwt, alg string, pub *rsa.PublicKey) (head, claims map[string]any, ok bool) {
	t.Helper()
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Errorf("JWT has %d parts", len(parts))
		return nil, nil, false
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	var err error
	if alg == "PS256" {
		err = rsa.VerifyPSS(pub, crypto.SHA256, sum[:], b64(t, parts[2]), &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
	} else {
		err = rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], b64(t, parts[2]))
	}
	if err != nil {
		t.Errorf("%s JWT signature: %v", alg, err)
		return nil, nil, false
	}
	if err := json.Unmarshal(b64(t, parts[0]), &head); err != nil {
		t.Errorf("JWT header: %v", err)
	}
	if err := json.Unmarshal(b64(t, parts[1]), &claims); err != nil {
		t.Errorf("JWT claims: %v", err)
	}
	if head["alg"] != alg {
		t.Errorf("JWT alg = %v, want %s", head["alg"], alg)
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
	head, claims, ok := verifyJWT(t, r.PostForm.Get("client_assertion"), "PS256", &f.certKey.PublicKey)
	if !ok {
		http.Error(w, "bad assertion", http.StatusUnauthorized)
		return
	}
	thumb := sha256.Sum256(f.certDER)
	if head["x5t#S256"] != base64.RawURLEncoding.EncodeToString(thumb[:]) {
		t.Errorf("assertion x5t#S256 = %v, not the certificate's SHA-256 thumbprint", head["x5t#S256"])
	}
	if _, old := head["x5t"]; old {
		t.Error("assertion carries the SHA-1 thumbprint x5t")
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
	f.answer(w, "{\"token_type\":\"Bearer\",\n\"expires_in\":3599,\n\"access_token\":\n\""+fakeAccess+"\"\n}\n")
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
	value := base64.RawURLEncoding.EncodeToString(sig)
	if f.crlf {
		value = value[:76] + "\n" + value[76:]
	}
	f.answer(w, fmt.Sprintf("{\"kid\":\"%s/keys/app-key/0123\",\n \"value\": \"%s\"}", f.srv.URL, value))
}

func (f *azureFakes) github(w http.ResponseWriter, r *http.Request) {
	t := f.t
	jwt, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !found {
		t.Errorf("GitHub Authorization = %q", r.Header.Get("Authorization"))
	}
	_, claims, ok := verifyJWT(t, jwt, "RS256", &f.appKey.PublicKey)
	if !ok {
		http.Error(w, `{"message":"A JSON web token could not be decoded"}`, http.StatusUnauthorized)
		return
	}
	if claims["iss"] != "7" {
		t.Errorf("App JWT iss = %v, want the App id", claims["iss"])
	}
	checkTimes(t, "App JWT", claims, "iat", 10*time.Minute)
	w.WriteHeader(http.StatusCreated)
	f.mu.Lock()
	answer := f.ghAnswer
	f.mu.Unlock()
	if answer == "" {
		answer = fmt.Sprintf("{\n  \"token\": \"%s\",\n  \"expires_at\": \"%s\",\n  \"permissions\": {\"actions\": \"read\"},\n  \"repository_selection\": \"selected\"\n}", fakeToken, fakeExpiry)
	}
	f.answer(w, answer)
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
		name    string
		over    map[string]string
		prep    func(f *azureFakes)
		cfgMode os.FileMode
		want    string
		not     string // must not be in stderr
	}{
		{name: "key file readable by others", prep: func(f *azureFakes) {
			if err := os.Chmod(filepath.Join(f.dir, "cert.key"), 0o644); err != nil {
				f.t.Fatal(err)
			}
		}, want: "must be mode 0600 (it is 644)"},
		{name: "config writable by others", cfgMode: 0o622, want: "must not be writable by group or others"},
		{name: "config writable by group", cfgMode: 0o660, want: "must not be writable by group or others"},
		{name: "certificate file is not one", prep: func(f *azureFakes) {
			f.write("cert.pem", []byte("not a certificate\n"), 0o644)
		}, want: "CERT_FILE is not a certificate"},
		{name: "key file is not a key", prep: func(f *azureFakes) {
			f.write("cert.key", []byte("not a key\n"), 0o600)
		}, want: "CERT_KEY_FILE is not a private key"},
		{name: "odd character in the key version", over: map[string]string{"KEY_VERSION": "1/../x"}, want: "may hold only"},
		{name: "plain http", over: map[string]string{"VAULT_URL": "http://vault.example.com"}, want: "must be https://"},
		{name: "missing setting", over: map[string]string{"KEY_NAME": ""}, want: "the config file needs"},
		{name: "unknown setting", over: map[string]string{"CLIENT_SECRET": "sEcReT-value"}, want: "unknown setting", not: "sEcReT-value"},
		{name: "app id not a number", over: map[string]string{"APP_ID": "7; id"}, want: "must be numbers"},
		{name: "odd character in a URL", over: map[string]string{"GITHUB_API": "https://api.example.com/$(id)"}, want: "not allowed"},
		{name: "config is a link to a file writable by group", prep: func(f *azureFakes) { f.link("signer.conf") },
			cfgMode: 0o660, want: "must not be writable by group or others"},
		{name: "key file is a link to a file readable by others", prep: func(f *azureFakes) {
			f.link("cert.key")
			if err := os.Chmod(filepath.Join(f.dir, "cert.key"), 0o644); err != nil { // follows the link
				f.t.Fatal(err)
			}
		}, want: "must be mode 0600 (it is 644)"},
		{name: "dots in the key name", over: map[string]string{"KEY_NAME": "..-SeCrEt"}, want: "two dots", not: "SeCrEt"},
		{name: "a dot as the key name", over: map[string]string{"KEY_NAME": "."}, want: "single dot"},
		{name: "dots in the key version", over: map[string]string{"KEY_VERSION": ".."}, want: "two dots"},
		{name: "dots in the tenant", over: map[string]string{"TENANT_ID": "a..b"}, want: "two dots"},
		{name: "dots in the client", over: map[string]string{"CLIENT_ID": "a..b"}, want: "two dots"},
		{name: "dash before the key name", over: map[string]string{"KEY_NAME": "-app-key"}, want: "starts with a dash"},
		{name: "dash before the key version", over: map[string]string{"KEY_VERSION": "-1"}, want: "starts with a dash"},
		{name: "dash before the tenant", over: map[string]string{"TENANT_ID": "-a"}, want: "starts with a dash"},
		{name: "dash before the client", over: map[string]string{"CLIENT_ID": "-a"}, want: "starts with a dash"},
		{name: "dash before the app id", over: map[string]string{"APP_ID": "-7"}, want: "must be numbers"},
		{name: "dots in the installation id", over: map[string]string{"INSTALLATION_ID": "4..2"}, want: "must be numbers"},
		{name: "relative certificate path", over: map[string]string{"CERT_FILE": "SeCrEt/cert.pem"}, want: "CERT_FILE must be an absolute path", not: "SeCrEt"},
		{name: "relative key path", over: map[string]string{"CERT_KEY_FILE": "SeCrEt/cert.key"}, want: "CERT_KEY_FILE must be an absolute path", not: "SeCrEt"},
		{name: "dash before the certificate path", over: map[string]string{"CERT_FILE": "-cert.pem"}, want: "CERT_FILE must be an absolute path"},
		{name: "dash before the key path", over: map[string]string{"CERT_KEY_FILE": "-cert.key"}, want: "CERT_KEY_FILE must be an absolute path"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newAzureFakes(t)
			f.t = t
			if c.prep != nil {
				c.prep(f)
			}
			cfg := f.config(c.over)
			if c.cfgMode != 0 {
				if err := os.Chmod(cfg, c.cfgMode); err != nil {
					t.Fatal(err)
				}
			}
			out, stderr, err := f.run(cfg)
			if err == nil || out != "" {
				t.Fatalf("err = %v, stdout = %q: want a failure and no output", err, out)
			}
			if !strings.Contains(stderr, c.want) {
				t.Errorf("stderr = %q, want it to hold %q", stderr, c.want)
			}
			if c.not != "" && strings.Contains(stderr, c.not) {
				t.Errorf("stderr repeats a config line: %q", stderr)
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
	testutil.SetHandler(f.srv, mux)
	out, stderr, err := f.run(f.config(nil))
	if err == nil || out != "" {
		t.Fatalf("err = %v, stdout = %q: want a failure and no output", err, out)
	}
	if !strings.Contains(stderr, "GitHub refused") {
		t.Errorf("stderr = %q", stderr)
	}
}

func TestAzureSignerNamesAKeyVersion(t *testing.T) {
	f := newAzureFakes(t)
	out, stderr, err := f.run(f.config(map[string]string{"KEY_VERSION": "0123abcd"}))
	if err != nil || !strings.Contains(out, fakeToken) {
		t.Fatalf("err = %v, stdout = %q, stderr = %q", err, out, stderr)
	}
	if len(f.seen) != 3 || f.seen[1] != "POST /keys/app-key/0123abcd/sign" {
		t.Errorf("requests = %v, want the sign call to name the version", f.seen)
	}
}

func TestAzureSignerRefusesOddAnswers(t *testing.T) {
	cases := map[string]struct{ answer, want string }{
		"a token that acts as a person": {`{"token":"ghp_TESTTOKEN","expires_at":"2026-01-02T17:00:00Z"}`, "not an installation token"},
		"no token":                      {`{"message":"ok"}`, "had no token"},
		"no expiry":                     {`{"token":"ghs_TESTTOKEN"}`, "had no token"},
		"not JSON":                      {`<html>busy</html>`, "had no token"},
		"an odd character":              {`{"token":"ghs_TEST$(id)","expires_at":"2026-01-02T17:00:00Z"}`, "unexpected character"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newAzureFakes(t)
			f.t = t
			f.ghAnswer = c.answer
			out, stderr, err := f.run(f.config(nil))
			if err == nil || out != "" {
				t.Fatalf("err = %v, stdout = %q: want a failure and no output", err, out)
			}
			if !strings.Contains(stderr, c.want) {
				t.Errorf("stderr = %q, want it to hold %q", stderr, c.want)
			}
		})
	}
}

// Nothing that could be used again may be in curl's arguments, where every
// account on the machine can read it. A stand-in curl records them.
func TestAzureSignerKeepsSecretsOutOfArguments(t *testing.T) {
	f := newAzureFakes(t)
	args := filepath.Join(f.dir, "curl-args")
	f.tool("curl", "for a in \"$@\"; do printf '%s\\n' \"$a\" >> '"+args+"'; done")
	out, stderr, err := f.run(f.config(nil))
	if err != nil || !strings.Contains(out, fakeToken) {
		t.Fatalf("err = %v, stdout = %q, stderr = %q", err, out, stderr)
	}
	seen, err := os.ReadFile(args)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(seen), "\n") {
		switch {
		case strings.Contains(line, fakeAccess):
			t.Error("the vault access token is a curl argument")
		case strings.Contains(line, "client_assertion="):
			t.Error("the sign-in assertion is a curl argument")
		case strings.Contains(line, "Bearer"):
			t.Errorf("an Authorization header is a curl argument")
		case strings.Count(line, ".") == 2 && strings.HasPrefix(line, "ey"):
			t.Error("a JWT is a curl argument")
		}
	}
	if !strings.Contains(string(seen), "-q\n") || !strings.HasPrefix(string(seen), "-q\n") {
		t.Error("curl's first argument is not -q, so ~/.curlrc is read")
	}
}

// Links to a config and a key with the right modes work: a link's own mode,
// 0777 on Linux and 0755 on macOS, says nothing.
func TestAzureSignerFollowsLinks(t *testing.T) {
	f := newAzureFakes(t)
	f.link("signer.conf")
	f.link("cert.key")
	out, stderr, err := f.run(f.config(nil))
	if err != nil || !strings.Contains(out, fakeToken) || stderr != "" {
		t.Fatalf("err = %v, stdout = %q, stderr = %q", err, out, stderr)
	}
}

// A config whose name starts with a dash is a file to stat, not an option.
func TestAzureSignerChecksAConfigNamedLikeAnOption(t *testing.T) {
	f := newAzureFakes(t)
	f.wd = f.dir
	if err := os.Rename(f.config(nil), filepath.Join(f.dir, "-signer.conf")); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := f.run("-signer.conf")
	if err != nil || !strings.Contains(out, fakeToken) || stderr != "" {
		t.Fatalf("err = %v, stdout = %q, stderr = %q", err, out, stderr)
	}
	if err := os.Chmod(filepath.Join(f.dir, "-signer.conf"), 0o660); err != nil {
		t.Fatal(err)
	}
	out, stderr, err = f.run("-signer.conf")
	if err == nil || out != "" || !strings.Contains(stderr, "must not be writable by group or others") {
		t.Fatalf("err = %v, stdout = %q, stderr = %q: want a refusal", err, out, stderr)
	}
}

func TestAzureSignerNamesTheLineWithoutASetting(t *testing.T) {
	f := newAzureFakes(t)
	f.write("signer.conf", []byte("# a comment\n\n \t\nAPP_ID=7\nsEcReT-value\n"), 0o600)
	out, stderr, err := f.run(filepath.Join(f.dir, "signer.conf"))
	if err == nil || out != "" {
		t.Fatalf("err = %v, stdout = %q: want a failure and no output", err, out)
	}
	if want := "app-token-azure: line 5 of the config file has no \"=\"\n"; stderr != want {
		t.Errorf("stderr = %q, want %q", stderr, want)
	}
}

func TestAzureSignerReadsCRLFAnswers(t *testing.T) {
	f := newAzureFakes(t)
	f.crlf = true
	out, stderr, err := f.run(f.config(nil))
	if want := `{"token":"` + fakeToken + `","expires_at":"` + fakeExpiry + "\"}\n"; err != nil || out != want {
		t.Fatalf("err = %v, stdout = %q, stderr = %q", err, out, stderr)
	}
}

// An openssl that fails inside a pipe stops the script before the request
// that needed its output.
func TestAzureSignerStopsWhenOpenSSLGivesNothing(t *testing.T) {
	cases := []struct {
		name, args string
		nth        int // which call with these arguments fails
		want       string
		requests   int
	}{
		{"thumbprint", "dgst -sha256 -binary", 1, "no thumbprint", 0},
		{"jti", "rand -hex 16", 1, "no random number", 0},
		{"digest", "dgst -sha256 -binary", 2, "no digest to sign", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newAzureFakes(t)
			f.t = t
			calls := filepath.Join(f.dir, "calls")
			f.tool("openssl", fmt.Sprintf("if [ \"$*\" = '%s' ]; then echo >> '%s'; [ $(wc -l < '%s') -ne %d ] || exit 1; fi",
				c.args, calls, calls, c.nth))
			out, stderr, err := f.run(f.config(nil))
			if err == nil || out != "" || !strings.Contains(stderr, c.want) {
				t.Errorf("err = %v, stdout = %q, stderr = %q: want a failure with %q", err, out, stderr, c.want)
			}
			if len(f.seen) != c.requests {
				t.Errorf("requests = %v, want %d", f.seen, c.requests)
			}
		})
	}
}

// A file whose mode cannot be read is refused, never taken as safe.
func TestAzureSignerRefusesAnUnreadableMode(t *testing.T) {
	files := map[string]string{"signer.conf": "the config file", "cert.key": "the key file"}
	answers := map[string]string{
		"stat fails":      `echo "stat: $*" >&2; exit 1`,
		"no answer":       "exit 0",
		"not octal":       "echo 698; exit 0",
		"words, then 600": "echo File; echo 600; exit 0",
	}
	for file, role := range files {
		for name, answer := range answers {
			t.Run(file+", "+name, func(t *testing.T) {
				f := newAzureFakes(t)
				f.t = t
				f.tool("stat", "case \"$*\" in *"+file+") "+answer+" ;; esac")
				out, stderr, err := f.run(f.config(nil))
				if err == nil || out != "" || !strings.Contains(stderr, "cannot read the permissions of "+role) {
					t.Errorf("err = %v, stdout = %q, stderr = %q: want a refusal that names %s", err, out, stderr, role)
				}
				if strings.Contains(stderr, f.dir) {
					t.Errorf("stderr prints a path: %q", stderr)
				}
				if len(f.seen) != 0 {
					t.Errorf("requests were made: %v", f.seen)
				}
			})
		}
	}
}

func TestAzureSignerNamesAFileItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read every file")
	}
	for file, want := range map[string]string{
		"signer.conf": "cannot read the config file",
		"cert.pem":    "cannot read CERT_FILE",
		"cert.key":    "cannot read CERT_KEY_FILE",
	} {
		t.Run(file, func(t *testing.T) {
			f := newAzureFakes(t)
			f.t = t
			cfg := f.config(nil)
			if err := os.Chmod(filepath.Join(f.dir, file), 0); err != nil {
				t.Fatal(err)
			}
			out, stderr, err := f.run(cfg)
			if err == nil || out != "" || !strings.HasPrefix(stderr, "app-token-azure: "+want) || strings.Count(stderr, "\n") != 1 {
				t.Errorf("err = %v, stdout = %q, stderr = %q: want one line, %q", err, out, stderr, want)
			}
			if strings.Contains(stderr, f.dir) {
				t.Errorf("stderr prints a path: %q", stderr)
			}
			if len(f.seen) != 0 {
				t.Errorf("requests were made: %v", f.seen)
			}
		})
	}
}

func TestAzureSignerReadsACRLFConfig(t *testing.T) {
	f := newAzureFakes(t)
	cfg := f.config(nil)
	data, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.write("signer.conf", bytes.ReplaceAll(data, []byte("\n"), []byte("\r\n")), 0o600)
	out, stderr, err := f.run(cfg)
	if err != nil || !strings.Contains(out, fakeToken) || stderr != "" {
		t.Fatalf("err = %v, stdout = %q, stderr = %q", err, out, stderr)
	}
}
