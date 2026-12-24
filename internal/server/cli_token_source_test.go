//go:build !windows

package server

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// The reference signer: the JWT it signs is what GitHub asks for, and what it
// prints is what a token source must answer.
func TestAppTokenSigner(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name, kind string, der []byte, mode os.FileMode) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	pkcs1File := write("app.pem", "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key), 0o600)
	pkcs8File := write("app8.pem", "PRIVATE KEY", pkcs8, 0o600)
	openFile := write("open.pem", "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key), 0o644)
	badFile := write("bad.pem", "RSA PRIVATE KEY", []byte("TESTKEYBYTES"), 0o600)

	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	issuer := ""
	gh := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method %s", r.Method)
		}
		parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
		if len(parts) != 3 {
			t.Fatalf("not a JWT: %d parts", len(parts))
		}
		sig, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			t.Error(err)
		}
		sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
			t.Errorf("signature: %v", err)
		}
		var head struct{ Alg, Typ string }
		var claims struct {
			Iat, Exp int64
			Iss      string
		}
		for i, into := range []any{&head, &claims} {
			raw, _ := base64.RawURLEncoding.DecodeString(parts[i])
			if err := json.Unmarshal(raw, into); err != nil {
				t.Error(err)
			}
		}
		now := time.Now().Unix()
		if head.Alg != "RS256" || head.Typ != "JWT" || claims.Iat > now-30 || claims.Exp <= now || claims.Exp-claims.Iat > 600 {
			t.Errorf("JWT %+v %+v at %d", head, claims, now)
		}
		issuer = claims.Iss
		if r.URL.Path != "/app/installations/42/access_tokens" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token":"ghs_TESTTOKEN","expires_at":%q,"permissions":{"actions":"read"}}`, expires.Format(time.RFC3339))
	}))
	defer gh.Close()

	run := func(args ...string) (*testCLI, error) {
		c := newTestCLI("")
		c.githubBase = gh.URL
		return c, c.main(append([]string{"github", "app-token"}, args...))
	}
	for _, tc := range []struct{ app, file string }{{"12345", pkcs1File}, {"Iv23TESTCLIENT", pkcs8File}} {
		c, err := run("--app-id", tc.app, "--installation-id", "42", "--key-file", tc.file)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := parseTokenAnswer(c.out.Bytes(), time.Now())
		if err != nil || tok.token != "ghs_TESTTOKEN" || !tok.expiresAt.Equal(expires) || issuer != tc.app {
			t.Fatalf("printed %q (%v), issuer %q", c.out, err, issuer)
		}
	}
	for name, args := range map[string][]string{
		"unknown installation": {"--app-id", "12345", "--installation-id", "7", "--key-file", pkcs1File},
		"key others can read":  {"--app-id", "12345", "--installation-id", "42", "--key-file", openFile},
		"not a key":            {"--app-id", "12345", "--installation-id", "42", "--key-file", badFile},
		"no app":               {"--installation-id", "42", "--key-file", pkcs1File},
		"no key":               {"--app-id", "12345", "--installation-id", "42"},
	} {
		c, err := run(args...)
		if err == nil || c.out.Len() > 0 || strings.Contains(err.Error(), "TESTKEYBYTES") {
			t.Errorf("%s: %v %q", name, err, c.out)
		}
	}
}

