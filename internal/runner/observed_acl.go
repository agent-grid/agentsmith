package runner

import (
	"path/filepath"
	"strings"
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

type observedACLProbe struct {
	children func(string) []string
	walk     func(string, func(string) bool)
	read     func(string) (runnerACL, error)
}

// exposed examines only security descriptors and directory entry names.
// An unreadable descriptor provides no evidence of exposure.
func (probe observedACLProbe) exposed(root, agentSID string) bool {
	check := func(path string, wanted runnerACLAccess) bool {
		dacl, err := probe.read(path)
		return err == nil && dacl.exposes(wanted, agentSID)
	}
	checkTree := func(dir string) bool {
		if check(dir, runnerACLWrite) {
			return true
		}
		var exposed bool
		probe.walk(dir, func(path string) bool {
			exposed = check(path, runnerACLWrite)
			return exposed
		})
		return exposed
	}
	exposed := check(root, runnerACLWrite)
	for _, name := range []string{"_work", ".runner", ".env", ".path", filepath.Join("bin", runnerServiceImage)} {
		exposed = check(filepath.Join(root, name), runnerACLWrite) || exposed
	}
	for _, name := range []string{"bin", "externals"} {
		exposed = checkTree(filepath.Join(root, name)) || exposed
	}
	seen := make(map[string]bool)
	for _, name := range probe.children(root) {
		lower := strings.ToLower(name)
		seen[lower] = true
		switch {
		case strings.HasPrefix(lower, ".credentials"):
			exposed = check(filepath.Join(root, name), runnerACLRead|runnerACLWrite) || exposed
		case strings.HasPrefix(lower, "bin."):
			exposed = checkTree(filepath.Join(root, name)) || exposed
		}
	}
	// Known credential names may be queryable even when directory listing is denied.
	for _, name := range []string{".credentials", ".credentials_rsaparams"} {
		if !seen[name] {
			exposed = check(filepath.Join(root, name), runnerACLRead|runnerACLWrite) || exposed
		}
	}
	return exposed
}
