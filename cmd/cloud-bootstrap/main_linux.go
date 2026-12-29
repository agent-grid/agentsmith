// Command cloud-bootstrap is the Linux container entry point.
package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"

	"github.com/agent-grid/agentsmith/cmd/cloud-bootstrap/internal/startup"
	"golang.org/x/sys/unix"
)

const serviceID = 65532

var unsafeState = errors.New("unsafe cloud startup")

func main() {
	// prctl and capabilities are per-thread. Stay on this thread through exec.
	runtime.LockOSThread()
	unix.Umask(0077)
	if run(os.Args[1:]) != nil {
		// Never print inputs or underlying errors, even on a failed exec.
		os.Stderr.WriteString("cloud bootstrap failed\n")
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 1 && args[0] == "prepare" {
		// The one-shot image has no server. Discard the platform environment
		// without reading any settings, then verify access as the service.
		os.Clearenv()
		if os.Geteuid() != 0 || prepareVolume("/data") != nil {
			return unsafeState
		}
		if err := dropPrivileges(); err != nil {
			return err
		}
		return prepareVolume("/data")
	}
	if os.Geteuid() != serviceID {
		return unsafeState
	}
	if err := dropPrivileges(); err != nil {
		return err
	}
	if err := cleanTemp("/tmp"); err != nil {
		return err
	}
	cfg, err := startup.Read(os.LookupEnv)
	os.Clearenv()
	if err != nil {
		return err
	}
	if cfg != nil {
		if len(args) != 0 || prepareVolume("/data") != nil {
			return unsafeState
		}
		path, err := cfg.Write("/tmp")
		if err != nil {
			return err
		}
		defer startup.RemoveFiles(filepath.Dir(path))
		args = []string{"serve", "--config", path}
	} else if len(args) == 0 {
		args = []string{"serve", "--config", "/etc/agentsmith-cloud/config.json"}
	}
	return syscall.Exec("/agentsmith", append([]string{"/agentsmith", "cloud"}, args...), nil)
}

func cleanTemp(tmp string) error {
	// A private image directory and a root-owned sticky tmpfs are both
	// suitable. Other users must not be able to replace our directory.
	var parent unix.Stat_t
	if err := unix.Lstat(tmp, &parent); err != nil || parent.Mode&unix.S_IFMT != unix.S_IFDIR ||
		(parent.Uid != 0 && parent.Uid != uint32(os.Geteuid())) ||
		(parent.Mode&0022 != 0 && parent.Mode&unix.S_ISVTX == 0) {
		return unsafeState
	}
	dir := filepath.Join(tmp, startup.TempName)
	var st unix.Statx_t
	err := unix.Statx(unix.AT_FDCWD, dir, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BASIC_STATS, &st)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil || st.Mode != unix.S_IFDIR|0700 || st.Uid != uint32(os.Geteuid()) || st.Gid != uint32(os.Getegid()) || st.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0 {
		return unsafeState
	}
	return startup.RemoveFiles(dir)
}

func dropPrivileges() error {
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	if os.Geteuid() == 0 {
		if err := syscall.Setgroups(nil); err != nil {
			return err
		}
		if err := syscall.Setresgid(serviceID, serviceID, serviceID); err != nil {
			return err
		}
		if err := syscall.Setresuid(serviceID, serviceID, serviceID); err != nil {
			return err
		}
	}
	// Also cover a container started with inheritable or retained caps.
	// Clearing permitted and inheritable clears any ambient capabilities.
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	caps := [2]unix.CapUserData{}
	if err := unix.Capset(&header, &caps[0]); err != nil {
		return err
	}
	if err := unix.Capget(&header, &caps[0]); err != nil || caps != [2]unix.CapUserData{} {
		return unsafeState
	}
	u, e, s := unix.Getresuid()
	g, eg, sg := unix.Getresgid()
	groups, err := os.Getgroups()
	if err != nil || len(groups) != 0 || u != serviceID || e != serviceID || s != serviceID || g != serviceID || eg != serviceID || sg != serviceID {
		return unsafeState
	}
	return nil
}

// Require an actual mount. A missing volume must not create a second,
// short-lived authority store in the image's writable layer.
func prepareVolume(path string) error {
	fd, err := unix.Open(path, unix.O_DIRECTORY|unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var st unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS, &st); err != nil {
		return err
	}
	if !safeMount(st) {
		return unsafeState
	}
	if os.Geteuid() == 0 && st.Uid == serviceID {
		// Let the service prepare a service-owned volume after dropping root.
		return nil
	}
	return prepareData(fd, serviceID, serviceID)
}

func safeMount(st unix.Statx_t) bool {
	if st.Attributes&unix.STATX_ATTR_MOUNT_ROOT == 0 || st.Mode&0022 != 0 {
		return false
	}
	switch st.Uid {
	case 0:
		// Search permission must survive the transition to the service.
		return st.Mode&0001 != 0
	case serviceID:
		return st.Mode&0100 != 0
	default:
		return false
	}
}

// Never follow links, adopt an existing tree, or recursively change ownership.
// Only a freshly created child of a trusted parent can be chowned.
func prepareData(fd, uid, gid int) error {
	name := filepath.Base(startup.DataDir)
	var st unix.Statx_t
	stat := func() error {
		return unix.Statx(fd, name, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BASIC_STATS, &st)
	}
	err := stat()
	if errors.Is(err, unix.ENOENT) {
		if err := unix.Mkdirat(fd, name, 0700); err != nil {
			return err
		}
		if os.Geteuid() != uid {
			if err := unix.Fchownat(fd, name, uid, gid, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return err
			}
		}
		err = stat()
	}
	if err != nil {
		return err
	}
	if st.Mode != unix.S_IFDIR|0700 || st.Uid != uint32(uid) || st.Gid != uint32(gid) || st.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0 {
		return unsafeState
	}
	return nil
}
