package runnername

import (
	"reflect"
	"strings"
	"testing"
)

func TestPrefixAndNames(t *testing.T) {
	for _, tc := range []struct{ goos, goarch, want string }{
		{"linux", "amd64", "linux-x64"}, {"linux", "arm64", "linux-arm64"},
		{"darwin", "arm64", "macos-arm64"}, {"darwin", "amd64", "macos-x64"},
	} {
		if got, ok := Prefix(tc.goos, tc.goarch); !ok || got != tc.want {
			t.Errorf("Prefix(%s, %s) = %q, %v", tc.goos, tc.goarch, got, ok)
		}
	}
	if _, ok := Prefix("windows", "amd64"); ok {
		t.Error("windows is not a managed-runner platform")
	}
	for _, n := range []string{"linux-arm64-3", "macos-x64-9999", "linux-x64-1"} {
		if !Valid(n) {
			t.Errorf("%q should be valid", n)
		}
	}
	// Never a host, machine or repo name; bounded index.
	for _, n := range []string{"build-1-3f2a", "linux-arm64-0", "linux-arm64-10000", "linux-arm64-01", "Linux-ARM64-3",
		"linux-arm64-3-acme", "acme-web-1", "", strings.Repeat("a", 70)} {
		if Valid(n) {
			t.Errorf("%q should be invalid", n)
		}
	}
}

func TestNextIndexes(t *testing.T) {
	taken := []string{"linux-arm64-1", "LINUX-ARM64-3", "macos-arm64-2", "build-1-3f2a", "linux-arm64-x"}
	got, err := Next("linux-arm64", taken, 3)
	if err != nil || !reflect.DeepEqual(got, []int{2, 4, 5}) {
		t.Fatalf("Next = %v, %v", got, err)
	}
	if got, _ := Next("macos-arm64", taken, 1); !reflect.DeepEqual(got, []int{1}) {
		t.Fatalf("other prefix: %v", got)
	}
	full := map[int]bool{}
	for n := 1; n <= MaxIndex; n++ {
		full[n] = true
	}
	if _, err := NextFree(full, 1); err == nil {
		t.Fatal("no free index left must fail")
	}
	for _, bad := range [][]int{{1, 1}, {0}, {MaxIndex + 1}, {1}} {
		if ValidIndexes(bad, 2) && len(bad) == 2 {
			t.Errorf("ValidIndexes(%v, 2)", bad)
		}
	}
	if !ValidIndexes([]int{3, 7}, 2) || ValidIndexes([]int{3, 7}, 3) || ValidIndexes([]int{3, 3}, 2) || ValidIndexes([]int{0, 2}, 2) {
		t.Fatal("ValidIndexes")
	}
}

// One optional role label, validated: every refusal the SPEC names.
func TestRoleLabel(t *testing.T) {
	for _, ok := range []string{"overflow-ci", "spare", "gpu-2", "agentsmith-ci"} {
		if err := RoleLabel(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{
		// pattern
		"x", "Overflow-ci", "1ci", "-ci", "ci_fast", "ci.fast", "two words", strings.Repeat("a", 33),
		// role words, case-insensitive (the pattern is lower case already)
		"release", "mac-release", "codesign", "sign-mac", "deploy", "pre-deploy", "publish-npm",
		// defaults
		"self-hosted", "linux", "macos", "windows", "x64", "arm64", "arm",
		// rule labels are not extra labels
		"as-gpu", "agentsmith",
	} {
		if RoleLabel(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestValidateLabels(t *testing.T) {
	for _, ok := range [][]string{nil, {"as-gpu"}, {"as-gpu", "as-fast", "overflow-ci"}, {"agentsmith"}, {"agentsmith", "overflow-ci"}} {
		if err := ValidateLabels(ok); err != nil {
			t.Errorf("%v refused: %v", ok, err)
		}
	}
	for _, bad := range [][]string{
		{"overflow-ci", "spare-ci"}, // at most one role label
		{"overflow-ci", "overflow-ci"},
		{"as-a", "as-b", "as-c", "as-d", "as-e", "as-f", "as-g", "as-h", "as-i"}, // at most 8
		{"self-hosted"}, {"release-mac"}, {"Free Text"},
	} {
		if ValidateLabels(bad) == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	if !Label("agentsmith") || !Label("as-gpu") || !Label("overflow-ci") || Label("release") || Label("ci.fast") {
		t.Fatal("Label")
	}
}
