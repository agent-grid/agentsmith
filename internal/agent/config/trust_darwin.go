package config

import (
	"context"
	"os/exec"
	"time"
)

// symlinkACLs: a macOS symlink has its own ACL (chmod -h +a), and ls -lde
// reports it without following the link.
const symlinkACLs = true

// aclWrite reports an ACL entry on path that lets another account change it.
//
// macOS keeps ACLs in a filesec that only libc's acl_get_file (cgo) or the
// private stat_extended syscalls return; the com.apple.system.Security xattr
// is hidden from getxattr. So without cgo this runs the system /bin/ls with a
// fixed, minimal environment (no locale or colour settings) and -q, so a name
// cannot inject lines, and parses its stable "N: who allow|deny rights"
// format. Anything unexpected fails closed.
func aclWrite(path string, _ uint32) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/ls", "-ldeq", "--", path)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return parseDarwinACL(string(out))
}
