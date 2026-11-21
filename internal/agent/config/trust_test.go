package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeTree maps absolute paths to owners; links maps a symlink to its target.
type fakeTree struct {
	files map[string]FileOwner
	links map[string]string
}

func (f fakeTree) trust(euid int) Trust {
	return Trust{
		EUID: euid,
		Lstat: func(path string) (FileOwner, error) {
			if owner, ok := f.files[path]; ok {
				return owner, nil
			}
			return FileOwner{}, &fs.PathError{Op: "lstat", Path: path, Err: syscall.ENOENT}
		},
		Readlink: func(path string) (string, error) {
			if target, ok := f.links[path]; ok {
				return target, nil
			}
			return "", &fs.PathError{Op: "readlink", Path: path, Err: syscall.EINVAL}
		},
	}
}

const (
	serviceUID = 501
	otherUID   = 502
)

func dir(uid uint32, perm fs.FileMode) FileOwner { return FileOwner{UID: uid, Mode: fs.ModeDir | perm} }

func link(uid uint32) FileOwner { return FileOwner{UID: uid, Mode: fs.ModeSymlink | 0777} }

func baseTree() fakeTree {
	return fakeTree{files: map[string]FileOwner{
		"/":                       dir(0, 0755),
		"/home":                   dir(0, 0755),
		"/home/svc":               dir(serviceUID, 0750),
		"/home/svc/.agentsmith":   dir(serviceUID, 0700),
		"/home/other":             dir(otherUID, 0750),
		"/home/other/.agentsmith": dir(otherUID, 0700),
		"/root":                   dir(0, 0700),
		"/root/.agentsmith":       dir(0, 0700),
		"/srv":                    dir(0, 0775),
		"/srv/agentsmith":         dir(serviceUID, 0700),
		"/data":                   dir(0, 0755),
		"/data/svc":               dir(serviceUID, 0700),
		"/link":                   link(0),
		"/home/svc/mine":          link(otherUID),
		"/home/svc/up":            link(serviceUID),
		"/loop":                   link(0),
		// macOS: /var and /tmp are root-owned links into /private.
		"/var":                   link(0),
		"/tmp":                   link(0),
		"/private":               dir(0, 0755),
		"/private/var":           dir(0, 0755),
		"/private/var/svc":       dir(serviceUID, 0700),
		"/private/tmp":           dir(0, fs.ModeSticky|0777),
		"/private/tmp/as":        dir(serviceUID, 0700),
		"/Users":                 dir(0, 0755),
		"/Users/svc":             dir(serviceUID, 0750),
		"/Users/svc/.agentsmith": dir(serviceUID, 0700),
		// A trusted-looking path whose second hop runs through a shared,
		// sticky directory: only the component walk sees /opt/hop.
		"/home/svc/hop":    link(serviceUID),
		"/opt":             dir(0, 0755),
		"/opt/hop":         dir(0, fs.ModeSticky|0777),
		"/opt/hop/next":    link(serviceUID),
		"/acl":             {UID: 0, Mode: fs.ModeDir | 0755, ACLWrite: "group:staff allow add_file"},
		"/home/svc/aclink": {UID: serviceUID, Mode: fs.ModeSymlink | 0755, ACLWrite: "group:staff allow delete"},
		"/acl/svc":         dir(serviceUID, 0700),
	}, links: map[string]string{
		"/link":            "/data/svc",
		"/home/svc/mine":   "/data/svc",
		"/home/svc/up":     "../svc/./.agentsmith",
		"/loop":            "/loop",
		"/var":             "private/var",
		"/tmp":             "private/tmp",
		"/home/svc/hop":    "/opt/hop/next",
		"/opt/hop/next":    "/data/svc",
		"/home/svc/aclink": "/data/svc",
	}}
}

