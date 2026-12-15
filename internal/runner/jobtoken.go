package runner

import (
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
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
	serviceSIDPrefix      = "S-1-5-80-"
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

func (g tokenGroup) logonSID() bool {
	return g.attributes&groupLogonID == groupLogonID || strings.HasPrefix(g.sid, logonSIDPrefix)
}

// serviceOnly reports whether a group identifies a service, not the account:
// SERVICE, every per-service SID (S-1-5-80-*, whichever service it names, so
// that no caller has to say which one is the host's), and the service's
// logon SID unless the fallback keeps it.
func (g tokenGroup) serviceOnly(keepLogonSID bool) bool {
	if g.logonSID() {
		return !keepLogonSID
	}
	return g.sid == serviceGroupSID || strings.HasPrefix(g.sid, serviceSIDPrefix)
}

// privilegedGroups are the groups SPEC §3.6 refuses for a service account
// (The accounts, Refusals). No job may hold one of them enabled. The same
// list is in internal/service/scm_account_windows.go, which refuses such an
// account at install: change both together.
var privilegedGroups = []string{
	"S-1-5-32-544", // Administrators
	"S-1-5-32-551", // Backup Operators
	"S-1-5-32-549", // Server Operators
	"S-1-5-32-548", // Account Operators
	"S-1-5-32-550", // Print Operators
	"S-1-5-32-578", // Hyper-V Administrators
	"S-1-5-32-555", // Remote Desktop Users
	"S-1-5-32-580", // Remote Management Users
	"S-1-5-32-556", // Network Configuration Operators
}

// notForJobs reports whether a job must hold a group deny-only or not at all.
func (g tokenGroup) notForJobs(keepLogonSID bool) bool {
	return g.serviceOnly(keepLogonSID) || slices.Contains(privilegedGroups, g.sid)
}

// jobTokenDenyOnly lists the source token's groups that the job token holds
// deny-only, so that no ACE meant for a service matches a job. A privileged
// group is on the list too, though a runner host never holds one
// (checkRunnerHost): whatever the source, the derived token has none enabled.
// The source must be above Medium: the job token's level is strictly below
// it.
func jobTokenDenyOnly(source tokenView, keepLogonSID bool) ([]string, error) {
	if source.integrity <= integrityMedium {
		return nil, errors.New("job token: the source token is not above Medium integrity")
	}
	var deny []string
	for _, g := range source.groups {
		if g.notForJobs(keepLogonSID) {
			deny = append(deny, g.sid)
		}
	}
	return deny, nil
}

// checkRunnerHost refuses a source token that is not a locked-down runner
// host's own. A service's token holds SERVICE, its per-service SID and a
// logon SID: one without them is some other process, and deriving from it
// would return a token on which the deny-only rule did nothing. label is the
// mandatory label of the token object in SDDL, which must be the one service
// lockdown sets (High, no-read-up, no-write-up): the job token is only as
// good as that. Without it a job could open the host's token and take back
// what the job token gave up. A source that holds a privileged group, in any
// state, is refused as well: a privileged runner host starts nothing.
func checkRunnerHost(source tokenView, label, hostSID string) error {
	var service, host, logon bool
	for _, g := range source.groups {
		service, host, logon = service || g.sid == serviceGroupSID, host || g.sid == hostSID, logon || g.logonSID()
		if slices.Contains(privilegedGroups, g.sid) {
			return fmt.Errorf("job token: the source token holds the privileged group %s", g.sid)
		}
	}
	if !service || !host || !logon {
		return errors.New("job token: the source token is not the runner host service's: it lacks SERVICE, the service SID or a logon SID")
	}
	// Windows writes the label of a kernel object as S:AI(ML;;…): the flag
	// says the SACL went through inheritance, and changes nothing.
	rights, isLabel := strings.CutPrefix(strings.Replace(label, "S:AI(", "S:(", 1), "S:(ML;;")
	rights, isHigh := strings.CutSuffix(rights, ";;;HI)")
	if !isLabel || !isHigh || (rights != "NRNW" && rights != "NWNR") {
		return errors.New("job token: the runner host's token is not locked down: no High label with no-read-up and no-write-up")
	}
	return nil
}

// checkJobToken refuses a token that breaks a rule of the job token: a level
// other than Medium, any privilege but SeChangeNotifyPrivilege, or a
// service-only or privileged group that is still enabled.
func checkJobToken(t tokenView, keepLogonSID bool) error {
	if t.integrity != integrityMedium {
		return fmt.Errorf("job token: integrity level %#x is not Medium", t.integrity)
	}
	for _, p := range t.privileges {
		if p != changeNotifyPrivilege {
			return fmt.Errorf("job token: it holds %s", p)
		}
	}
	for _, g := range t.groups {
		if g.notForJobs(keepLogonSID) && g.attributes&(groupEnabled|groupDenyOnly) != groupDenyOnly {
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

const (
	fileTypeDisk = 1 // FILE_TYPE_DISK
	fileTypeChar = 2 // FILE_TYPE_CHAR
)

var errJobHandles = errors.New("job token: stdio needs NUL and the log file, as two open file handles")

// jobHandles judges the two handles a caller offers for a job's stdio, as
// given and before anything is done with them. 0 is no handle. A negative
// value is a pseudo-handle: -1 is what a failed open returns and also means
// "this process", -2 "this thread", and duplicating one makes a real handle
// to the host with every right, which the job would then inherit.
func jobHandles(nul, log uintptr) error {
	if int(nul) <= 0 || int(log) <= 0 || nul == log {
		return errJobHandles
	}
	return nil
}

// jobStdioFor gives a job the copy of NUL as stdin and the copy of the log
// file as stdout and stderr, and lets it inherit those two and nothing else.
// The copies must be what they stand for, a character device and a disk
// file, so that no process, thread, token or pipe is ever on the list,
// whatever value the caller passed.
func jobStdioFor(nul, log uintptr, nulType, logType uint32) (jobStdio, error) {
	if err := jobHandles(nul, log); err != nil || nulType != fileTypeChar || logType != fileTypeDisk {
		return jobStdio{}, errJobHandles
	}
	return jobStdio{stdin: nul, stdout: log, stderr: log, inherit: []uintptr{nul, log}}, nil
}

var errJobEnvironment = errors.New("job token: an environment entry is not NAME=value")

// jobEnvironment builds the environment block of a process started under
// the job token: each entry, then a NUL, and one more NUL after the last. An
// entry that is empty or holds a NUL would end the block early and drop the
// entries after it, so it is refused, as is one without a name and a value.
// No entries give an empty environment, never the host's.
func jobEnvironment(env []string) ([]uint16, error) {
	var block []uint16
	for _, entry := range env {
		// The name may start with "=": Windows keeps each drive's current
		// directory in a variable named like "=C:".
		if len(entry) < 2 || !strings.Contains(entry[1:], "=") || strings.ContainsRune(entry, 0) {
			return nil, errJobEnvironment
		}
		block = append(append(block, utf16.Encode([]rune(entry))...), 0)
	}
	return append(block, 0, 0), nil // two, so that no entries are a valid block too
}
