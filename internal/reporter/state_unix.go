//go:build !windows

package reporter

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	account "github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/cloudpath"
	"github.com/agent-grid/agentsmith/internal/platform"
	"golang.org/x/sys/unix"
)

func stateDirectory() (string, error) {
	if os.Geteuid() == 0 || os.Getuid() != os.Geteuid() {
		return "", errAccount
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", errState
	}
	return filepath.Join(home, ".agentsmith-report"), nil
}

func privateDir(path string, create bool) (*os.File, error) {
	if !cloudpath.Parents(path) {
		return nil, errState
	}
	parent, err := platform.OpenDirNoFollow(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	info, err := parent.Stat()
	if err != nil || info.Mode().Perm()&0022 != 0 || !owned(info) {
		return nil, errState
	}
	// A writable home ACL permits replacing the private directory itself.
	// Reuse the system ACL parser, including standard deny-only entries.
	if runtime.GOOS == "darwin" && account.SystemTrust().CheckInfo(filepath.Dir(path), info) != nil {
		return nil, errState
	}
	name := filepath.Base(path)
	if create {
		if err := unix.Mkdirat(int(parent.Fd()), name, 0700); err != nil && !errors.Is(err, unix.EEXIST) {
			return nil, err
		}
	}
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	return checked(fd, path, os.ModeDir|0700)
}

func owned(info os.FileInfo) bool {
	uid, ok := platform.FileUID(info)
	return ok && uid == uint32(os.Geteuid())
}

// Unlike Linux's POSIX ACL mask, a macOS ACL can grant additional
// access even at 0600. Reject extended entries on the private objects.
func privateACL(path string) bool {
	if runtime.GOOS != "darwin" {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/ls", "-ldeq", "--", path)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	return err == nil && bytes.Count(out, []byte("\n")) == 1
}

func checked(fd int, path string, mode os.FileMode) (*os.File, error) {
	f := os.NewFile(uintptr(fd), path)
	st, err := f.Stat()
	if err != nil || st.Mode() != mode || !owned(st) ||
		(mode.IsRegular() && st.Sys().(*syscall.Stat_t).Nlink != 1) || !privateACL(path) {
		f.Close()
		return nil, errState
	}
	return f, nil
}

func (s *store) file(name string, flags int) (*os.File, error) {
	fd, err := unix.Openat(int(s.dir.Fd()), name, flags|unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	return checked(fd, filepath.Join(s.path, name), 0600)
}

func (s *store) open(name string) (*os.File, error) { return s.file(name, unix.O_RDONLY) }
func (s *store) create(name string) (*os.File, error) {
	return s.file(name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL)
}

func (s *store) removeCredential() error {
	return unix.Unlinkat(int(s.dir.Fd()), credentialFile, 0)
}
