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

// fakeTree maps absolute paths to owners; links maps a path to its resolution.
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
		EvalSymlinks: func(path string) (string, error) {
			for link, target := range f.links {
				if path == link || strings.HasPrefix(path, link+"/") {
					return target + strings.TrimPrefix(path, link), nil
				}
			}
			return path, nil
		},
	}
}

const (
	serviceUID = 501
	otherUID   = 502
)

func dir(uid uint32, perm fs.FileMode) FileOwner { return FileOwner{UID: uid, Mode: fs.ModeDir | perm} }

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
		"/tmp":                    dir(0, fs.ModeSticky|0777),
		"/tmp/agentsmith":         dir(serviceUID, 0700),
		"/srv":                    dir(0, 0775),
		"/srv/agentsmith":         dir(serviceUID, 0700),
		"/data":                   dir(0, 0755),
		"/data/svc":               dir(serviceUID, 0700),
		"/link":                   {UID: 0, Mode: fs.ModeSymlink | 0777},
		"/home/svc/mine":          {UID: otherUID, Mode: fs.ModeSymlink | 0777},
	}, links: map[string]string{"/link": "/data/svc", "/home/svc/mine": "/data/svc"}}
}

func TestTrustCheckPath(t *testing.T) {
	for _, tc := range []struct {
		name string
		euid int
		path string
		want string // substring of the error; empty means trusted
	}{
		{"service account home", serviceUID, "/home/svc/.agentsmith", ""},
		{"root agent with root home", 0, "/root/.agentsmith", ""},
		{"foreign-owned home", serviceUID, "/home/other/.agentsmith", "/home/other/.agentsmith is owned by uid 502"},
		{"root agent with a lower-privileged home", 0, "/home/svc/.agentsmith", "/home/svc/.agentsmith is owned by uid 501; agent state and every parent directory must be owned by uid 0 or root"},
		{"sticky world-writable ancestor", serviceUID, "/tmp/agentsmith", "/tmp is writable by group or others"},
		{"group-writable root-owned ancestor", serviceUID, "/srv/agentsmith", "/srv is writable by group or others"},
		{"root-owned symlink to a trusted dir", serviceUID, "/link", ""},
		{"symlink owned by another account", serviceUID, "/home/svc/mine", "/home/svc/mine is owned by uid 502"},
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

func TestTrustChecksResolvedPath(t *testing.T) {
	tree := baseTree()
	tree.files["/data"] = dir(0, 0777)
	err := tree.trust(serviceUID).CheckPath("/link")
	if err == nil || !strings.Contains(err.Error(), "/data is writable by group or others") {
		t.Fatalf("a writable ancestor behind a symlink was accepted: %v", err)
	}
}

func TestTrustMissingPath(t *testing.T) {
	err := baseTree().trust(serviceUID).CheckPath("/home/svc/.agentsmith/runners")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing path error = %v, want ErrNotExist", err)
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
	if err := trust.CheckInfo("/x/agent.json", statInfo{0600, &syscall.Stat_t{Uid: serviceUID}}); err != nil {
		t.Fatal(err)
	}
	if err := trust.CheckInfo("/x/agent.json", statInfo{0600, &syscall.Stat_t{Uid: 0}}); err != nil {
		t.Fatal("a root-owned config was refused")
	}
	if err := trust.CheckInfo("/x/agent.json", statInfo{0600, &syscall.Stat_t{Uid: otherUID}}); err == nil {
		t.Fatal("a config owned by another account was accepted")
	}
	if err := trust.CheckInfo("/x/agent.json", statInfo{0620, &syscall.Stat_t{Uid: serviceUID}}); err == nil {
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
