package runner

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func kernelProcess(pid int) (processIdentity, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		// When the pid is absent, sysctl can return no bytes without errno.
		if _, groupErr := unix.Getpgid(pid); groupErr == unix.ESRCH {
			return processIdentity{}, syscall.ESRCH
		}
		return processIdentity{}, err
	}
	if int(info.Proc.P_pid) != pid || info.Proc.P_stat == 5 { // SZOMB
		return processIdentity{}, syscall.ESRCH
	}
	session, err := unix.Getsid(pid)
	if err != nil {
		return processIdentity{}, err
	}
	start := info.Proc.P_starttime
	return processIdentity{group: int(info.Eproc.Pgid), session: session, start: start.Sec*1_000_000 + int64(start.Usec)}, nil
}
