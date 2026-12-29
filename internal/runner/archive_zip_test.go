package runner

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"fmt"
	"hash/crc32"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

type zipEntry struct {
	name, body string
	mode       fs.FileMode // the entry's type; 0 is a regular file
	store      bool        // write without compression
	attrs      uint32      // extra external (DOS) attributes
	declared   uint64      // when not 0: the size the header claims, whatever body holds
}

func zipFiles(names ...string) []zipEntry {
	entries := make([]zipEntry, len(names))
	for i, name := range names {
		entries[i] = zipEntry{name: name, body: "data"}
	}
	return entries
}

// makeZIP writes the entries to a new archive and returns its path and digest.
func makeZIP(t *testing.T, entries []zipEntry) (string, []byte) {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.store {
			h.Method = zip.Store
		}
		if e.mode != 0 {
			h.SetMode(e.mode | 0777)
		}
		h.ExternalAttrs |= e.attrs
		body, create := []byte(e.body), w.CreateHeader
		if e.declared != 0 {
			var packed bytes.Buffer
			fw, _ := flate.NewWriter(&packed, flate.BestSpeed)
			fw.Write(body)
			fw.Close()
			h.UncompressedSize64, h.CompressedSize64, h.CRC32 = e.declared, uint64(packed.Len()), crc32.ChecksumIEEE(body)
			body, create = packed.Bytes(), w.CreateRaw
		}
		out, err := create(h)
		if err == nil {
			_, err = out.Write(body)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "runner.zip")
	if err := os.WriteFile(archive, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(buf.Bytes())
	return archive, digest[:]
}

// extractZIP opens the archive the way a caller must, and extracts it. Off
// Windows the opener must refuse, and the test opens the file itself.
func extractZIP(t *testing.T, archive string, digest []byte, destination string) error {
	t.Helper()
	held, err := openRunnerZIP(archive)
	if runtime.GOOS != "windows" {
		if err == nil {
			t.Fatal("openRunnerZIP did not fail closed off Windows")
		}
		var file *os.File
		file, err = os.Open(archive)
		held = &runnerZIP{file}
	}
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	return extractRunnerZIP(held, digest, destination)
}

func TestRunnerZIPExtracts(t *testing.T) {
	node := strings.Repeat("node", 1<<16)
	archive, digest := makeZIP(t, []zipEntry{
		{name: "config.cmd", body: "@echo off\r\n"},
		{name: "bin/"},
		{name: "bin/Runner.Listener.exe", body: "listener"},
		{name: "bin/Console.Helper.dll", body: "not the CON device"},
		{name: "bin/com10.dat", body: "not a COM port"},
		{name: "externals/node20/bin/node.exe", body: node},
		{name: "externals/"},
		{name: "_diag/"},
	})
	destination := filepath.Join(t.TempDir(), "staging")
	if err := extractZIP(t, archive, digest, destination); err != nil {
		t.Fatal(err)
	}
	got := make(map[string]string)
	err := filepath.WalkDir(destination, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			got[filepath.ToSlash(strings.TrimPrefix(name, destination))+"/"] = ""
			return err
		}
		data, err := os.ReadFile(name)
		got[filepath.ToSlash(strings.TrimPrefix(name, destination))] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"/": "", "/bin/": "", "/externals/": "", "/externals/node20/": "", "/externals/node20/bin/": "", "/_diag/": "",
		"/config.cmd": "@echo off\r\n", "/bin/Runner.Listener.exe": "listener", "/bin/Console.Helper.dll": "not the CON device",
		"/bin/com10.dat": "not a COM port", "/externals/node20/bin/node.exe": node,
	}
	if !maps.Equal(got, want) {
		t.Fatalf("extracted tree = %d entries %v, want %d", len(got), slices.Sorted(maps.Keys(got)), len(want))
	}
}

