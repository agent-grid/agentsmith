//go:build !windows

package platform

import (
	"io/fs"
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

// OpenNoFollow is os.OpenFile with O_NOFOLLOW: a symlink as the last
// component is refused.
func OpenNoFollow(path string, flag int, perm fs.FileMode) (*os.File, error) {
	return os.OpenFile(path, flag|syscall.O_NOFOLLOW, perm)
}

// RootOpenNoFollow is root.OpenFile with O_NOFOLLOW.
func RootOpenNoFollow(root *os.Root, name string, flag int, perm fs.FileMode) (*os.File, error) {
	return root.OpenFile(name, flag|syscall.O_NOFOLLOW, perm)
}

// OpenDirNoFollow opens a directory read-only with O_DIRECTORY|O_NOFOLLOW.
func OpenDirNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
}

// FileUID is the owning uid of info, when the platform reports one.
func FileUID(info fs.FileInfo) (uint32, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Uid, true
}

// FileOwner is the owning uid and gid of info, when the platform reports
// them.
func FileOwner(info fs.FileInfo) (uid, gid uint32, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return st.Uid, st.Gid, true
}

// FileID is the device and inode of info, when the platform reports them.
func FileID(info fs.FileInfo) (dev, ino uint64, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), true
}

// Lock takes an flock(2) lock on f: shared or exclusive, and failing with
// syscall.EWOULDBLOCK instead of waiting when nonblocking.
func Lock(f *os.File, shared, nonblocking bool) error {
	how := syscall.LOCK_EX
	if shared {
		how = syscall.LOCK_SH
	}
	if nonblocking {
		how |= syscall.LOCK_NB
	}
	return syscall.Flock(int(f.Fd()), how)
}

// Unlock releases a lock taken with Lock.
func Unlock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

// Signal sends sig to pid; with pid 0 it probes the process.
func Signal(pid int, sig syscall.Signal) error {
	return syscall.Kill(pid, sig)
}

// SignalGroup sends sig to every process in group pgid; with sig 0 it probes
// the group.
func SignalGroup(pgid int, sig syscall.Signal) error {
	return syscall.Kill(-pgid, sig)
}

// NewProcessGroup makes cmd start its own process group (Setpgid).
func NewProcessGroup(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return nil
}

// NewSession makes cmd start a new session (Setsid).
func NewSession(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return nil
}

// RunAs makes cmd run as uid and gid, with gid as its only supplementary
// group. It keeps the SysProcAttr already set (a group or session).
func RunAs(cmd *exec.Cmd, uid, gid uint32) error {
	return RunAsGroups(cmd, uid, gid, []uint32{gid})
}

// RunAsGroups is RunAs with these supplementary groups. Before the program
// starts, Go sets the groups, then the gid, then the uid, and starts nothing
// when one of them fails.
func RunAsGroups(cmd *exec.Cmd, uid, gid uint32, groups []uint32) error {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Credential = &syscall.Credential{Uid: uid, Gid: gid, Groups: groups}
	return nil
}

// BecomesRoot tries to get root's rights, and reports whether that worked.
func BecomesRoot() bool {
	return syscall.Setuid(0) == nil || syscall.Setreuid(0, 0) == nil
}

// Umask sets the mask for new files.
func Umask(mask int) { syscall.Umask(mask) }

// CloseOthersOnExec sees to it that a program that this process starts gets no
// handle that this process was itself given by whoever started it.
func CloseOthersOnExec() error {
	names, err := os.ReadDir("/dev/fd")
	if err != nil {
		return err
	}
	for _, n := range names {
		if fd, err := strconv.Atoi(n.Name()); err == nil && fd > 2 {
			syscall.CloseOnExec(fd)
		}
	}
	return nil
}

// Access is access(2) on path with mode (e.g. 0x2, W_OK).
func Access(path string, mode uint32) error {
	return syscall.Access(path, mode)
}
