package runner

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

const (
	jobTestServiceSID = "S-1-5-80-1-2-3-4-5"
	jobTestOwnerSID   = "S-1-5-21-1-2-3-1001"
)

func TestJobObjectName(t *testing.T) {
	if name, err := jobObjectName("0123456789ab"); err != nil || name != `Global\agentsmith-0123456789ab` {
		t.Fatalf("jobObjectName = %q, %v", name, err)
	}
	for _, hash := range []string{"", "0123456789a", "0123456789abc", "0123456789AB", "0123456789ag", `..\..\x12345`, "012345 6789a"} {
		if _, err := jobObjectName(hash); err == nil {
			t.Errorf("jobObjectName(%q) accepted", hash)
		}
	}
}

func TestJobCreated(t *testing.T) {
	if err := jobCreated(0x40, 0); err != nil {
		t.Fatalf("a new object: %v", err)
	}
	// A job object under the name, each way CreateJobObjectW reports one:
	// it could open the object (a handle comes back), or it could not, which
	// is what our own object answers.
	for _, taken := range [][2]uintptr{{0x40, winAlreadyExists}, {0, winAlreadyExists}, {0, winAccessDenied}} {
		if err := jobCreated(taken[0], uint32(taken[1])); !errors.Is(err, errJobObjectTaken) {
			t.Errorf("handle %#x with Windows error %d = %v", taken[0], taken[1], err)
		}
	}
	// Another kind of object under the name is its own refusal.
	if err := jobCreated(0, winInvalidHandle); !errors.Is(err, errJobNameNotAJob) || errors.Is(err, errJobObjectTaken) {
		t.Errorf("an event under the name = %v", err)
	}
	// Any other failure is a failure, and neither of those.
	for _, code := range []uint32{0, 2, 8, 1314} {
		if err := jobCreated(0, code); err == nil || errors.Is(err, errJobObjectTaken) || errors.Is(err, errJobNameNotAJob) {
			t.Errorf("no handle with Windows error %d = %v", code, err)
		}
	}
}

