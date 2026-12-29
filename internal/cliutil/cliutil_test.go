package cliutil

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

func TestCodes(t *testing.T) {
	cases := []struct {
		err  error
		code int
		name string
	}{
		{nil, OK, ""},
		{flag.ErrHelp, OK, ""},
		{errors.New("boom"), Failure, "error"},
		{Usagef("bad"), Usage, "usage"},
		{fmt.Errorf("wrapped: %w", Errorf(NotConfigured, "x")), NotConfigured, "not_configured"},
		{Wrap(Failure, Errorf(Unreachable, "x")), Unreachable, "unreachable"},
		{MarkReported(Errorf(AuthRefused, "x")), AuthRefused, "auth_refused"},
		{Errorf(CheckFailed, "x"), CheckFailed, "check_failed"},
	}
	for _, tc := range cases {
		if got := Code(tc.err); got != tc.code {
			t.Errorf("Code(%v) = %d, want %d", tc.err, got, tc.code)
		}
		if tc.err != nil && tc.code != OK && NewErrorJSON(tc.err).Error.Code != tc.name {
			t.Errorf("NewErrorJSON(%v).code = %q, want %q", tc.err, NewErrorJSON(tc.err).Error.Code, tc.name)
		}
	}
	if !Reported(MarkReported(errors.New("x"))) || Reported(errors.New("x")) {
		t.Fatal("Reported is wrong")
	}
}

func TestLineIsOneLine(t *testing.T) {
	if got := Line(errors.New("first\n\n  second\tthird ")); got != "first second third" {
		t.Fatalf("Line = %q", got)
	}
}

func TestWantsJSON(t *testing.T) {
	for args, want := range map[string]bool{"--json": true, "list --json": true, "-json": true, "list": false, "-- --json": false} {
		if got := WantsJSON(strings.Fields(args)); got != want {
			t.Errorf("WantsJSON(%q) = %v", args, got)
		}
	}
}

func TestParse(t *testing.T) {
	fs := flag.NewFlagSet("agentsmith demo", flag.ContinueOnError)
	fs.Bool("json", false, "print JSON")
	if err := Parse(fs, []string{"--nope"}, io.Discard, io.Discard); Code(err) != Usage || strings.Contains(err.Error(), "\n") {
		t.Fatalf("bad flag: %v", err)
	}
	var help strings.Builder
	if err := Parse(fs, []string{"-h"}, &help, io.Discard); !errors.Is(err, flag.ErrHelp) || Code(err) != OK || !strings.Contains(help.String(), "-json") {
		t.Fatalf("help: %v %q", err, help.String())
	}
}

func TestSecretFiles(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "pw")
	if err := WriteSecretFile(p, "s3cret-TEST"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Fatalf("stat: %v, %v", fi, err)
	}
	got, err := ReadSecretFile(p, 64)
	if err != nil || got != "s3cret-TEST" {
		t.Fatalf("ReadSecretFile = %q, %v", got, err)
	}
	t.Run("symlink", func(t *testing.T) {
		link := filepath.Join(dir, "link")
		testutil.Symlink(t, p, link)
		if err := WriteSecretFile(link, "x"); err == nil {
			t.Fatal("wrote through a symlink")
		}
		if b, _ := os.ReadFile(p); string(b) != "s3cret-TEST\n" {
			t.Fatal("symlink target changed")
		}
		if _, err := ReadSecretFile(link, 64); Code(err) != Usage {
			t.Fatalf("read through a symlink: %v", err)
		}
	})
	empty := filepath.Join(dir, "empty")
	if err := WriteSecretFile(empty, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSecretFile(empty, 64); Code(err) != Usage {
		t.Fatal("empty secret file accepted")
	}
	if _, err := ReadSecretFile(p, 4); Code(err) != Usage {
		t.Fatal("oversized secret file accepted")
	}
}

