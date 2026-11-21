package cliutil

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	if err := Parse(fs, []string{"--nope"}, io.Discard); Code(err) != Usage || strings.Contains(err.Error(), "\n") {
		t.Fatalf("bad flag: %v", err)
	}
	var help strings.Builder
	if err := Parse(fs, []string{"-h"}, &help); !errors.Is(err, flag.ErrHelp) || Code(err) != OK || !strings.Contains(help.String(), "-json") {
		t.Fatalf("help: %v %q", err, help.String())
	}
}

func TestSecretFiles(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "pw")
	if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteSecretFile(p, "s3cret-TEST"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", fi.Mode().Perm())
	}
	got, err := ReadSecretFile(p, 64)
	if err != nil || got != "s3cret-TEST" {
		t.Fatalf("ReadSecretFile = %q, %v", got, err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(p, link); err != nil {
		t.Fatal(err)
	}
	if err := WriteSecretFile(link, "x"); err == nil {
		t.Fatal("wrote through a symlink")
	}
	if _, err := ReadSecretFile(link, 64); Code(err) != Usage {
		t.Fatalf("read through a symlink: %v", err)
	}
	empty := filepath.Join(dir, "empty")
	_ = os.WriteFile(empty, []byte("\n"), 0o600)
	if _, err := ReadSecretFile(empty, 64); Code(err) != Usage {
		t.Fatal("empty secret file accepted")
	}
	if _, err := ReadSecretFile(p, 4); Code(err) != Usage {
		t.Fatal("oversized secret file accepted")
	}
}
