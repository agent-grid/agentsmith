package runner

import "golang.org/x/sys/unix"

func bootID() (string, error) { return unix.Sysctl("kern.bootsessionuuid") }

// ProcHidden: macOS has no /proc; visibility rests on the process list.
var ProcHidden func() (bool, error)

// cwdIs is a Linux check; macOS relies on the group and command checks.
func cwdIs(int, string) bool { return true }