func TestTrustCheckPath(t *testing.T) {
	for _, tc := range []struct {
		name string
		euid int
		path string
		want string // substring of the error; empty means trusted
	}{
		{"linux service account home", serviceUID, "/home/svc/.agentsmith", ""},
		{"macOS service account home", serviceUID, "/Users/svc/.agentsmith", ""},
		{"root agent with root home", 0, "/root/.agentsmith", ""},
		{"through root-owned macOS /var link", serviceUID, "/var/svc", ""},
		{"root-owned symlink to a trusted dir", serviceUID, "/link", ""},
		{"relative symlink with ..", serviceUID, "/home/svc/up", ""},
		{"foreign-owned home", serviceUID, "/home/other/.agentsmith", "/home/other is owned by uid 502"},
		{"root agent with a lower-privileged home", 0, "/home/svc/.agentsmith", "/home/svc is owned by uid 501; agent state and every directory on its path must be owned by uid 0 or root"},
		{"sticky world-writable dir behind macOS /tmp", serviceUID, "/tmp/as", "/private/tmp is writable by group or others"},
		{"group-writable root-owned ancestor", serviceUID, "/srv/agentsmith", "/srv is writable by group or others"},
		{"symlink owned by another account", serviceUID, "/home/svc/mine", "/home/svc/mine is owned by uid 502"},
		{"writable dir reached only through an intermediate symlink", serviceUID, "/home/svc/hop", "/opt/hop is writable by group or others"},
		{"ACL grant on an ancestor", serviceUID, "/acl/svc", "/acl has an ACL entry that lets another account change it (group:staff allow add_file)"},
		{"ACL grant on a symlink itself", serviceUID, "/home/svc/aclink", "/home/svc/aclink has an ACL entry that lets another account change it (group:staff allow delete)"},
		{"symlink loop", serviceUID, "/loop", "too many levels of symbolic links"},
		{"relative path", serviceUID, "home/svc", "must be absolute"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := baseTree().trust(tc.euid).CheckPath(tc.path)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected refusal: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "\n") {
				t.Fatal("error spans more than one line")
			}
		})
	}
}

func TestTrustMissingPath(t *testing.T) {
	err := baseTree().trust(serviceUID).CheckPath("/home/svc/.agentsmith/runners")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing path error = %v, want ErrNotExist", err)
	}
}

func TestParseDarwinACL(t *testing.T) {
	const head = "drwxr-x---+ 12 svc  staff  384 Nov 21 05:04 /Users/svc\n"
	for _, tc := range []struct {
		name, out, want string
		fails           bool
	}{
		{"no ACL", "drwx------  3 svc  staff  96 Nov 21 05:04 /Users/svc/.agentsmith\n", "", false},
		{"default home deny-only", head + " 0: group:everyone deny delete\n", "", false},
		{"grant to the owner", head + " 0: user:svc allow write,append\n", "", false},
		{"grant to root", head + " 0: user:root allow add_file\n", "", false},
		{"read-only grant", head + " 0: group:staff allow list,search,readattr,readextattr,readsecurity\n", "", false},
		{"add_file grant", head + " 0: group:everyone deny delete\n 1: group:staff allow list,add_file\n", "group:staff allow add_file", false},
		{"inherited grant", head + " 0: user:alice inherited allow search,delete_child,file_inherit\n", "user:alice allow delete_child", false},
		{"delete grant", head + " 0: group:everyone deny delete\n 1: group:staff allow readattr,delete\n", "group:staff allow delete", false},
		{"writesecurity grant", head + " 0: group:admin allow writesecurity\n", "group:admin allow writesecurity", false},
		{"principal with a space", head + " 0: group:build team allow writeextattr\n", "group:build team allow writeextattr", false},
		{"unknown line fails closed", head + "garbage\n", "", true},
		{"empty output fails closed", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseDarwinACL(tc.out)
			if (err != nil) != tc.fails || got != tc.want {
				t.Fatalf("parseDarwinACL = %q, %v; want %q, fails=%t", got, err, tc.want, tc.fails)
			}
		})
	}
}

