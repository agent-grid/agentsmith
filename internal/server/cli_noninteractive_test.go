//go:build !windows

package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/store"
)

func TestInitPasswordStdin(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "srv")
	c := newTestCLI("a-chosen-password\n")
	if err := c.main([]string{"init", "--data-dir", dir, "--password-stdin"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c.out.String()+c.errOut.String(), "a-chosen-password") || passwordLineRE.MatchString(c.out.String()) {
		t.Fatalf("password echoed:\n%s", c.out)
	}
	if !storedPasswordMatches(t, dir, "a-chosen-password") {
		t.Fatal("stdin password not stored")
	}

	for name, input := range map[string]string{"empty": "", "short": "short\n"} {
		c := newTestCLI(input)
		err := c.main([]string{"init", "--data-dir", filepath.Join(t.TempDir(), "srv"), "--password-stdin"})
		if cliutil.Code(err) != cliutil.Usage {
			t.Errorf("%s password: exit %d (%v), want 2", name, cliutil.Code(err), err)
		}
	}

	c = newTestCLI("a-chosen-password\n")
	c.stdinTTY = func() bool { return true }
	if err := c.main([]string{"init", "--data-dir", filepath.Join(t.TempDir(), "srv"), "--password-stdin"}); cliutil.Code(err) != cliutil.Usage {
		t.Fatalf("terminal stdin: %v, want a usage error", err)
	}
}

func TestInitPasswordFileAndJSON(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "srv")
	pwFile := filepath.Join(t.TempDir(), "admin-password")
	c := newTestCLI("")
	if err := c.main([]string{"init", "--data-dir", dir, "--password-file", pwFile, "--json"}); err != nil {
		t.Fatal(err)
	}
	var res api.ServerInitResult
	if err := json.Unmarshal(c.out.Bytes(), &res); err != nil {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, c.out)
	}
	if res.DataDir != dir || res.PublicURL != "http://127.0.0.1:7878" || res.Listen != defaultListen || res.PasswordFile != pwFile || res.Password != "" {
		t.Fatalf("init --json = %+v", res)
	}
	fi, err := os.Stat(pwFile)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("password file mode: %v %v", fi, err)
	}
	b, _ := os.ReadFile(pwFile)
	pw := strings.TrimSpace(string(b))
	if len(pw) != 24 || !storedPasswordMatches(t, dir, pw) || strings.Contains(c.out.String(), pw) {
		t.Fatal("password file does not hold the stored password, or it was printed")
	}

	// Without a file, --json carries the generated password (shown once).
	c = newTestCLI("")
	if err := c.main([]string{"init", "--data-dir", filepath.Join(t.TempDir(), "srv"), "--json"}); err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(c.out.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"data_dir", "public_url", "listen", "password"} {
		if _, ok := raw[k]; !ok {
			t.Errorf("init --json lacks %q", k)
		}
	}

	// Both password flags at once: a usage error, nothing written.
	other := filepath.Join(t.TempDir(), "srv")
	err = newTestCLI("a-chosen-password").main([]string{"init", "--data-dir", other, "--password-stdin", "--password-file", pwFile})
	if cliutil.Code(err) != cliutil.Usage {
		t.Fatalf("both flags: %v", err)
	}
	if _, err := os.Stat(other); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a refused init created the data dir")
	}
}

