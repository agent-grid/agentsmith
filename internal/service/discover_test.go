//go:build !windows

package service

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
)

func me(t *testing.T) (*user.User, uint32) {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Skip("no current user")
	}
	uid, _ := strconv.ParseUint(u.Uid, 10, 32)
	return u, uint32(uid)
}

func writeFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func TestFindAgent(t *testing.T) {
	caller, uid := me(t)
	home := filepath.Join(caller.HomeDir, ".agentsmith")
	lookup := func(name string) (*user.User, error) {
		if name == caller.Username {
			return caller, nil
		}
		return nil, errors.New("no such user")
	}
	sysUnit := unit{role: "agent", binary: "/usr/local/bin/agentsmith", account: caller.Username, accountHome: caller.HomeDir, home: home, system: true}
	userUnit := sysUnit
	userUnit.system = false

	for _, goos := range []string{"linux", "darwin"} {
		render := renderSystemd
		if goos == "darwin" {
			render = renderPlist
		}
		t.Run(goos, func(t *testing.T) {
			dir := t.TempDir()
			opts := FindOptions{GOOS: goos, Caller: caller, SystemPath: filepath.Join(dir, "sys"), UserPath: filepath.Join(dir, "user"), SystemOwner: uid, LookupUser: lookup}

			if got, err := FindAgent(opts); got != nil || err != nil {
				t.Fatalf("no units: %v %v", got, err)
			}
			writeFile(t, opts.SystemPath, render(sysUnit), 0644)
			got, err := FindAgent(opts)
			if err != nil || got == nil || !got.System || got.Binary != sysUnit.binary || got.Home != home || got.Account != caller.Username || got.AccountUID != uid {
				t.Fatalf("system unit: %+v %v", got, err)
			}
			// Both kinds present: ambiguous.
			writeFile(t, opts.UserPath, render(userUnit), 0644)
			if _, err := FindAgent(opts); !errors.Is(err, ErrAmbiguousUnit) {
				t.Fatalf("both units: %v", err)
			}
			os.Remove(opts.SystemPath)
			got, err = FindAgent(opts)
			if err != nil || got == nil || got.System || got.Home != home {
				t.Fatalf("user unit: %+v %v", got, err)
			}
			// An edited unit is not the form service install writes.
			writeFile(t, opts.UserPath, append(render(userUnit), '\n'), 0644)
			if _, err := FindAgent(opts); !errors.Is(err, ErrForeignUnit) {
				t.Fatalf("edited unit: %v", err)
			}
			// Group-writable: untrusted bytes.
			writeFile(t, opts.UserPath, render(userUnit), 0664)
			if _, err := FindAgent(opts); err == nil {
				t.Fatal("group-writable unit accepted")
			}
			// Wrong owner.
			writeFile(t, opts.UserPath, render(userUnit), 0644)
			opts2 := opts
			opts2.Caller = &user.User{Uid: strconv.Itoa(int(uid) + 1), Gid: caller.Gid, Username: "other", HomeDir: caller.HomeDir}
			if _, err := FindAgent(opts2); err == nil {
				t.Fatal("unit owned by another account accepted")
			}
			// A symlinked unit is not followed.
			os.Remove(opts.UserPath)
			target := filepath.Join(dir, "real")
			writeFile(t, target, render(userUnit), 0644)
			if err := os.Symlink(target, opts.UserPath); err != nil {
				t.Fatal(err)
			}
			if _, err := FindAgent(opts); err == nil {
				t.Fatal("symlinked unit followed")
			}
		})
	}
}

func TestReadUntrustedFIFODoesNotBlock(t *testing.T) {
	_, uid := me(t)
	path := filepath.Join(t.TempDir(), "agent.json")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Skip("mkfifo unavailable")
	}
	if _, err := ReadUntrusted(path, uid, 1024); err == nil {
		t.Fatal("FIFO accepted")
	}
}