func TestTokenSourceCLI(t *testing.T) {
	expires := time.Now().Add(time.Hour)
	accepted := true
	readable := map[string]bool{}
	gh := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if repo, ok := strings.CutPrefix(r.URL.Path, "/repos/"); ok {
			if !readable[repo] {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, `{"default_branch":"main"}`)
			return
		}
		if !accepted || r.URL.Path != "/installation/repositories" || r.Header.Get("Authorization") != "Bearer ghs_TESTTOKEN" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"total_count":3,"repositories":[]}`)
	}))
	defer gh.Close()
	body := fmt.Sprintf(`{"token":"ghs_TESTTOKEN","expires_at":%q}`, expires.UTC().Format(time.RFC3339))
	signer := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testSignerCredential {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, body)
	}))
	defer signer.Close()
	dir := initForTest(t)
	run := func(stdin string, args ...string) (*testCLI, error) {
		c := newTestCLI(stdin)
		c.githubBase = gh.URL
		verb := args[0]
		return c, c.main(append([]string{"github", "token-source", verb, "--data-dir", dir}, args[1:]...))
	}
	state := func() (Config, string) {
		t.Helper()
		cfg, st, err := openAdmin(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		raw, found, err := st.GetSecret(t.Context(), store.SecretGitHubTokenURL)
		if err != nil {
			t.Fatal(err)
		}
		cred, err := urlCredential(t.Context(), st, cfg.GitHubTokenURL)
		if err != nil || found != (cred != "") {
			t.Fatalf("stored %q for another URL than %q (%v)", raw, cfg.GitHubTokenURL, err)
		}
		return cfg, cred
	}
	doctor := func() api.DoctorReport {
		t.Helper()
		return serverDoctor(t.Context(), dir, func(context.Context, string) (healthInfo, error) { return healthInfo{}, nil })
	}
	before, _ := state()

	// Nothing is saved when the source does not work.
	if _, err := run("asa_TESTWRONG\n", "set", "--url", signer.URL); err == nil || !strings.Contains(err.Error(), "nothing was changed") || strings.Contains(err.Error(), "asa_") {
		t.Fatalf("wrong credential: %v", err)
	}
	accepted = false
	if _, err := run(testSignerCredential, "set", "--url", signer.URL); err == nil || !strings.Contains(err.Error(), "GitHub did not accept") {
		t.Fatalf("refused token: %v", err)
	}
	accepted = true
	if cfg, cred := state(); cfg.tokenSource().configured() || cred != "" {
		t.Fatalf("saved after a failure: %+v %q", cfg.tokenSource(), cred)
	}

	c, err := run(testSignerCredential+"\n", "set", "--url", signer.URL)
	if err != nil || !strings.Contains(c.out.String(), "3 repositories") || !strings.Contains(c.out.String(), "Restart the server") {
		t.Fatalf("set --url: %v %q", err, c.out)
	}
	for _, secret := range []string{"ghs_TESTTOKEN", testSignerCredential} {
		if strings.Contains(c.out.String()+c.errOut.String(), secret) {
			t.Fatalf("output shows %s", secret)
		}
	}
	cfg, cred := state()
	if cfg.GitHubTokenURL != signer.URL || cred != testSignerCredential || cfg.PublicURL != before.PublicURL {
		t.Fatalf("config %+v credential %q", cfg, cred)
	}
	raw, err := os.ReadFile(configPath(dir))
	fi, serr := os.Stat(configPath(dir))
	if err != nil || serr != nil || bytes.Contains(raw, []byte(testSignerCredential)) || fi.Mode().Perm() != 0o600 {
		t.Fatalf("server.json %v %v %v: %s", fi.Mode(), err, serr, raw)
	}
	if _, err := run("", "check"); err != nil {
		t.Fatalf("check: %v", err)
	}
	if ch := doctorCheck(doctor(), "github.token_source"); ch.Status != api.CheckOK || strings.Contains(ch.Message, signer.URL) {
		t.Fatalf("doctor: %+v", ch)
	}

	// Edited to another URL, the stored credential is not that one's.
	other := cfg
	other.GitHubTokenURL = "https://signer.example.com/token"
	if err := saveConfig(other); err != nil {
		t.Fatal(err)
	}
	if ch := doctorCheck(doctor(), "github.token_source"); ch.Status != api.CheckFail || ch.Fix == "" {
		t.Fatalf("doctor with another URL's credential: %+v", ch)
	}
	if err := saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	// Set again, the running server needs no restart.
	if c, err = run(testSignerCredential, "set", "--url", signer.URL); err != nil || !strings.Contains(c.out.String(), "needs no restart") {
		t.Fatalf("the same source again: %v %q", err, c.out)
	}

	// The App has to be installed on the watched repositories.
	watch := func(repos ...string) {
		t.Helper()
		_, st, err := openAdmin(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if err := st.PutSetting(t.Context(), store.SettingWatchedRepos, repos); err != nil {
			t.Fatal(err)
		}
	}
	watch("acme/web", "acme/api")
	if _, err := run("", "check"); err == nil || !strings.Contains(err.Error(), "not installed on any watched repository") {
		t.Fatalf("check with an App on no watched repo: %v", err)
	}
	readable["acme/web"] = true
	if c, err = run("", "check"); err != nil || !strings.Contains(c.out.String(), "not synced with it: acme/api.") {
		t.Fatalf("check with an App on one of two: %v %q", err, c.out)
	}
	readable["acme/api"] = true
	if c, err = run("", "check"); err != nil || strings.Contains(c.out.String(), "acme/") {
		t.Fatalf("check with an App on both: %v %q", err, c.out)
	}

	// A command replaces the URL, and its credential goes.
	program := script(t, "echo \"signer: asked for $1\" >&2; echo '"+body+"'")
	c, err = run("", "set", "--", program, "--flag")
	if err != nil || !strings.Contains(c.errOut.String(), "signer: asked for --flag") {
		t.Fatalf("set command: %v %q", err, c.errOut)
	}
	cfg, cred = state()
	if cfg.GitHubTokenURL != "" || len(cfg.GitHubTokenCommand) != 2 || cfg.GitHubTokenCommand[1] != "--flag" || cred != "" {
		t.Fatalf("config %+v credential %q", cfg.tokenSource(), cred)
	}
	report := doctor()
	if doctorCheck(report, "github.token_source").Status != api.CheckOK || doctorCheck(report, "github.token").Status != api.CheckOK ||
		!strings.Contains(doctorCheck(report, "server.settings").Message, "with the GitHub App token (4000 requests an hour at most)") {
		t.Fatalf("doctor: %+v", report)
	}
	if err := os.Remove(program); err != nil {
		t.Fatal(err)
	}
	if ch := doctorCheck(doctor(), "github.token_source"); ch.Status != api.CheckFail || ch.Fix == "" || strings.Contains(ch.Message, program) {
		t.Fatalf("doctor without the program: %+v", ch)
	}
	if _, err := run("", "check"); err == nil {
		t.Fatal("check passes without the program")
	}

	if _, err := run("", "clear"); err != nil {
		t.Fatal(err)
	}
	if cfg, _ = state(); cfg.tokenSource().configured() {
		t.Fatalf("not cleared: %+v", cfg.tokenSource())
	}
	if _, err := run("", "check"); cliutil.Code(err) != cliutil.NotConfigured {
		t.Fatalf("check with none: %v", err)
	}
	if ch := doctorCheck(doctor(), "github.token_source"); ch.Name != "" {
		t.Fatalf("doctor lists a source that is not there: %+v", ch)
	}

	for name, args := range map[string][]string{
		"nothing":               {"set"},
		"both":                  {"set", "--url", signer.URL, "--", "/bin/echo"},
		"relative program":      {"set", "--", "echo"},
		"no such program":       {"set", "--", filepath.Join(dir, "none")},
		"plain http":            {"set", "--url", "http://signer.example.com/token"},
		"no credential":         {"set", "--url", signer.URL},
		"file without --url":    {"set", "--credential-file", "x", "--", "/bin/echo"},
		"an unknown subcommand": {"show"},
	} {
		if _, err := run("", args...); cliutil.Code(err) != cliutil.Usage {
			t.Errorf("%s: exit %d (%v), want a usage error", name, cliutil.Code(err), err)
		}
	}
	tty := newTestCLI("")
	tty.stdinTTY = func() bool { return true }
	if err := tty.main([]string{"github", "token-source", "set", "--url", signer.URL, "--data-dir", dir}); err == nil || !strings.Contains(err.Error(), "terminal") {
		t.Fatalf("credential typed in a terminal: %v", err)
	}
	// Without the check it is saved as it is.
	if _, err := run(testSignerCredential, "set", "--no-check", "--url", "https://signer.example.com/token"); err != nil {
		t.Fatal(err)
	}
}