func TestPasswdFlags(t *testing.T) {
	dir := initForTest(t)
	c := newTestCLI("another-password-2\n")
	if err := c.main([]string{"passwd", "--data-dir", dir, "--password-stdin"}); err != nil {
		t.Fatal(err)
	}
	if !storedPasswordMatches(t, dir, "another-password-2") || strings.Contains(c.out.String(), "another-password-2") {
		t.Fatal("passwd --password-stdin")
	}
	pwFile := filepath.Join(t.TempDir(), "pw")
	c = newTestCLI("")
	if err := c.main([]string{"passwd", "--data-dir", dir, "--password-file", pwFile}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(pwFile)
	if pw := strings.TrimSpace(string(b)); !storedPasswordMatches(t, dir, pw) || strings.Contains(c.out.String(), pw) {
		t.Fatal("passwd --password-file")
	}
}

func TestTokenCreateJSON(t *testing.T) {
	dir := initForTest(t)
	c := newTestCLI("")
	if err := c.main([]string{"token", "create", "--data-dir", dir, "--json"}); err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(c.out.Bytes(), &raw); err != nil {
		t.Fatalf("stdout is not one JSON object: %v", err)
	}
	if len(raw) != 5 || raw["windows"] != api.WindowsInstallerMissing || raw["id"] == nil || !joinTokenRE.MatchString(raw["token"].(string)) || raw["expires_at"] == "" ||
		!strings.Contains(raw["command"].(string), "--join 'http://127.0.0.1:7878'") {
		t.Fatalf("token create --json has unexpected fields (%d)", len(raw))
	}
}

func TestGitHubSetTokenFile(t *testing.T) {
	dir := initForTest(t)
	const tok = "ghp_TESTTOKENfile000000000000000000000"
	f := filepath.Join(t.TempDir(), "gh")
	if err := os.WriteFile(f, []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := newTestCLI("")
	c.stdinTTY = func() bool { return true } // a terminal is fine when the token comes from a file
	if err := c.main([]string{"github", "set-token", "--data-dir", dir, "--token-file", f}); err != nil {
		t.Fatal(err)
	}
	st, _ := openStore(dir)
	defer st.Close()
	if v, found, _ := st.GetSecret(context.Background(), store.SecretGitHubToken); !found || v != tok {
		t.Fatal("token from file not stored")
	}
	if err := newTestCLI("").main([]string{"github", "set-token", "--data-dir", dir, tok}); cliutil.Code(err) != cliutil.Usage || strings.Contains(err.Error(), tok) {
		t.Fatal("a token argument was not refused as a usage error, or was echoed")
	}
}

func TestServerUsageAndNotConfigured(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "none")
	cases := map[string]struct {
		args []string
		code int
	}{
		"unknown flag":       {[]string{"init", "--bogus"}, cliutil.Usage},
		"unknown command":    {[]string{"frobnicate"}, cliutil.Usage},
		"extra argument":     {[]string{"token", "create", "extra", "--data-dir", missing}, cliutil.Usage},
		"no server.json":     {[]string{"token", "create", "--data-dir", missing}, cliutil.NotConfigured},
		"watch without repo": {[]string{"watch", "add", "--data-dir", missing}, cliutil.Usage},
	}
	for name, tc := range cases {
		c := newTestCLI("")
		err := c.main(tc.args)
		if cliutil.Code(err) != tc.code {
			t.Errorf("%s: exit %d (%v), want %d", name, cliutil.Code(err), err, tc.code)
		}
		if c.errOut.Len() != 0 {
			t.Errorf("%s: flag package wrote to stderr: %q", name, c.errOut)
		}
	}
	c := newTestCLI("")
	if err := c.main([]string{"init", "-h"}); cliutil.Code(err) != cliutil.OK || !strings.Contains(c.out.String(), "-password-stdin") {
		t.Fatalf("init -h: %v %q", err, c.out)
	}
}

func doctorCheck(report api.DoctorReport, name string) api.DoctorCheck {
	for _, c := range report.Checks {
		if c.Name == name {
			return c
		}
	}
	return api.DoctorCheck{}
}

func TestServerDoctor(t *testing.T) {
	healthy := func(context.Context, string) (healthInfo, error) { return healthInfo{}, nil }

	t.Run("not initialised", func(t *testing.T) {
		c := newTestCLI("")
		c.health = healthy
		err := c.main([]string{"doctor", "--data-dir", filepath.Join(t.TempDir(), "none"), "--json"})
		if cliutil.Code(err) != cliutil.CheckFailed || !cliutil.Reported(err) {
			t.Fatalf("want exit 6, got %v", err)
		}
		var report api.DoctorReport
		if json.Unmarshal(c.out.Bytes(), &report) != nil || report.OK || doctorCheck(report, "server.data_dir").Status != api.CheckFail {
			t.Fatalf("report: %s", c.out)
		}
	})

	t.Run("fresh init", func(t *testing.T) {
		dir := initForTest(t)
		c := newTestCLI("")
		c.health = healthy
		if err := c.main([]string{"doctor", "--data-dir", dir, "--json"}); err != nil {
			t.Fatalf("doctor: %v\n%s", err, c.out)
		}
		var report api.DoctorReport
		if err := json.Unmarshal(c.out.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{
			"server.data_dir": api.CheckOK, "server.config": api.CheckOK, "server.transport": api.CheckOK,
			"server.health": api.CheckOK, "github.token": api.CheckWarn, "github.watch": api.CheckWarn, "server.dist": api.CheckWarn,
		}
		for name, status := range want {
			got := doctorCheck(report, name)
			if got.Status != status || (status != api.CheckOK && got.Fix == "") {
				t.Errorf("%s = %+v, want %s with a fix", name, got, status)
			}
		}
		// What Settings no longer shows (SPEC §7): join URL, the GitHub
		// App in effect, sync interval and import window.
		facts := doctorCheck(report, "server.settings")
		for _, want := range []string{"join URL http", "GitHub App Client ID " + DefaultGitHubAppClientID + " (built in)", "GitHub sync every 120 s (set to 60 s; ", "at most 400 GitHub requests an hour (the default; none set);", "job history import window ", " h"} {
			if facts.Status != api.CheckOK || !strings.Contains(facts.Message, want) {
				t.Errorf("server.settings = %+v, lacks %q", facts, want)
			}
		}
	})

	t.Run("token and repo set, server down, loose modes", func(t *testing.T) {
		dir := initForTest(t)
		if err := newTestCLI("ghp_TESTTOKENdoc0000000000000000000000\n").main([]string{"github", "set-token", "--data-dir", dir}); err != nil {
			t.Fatal(err)
		}
		if err := newTestCLI("").main([]string{"watch", "add", "acme/web", "--data-dir", dir}); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(dir, configFileName), 0o644); err != nil {
			t.Fatal(err)
		}
		c := newTestCLI("")
		c.health = func(context.Context, string) (healthInfo, error) { return healthInfo{}, errors.New("no answer") }
		err := c.main([]string{"doctor", "--data-dir", dir})
		if cliutil.Code(err) != cliutil.CheckFailed {
			t.Fatalf("want exit 6, got %v", err)
		}
		out := c.out.String()
		for _, want := range []string{"fail  server.data_dir", "fail  server.health", "ok    github.token", "ok    github.watch", "fix: "} {
			if !strings.Contains(out, want) {
				t.Errorf("output lacks %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "TESTTOKEN") {
			t.Fatal("doctor printed the GitHub token")
		}
		// Read-only: the loose mode is reported, not fixed.
		if fi, _ := os.Stat(filepath.Join(dir, configFileName)); fi.Mode().Perm() != 0o644 {
			t.Fatal("doctor changed a file mode")
		}
	})

	t.Run("refused transport", func(t *testing.T) {
		dir := initForTest(t)
		b, _ := json.Marshal(Config{Listen: "192.0.2.10:7878", PublicURL: "http://192.0.2.10:7878"})
		if err := os.WriteFile(filepath.Join(dir, configFileName), b, 0o600); err != nil {
			t.Fatal(err)
		}
		report := serverDoctor(context.Background(), dir, healthy)
		if doctorCheck(report, "server.transport").Status != api.CheckFail || report.OK {
			t.Fatalf("transport: %+v", doctorCheck(report, "server.transport"))
		}
	})
}

func TestPasswordFileNeverOverwritten(t *testing.T) {
	existing := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(existing, []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// init refuses before it creates anything.
	dir := filepath.Join(t.TempDir(), "srv")
	err := newTestCLI("").main([]string{"init", "--data-dir", dir, "--password-file", existing})
	if cliutil.Code(err) != cliutil.Usage {
		t.Fatalf("init over an existing file: %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("refused init created the data dir")
	}
	// passwd refuses and keeps the old password.
	srv := filepath.Join(t.TempDir(), "srv")
	if err := newTestCLI("first-password-1\n").main([]string{"init", "--data-dir", srv, "--password-stdin"}); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "pw-link")
	if err := os.Link(existing, link); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{existing, link} {
		err := newTestCLI("").main([]string{"passwd", "--data-dir", srv, "--password-file", target})
		if cliutil.Code(err) != cliutil.Usage || strings.Contains(err.Error(), target) {
			t.Fatalf("passwd over an existing path: %v", err)
		}
	}
	if b, _ := os.ReadFile(existing); string(b) != "keep\n" || !storedPasswordMatches(t, srv, "first-password-1") {
		t.Fatal("a refused passwd changed the file or the password")
	}
}

func TestMisplacedSecretsAreNotEchoed(t *testing.T) {
	const secret = "xxxxSENTINELxxxx"
	missing := filepath.Join(t.TempDir(), "none")
	cases := [][]string{
		{"init", "--data-dir", missing, "--password-stdin", secret, "--json"},
		{"init", "--data-dir", missing, "--password-stdin=" + secret},
		{"passwd", "--data-dir", missing, secret},
		{"token", "create", "--data-dir", missing, secret},
		{"github", "set-token", "--data-dir", missing, secret},
		{"burst", "set-credential", secret, "--data-dir", missing},
		{"burst", "set-credential", "azure", secret, "--data-dir", missing},
		{"burst", "set-credential", "azure", "--" + secret, "--data-dir", missing},
		{"burst", secret, "azure"},
		{"run", "--data-dir", missing, secret},
		{"doctor", "--data-dir", missing, secret},
	}
	for _, args := range cases {
		c := newTestCLI("")
		err := c.main(args)
		if cliutil.Code(err) != cliutil.Usage {
			t.Errorf("%v: exit %d, want 2", args[:2], cliutil.Code(err))
		}
		if err != nil && strings.Contains(err.Error(), secret) || strings.Contains(c.out.String()+c.errOut.String(), secret) {
			t.Errorf("%v: the misplaced value was echoed", args[:2])
		}
	}
	// A token given where --token-file expects a path.
	err := newTestCLI("").main([]string{"github", "set-token", "--data-dir", initForTest(t), "--token-file", secret})
	if cliutil.Code(err) != cliutil.Usage || strings.Contains(err.Error(), secret) {
		t.Fatalf("--token-file with a token: %v", err)
	}
}

// unblockFIFO lets go whoever is blocked on opening, reading or writing the FIFO
// at path, for a test that found it there: it must not outlive the test. It is
// open for a moment, so that a blocked open sees it, and closed again, so that a
// read or a write ends too.
func unblockFIFO[T any](path string, done <-chan T) {
	ended := func() bool {
		select {
		case <-done:
			return true
		case <-time.After(50 * time.Millisecond):
			return false
		}
	}
	for range 50 {
		f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
		if err != nil {
			return
		}
		over := ended()
		_ = f.Close()
		if over || ended() {
			return
		}
	}
}

// --password-file must never point at something that exists: not the
// database, not a FIFO (refused without blocking), not a planted file.
func TestPasswordFileRefusesUnsafeTargets(t *testing.T) {
	srv := filepath.Join(t.TempDir(), "srv")
	if err := newTestCLI("first-password-1\n").main([]string{"init", "--data-dir", srv, "--password-stdin"}); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(srv, dbFileName)
	before, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{db, configPath(srv), fifo} {
		done := make(chan error, 1)
		go func() {
			defer close(done)
			done <- newTestCLI("").main([]string{"passwd", "--data-dir", srv, "--password-file", target})
		}()
		select {
		case err := <-done:
			if cliutil.Code(err) != cliutil.Usage {
				t.Errorf("%s: %v, want a usage error", filepath.Base(target), err)
			}
		case <-time.After(5 * time.Second):
			if target == fifo {
				unblockFIFO(fifo, done)
			}
			t.Fatalf("%s: passwd blocked", filepath.Base(target))
		}
	}
	if after, _ := os.ReadFile(db); !bytes.Equal(before, after) {
		t.Fatal("the database changed")
	}
	if !storedPasswordMatches(t, srv, "first-password-1") {
		t.Fatal("the password changed")
	}
	// init too, before it writes server.json.
	err = newTestCLI("").main([]string{"init", "--data-dir", srv, "--force", "--password-file", db})
	if cliutil.Code(err) != cliutil.Usage || !storedPasswordMatches(t, srv, "first-password-1") {
		t.Fatalf("init --force --password-file over the db: %v", err)
	}
}

func TestTokenFilesMustBePrivate(t *testing.T) {
	dir := initForTest(t)
	f := filepath.Join(t.TempDir(), "gh")
	if err := os.WriteFile(f, []byte("ghp_TESTTOKENloose00000000000000000000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f, 0o644); err != nil {
		t.Fatal(err)
	}
	err := newTestCLI("").main([]string{"github", "set-token", "--data-dir", dir, "--token-file", f})
	if cliutil.Code(err) != cliutil.Usage || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("0644 token file: %v", err)
	}
	st, _ := openStore(dir)
	defer st.Close()
	if _, found, _ := st.GetSecret(context.Background(), store.SecretGitHubToken); found {
		t.Fatal("a token from a 0644 file was stored")
	}
}

func TestMoreUsageExitCodes(t *testing.T) {
	dir := initForTest(t)
	cert := filepath.Join(t.TempDir(), "cert.pem")
	_ = os.WriteFile(cert, []byte("x"), 0o600)
	cases := map[string]struct {
		stdin string
		args  []string
	}{
		"init tls cert alone":   {"", []string{"init", "--data-dir", filepath.Join(t.TempDir(), "srv"), "--tls-cert", cert}},
		"run tls cert alone":    {"", []string{"run", "--data-dir", dir, "--tls-cert", cert}},
		"uses out of range":     {"", []string{"token", "create", "--data-dir", dir, "--uses", "51"}},
		"ttl out of range":      {"", []string{"token", "create", "--data-dir", dir, "--ttl", "200h"}},
		"empty piped token":     {"", []string{"github", "set-token", "--data-dir", dir}},
		"tailscale with listen": {"", []string{"init", "--data-dir", filepath.Join(t.TempDir(), "srv"), "--tailscale", "--listen", "127.0.0.1:1"}},
		"demo off loopback":     {"", []string{"run", "--demo", "--listen", "192.0.2.10:7878"}},
	}
	for name, tc := range cases {
		if err := newTestCLI(tc.stdin).main(tc.args); cliutil.Code(err) != cliutil.Usage {
			t.Errorf("%s: exit %d (%v), want 2", name, cliutil.Code(err), err)
		}
	}
	c := newTestCLI("")
	if err := c.main([]string{"doctor", "--json", "-h"}); cliutil.Code(err) != cliutil.OK || c.out.Len() != 0 || c.errOut.Len() == 0 {
		t.Fatalf("doctor --json -h: %v stdout=%q", err, c.out)
	}
}

func TestServerDoctorQuotesPaths(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "my data $(touch x)")
	report := serverDoctor(context.Background(), dir, func(context.Context, string) (healthInfo, error) { return healthInfo{}, nil })
	fix := doctorCheck(report, "server.data_dir").Fix
	if !strings.Contains(fix, "'"+dir+"'") {
		t.Fatalf("path not shell-quoted in %q", fix)
	}
}

// server doctor reads the database from a private copy: a cleanly closed
// data dir keeps no sidecars, and a pending WAL keeps its bytes.
func TestServerDoctorLeavesDataDirUntouched(t *testing.T) {
	healthy := func(context.Context, string) (healthInfo, error) { return healthInfo{}, nil }
	state := func(dir string) map[string]string {
		out := map[string]string{}
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
			fi, _ := e.Info()
			out[e.Name()] = fmt.Sprintf("%v %x", fi.Mode(), sha256.Sum256(b))
		}
		return out
	}
	t.Run("clean", func(t *testing.T) {
		dir := initForTest(t)
		before := state(dir)
		if _, ok := before[dbFileName+"-wal"]; ok {
			t.Fatal("fixture has a WAL")
		}
		report := serverDoctor(context.Background(), dir, healthy)
		if doctorCheck(report, "github.token").Status != api.CheckWarn {
			t.Fatalf("github.token = %+v", doctorCheck(report, "github.token"))
		}
		if after := state(dir); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Fatalf("data dir changed:\nbefore %v\nafter  %v", before, after)
		}
	})
	t.Run("pending WAL", func(t *testing.T) {
		dir := initForTest(t)
		src := filepath.Join(t.TempDir(), dbFileName)
		w, err := store.Open(src)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		if err := w.PutSecret(context.Background(), store.SecretGitHubToken, "ghp_TESTTOKENpending"); err != nil {
			t.Fatal(err)
		}
		for _, suffix := range []string{"", "-wal", "-shm"} {
			b, err := os.ReadFile(src + suffix)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, dbFileName+suffix), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		before := state(dir)
		report := serverDoctor(context.Background(), dir, healthy)
		if doctorCheck(report, "github.token").Status != api.CheckOK {
			t.Fatalf("token in the WAL not seen: %+v", doctorCheck(report, "github.token"))
		}
		if after := state(dir); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Fatalf("data dir changed:\nbefore %v\nafter  %v", before, after)
		}
	})
}