func TestParsePosixACL(t *testing.T) {
	acl := func(entries ...[3]uint32) []byte {
		data := []byte{2, 0, 0, 0}
		for _, e := range entries {
			data = append(data, byte(e[0]), byte(e[0]>>8), byte(e[1]), byte(e[1]>>8),
				byte(e[2]), byte(e[2]>>8), byte(e[2]>>16), byte(e[2]>>24))
		}
		return data
	}
	const userObj, user, groupObj, group, mask, other = 0x01, 0x02, 0x04, 0x08, 0x10, 0x20
	base := [][3]uint32{{userObj, 7, 0xffffffff}, {groupObj, 5, 0xffffffff}, {other, 5, 0xffffffff}}
	for _, tc := range []struct {
		name  string
		extra [][3]uint32
		want  string
	}{
		{"minimal", nil, ""},
		{"named user read-only", [][3]uint32{{user, 5, 1000}, {mask, 5, 0xffffffff}}, ""},
		{"named owner with write", [][3]uint32{{user, 7, serviceUID}, {mask, 7, 0xffffffff}}, ""},
		{"named other user with write", [][3]uint32{{user, 6, 1000}, {mask, 7, 0xffffffff}}, "user:1000 allow write"},
		{"named group with write", [][3]uint32{{group, 2, 27}, {mask, 7, 0xffffffff}}, "group:27 allow write"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parsePosixACL(acl(append(append([][3]uint32{}, base...), tc.extra...)...), serviceUID)
			if err != nil || got != tc.want {
				t.Fatalf("parsePosixACL = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
	if _, err := parsePosixACL([]byte{1, 0, 0, 0}, serviceUID); err == nil {
		t.Fatal("an unknown ACL version was accepted")
	}
	if _, err := parsePosixACL([]byte{2, 0, 0, 0, 1}, serviceUID); err == nil {
		t.Fatal("a truncated ACL was accepted")
	}
}

// statInfo is a FileInfo carrying a syscall.Stat_t, as os.Lstat returns on
// darwin and linux.
type statInfo struct {
	mode fs.FileMode
	st   *syscall.Stat_t
}

func (s statInfo) Name() string       { return "agent.json" }
func (s statInfo) Size() int64        { return 0 }
func (s statInfo) Mode() fs.FileMode  { return s.mode }
func (s statInfo) ModTime() time.Time { return time.Time{} }
func (s statInfo) IsDir() bool        { return false }
func (s statInfo) Sys() any           { return s.st }

func TestTrustCheckInfoReadsStatOwner(t *testing.T) {
	trust := Trust{EUID: serviceUID}
	// A real file without ACL entries; owner and mode come from the fake info.
	path := filepath.Join(t.TempDir(), "agent.json")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := trust.CheckInfo(path, statInfo{0600, &syscall.Stat_t{Uid: serviceUID}}); err != nil {
		t.Fatal(err)
	}
	if err := trust.CheckInfo(path, statInfo{0600, &syscall.Stat_t{Uid: 0}}); err != nil {
		t.Fatal("a root-owned config was refused")
	}
	if err := trust.CheckInfo(path, statInfo{0600, &syscall.Stat_t{Uid: otherUID}}); err == nil {
		t.Fatal("a config owned by another account was accepted")
	}
	if err := trust.CheckInfo(path, statInfo{0620, &syscall.Stat_t{Uid: serviceUID}}); err == nil {
		t.Fatal("a group-writable config was accepted")
	}
}

func TestSystemOwnerMatchesEffectiveUID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	owner, err := lstatOwner(path)
	if err != nil {
		t.Fatal(err)
	}
	if int(owner.UID) != os.Geteuid() || !owner.Mode.IsRegular() {
		t.Fatalf("owner = %+v, want uid %d and a regular file", owner, os.Geteuid())
	}
}

func TestLoadRefusesForeignOwnedConfig(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("changing a file's owner needs root")
	}
	home := filepath.Join(t.TempDir(), "agent")
	if err := Update(home, func(*Config) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(filepath.Join(home, "agent.json"), otherUID, otherUID); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(home); err == nil || !strings.Contains(err.Error(), "owned by uid 502") {
		t.Fatalf("a foreign-owned agent.json was loaded: %v", err)
	}
}

// trustedTempDir returns a fresh 0700 directory whose whole path passes
// SystemTrust. Go's default temp dir passes on macOS (/var/folders/…) but is
// the sticky /tmp on Ubuntu; then a private directory under the user's cache
// or home directory is used. internal/runner's tests carry the same helper.
func trustedTempDir(t *testing.T) string {
	t.Helper()
	if dir := t.TempDir(); SystemTrust().CheckPath(dir) == nil {
		return dir
	}
	var bases []string
	if cache, err := os.UserCacheDir(); err == nil {
		bases = append(bases, cache)
	}
	if home, err := os.UserHomeDir(); err == nil {
		bases = append(bases, home)
	}
	for _, base := range bases {
		if SystemTrust().CheckPath(base) != nil {
			continue
		}
		parent, err := os.MkdirTemp(base, "agentsmith-test-*")
		if err != nil {
			continue
		}
		t.Cleanup(func() { _ = os.RemoveAll(parent) })
		dir := filepath.Join(parent, "t")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := SystemTrust().CheckPath(dir); err != nil {
			t.Fatalf("private test directory is not trusted: %v", err)
		}
		return dir
	}
	t.Fatal("no temp, cache or home directory passes the agent trust check")
	return ""
}
