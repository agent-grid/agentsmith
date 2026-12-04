//go:build windows

package platform

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

func pathErr(op, path string) error { return &fs.PathError{Op: op, Path: path, Err: ErrNotOnWindows} }

// OpenNoFollow: Windows has no O_NOFOLLOW, and a plain open would follow a
// symlink or junction, so it is refused.
func OpenNoFollow(path string, _ int, _ fs.FileMode) (*os.File, error) {
	return nil, pathErr("open", path)
}

// RootOpenNoFollow is refused like OpenNoFollow.
func RootOpenNoFollow(_ *os.Root, name string, _ int, _ fs.FileMode) (*os.File, error) {
	return nil, pathErr("open", name)
}

// OpenDirNoFollow is refused like OpenNoFollow.
func OpenDirNoFollow(path string) (*os.File, error) { return nil, pathErr("open", path) }

// FileUID: Windows files have an owner SID, not a uid; no owner is reported,
// so every owner check fails.
func FileUID(fs.FileInfo) (uint32, bool) { return 0, false }

// FileOwner: no uid or gid is reported.
func FileOwner(fs.FileInfo) (uid, gid uint32, ok bool) { return 0, 0, false }

// FileID: no device and inode are reported.
func FileID(fs.FileInfo) (dev, ino uint64, ok bool) { return 0, 0, false }

// Lock takes a LockFileEx lock on the file's first byte: shared or
// exclusive, and failing with syscall.EWOULDBLOCK instead of waiting when
// nonblocking, as flock does on Unix.
func Lock(f *os.File, shared, nonblocking bool) error {
	var flags uint32
	if !shared {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	if nonblocking {
		flags |= windows.LOCKFILE_FAIL_IMMEDIATELY
	}
	err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, new(windows.Overlapped))
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return syscall.EWOULDBLOCK
	}
	return err
}

// Unlock releases a lock taken with Lock.
func Unlock(f *os.File) error {
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, new(windows.Overlapped))
}

// Signal is refused: Windows has no Unix signals to send.
func Signal(int, syscall.Signal) error { return ErrNotOnWindows }

// SignalGroup is refused: Windows has no Unix process groups.
func SignalGroup(int, syscall.Signal) error { return ErrNotOnWindows }

// NewProcessGroup is refused.
func NewProcessGroup(*exec.Cmd) error { return ErrNotOnWindows }

// NewSession is refused.
func NewSession(*exec.Cmd) error { return ErrNotOnWindows }

// RunAs is refused: running as another account is not supported yet.
func RunAs(*exec.Cmd, uint32, uint32) error { return ErrNotOnWindows }

// Access is refused.
func Access(path string, _ uint32) error { return pathErr("access", path) }
