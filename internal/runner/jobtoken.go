package runner

import (
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf16"
)

// The job token (SPEC.md §3.6, Managed runners): the token every runner
// process, and through it every job, starts under on Windows. This file
// decides which groups become deny-only, what a derived token may still hold
// and which handles a process started under it inherits. The Windows calls
// are in jobtoken_windows.go. Nothing outside tests calls either yet (#373).

const (
	runnerHostService     = "agentsmith-runners"
	serviceGroupSID       = "S-1-5-6" // SERVICE: every process a service starts holds it
	logonSIDPrefix        = "S-1-5-5-"
	changeNotifyPrivilege = "SeChangeNotifyPrivilege"
	integrityMedium       = 0x2000

	groupEnabled  = 0x00000004 // SE_GROUP_ENABLED
	groupDenyOnly = 0x00000010 // SE_GROUP_USE_FOR_DENY_ONLY
	groupLogonID  = 0xC0000000 // SE_GROUP_LOGON_ID
)

// jobTokenKeepsLogonSID is the SPEC's logon SID fallback. True leaves the
// service's logon SID enabled in the job token, which a job's console may
// turn out to need. It is off until the console test on a real machine
// decides (#227, PR 8), and turning it on is safe only with the runner host's
// token default DACL and an explicit DACL on every object the host creates.
const jobTokenKeepsLogonSID = false

type tokenGroup struct {
	sid        string
	attributes uint32
}

// tokenView is what the job token rules read from a token.
type tokenView struct {
	groups     []tokenGroup
	privileges []string
	integrity  uint32 // the level in its mandatory label
}

// serviceSID is the per-service SID SCM gives a service: S-1-5-80 and the
// SHA-1 of the upper-cased UTF-16LE name as five little-endian words.
func serviceSID(name string) string {
	var raw []byte
	for _, unit := range utf16.Encode([]rune(strings.ToUpper(name))) {
		raw = binary.LittleEndian.AppendUint16(raw, unit)
	}
	sum := sha1.Sum(raw) // the algorithm Windows defines, not a security choice
	sid := "S-1-5-80"
	for i := 0; i < len(sum); i += 4 {
		sid += "-" + strconv.FormatUint(uint64(binary.LittleEndian.Uint32(sum[i:])), 10)
	}
	return sid
}

// serviceOnly reports whether a group identifies the service, not the
// account: SERVICE, the runner host's per-service SID, and the service's
// logon SID unless the fallback keeps it.
func (g tokenGroup) serviceOnly(hostSID string, keepLogonSID bool) bool {
	if g.attributes&groupLogonID == groupLogonID || strings.HasPrefix(g.sid, logonSIDPrefix) {
		return !keepLogonSID
	}
	return g.sid == serviceGroupSID || g.sid == hostSID
}

// jobTokenDenyOnly lists the source token's groups that the job token holds
// deny-only, so that no ACE meant for the service matches a job. The source
// must be above Medium: the job token's level is strictly below it.
func jobTokenDenyOnly(source tokenView, hostSID string, keepLogonSID bool) ([]string, error) {
	if source.integrity <= integrityMedium {
		return nil, errors.New("job token: the source token is not above Medium integrity")
	}
	var deny []string
	for _, g := range source.groups {
		if g.serviceOnly(hostSID, keepLogonSID) {
			deny = append(deny, g.sid)
		}
	}
	return deny, nil
}

// checkJobToken refuses a token that breaks a rule of the job token: a level
// other than Medium, any privilege but SeChangeNotifyPrivilege, or a
// service-only group that is still enabled.
func checkJobToken(t tokenView, hostSID string, keepLogonSID bool) error {
	if t.integrity != integrityMedium {
		return fmt.Errorf("job token: integrity level %#x is not Medium", t.integrity)
	}
	for _, p := range t.privileges {
		if p != changeNotifyPrivilege {
			return fmt.Errorf("job token: it holds %s", p)
		}
	}
	for _, g := range t.groups {
		if g.serviceOnly(hostSID, keepLogonSID) && g.attributes&(groupEnabled|groupDenyOnly) != groupDenyOnly {
			return fmt.Errorf("job token: %s is not deny-only", g.sid)
		}
	}
	return nil
}

// integrityRID reads the level from a mandatory label's SID in string form,
// S-1-16-<level>.
func integrityRID(sid string) (uint32, error) {
	level, ok := strings.CutPrefix(sid, "S-1-16-")
	rid, err := strconv.ParseUint(level, 10, 32)
	if !ok || err != nil {
		return 0, fmt.Errorf("job token: %q is not a mandatory label", sid)
	}
	return uint32(rid), nil
}

// jobStdio is the stdio of a process started under the job token, and the
// complete list of handles it inherits.
type jobStdio struct {
	stdin, stdout, stderr uintptr
	inherit               []uintptr
}

// jobHandles gives a job NUL as stdin and the runner's log file as stdout
// and stderr, and lets it inherit those two handles and nothing else.
func jobHandles(nul, log uintptr) (jobStdio, error) {
	const invalid = ^uintptr(0)
	if nul == 0 || log == 0 || nul == invalid || log == invalid || nul == log {
		return jobStdio{}, errors.New("job token: stdio needs NUL and the log file as two open handles")
	}
	return jobStdio{stdin: nul, stdout: log, stderr: log, inherit: []uintptr{nul, log}}, nil
}