// One bad archive per rule. Each is refused by that rule (the error names
// it), before the destination exists.
func TestRunnerZIPRefusals(t *testing.T) {
	type refusal struct {
		name    string
		entries []zipEntry
		want    string
	}
	cases := []refusal{
		{"absolute path", zipFiles("/outside"), "absolute path"},
		{"UNC path", zipFiles("//build-1/share/outside"), "absolute path"},
		{"drive path", zipFiles("C:/outside"), "colon"},
		{"drive-relative path", zipFiles("C:outside"), "colon"},
		{"alternate data stream", zipFiles("bin/tool.exe:hidden"), "colon"},
		{"parent directory", zipFiles("bin/../../outside"), "parent directory"},
		{"backslash", zipFiles(`bin\..\..\outside`), "backslash"},
		{"empty path element", zipFiles("bin//tool"), "empty path element"},
		{"trailing dot", zipFiles("bin/tool."), "trailing dot or space"},
		{"trailing space", zipFiles("bin/tool "), "trailing dot or space"},
		{"directory with a trailing dot", zipFiles("bin./tool"), "trailing dot or space"},
		{"same name twice", zipFiles("bin/tool", "bin/tool"), "collides"},
		{"case collision", zipFiles("bin/Tool.exe", "bin/TOOL.EXE"), "collides"},
		{"case collision beyond ASCII", zipFiles("é.txt", "É.txt"), "collides"},
		{"directory spelled two ways", zipFiles("bin/a", "BIN/b"), "collides"},
		{"file used as a directory", zipFiles("bin", "bin/tool"), "collides"},
		{"directory used as a file", zipFiles("bin/tool", "bin"), "collides"},
		{"same directory twice", []zipEntry{{name: "bin/"}, {name: "bin/"}}, "collides"},
		{"symbolic link", []zipEntry{{name: "link", body: "config.cmd", mode: fs.ModeSymlink}}, "not a regular file or directory"},
		{"reparse point", []zipEntry{{name: "junction", attrs: 0x400}}, "not a regular file or directory"},
		{"entry over the size cap", []zipEntry{{name: "big", declared: maxArchiveBytes + 1}}, "size limit"},
		{"total over the size cap", []zipEntry{{name: "a", declared: maxArchiveBytes/2 + 1}, {name: "b", declared: maxArchiveBytes/2 + 1}}, "size limit"},
		// The header says 4 bytes; the data inflates to a megabyte. A good
		// entry comes first, so this also shows a failed extraction leaves nothing.
		{"more bytes than declared", []zipEntry{{name: "ok", body: "ok"}, {name: "bomb", body: strings.Repeat("0", 1<<20), declared: 4}}, "bomb"},
		{"fewer bytes than declared", []zipEntry{{name: "ok", body: "ok"}, {name: "short", body: "abc", declared: 1 << 20}}, "short"},
	}
	for _, device := range []string{"CON", "PRN", "AUX", "NUL", "COM0", "COM1", "COM9", "COM¹", "COM²", "COM³", "LPT0", "LPT1", "LPT9", "LPT¹", "LPT²", "LPT³", "CONIN$", "CONOUT$"} {
		for _, name := range []string{device, strings.ToLower(device) + ".txt", device + " .tar.gz", "bin/" + device + "/tool"} {
			cases = append(cases, refusal{"device " + name, zipFiles(name), "reserved device name"})
		}
	}
	many := make([]zipEntry, maxArchiveEntries+1)
	for i := range many {
		many[i] = zipEntry{name: fmt.Sprintf("f%d", i), store: true}
	}
	cases = append(cases, refusal{"too many entries", many, "excessive"})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archive, digest := makeZIP(t, tc.entries)
			refused(t, archive, digest, tc.want)
		})
	}
	archive, digest := makeZIP(t, zipFiles("config.cmd"))
	t.Run("wrong digest", func(t *testing.T) {
		wrong := bytes.Clone(digest)
		wrong[0] ^= 1
		refused(t, archive, wrong, "SHA-256 mismatch")
	})
	t.Run("missing digest", func(t *testing.T) { refused(t, archive, nil, "needs a SHA-256 digest") })
	t.Run("truncated digest", func(t *testing.T) { refused(t, archive, digest[:16], "needs a SHA-256 digest") })
}

func refused(t *testing.T, archive string, digest []byte, want string) {
	t.Helper()
	destination := filepath.Join(t.TempDir(), "staging")
	err := extractZIP(t, archive, digest, destination)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("extraction returned %v, want an error naming %q", err, want)
	}
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatalf("a refused archive left the destination behind: %v", err)
	}
}

// The destination is created new, and so is everything in it: nothing is
// written into a directory or through a file that was already there.
func TestRunnerZIPCreatesNew(t *testing.T) {
	archive, digest := makeZIP(t, zipFiles("config.cmd"))
	destination := t.TempDir()
	kept := filepath.Join(destination, "kept")
	if err := os.WriteFile(kept, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := extractZIP(t, archive, digest, destination); err == nil {
		t.Fatal("extracted into an existing destination")
	}
	if entries, err := os.ReadDir(destination); err != nil || len(entries) != 1 {
		t.Fatalf("the existing destination was changed: %v, %v", entries, err)
	}

	root, err := os.OpenRoot(destination)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	reader, err := zip.OpenReader(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if err := writeZIPFile(root, "kept", reader.File[0]); err == nil {
		t.Fatal("wrote through an existing file")
	}
	if data, err := os.ReadFile(kept); err != nil || string(data) != "old" {
		t.Fatalf("the existing file now holds %q, %v", data, err)
	}
	if err := root.Mkdir("bin", 0700); err != nil {
		t.Fatal(err)
	}
	if err := makeZIPDirs(root, "bin/sub", make(map[string]bool)); err == nil {
		t.Fatal("reused a directory the extraction did not create")
	}
}

// The write holds to the declared size itself, whatever the reader allows:
// one byte more or one byte fewer is an error, and at most one byte past
// the declared size is ever written.
func TestRunnerZIPCopyIsBounded(t *testing.T) {
	for _, tc := range []struct {
		name     string
		supplied int
		ok       bool
	}{{"exact", 8, true}, {"one byte over", 9, false}, {"far over", 1 << 16, false}, {"one byte under", 7, false}} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := copyZIPEntry(&out, strings.NewReader(strings.Repeat("x", tc.supplied)), 8)
			if (err == nil) != tc.ok {
				t.Fatalf("copying %d bytes into a declared 8 returned %v", tc.supplied, err)
			}
			if out.Len() > 9 || (tc.ok && out.String() != "xxxxxxxx") {
				t.Fatalf("wrote %d bytes for a declared 8", out.Len())
			}
		})
	}
}
