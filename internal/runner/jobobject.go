package runner

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// The per-runner job object (SPEC.md §3.6, Managed runners): its name, the
// security it is created with, the check an existing object must pass before
// its member list is trusted, and what counts as a complete member list. The
// Windows calls are in jobobject_windows.go. Nothing outside tests calls
// either yet (#376).
//
// A job object's name lives only as long as a handle to the object is open,
// whatever processes are in the job. Once the last handle closes, the name
// is vacant and anyone may take it, while the members run on in an object
// nobody can reach by name. Keeping a handle open for as long as a runner
// lives is the custodian's part (a later PR), not this file's.

const (
	jobObjectNamespace  = `Global\agentsmith-`
	jobObjectKernelPath = `\BaseNamedObjects\agentsmith-` // where Global\ leads, in every session

	jobObjectManage  = 0x13003F // JOB_OBJECT_ALL_ACCESS without WRITE_DAC and WRITE_OWNER
	jobObjectInspect = 0x020004 // JOB_OBJECT_QUERY | READ_CONTROL
)

// jobTrust names who a runner's job object belongs to: the account that owns
// it and the service SID that manages it.
type jobTrust struct{ owner, service string }

type sddlACE struct {
	kind string
	mask uint32
	sid  string
}

func (a sddlACE) String() string { return fmt.Sprintf("(%s;;%#x;;;%s)", a.kind, a.mask, a.sid) }

// jobObjectLabel is a High mandatory label with no-write-up and no-read-up,
// as on the services' own objects: an administrator, at High, can still read
// the object, and a job is refused a query by the label as well as by the
// DACL. It is what tells our object from a squatter's: a job, at Medium, can take a vacant name and copy the owner
// and the DACL, but Windows refuses it a label above its own level.
//
// The SPEC asks for a System label. Windows refuses that to a caller at
// High without SeRelabelPrivilege, which the runner host does not hold, so
// High is the strictest label the host can set. The design assumes the host
// runs at High.
var jobObjectLabel = sddlACE{"ML", 0x3, "S-1-16-12288"}

// dacl is the whole DACL: the service SID manages the job, Administrators
// may query it and read its security, and nobody else gets anything. The
// OWNER RIGHTS entry takes away the rights an owner otherwise holds
// implicitly, and jobs run as the owning account.
func (t jobTrust) dacl() []sddlACE {
	return []sddlACE{
		{"D", 0xC0000, "S-1-3-4"}, // WRITE_DAC | WRITE_OWNER, OWNER RIGHTS
		{"A", jobObjectManage, t.service},
		{"A", jobObjectInspect, "S-1-5-32-544"},
	}
}

// sddl is the security descriptor a new job object is created with. It sets
// no limit, so the job neither kills on close nor allows breakaway.
func (t jobTrust) sddl() string {
	s := "O:" + t.owner + "D:P"
	for _, ace := range t.dacl() {
		s += ace.String()
	}
	return s + "S:" + jobObjectLabel.String()
}

var (
	errJobObjectTaken = errors.New("job object: the name is taken")
	errJobNameNotAJob = errors.New("job object: the name is held by an object that is not a job object")
)

// What CreateJobObjectW answers for a name that is taken. It does not fail
// for an existing job object: it opens it, asking for every right.
const (
	winAccessDenied  = 5   // a job object that does not grant the caller every right, which ours grants nobody
	winInvalidHandle = 6   // an object of another type
	winAlreadyExists = 183 // a job object that does: the handle returned is to it, not to a new one
)

// jobCreated reads the answer of CreateJobObjectW, a handle and an error
// code, and is nil only for a new object. A job object under the name is
// one refusal, errJobObjectTaken, whichever of the two answers Windows
// gives: a caller must never take "already exists" alone for it, since our
// own object answers "access denied". Access denied can also mean this
// process may not create the name at all: refused too. Another kind of
// object under the name is errJobNameNotAJob.
func jobCreated(handle uintptr, code uint32) error {
	switch {
	case code == winAlreadyExists, handle == 0 && code == winAccessDenied:
		return fmt.Errorf("%w (Windows error %d)", errJobObjectTaken, code)
	case handle == 0 && code == winInvalidHandle:
		return fmt.Errorf("%w (Windows error %d)", errJobNameNotAJob, code)
	case handle == 0:
		return fmt.Errorf("job object: not created (Windows error %d)", code)
	}
	return nil
}

func jobObjectName(rootHash string) (string, error) {
	if len(rootHash) != 12 || strings.Trim(rootHash, "0123456789abcdef") != "" {
		return "", errors.New("job object: the root hash is not 12 lowercase hex digits")
	}
	return jobObjectNamespace + rootHash, nil
}

