package pause

import (
	"encoding/binary"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

// An ACL can let an account write to a file that the mode seems to keep from
// all but the owner's group.
func TestLstat(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "x")
	if err := errors.Join(os.WriteFile(file, nil, 0o600), os.Chmod(file, 0o640)); err != nil {
		t.Fatal(err)
	}
	plain := node{Mode: 0o640, UID: os.Getuid(), GID: os.Getgid()}
	if n, err := (linux{}).Lstat(file); err != nil || n != plain {
		t.Fatalf("%+v, %v; want %+v", n, err, plain)
	}

	var acl []byte
	add := func(tag, perm uint16, id uint32) {
		acl = binary.LittleEndian.AppendUint16(acl, tag)
		acl = binary.LittleEndian.AppendUint16(acl, perm)
		acl = binary.LittleEndian.AppendUint32(acl, id)
	}
	const none = 1<<32 - 1
	acl = binary.LittleEndian.AppendUint32(acl, 2) // the version
	add(1, 6, none)                                // the owner
	add(2, 6, 12345)                               // one more account
	add(4, 4, none)                                // the group
	add(16, 6, none)                               // the most that these two may do
	add(32, 0, none)                               // others
	switch err := syscall.Setxattr(file, "system.posix_acl_access", acl, 0); {
	case errors.Is(err, syscall.ENOTSUP):
		t.Log("no ACLs here")
	case err != nil:
		t.Fatal(err)
	default:
		n, err := (linux{}).Lstat(file)
		if err != nil || !n.ACL || n.Mode.Perm() != 0o660 {
			t.Fatalf("with an ACL: %+v, %v", n, err)
		}
	}

	link := filepath.Join(dir, "link")
	if err := os.Symlink("x", link); err != nil {
		t.Fatal(err)
	}
	if n, err := (linux{}).Lstat(link); err != nil || n.Mode.Type() != fs.ModeSymlink || n.ACL {
		t.Fatalf("a link: %+v, %v", n, err)
	}
	if to, err := (linux{}).Readlink(link); err != nil || to != "x" {
		t.Fatalf("%q, %v", to, err)
	}
	if names, err := (linux{}).List(dir); err != nil || !slices.Equal(names, []string{"link", "x"}) {
		t.Fatalf("%q, %v", names, err)
	}
	if _, err := (linux{}).Lstat(filepath.Join(dir, "none")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a missing file: %v", err)
	}
}

func TestText(t *testing.T) {
	dir := t.TempDir()
	put := func(name, text string) string {
		name = filepath.Join(dir, name)
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	for _, text := range []string{"", "a", "#!/bin/sh\nexit\n"} {
		if data, err := (linux{}).Text(put("text", text)); err != nil || string(data) != text || data == nil {
			t.Errorf("%q: %q, %v", text, data, err)
		}
	}
	if data, err := (linux{}).Text(put("program", "\x7fELF\x02\x01")); err != nil || data != nil {
		t.Errorf("a compiled program: %q, %v", data, err)
	}
	large, link, pipe := put("large", ""), filepath.Join(dir, "link"), filepath.Join(dir, "pipe")
	if err := errors.Join(os.Truncate(large, maxText+8), os.Symlink("text", link), syscall.Mkfifo(pipe, 0o600)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{large, link, pipe, dir, filepath.Join(dir, "none")} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			if data, err := (linux{}).Text(name); err == nil {
				t.Errorf("%s: read as %d bytes", filepath.Base(name), len(data))
			}
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: it waits", filepath.Base(name))
		}
	}
}

func TestSockets(t *testing.T) {
	file := filepath.Join(t.TempDir(), "s")
	l, err := net.Listen("unix", file)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if names, err := (linux{}).Sockets(); err != nil || !slices.Contains(names, file) {
		t.Fatalf("%v; it is not among %d", err, len(names))
	}
}

func TestAgentNeedsAnAccount(t *testing.T) {
	if program, home, err := (linux{}).Agent("no-such-account"); err == nil {
		t.Fatalf("%q, %q", program, home)
	}
}

func TestSetupArguments(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("this is root")
	}
	for args, want := range map[string]int{
		"":                  cliutil.Usage,
		"status":            cliutil.Usage,
		"check now":         cliutil.Usage,
		"install --json":    cliutil.Usage,
		"uninstall --force": cliutil.Usage,
		"check --json":      cliutil.Failure, // not root
		"check":             cliutil.Failure,
		"install":           cliutil.Failure,
		"uninstall":         cliutil.Failure,
	} {
		var out, errs strings.Builder
		if err := Setup(strings.Fields(args), &out, &errs); cliutil.Code(err) != want || out.Len() > 0 {
			t.Errorf("%q: %v, %q", args, err, out.String())
		}
	}
}
