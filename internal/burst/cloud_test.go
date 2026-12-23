package burst

import (
	"errors"
	"fmt"
	"testing"
)

func TestVMNames(t *testing.T) {
	inst, row := NewInstallID(), NewRowID()
	name := VMName(inst, row)
	if len(name) > 64 {
		t.Fatalf("%q is too long for a runner name", name)
	}
	if got, ok := ParseVMName(inst, name); !ok || got != row {
		t.Fatalf("ParseVMName(%q) = %q, %v", name, got, ok)
	}
	for _, other := range []string{
		"", "build-1", VMName(NewInstallID(), row), VMName(inst, ""), name + "0", name + "-nic", VMName(inst, "ABCDEF012345"), "x" + name,
	} {
		if _, ok := ParseVMName(inst, other); ok {
			t.Errorf("%q counts as ours", other)
		}
	}
	// Without an installation id nothing is ours.
	if _, ok := ParseVMName("", VMName("", row)); ok {
		t.Error("an empty installation id matches")
	}
}

func TestCloudCode(t *testing.T) {
	for want, err := range map[string]error{
		"":               nil,
		CloudQuota:       fmt.Errorf("create: %w", &CloudError{Code: CloudQuota, Definite: true}),
		CloudUnavailable: errors.New("anything else"),
	} {
		if got := CloudCode(err); got != want {
			t.Errorf("CloudCode(%v) = %q, want %q", err, got, want)
		}
	}
}
