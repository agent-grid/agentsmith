package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/release"
)

const (
	version = "v0.2.0"
	commit  = "0123456789abcdef0123456789abcdef01234567"
)

func TestKeygen(t *testing.T) {
	var out, log bytes.Buffer
	if err := run([]string{"keygen"}, &out, &log, false); err == nil || out.Len() != 0 {
		t.Fatal("the private key went to something that is no pipe")
	}
	if err := run([]string{"keygen"}, &out, &log, true); err != nil {
		t.Fatal(err)
	}
	t.Setenv(keyVariable, out.String()+"\n")
	key, err := readKey()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey))) {
		t.Error("the public half is not that of the private one")
	}
	if strings.Contains(log.String(), out.String()) {
		t.Error("the private half is in the messages")
	}
}

func TestBadKeyIsNotRepeated(t *testing.T) {
	for _, bad := range []string{"", "  ", "NOTAKEY", base64.StdEncoding.EncodeToString(make([]byte, 31))} {
		t.Setenv(keyVariable, bad)
		_, err := readKey()
		if err == nil {
			t.Errorf("%q is taken as a key", bad)
		} else if strings.TrimSpace(bad) != "" && strings.Contains(err.Error(), bad) {
			t.Errorf("the message repeats the key: %v", err)
		}
	}
}

// The public half of this key is in no build, so nothing may be signed with it.
func TestSignRefusesAnUnknownKey(t *testing.T) {
	t.Setenv(keyVariable, base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, ed25519.SeedSize)))
	var out, log bytes.Buffer
	err := run([]string{"sign", version, commit, strings.Repeat("a", 64)}, &out, &log, true)
	if !errors.Is(err, release.ErrNoKey) && !errors.Is(err, release.ErrSignature) {
		t.Errorf("err = %v", err)
	}
	if out.Len() != 0 {
		t.Error("a signature was written")
	}
}

func TestVerifyRefuses(t *testing.T) {
	dir := t.TempDir()
	var out, log bytes.Buffer
	check := func() error { return run([]string{"verify", dir, version, commit}, &out, &log, true) }
	if err := check(); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("no files: %v", err)
	}
	for _, name := range []string{"checksums.txt", release.SignatureFile} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := check(); err == nil {
		t.Error("a signature that is none is good")
	}
	// A good signature, but not for the commit that was asked for.
	signedCommit := commit
	verifySignature = func(signature, checksums []byte, v string) (string, error) {
		if string(signature) != "x\n" || string(checksums) != "x\n" || v != version {
			t.Errorf("checked %q, %q, %q", signature, checksums, v)
		}
		return signedCommit, nil
	}
	t.Cleanup(func() { verifySignature = release.Verify })
	if err := check(); err != nil {
		t.Errorf("the right commit: %v", err)
	}
	signedCommit = strings.Repeat("0", 40)
	if err := check(); err == nil {
		t.Error("the wrong commit is good")
	}
	for _, args := range [][]string{nil, {"sign"}, {"verify", dir}, {"keygen", "x"}, {"other"}} {
		if err := run(args, &out, &log, true); err == nil {
			t.Errorf("%q: accepted", args)
		}
	}
	if out.Len() != 0 {
		t.Errorf("output: %s", out.String())
	}
}