func TestCheckJobObject(t *testing.T) {
	const hash = "0123456789ab"
	const kernelName = `\BaseNamedObjects\agentsmith-` + hash
	trust := jobTrust{owner: jobTestOwnerSID, service: jobTestServiceSID}
	// As Windows 11 wrote a descriptor of ours back on a real machine (its
	// own order of rights, aliases, the auto-inherited flag on the label),
	// as createJobObject writes it, and with entries and rights in another
	// order. The label there was no-write-up only; with no-read-up Windows
	// may write the two in either order.
	windowsForm := "O:" + jobTestOwnerSID + "D:P(D;;WDWO;;;OW)(A;;0x13003f;;;" + jobTestServiceSID + ")(A;;LCRC;;;BA)S:AI(ML;;NWNR;;;HI)"
	accepted := []string{
		windowsForm,
		trust.sddl(),
		"O:" + jobTestOwnerSID + "D:PAI(A;;RCLC;;;BA)(A;;0x13003f;;;" + jobTestServiceSID + ")(D;;WOWD;;;OW)S:(ML;;NRNW;;;S-1-16-12288)",
	}
	for _, sddl := range accepted {
		if err := checkJobObject(kernelName, jobTestOwnerSID, sddl, hash, trust); err != nil {
			t.Fatalf("%s: %v", sddl, err)
		}
	}
	// The owner is judged by the SID read from the object, never by the text:
	// Windows writes some accounts there as aliases, and an alias must not
	// refuse our own object nor pass for another's.
	aliased := strings.Replace(windowsForm, "O:"+jobTestOwnerSID, "O:LA", 1)
	if err := checkJobObject(kernelName, jobTestOwnerSID, aliased, hash, trust); err != nil {
		t.Errorf("our owner written as an alias: %v", err)
	}
	for _, owner := range []string{"", "S-1-5-21-1-2-3-1002", "S-1-5-32-544", "LA"} {
		if err := checkJobObject(kernelName, owner, windowsForm, hash, trust); err == nil {
			t.Errorf("owner %q accepted", owner)
		}
	}
	refused := map[string]string{
		"no owner":               strings.TrimPrefix(windowsForm, "O:"+jobTestOwnerSID),
		"a group too":            strings.Replace(windowsForm, "D:P", "G:BAD:P", 1),
		"DACL not protected":     strings.Replace(windowsForm, "D:P", "D:", 1),
		"DACL inherited only":    strings.Replace(windowsForm, "D:P", "D:AI", 1),
		"no DACL":                "O:" + jobTestOwnerSID + "S:AI(ML;;NWNR;;;HI)",
		"empty DACL":             "O:" + jobTestOwnerSID + "D:PS:AI(ML;;NWNR;;;HI)",
		"owner rights kept":      strings.Replace(windowsForm, "(D;;WDWO;;;OW)", "", 1),
		"owner rights allowed":   strings.Replace(windowsForm, "(D;;WDWO;;;OW)", "(A;;WDWO;;;OW)", 1),
		"another service SID":    strings.Replace(windowsForm, jobTestServiceSID, "S-1-5-80-9-9-9-9-9", 1),
		"service may write DACL": strings.Replace(windowsForm, "0x13003f", "0x1f003f", 1),
		"Administrators manage":  strings.Replace(windowsForm, "LCRC", "0x1f003f", 1),
		"Everyone may query":     strings.Replace(windowsForm, "S:", "(A;;LCRC;;;WD)S:", 1),
		"the runner account too": strings.Replace(windowsForm, "S:", "(A;;LCRC;;;"+jobTestOwnerSID+")S:", 1),
		"an entry twice":         strings.Replace(windowsForm, "S:", "(A;;LCRC;;;BA)S:", 1),
		"inheritable entry":      strings.Replace(windowsForm, "(A;;LCRC;;;BA)", "(A;OICI;LCRC;;;BA)", 1),
		"unknown right":          strings.Replace(windowsForm, "LCRC", "LCRCXX", 1),
		"no label":               strings.TrimSuffix(windowsForm, "S:AI(ML;;NWNR;;;HI)"),
		"empty label":            strings.TrimSuffix(windowsForm, "(ML;;NWNR;;;HI)"),
		"Medium label":           strings.Replace(windowsForm, ";HI)", ";ME)", 1),
		"Low label":              strings.Replace(windowsForm, ";HI)", ";LW)", 1),
		"System label":           strings.Replace(windowsForm, ";HI)", ";SI)", 1),
		"label without no-write": strings.Replace(windowsForm, "NWNR", "NR", 1),
		"label without no-read":  strings.Replace(windowsForm, "NWNR", "NW", 1),
		"label with no-execute":  strings.Replace(windowsForm, "NWNR", "NWNRNX", 1),
		"two labels":             windowsForm + "(ML;;NW;;;ME)",
		"an audit entry":         windowsForm + "(AU;SA;LCRC;;;WD)",
		"unknown label flag":     strings.Replace(windowsForm, "S:AI", "S:P", 1),
		"unclosed entry":         strings.TrimSuffix(windowsForm, ")"),
		"empty":                  "",
	}
	for name, sddl := range refused {
		if err := checkJobObject(kernelName, jobTestOwnerSID, sddl, hash, trust); err == nil {
			t.Errorf("%s: accepted %s", name, sddl)
		}
	}
	// A symbolic link under the reserved name opens some other job object.
	for _, other := range []string{`\BaseNamedObjects\agentsmith-ba9876543210`, `\Sessions\1\BaseNamedObjects\agentsmith-` + hash, ""} {
		if err := checkJobObject(other, jobTestOwnerSID, windowsForm, hash, trust); err == nil {
			t.Errorf("accepted an object named %q", other)
		}
	}
	if err := checkJobObject(kernelName, jobTestOwnerSID, windowsForm, "0123456789AB", trust); err == nil {
		t.Error("accepted a root hash that is not lowercase hex")
	}
}

func TestCompleteJobList(t *testing.T) {
	members := make([]uintptr, 200)
	for i := range members {
		members[i] = uintptr(4 * (i + 1))
	}
	// The first buffer is too small: the list is asked for again, whole.
	var asked []int
	got, err := completeJobList(func(capacity int) (uint32, []uintptr, error) {
		asked = append(asked, capacity)
		return uint32(len(members)), members[:min(capacity, len(members))], nil
	})
	if err != nil || !slices.Equal(got, members) || len(asked) != 2 || asked[1] < len(members) {
		t.Fatalf("got %d pids, %v, capacities %v", len(got), err, asked)
	}
	if got, err := completeJobList(func(int) (uint32, []uintptr, error) { return 0, nil, nil }); err != nil || len(got) != 0 {
		t.Fatalf("an empty job: %v, %v", got, err)
	}
	// A list that never fills is an error, not a short list.
	calls := 0
	got, err = completeJobList(func(int) (uint32, []uintptr, error) {
		calls++
		return 3, []uintptr{4, 8}, nil
	})
	if err == nil || got != nil || calls < 2 {
		t.Fatalf("a partial list: %v, %v after %d calls", got, err, calls)
	}
	if got, err := completeJobList(func(int) (uint32, []uintptr, error) { return 1 << 30, nil, nil }); err == nil || got != nil {
		t.Fatalf("an absurd member count: %v, %v", got, err)
	}
	failure := errors.New("access denied")
	if _, err := completeJobList(func(int) (uint32, []uintptr, error) { return 0, nil, failure }); !errors.Is(err, failure) {
		t.Fatalf("a failed query: %v", err)
	}
}