// checkJobObject refuses a job object that is not the one createJobObject
// makes for this root hash and trust. kernelName is its name as the kernel
// reports it: an alias under the reserved name leads elsewhere. owner is its
// owner's SID; the owner in sddl is not read, since Windows writes some
// accounts there as aliases. sddl is its owner, DACL and mandatory label as
// read from the object. The DACL and label are compared entry by entry, not
// as text: Windows writes the entries and their rights
// in its own order and adds the auto-inherited flag, and none of that may
// refuse our own object. The DACL must be protected and hold exactly our
// entries; none of them allows a right another denies, so their order
// changes nothing.
func checkJobObject(kernelName, owner, sddl, rootHash string, t jobTrust) error {
	if _, err := jobObjectName(rootHash); err != nil {
		return err
	}
	if kernelName != jobObjectKernelPath+rootHash {
		return errors.New("job object: the name leads to another object")
	}
	owned, rest, hasDACL := strings.Cut(strings.TrimPrefix(sddl, "O:"), "D:")
	dacl, label, hasLabel := strings.Cut(rest, "S:")
	// The owner as text is not compared, but it must be the owner alone:
	// a colon there would be another section, a group, slipping through.
	if !strings.HasPrefix(sddl, "O:") || !hasDACL || strings.Contains(owned, ":") || owner != t.owner {
		return errors.New("job object: unexpected owner")
	}
	flags, aces, err := parseSDDLACL(dacl)
	if err != nil || (flags != "P" && flags != "PAI") || !sameACEs(aces, t.dacl()) {
		return errors.New("job object: unexpected DACL")
	}
	flags, aces, err = parseSDDLACL(label)
	if err != nil || !hasLabel || (flags != "" && flags != "AI") || !sameACEs(aces, []sddlACE{jobObjectLabel}) {
		return errors.New("job object: unexpected mandatory label")
	}
	return nil
}

// sameACEs reports whether two ACLs hold the same entries, in any order.
func sameACEs(a, b []sddlACE) bool {
	order := func(x, y sddlACE) int { return strings.Compare(x.String(), y.String()) }
	a, b = slices.Clone(a), slices.Clone(b)
	slices.SortFunc(a, order)
	slices.SortFunc(b, order)
	return slices.Equal(a, b)
}

// The aliases Windows writes for the SIDs and rights in the job object's
// descriptor. parseSDDLACL knows no others: a descriptor it cannot read in
// full is refused, never half-read.
var (
	sddlSIDs   = map[string]string{"OW": "S-1-3-4", "BA": "S-1-5-32-544", "HI": "S-1-16-12288"}
	sddlRights = map[string]uint32{"RC": 0x20000, "WD": 0x40000, "WO": 0x80000, "LC": 0x4, "NW": 0x1, "NR": 0x2}
)

// parseSDDLACL reads one ACL in SDDL: its flags, then its entries, which
// carry no ACE flags and no object types, as a job object's never do.
func parseSDDLACL(acl string) (flags string, aces []sddlACE, err error) {
	if i := strings.IndexByte(acl, '('); i >= 0 {
		flags, acl = acl[:i], acl[i:]
	} else {
		flags, acl = acl, ""
	}
	for acl != "" {
		body, rest, closed := strings.Cut(acl, ")")
		fields := strings.Split(strings.TrimPrefix(body, "("), ";")
		if !closed || !strings.HasPrefix(body, "(") || len(fields) != 6 || fields[1] != "" || fields[3] != "" || fields[4] != "" {
			return "", nil, errors.New("job object: unsupported ACE")
		}
		ace := sddlACE{kind: fields[0], sid: fields[5]}
		if full, ok := sddlSIDs[ace.sid]; ok {
			ace.sid = full
		}
		rights := fields[2]
		if hex, ok := strings.CutPrefix(rights, "0x"); ok {
			mask, err := strconv.ParseUint(hex, 16, 32)
			if err != nil {
				return "", nil, err
			}
			ace.mask, rights = uint32(mask), ""
		}
		for ; len(rights) >= 2 && sddlRights[rights[:2]] != 0; rights = rights[2:] {
			ace.mask |= sddlRights[rights[:2]]
		}
		if rights != "" {
			return "", nil, errors.New("job object: unsupported access right")
		}
		aces, acl = append(aces, ace), rest
	}
	return flags, aces, nil
}

// completeJobList asks for a job's member pids until one answer holds all of
// them. query takes a capacity and returns how many processes the job has
// and the pids that fitted. A list that stays short is an error, never a
// shorter list: a missing pid would read as a process that is not there.
func completeJobList(query func(capacity int) (assigned uint32, pids []uintptr, err error)) ([]uintptr, error) {
	capacity := 64
	for range 4 {
		assigned, pids, err := query(capacity)
		if err != nil {
			return nil, err
		}
		if uint64(len(pids)) == uint64(assigned) {
			return pids, nil
		}
		if assigned > 1<<20 {
			break
		}
		capacity = max(2*capacity, int(assigned)+64)
	}
	return nil, errors.New("job object: the member list is incomplete")
}
