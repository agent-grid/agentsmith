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

func TestCheckJobObject(t *testing.T) {
	const hash = "0123456789ab"
	const kernelName = `\BaseNamedObjects\agentsmith-` + hash
	trust := jobTrust{owner: jobTestOwnerSID, service: jobTestServiceSID}
	// As Windows 11 writes the descriptor back (aliases and all), and as
	// createJobObject writes it.
	windowsForm := "O:" + jobTestOwnerSID + "D:P(D;;WDWO;;;OW)(A;;0x13003f;;;" + jobTestServiceSID + ")(A;;RCLC;;;BA)S:(ML;;NW;;;SI)"
	for _, sddl := range []string{windowsForm, trust.sddl()} {
		if err := checkJobObject(kernelName, sddl, hash, trust); err != nil {
			t.Fatalf("%s: %v", sddl, err)
		}
	}
	refused := map[string]string{
		"another owner":            strings.Replace(windowsForm, jobTestOwnerSID, "S-1-5-21-1-2-3-1002", 1),
		"owner by alias":           strings.Replace(windowsForm, "O:"+jobTestOwnerSID, "O:BA", 1),
		"no owner":                 strings.TrimPrefix(windowsForm, "O:"+jobTestOwnerSID),
		"a group too":              strings.Replace(windowsForm, "D:P", "G:BAD:P", 1),
		"DACL not protected":       strings.Replace(windowsForm, "D:P", "D:", 1),
		"DACL auto-inherited":      strings.Replace(windowsForm, "D:P", "D:PAI", 1),
		"no DACL":                  "O:" + jobTestOwnerSID + "S:(ML;;NW;;;SI)",
		"empty DACL":               "O:" + jobTestOwnerSID + "D:PS:(ML;;NW;;;SI)",
		"owner rights kept":        strings.Replace(windowsForm, "(D;;WDWO;;;OW)", "", 1),
		"another service SID":      strings.Replace(windowsForm, jobTestServiceSID, "S-1-5-80-9-9-9-9-9", 1),
		"service may write DACL":   strings.Replace(windowsForm, "0x13003f", "0x1f003f", 1),
		"Administrators manage":    strings.Replace(windowsForm, "RCLC", "0x1f003f", 1),
		"Everyone may query":       strings.Replace(windowsForm, "S:", "(A;;RCLC;;;WD)S:", 1),
		"the runner account too":   strings.Replace(windowsForm, "S:", "(A;;RCLC;;;"+jobTestOwnerSID+")S:", 1),
		"entries in another order": "O:" + jobTestOwnerSID + "D:P(A;;0x13003f;;;" + jobTestServiceSID + ")(D;;WDWO;;;OW)(A;;RCLC;;;BA)S:(ML;;NW;;;SI)",
		"inheritable entry":        strings.Replace(windowsForm, "(A;;RCLC;;;BA)", "(A;OICI;RCLC;;;BA)", 1),
		"unknown right":            strings.Replace(windowsForm, "RCLC", "RCLCXX", 1),
		"no label":                 strings.TrimSuffix(windowsForm, "S:(ML;;NW;;;SI)"),
		"empty label":              strings.TrimSuffix(windowsForm, "(ML;;NW;;;SI)"),
		"Medium label":             strings.Replace(windowsForm, ";SI)", ";ME)", 1),
		"High label":               strings.Replace(windowsForm, ";SI)", ";HI)", 1),
		"label without no-write":   strings.Replace(windowsForm, "NW", "NR", 1),
		"label with no-read":       strings.Replace(windowsForm, "NW", "NRNW", 1),
		"two labels":               windowsForm + "(ML;;NW;;;ME)",
		"an audit entry":           windowsForm + "(AU;SA;RCLC;;;WD)",
		"unclosed entry":           strings.TrimSuffix(windowsForm, ")"),
		"empty":                    "",
	}
	for name, sddl := range refused {
		if err := checkJobObject(kernelName, sddl, hash, trust); err == nil {
			t.Errorf("%s: accepted %s", name, sddl)
		}
	}
	// A symbolic link under the reserved name opens some other job object.
	for _, other := range []string{`\BaseNamedObjects\agentsmith-ba9876543210`, `\Sessions\1\BaseNamedObjects\agentsmith-` + hash, ""} {
		if err := checkJobObject(other, windowsForm, hash, trust); err == nil {
			t.Errorf("accepted an object named %q", other)
		}
	}
	if err := checkJobObject(kernelName, windowsForm, "0123456789AB", trust); err == nil {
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
