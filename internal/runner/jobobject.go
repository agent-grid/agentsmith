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
// either yet (#373).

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

// jobObjectLabel is a System mandatory label with no-write-up only, so a
// High administrator can still read the object. A job cannot give an object
// a label above its own Medium level, which is what tells a squatter's
// object from ours: an owner and a DACL it could copy.
var jobObjectLabel = sddlACE{"ML", 0x1, "S-1-16-16384"}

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

func jobObjectName(rootHash string) (string, error) {
	if len(rootHash) != 12 || strings.Trim(rootHash, "0123456789abcdef") != "" {
		return "", errors.New("job object: the root hash is not 12 lowercase hex digits")
	}
	return jobObjectNamespace + rootHash, nil
}

// checkJobObject refuses a job object that is not exactly the one
// createJobObject makes for this root hash and trust: its name as the kernel
// reports it (an alias under the reserved name leads elsewhere), and its
// owner, protected DACL and mandatory label in SDDL as read from the object.
func checkJobObject(kernelName, sddl, rootHash string, t jobTrust) error {
	if _, err := jobObjectName(rootHash); err != nil {
		return err
	}
	if kernelName != jobObjectKernelPath+rootHash {
		return errors.New("job object: the name leads to another object")
	}
	owner, rest, hasDACL := strings.Cut(strings.TrimPrefix(sddl, "O:"), "D:")
	dacl, label, hasLabel := strings.Cut(rest, "S:")
	if !strings.HasPrefix(sddl, "O:") || !hasDACL || owner != t.owner {
		return errors.New("job object: unexpected owner")
	}
	aces, err := parseSDDLACL(strings.TrimPrefix(dacl, "P"))
	if err != nil || !strings.HasPrefix(dacl, "P") || !slices.Equal(aces, t.dacl()) {
		return errors.New("job object: unexpected DACL")
	}
	if aces, err = parseSDDLACL(label); err != nil || !hasLabel || !slices.Equal(aces, []sddlACE{jobObjectLabel}) {
		return errors.New("job object: unexpected mandatory label")
	}
	return nil
}

// The aliases Windows writes for the SIDs and rights in the job object's
// descriptor. parseSDDLACL knows no others: a descriptor it cannot read in
// full is refused, never half-read.
var (
	sddlSIDs   = map[string]string{"OW": "S-1-3-4", "BA": "S-1-5-32-544", "SI": "S-1-16-16384"}
	sddlRights = map[string]uint32{"RC": 0x20000, "WD": 0x40000, "WO": 0x80000, "LC": 0x4, "NW": 0x1}
)

// parseSDDLACL reads the entries of one ACL in SDDL: no ACL flags, and no
// ACE flags or object types, which a job object's entries never carry.
func parseSDDLACL(acl string) ([]sddlACE, error) {
	var aces []sddlACE
	for acl != "" {
		body, rest, closed := strings.Cut(acl, ")")
		fields := strings.Split(strings.TrimPrefix(body, "("), ";")
		if !closed || !strings.HasPrefix(body, "(") || len(fields) != 6 || fields[1] != "" || fields[3] != "" || fields[4] != "" {
			return nil, errors.New("job object: unsupported ACE")
		}
		ace := sddlACE{kind: fields[0], sid: fields[5]}
		if full, ok := sddlSIDs[ace.sid]; ok {
			ace.sid = full
		}
		rights := fields[2]
		if hex, ok := strings.CutPrefix(rights, "0x"); ok {
			mask, err := strconv.ParseUint(hex, 16, 32)
			if err != nil {
				return nil, err
			}
			ace.mask, rights = uint32(mask), ""
		}
		for ; len(rights) >= 2 && sddlRights[rights[:2]] != 0; rights = rights[2:] {
			ace.mask |= sddlRights[rights[:2]]
		}
		if rights != "" {
			return nil, errors.New("job object: unsupported access right")
		}
		aces, acl = append(aces, ace), rest
	}
	return aces, nil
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