func TestServerDoctorRefusesRootOnForeignDataDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs a data dir owned by a non-root account")
	}
	dir := initForTest(t)
	old := geteuid
	geteuid = func() int { return 0 }
	defer func() { geteuid = old }()
	c := newTestCLI("")
	err := c.main([]string{"doctor", "--data-dir", dir})
	if err == nil || cliutil.Code(err) != cliutil.Failure || !strings.Contains(err.Error(), "sudo -u") || c.out.Len() != 0 {
		t.Fatalf("root on a foreign data dir: %v", err)
	}
}

func TestNoEchoOfURLUserinfoOrFlagSyntax(t *testing.T) {
	const secret = "xxxxSENTINELxxxx"
	missing := filepath.Join(t.TempDir(), "srv")
	cases := [][]string{
		{"init", "--data-dir", missing, "--public-url", "http://admin:" + secret + "@ci.example.com"},
		{"init", "--data-dir", missing, "---password-file=" + secret},
		{"init", "--data-dir", missing, "-" + secret},
		{"init", "--data-dir", missing, "--listen", secret},
		{"token", "create", "--data-dir", missing, "--ttl=" + secret},
		{secret},
		{"watch", "add", secret + "/x/y", "--data-dir", missing},
	}
	for _, args := range cases {
		c := newTestCLI("")
		err := c.main(args)
		if cliutil.Code(err) != cliutil.Usage {
			t.Errorf("%d args: exit %d (%v), want 2", len(args), cliutil.Code(err), err)
		}
		if err != nil && strings.Contains(err.Error(), secret) || strings.Contains(c.out.String()+c.errOut.String(), secret) {
			t.Errorf("echoed: %v", err)
		}
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a refused init created the data dir")
	}
}

func TestInitPasswordFileFailureLeavesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "srv")
	nothing := func(t *testing.T) {
		t.Helper()
		if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
			t.Fatalf("init left %d files in the data dir", len(entries))
		}
	}
	// Missing parent directory for the password file.
	badFile := filepath.Join(t.TempDir(), "no-such-dir", "pw")
	if err := newTestCLI("").main([]string{"init", "--data-dir", dir, "--password-file", badFile}); err == nil {
		t.Fatal("init succeeded without a password file")
	}
	nothing(t)
	// The password file where server.json or the database would go.
	for _, inside := range []string{configPath(dir), filepath.Join(dir, dbFileName), filepath.Join(dir, "sub", "pw")} {
		err := newTestCLI("").main([]string{"init", "--data-dir", dir, "--password-file", inside})
		if cliutil.Code(err) != cliutil.Usage {
			t.Fatalf("password file inside the data dir: %v", err)
		}
		nothing(t)
	}
	// A failure after the password file: it is removed with everything else.
	pwFile := filepath.Join(t.TempDir(), "pw")
	c := newTestCLI("")
	c.writeConfig = func(Config) error { return errors.New("injected config failure") }
	if err := c.main([]string{"init", "--data-dir", dir, "--password-file", pwFile}); err == nil {
		t.Fatal("init succeeded despite the config failure")
	}
	if _, err := os.Stat(pwFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("password file of a failed init kept")
	}
	nothing(t)
	// The corrected retry just works.
	if err := newTestCLI("").main([]string{"init", "--data-dir", dir, "--password-file", pwFile}); err != nil {
		t.Fatalf("corrected retry: %v", err)
	}
	b, _ := os.ReadFile(pwFile)
	if !storedPasswordMatches(t, dir, strings.TrimSpace(string(b))) {
		t.Fatal("retry did not store the password from the file")
	}
}

