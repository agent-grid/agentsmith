package runner

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/agent-grid/agentsmith/internal/api"
)

const everyoneSID = "S-1-1-0"

var broadRunnerSIDs = [...]string{
	everyoneSID,
	"S-1-5-32-545", // Builtin Users
	"S-1-5-11",     // Authenticated Users
	"S-1-5-4",      // Interactive
}

type runnerACLAccess uint32

// Windows file-specific rights plus DELETE, WRITE_DAC and WRITE_OWNER.
// Keep individual bits so denying one kind of write does not hide another.
const (
	runnerACLRead  runnerACLAccess = 0x000001
	runnerACLWrite runnerACLAccess = 0x0D0156
)

type runnerACE struct {
	sid    string
	access runnerACLAccess
	deny   bool
}

type runnerACL struct {
	unrestricted bool // absent or NULL DACL
	entries      []runnerACE
}

func (acl runnerACL) exposes(wanted runnerACLAccess, agentSID string) bool {
	if acl.unrestricted {
		return true
	}
	for _, sid := range broadRunnerSIDs {
		if acl.grants(sid, wanted) {
			return true
		}
	}
	return agentSID != "" && acl.grants(agentSID, wanted)
}

func (acl runnerACL) grants(sid string, wanted runnerACLAccess) bool {
	for _, ace := range acl.entries {
		if ace.sid != sid && ace.sid != everyoneSID {
			continue
		}
		if !ace.deny && ace.access&wanted != 0 {
			return true
		}
		if ace.deny {
			wanted &^= ace.access
		}
	}
	return false
}

// errObservedReparsePoint reports a reparse point in an observed runner's
// tree: what it leads to is not checked, so it counts as unknown.
var errObservedReparsePoint = errors.New("reparse point in an observed runner tree")

type observedACLProbe struct {
	// children lists the names directly in the root; an error leaves the
	// wildcard targets unchecked.
	children func(string) ([]string, error)
	// walk visits every path below a directory without following reparse
	// points; visit returns true to stop. A walk error leaves part of the
	// tree unchecked.
	walk func(string, func(string) bool) error
	read func(string) (runnerACL, error)
}

// exposed examines only security descriptors and directory entry names,
// and returns the fixed codes of SPEC.md §3.6 in the order write,
// credentials_read, unknown, or nil when every check is clear. A missing
// object is clear; a descriptor that cannot be read, a reparse point or a
// listing that fails is unknown, which on its own is reported as couldn't
// be checked, not as an exposure.
func (probe observedACLProbe) exposed(root, agentSID string) []string {
	var write, credentialsRead, unknown bool
	readable := func(path string) (runnerACL, bool) {
		dacl, err := probe.read(path)
		if errors.Is(err, fs.ErrNotExist) {
			return runnerACL{}, false
		}
		if err != nil {
			unknown = true
			return runnerACL{}, false
		}
		return dacl, true
	}
	checkWrite := func(path string) bool {
		dacl, ok := readable(path)
		if ok && dacl.exposes(runnerACLWrite, agentSID) {
			write = true
			return true
		}
		return false
	}
	checkTree := func(dir string) {
		if checkWrite(dir) {
			return
		}
		if err := probe.walk(dir, checkWrite); err != nil && !errors.Is(err, fs.ErrNotExist) {
			unknown = true
		}
	}
	checkCredentials := func(path string) {
		dacl, ok := readable(path)
		if !ok {
			return
		}
		if dacl.exposes(runnerACLWrite, agentSID) {
			write = true
		}
		if dacl.exposes(runnerACLRead, agentSID) {
			credentialsRead = true
		}
	}
	checkWrite(root)
	for _, name := range []string{"_work", ".runner", ".env", ".path", filepath.Join("bin", runnerServiceImage)} {
		checkWrite(filepath.Join(root, name))
	}
	for _, name := range []string{"bin", "externals"} {
		checkTree(filepath.Join(root, name))
	}
	seen := make(map[string]bool)
	names, err := probe.children(root)
	if err != nil {
		unknown = true
	}
	for _, name := range names {
		lower := strings.ToLower(name)
		seen[lower] = true
		switch {
		case strings.HasPrefix(lower, ".credentials"):
			checkCredentials(filepath.Join(root, name))
		case strings.HasPrefix(lower, "bin."):
			checkTree(filepath.Join(root, name))
		}
	}
	// Known credential names may be queryable even when directory listing is denied.
	for _, name := range []string{".credentials", ".credentials_rsaparams"} {
		if !seen[name] {
			checkCredentials(filepath.Join(root, name))
		}
	}
	var codes []string
	for _, c := range []struct {
		set  bool
		code string
	}{{write, api.ExposedWrite}, {credentialsRead, api.ExposedCredentialsRead}, {unknown, api.ExposedUnknown}} {
		if c.set {
			codes = append(codes, c.code)
		}
	}
	return codes
}