// WriteSecretFile must never write through an existing directory entry: a
// planted file someone already holds open, or a hard link to another file.
func TestWriteSecretFileRefusesExistingPaths(t *testing.T) {
	dir := t.TempDir()
	planted := filepath.Join(dir, "pw")
	if err := os.WriteFile(planted, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(planted, 0o666); err != nil {
		t.Fatal(err)
	}
	spy, err := os.Open(planted) // opened while the file was 0666
	if err != nil {
		t.Fatal(err)
	}
	defer spy.Close()
	if err := WriteSecretFile(planted, "s3cret-TEST-pw"); err == nil {
		t.Error("wrote into an existing file")
	}
	if b, _ := io.ReadAll(spy); len(b) > 0 {
		t.Errorf("a descriptor opened before the write can read the secret: %q", b)
	}

	victim := filepath.Join(dir, "victim.conf")
	if err := os.WriteFile(victim, []byte("important\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(victim, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "pw2")
	if err := os.Link(victim, link); err != nil {
		t.Fatal(err)
	}
	if err := WriteSecretFile(link, "s3cret-TEST-pw"); err == nil {
		t.Error("wrote through a hard link")
	}
	if got, _ := os.ReadFile(victim); string(got) != "important\n" {
		t.Errorf("hard-link target changed to %q", got)
	}
	if fi, _ := os.Stat(victim); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o644 {
		t.Errorf("hard-link target mode changed to %04o", fi.Mode().Perm())
	}
	if err := WriteSecretFile(link, "x"); err != nil && strings.Contains(err.Error(), link) {
		t.Error("error repeats the path")
	}
}

func TestReadSecretFileRefusesLooseModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows enforces DACLs instead of Unix permission bits")
	}
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte("asj_TESTTOKEN\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadSecretFile(p, 64); err != nil || got != "asj_TESTTOKEN" {
		t.Fatalf("0600 file: %q %v", got, err)
	}
	for _, mode := range []os.FileMode{0o640, 0o604, 0o644, 0o660, 0o610} {
		_ = os.Chmod(p, mode)
		_, err := ReadSecretFile(p, 64)
		if Code(err) != Usage || !strings.Contains(err.Error(), "chmod 600") || strings.Contains(err.Error(), p) {
			t.Errorf("mode %04o: %v", mode, err)
		}
	}
}

func TestIsTerminal(t *testing.T) {
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	if IsTerminal(null) {
		t.Fatal("/dev/null is not a terminal")
	}
	r, w, _ := os.Pipe()
	defer r.Close()
	defer w.Close()
	if IsTerminal(r) {
		t.Fatal("a pipe is not a terminal")
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"/home/runner/.agentsmith": "/home/runner/.agentsmith",
		"build-1-a1b2":             "build-1-a1b2",
		"/srv/my data":             "'/srv/my data'",
		"/x/$(touch pwned)":        "'/x/$(touch pwned)'",
		"it's":                     `'it'\''s'`,
		"":                         "''",
	} {
		if got := ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestHelpUnderJSONGoesToStderr(t *testing.T) {
	fs := flag.NewFlagSet("agentsmith demo", flag.ContinueOnError)
	fs.Bool("json", false, "print JSON")
	var out, errOut strings.Builder
	if err := Parse(fs, []string{"--json", "-h"}, &out, &errOut); Code(err) != OK || out.Len() != 0 || !strings.Contains(errOut.String(), "-json") {
		t.Fatalf("--json -h: %v stdout=%q stderr=%q", err, out.String(), errOut.String())
	}
}

func TestNamedOptionHelp(t *testing.T) {
	const usage = "agentsmith demo --file FILE"
	for _, args := range [][]string{{"--json", "--help"}, {"-h", "--json"}} {
		var out, errOut strings.Builder
		err := HelpOrUsage(args, &out, &errOut, usage)
		if !errors.Is(err, flag.ErrHelp) || out.Len() != 0 || errOut.String() != usage+"\n" {
			t.Fatal("expected only help on stderr")
		}
		errOut.Reset()
		fs := flag.NewFlagSet("demo", flag.ContinueOnError)
		file := fs.String("file", "", "")
		err = ParseOptions(fs, append([]string{"--file", "private-value"}, args...), &out, &errOut, usage)
		if !errors.Is(err, flag.ErrHelp) || out.Len() != 0 || errOut.String() != usage+"\n" || *file != "" {
			t.Fatal("help must precede option processing and leave stdout empty under --json")
		}
	}
}

func TestParseDoesNotEchoFlagValues(t *testing.T) {
	fs := flag.NewFlagSet("agentsmith demo", flag.ContinueOnError)
	fs.Bool("password-stdin", false, "")
	fs.Int("count", 1, "")
	for _, arg := range []string{"--password-stdin=xxxxSENTINELxxxx", "--count=xxxxSENTINELxxxx"} {
		err := Parse(fs, []string{arg}, io.Discard, io.Discard)
		if Code(err) != Usage || strings.Contains(err.Error(), "xxxxSENTINELxxxx") || !strings.Contains(err.Error(), "invalid value for -") {
			t.Errorf("%s: %v", arg, err)
		}
	}
}

func TestFlagErrorsNameOnlyKnownFlags(t *testing.T) {
	const secret = "xxxxSENTINELxxxx"
	for arg, want := range map[string]string{
		"---password-file=" + secret: "invalid flag syntax",
		"--" + secret:                "unknown flag",
		"--" + secret + "=x":         "unknown flag",
		"--count=" + secret:          "invalid value for --count",
		"--password-file":            "--password-file needs a value",
	} {
		fs := flag.NewFlagSet("agentsmith demo", flag.ContinueOnError)
		fs.String("password-file", "", "")
		fs.Int("count", 1, "")
		err := Parse(fs, []string{arg}, io.Discard, io.Discard)
		if Code(err) != Usage || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v (want %q)", strings.ReplaceAll(arg, secret, "SECRET"), err, want)
		}
	}
}