// Bad input is refused before the data dir is opened, which would tighten
// file modes.
func TestInputCheckedBeforeDataDirIsTouched(t *testing.T) {
	dir := initForTest(t)
	if err := os.Chmod(configPath(dir), 0o644); err != nil {
		t.Fatal(err)
	}
	loose := filepath.Join(t.TempDir(), "gh")
	if err := os.WriteFile(loose, []byte("ghp_TESTTOKENloose0000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"github", "set-token", "--data-dir", dir, "--token-file", loose},
		{"github", "set-token", "--data-dir", dir},
		{"token", "create", "--data-dir", dir, "--uses", "99"},
		{"passwd", "--data-dir", dir, "--password-file", configPath(dir)},
	} {
		if err := newTestCLI("").main(args); cliutil.Code(err) != cliutil.Usage {
			t.Errorf("%v: %v, want a usage error", args[:2], err)
		}
		if fi, _ := os.Stat(configPath(dir)); fi.Mode().Perm() != 0o644 {
			t.Fatalf("%v touched the data dir before refusing", args[:2])
		}
	}
}

// A failed init removes only what it created: a WAL that was already there
// (it may hold committed data) is never touched.
func TestFailedInitKeepsPreexistingFiles(t *testing.T) {
	wal := []byte("pre-existing WAL bytes")
	t.Run("WAL without its database", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "srv")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, dbFileName+"-wal"), wal, 0o600); err != nil {
			t.Fatal(err)
		}
		err := newTestCLI("").main([]string{"init", "--data-dir", dir})
		if err == nil || !strings.Contains(err.Error(), "may hold data") {
			t.Fatalf("init beside an orphan WAL: %v", err)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, dbFileName+"-wal")); !bytes.Equal(b, wal) {
			t.Fatal("the pre-existing WAL was changed or removed")
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 1 {
			t.Fatalf("init left %d entries, want only the WAL", len(entries))
		}
	})
	t.Run("symlinked data dir", func(t *testing.T) {
		real := t.TempDir()
		if err := os.WriteFile(filepath.Join(real, dbFileName+"-wal"), wal, 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(t.TempDir(), "srv")
		if err := os.Symlink(real, link); err != nil {
			t.Fatal(err)
		}
		pw := filepath.Join(t.TempDir(), "pw")
		if err := newTestCLI("").main([]string{"init", "--data-dir", link, "--password-file", pw}); err == nil {
			t.Fatal("init accepted a symlinked data dir")
		}
		if b, _ := os.ReadFile(filepath.Join(real, dbFileName+"-wal")); !bytes.Equal(b, wal) {
			t.Fatal("the WAL behind the symlink was changed or removed")
		}
		if _, err := os.Lstat(pw); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("a password file was written for a refused data dir")
		}
	})
	t.Run("invalid entry in a regular data dir", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "srv")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, dbFileName+"-wal"), wal, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(dir, dbFileName), 0o700); err != nil { // not a regular file
			t.Fatal(err)
		}
		if err := newTestCLI("").main([]string{"init", "--data-dir", dir}); err == nil {
			t.Fatal("init accepted a directory where the database goes")
		}
		if b, _ := os.ReadFile(filepath.Join(dir, dbFileName+"-wal")); !bytes.Equal(b, wal) {
			t.Fatal("the pre-existing WAL was changed or removed")
		}
	})
	t.Run("--force keeps the existing database when the password fails", func(t *testing.T) {
		dir := initForTest(t)
		before, _ := os.ReadFile(filepath.Join(dir, dbFileName))
		c := newTestCLI("")
		c.writeConfig = func(Config) error { return errors.New("injected config failure") }
		if err := c.main([]string{"init", "--force", "--data-dir", dir}); err == nil {
			t.Fatal("init succeeded")
		}
		after, err := os.ReadFile(filepath.Join(dir, dbFileName))
		if err != nil || !bytes.Equal(before, after) || !pathExists(configPath(dir)) {
			t.Fatal("a failed init --force removed or changed existing files")
		}
	})
}

