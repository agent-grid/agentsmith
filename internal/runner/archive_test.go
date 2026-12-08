package runner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

type archiveEntry struct {
	kind           byte
	name, contents string
	mode           int64
}

func TestArchiveAndConfiguration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the runner tarball fixture executes config.sh and checks Unix permissions")
	}
	const token = "TEST_REGISTRATION_TOKEN"
	root := t.TempDir()
	script := `#!/bin/sh
set -eu
[ "$ACTIONS_RUNNER_INPUT_TOKEN" = TEST_REGISTRATION_TOKEN ]
[ "$#" = 9 ]
[ "$1" = --unattended ]
[ "$2" = --url ]
[ "$3" = https://github.com/acme/web ]
[ "$4" = --name ]
[ "$5" = linux-arm64-3 ]
[ "$6" = --work ]
[ "$7" = _work ]
[ "$8" = --labels ]
[ "$9" = as-gpu,overflow-ci ] || exit 1
printf '%s' TEST_REGISTRATION_
printf '%s\n' TOKEN
: > .runner
`
	archive, digest := makeArchive(t, []archiveEntry{
		{tar.TypeDir, "bin.2.0.0", "", 0750},
		{tar.TypeReg, "config.sh", script, 0755},
		{tar.TypeReg, "bin.2.0.0/example", "example", 0640},
		{tar.TypeSymlink, "bin", "bin.2.0.0", 0777},
		{tar.TypeSymlink, "bin.2.0.0/config", "../config.sh", 0777},
	})
	expected, err := expectedDigest(releaseAsset{Digest: "sha256:" + hex.EncodeToString(digest[:])}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyRelease(archive, expected); err != nil {
		t.Fatal(err)
	}
	expected[0] ^= 1
	if err := verifyRelease(archive, expected); err == nil {
		t.Fatal("accepted a mismatched archive digest")
	}
	if err := extractArchive(archive, root); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "bin", "example")); err != nil || string(data) != "example" {
		t.Fatal("in-root archive symlink does not resolve")
	}
	for path, mode := range map[string]os.FileMode{"config.sh": 0755, "bin.2.0.0": 0750, "bin/example": 0640} {
		info, err := os.Stat(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode {
			t.Fatalf("%s mode = %o, want %o", path, info.Mode().Perm(), mode)
		}
	}
	spec := api.RunnerSpec{Repo: "acme/web", Labels: []string{"as-gpu", "overflow-ci"}}
	var out bytes.Buffer
	if err := configureRunner(t.Context(), root, "linux-arm64-3", spec, token, &out); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(root, ".runner"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("configure did not give generated files a private umask")
	}
	if out.String() != "[redacted]\n" {
		t.Fatal("configuration output did not mask its token")
	}
}

func TestRejectUnsafeArchive(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entries []archiveEntry
	}{
		{"traversal", []archiveEntry{{tar.TypeReg, "../outside", "bad", 0600}}},
		{"absolute", []archiveEntry{{tar.TypeReg, "/home/runner/outside", "bad", 0600}}},
		{"absolute symlink", []archiveEntry{{tar.TypeSymlink, "link", "/home/runner/outside", 0777}}},
		{"escaping symlink", []archiveEntry{{tar.TypeSymlink, "link", "../outside", 0777}}},
		{"writing through symlink", []archiveEntry{{tar.TypeSymlink, "link", "../outside", 0777}, {tar.TypeReg, "link/file", "bad", 0600}}},
		{"hard link", []archiveEntry{{tar.TypeLink, "link", "../outside", 0777}}},
		{"duplicate", []archiveEntry{{tar.TypeReg, "file", "original", 0600}, {tar.TypeReg, "file", "duplicate", 0600}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive, _ := makeArchive(t, tc.entries)
			if err := extractArchive(archive, t.TempDir()); err == nil {
				t.Fatal("unsafe runner archive was accepted")
			}
		})
	}
}

func TestMaskAcrossWrites(t *testing.T) {
	var out bytes.Buffer
	m := &maskedOutput{out: &out, token: "TEST_REGISTRATION_TOKEN"}
	for _, part := range []string{"TEST_", "REGISTRATION_", "TOKEN: ok\n"} {
		if _, err := io.WriteString(m, part); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.flush(); err != nil || out.String() != "[redacted]: ok\n" {
		t.Fatal("token split across writes was not masked")
	}
}

func makeArchive(t *testing.T, entries []archiveEntry) (string, [32]byte) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, entry := range entries {
		header := &tar.Header{Name: entry.name, Mode: entry.mode, Typeflag: entry.kind}
		switch entry.kind {
		case tar.TypeReg:
			header.Size = int64(len(entry.contents))
		case tar.TypeSymlink, tar.TypeLink:
			header.Linkname = entry.contents
		}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if entry.kind == tar.TypeReg {
			if _, err := io.WriteString(tw, entry.contents); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "fixture.tar.gz")
	if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return path, sha256.Sum256(buf.Bytes())
}
