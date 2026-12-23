package burst

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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

// Printing or marshalling a VMSpec, alone or inside something, never shows
// the runner's config.
func TestVMSpecHidesItsConfig(t *testing.T) {
	spec := VMSpec{Name: "asb-0123456789-0123456789ab", JITConfig: "fake-jit-config"}
	for _, v := range []any{spec, &spec, []VMSpec{spec}, struct{ Spec VMSpec }{spec}} {
		out, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{fmt.Sprint(v), fmt.Sprintf("%+v", v), fmt.Sprintf("%#v", v), fmt.Sprintf("%s", v), fmt.Sprintf("%q", v), string(out)} {
			if strings.Contains(s, spec.JITConfig) || strings.Contains(s, fmt.Sprintf("%x", spec.JITConfig)) {
				t.Errorf("%T shows the config: %s", v, s)
			}
		}
	}
}