// The password file is checked and written at one resolved path: a symlink
// followed by ".." or a case variant of the data dir cannot reach
// server.json.
func TestPasswordFilePathResolvesBeforeCheck(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "srv")
	if err := newTestCLI("first-password-1\n").main([]string{"init", "--data-dir", dir, "--password-stdin"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(filepath.Join(dir, "child"), link); err != nil {
		t.Fatal(err)
	}
	cfgBefore, _ := os.ReadFile(configPath(dir))
	paths := []string{
		link + "/../server.json.pw",        // resolves into the data dir
		link + "/../child/pw",              // inside, via the symlink
		filepath.Join(base, "SRV") + "/pw", // case variant: the data dir on a case-insensitive fs, absent otherwise
		base + "/..",
		base + "/",
	}
	for _, p := range paths {
		for _, cmd := range [][]string{
			{"passwd", "--data-dir", dir, "--password-file", p},
			{"init", "--force", "--data-dir", dir, "--password-file", p},
		} {
			err := newTestCLI("").main(cmd)
			if err == nil {
				t.Fatalf("%s accepted %q", cmd[0], p)
			}
		}
	}
	if after, _ := os.ReadFile(configPath(dir)); !bytes.Equal(cfgBefore, after) || !storedPasswordMatches(t, dir, "first-password-1") {
		t.Fatal("server.json or the password changed")
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "child"))
	if len(entries) != 0 {
		t.Fatal("a password file was written inside the data dir")
	}
}

