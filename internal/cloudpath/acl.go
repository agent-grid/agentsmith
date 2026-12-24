package cloudpath

import (
	"context"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// PrivateACL rejects extended entries on private Cloud files and directories.
// On Darwin even mode 0600 can admit another reader. Ancestor checks have
// different requirements and still permit standard home-directory ACLs.
func PrivateACL(path string) bool {
	if runtime.GOOS != "darwin" {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/ls", "-ldeq", "--", path)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	return err == nil && privateListing(string(out))
}

func privateListing(out string) bool {
	line, ok := strings.CutSuffix(out, "\n")
	if !ok || strings.ContainsAny(line, "\r\n") {
		return false
	}
	fields := strings.Fields(line)
	if len(fields) < 9 {
		return false
	}
	// @ denotes extended attributes. With -e an ACL also produces extra
	// lines even when an attribute masks its + marker.
	mode := strings.TrimSuffix(fields[0], "@")
	return len(mode) == 10 && (mode[0] == '-' || mode[0] == 'd') && mode[4:] == "------"
}