func TestWatchVerbAndTLSPathNotEchoed(t *testing.T) {
	const secret = "xxxxSENTINELxxxx"
	missing := filepath.Join(t.TempDir(), "srv")
	for _, args := range [][]string{
		{"watch", secret, "--bogus"},
		{"watch", secret},
		{"init", "--data-dir", missing, "--tls-cert", "/nope/" + secret, "--tls-key", "/nope/" + secret},
	} {
		c := newTestCLI("")
		err := c.main(args)
		if cliutil.Code(err) != cliutil.Usage || strings.Contains(err.Error(), secret) || strings.Contains(c.out.String()+c.errOut.String(), secret) {
			t.Errorf("%s: %v", args[0], err)
		}
	}
	err := newTestCLI("").main([]string{"init", "--data-dir", missing, "--tls-cert", "/nope/" + secret, "--tls-key", "/nope/x"})
	if err == nil || !strings.Contains(err.Error(), "--tls-cert") {
		t.Fatalf("TLS error does not name the option: %v", err)
	}
}

// server github clear-token removes the poll or provision token.
func TestGitHubClearToken(t *testing.T) {
	dir := initForTest(t)
	for _, kind := range []string{"", "--provision"} {
		args := []string{"github", "set-token", "--data-dir", dir}
		if kind != "" {
			args = append(args, kind)
		}
		if err := newTestCLI("ghp_TESTTOKENclear000000000000000000000\n").main(args); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range [][]string{{}, {"--poll", "--provision"}, {"--poll", "extra"}} {
		if err := newTestCLI("").main(append([]string{"github", "clear-token", "--data-dir", dir}, bad...)); cliutil.Code(err) != cliutil.Usage {
			t.Errorf("clear-token %v: %v", bad, err)
		}
	}
	has := func(key string) bool {
		_, st, err := openAdmin(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		_, found, err := st.GetSecret(context.Background(), key)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	c := newTestCLI("")
	if err := c.main([]string{"github", "clear-token", "--provision", "--data-dir", dir}); err != nil || !strings.Contains(c.out.String(), "provision token removed") {
		t.Fatalf("clear provision: %v %s", err, c.out)
	}
	if has(store.SecretGitHubProvisionToken) || !has(store.SecretGitHubToken) {
		t.Fatal("clear --provision removed the wrong token")
	}
	if err := newTestCLI("").main([]string{"github", "clear-token", "--poll", "--data-dir", dir}); err != nil || has(store.SecretGitHubToken) {
		t.Fatalf("clear poll: %v", err)
	}
	c = newTestCLI("")
	if err := c.main([]string{"github", "clear-token", "--poll", "--data-dir", dir}); err != nil || !strings.Contains(c.out.String(), "No GitHub poll token") {
		t.Fatalf("clear again: %v %s", err, c.out)
	}
}
