package runnername

import (
	"reflect"
	"strings"
	"testing"
)

func TestPrefixAndNames(t *testing.T) {
	for _, tc := range []struct{ goos, goarch, want string }{
		{"windows", "amd64", "windows-x64"}, {"windows", "arm64", "windows-arm64"},
		{"linux", "amd64", "linux-x64"}, {"linux", "arm64", "linux-arm64"},
		{"darwin", "arm64", "macos-arm64"}, {"darwin", "amd64", "macos-x64"},
	} {
		if got, ok := Prefix(tc.goos, tc.goarch); !ok || got != tc.want {
			t.Errorf("Prefix(%s, %s) = %q, %v", tc.goos, tc.goarch, got, ok)
		}
	}
	if _, ok := Prefix("windows", "386"); ok {
		t.Error("windows/386 is not a managed-runner platform")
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

// The role label rule: every refusal the SPEC names, and the words matched
// per '-'-separated part, so design-ci passes and ios-release does not.
func TestRoleLabel(t *testing.T) {
	for _, ok := range []string{"ci", "overflow-ci", "spare", "gpu-2", "agentsmith-ci", "design-ci", "design", "laptop-ci",
		// #200: ordinary words that start like a release word
		"signal-ci", "product-ci", "signal", "producer", "shipyard", "signature-check", "prodigy"} {
		if err := RoleLabel(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{
		// pattern
		"x", "Overflow-ci", "1ci", "-ci", "ci_fast", "ci.fast", "two words", strings.Repeat("a", 33),
		// release-lane words, as a part, at its start, or (some) at its end
		"release", "ios-release", "mac-release", "prerelease", "sign", "signing", "codesign", "sign-mac",
		"deploy", "pre-deploy", "autodeploy", "publish-npm", "ship", "ship-ios", "shipping", "prod", "prod-ci",
		"production", "upload", "uploads-ci", "promote", "promotion", "notarize", "mac-notary",
		"signed", "signer", "ships", "shipped", "promoted", "releases", "deploying", "publisher", "codesign-mac", "mac-codesign",
		// #205 security Low: trailing digits, prd, fixed word + platform
		"prod1", "ship2", "sign2", "promote2", "prd", "prd-ci", "prodmac", "shipios", "signmac", "productionmac", "prdlinux",
		// defaults
		"self-hosted", "linux", "macos", "windows", "x64", "arm64", "arm",
		// set by Agent Smith itself
		"as-gpu", "agentsmith",
	} {
		if RoleLabel(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if err := RoleLabel("as-gpu"); err == nil || strings.Contains(err.Error(), "rule label") {
		t.Errorf("jargon in %v", err)
	}
}

// Exactly one role: ci when none is given; the legacy agentsmith stands in
// for it. A machine accepts the roles its allowlist lists for the repo, else
// for the owner, else ci.
func TestRoles(t *testing.T) {
	if got := WithRole(nil); !reflect.DeepEqual(got, []string{"ci"}) {
		t.Fatalf("WithRole(nil) = %v", got)
	}
	if got := WithRole([]string{"as-gpu"}); !reflect.DeepEqual(got, []string{"as-gpu", "ci"}) {
		t.Fatalf("rule label only: %v", got)
	}
	if got := WithRole([]string{"overflow-ci", "as-gpu"}); !reflect.DeepEqual(got, []string{"overflow-ci", "as-gpu"}) {
		t.Fatalf("role kept: %v", got)
	}
	if got := WithRole([]string{"agentsmith"}); !reflect.DeepEqual(got, []string{"agentsmith"}) {
		t.Fatalf("legacy: %v", got)
	}
	if Role([]string{"as-a", "overflow-ci"}) != "overflow-ci" || Role([]string{"agentsmith", "as-a"}) != "" {
		t.Fatal("Role")
	}
	roles := map[string][]string{"acme": {"ci", "spare"}, "acme/web": {"overflow-ci"}}
	if !reflect.DeepEqual(RolesFor(roles, "ACME/web"), []string{"overflow-ci"}) || !reflect.DeepEqual(RolesFor(roles, "acme/api"), []string{"ci", "spare"}) ||
		!reflect.DeepEqual(RolesFor(roles, "other/x"), []string{"ci"}) || !reflect.DeepEqual(RolesFor(nil, "acme/web"), []string{"ci"}) {
		t.Fatal("RolesFor")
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

// Job and workflow names are folded before matching: look-alike letters,
// fullwidth forms and ligatures can't hide a release word; a word still
// mixing scripts is flagged.
func TestReleaseLaneFolds(t *testing.T) {
	for name, want := range map[string]string{
		"R\u0435lease / build": "release", "\uff32\uff25\uff2c\uff25\uff21\uff33\uff25": "release", "\u0440rod deploy": "prod",
		"Rel\u00e9ase": "release", "CI / test": "", "Code \ufb01x": "", "s\u0456gn": "sign",
		// #205 round 2: accented Latin folds, so these are plain words.
		"Caf\u00e9 build": "", "Na\u00efve r\u00e9sum\u00e9 test": "", "\u00c9tape d\u00e9ploiement": "",
		// a format character or combining mark inside a word hides nothing
		"Re\u200blease": "hidden-char", "Rel\u00adease": "hidden-char", "Release\u200d": "hidden-char", "Cafe\u0301 build": "hidden-char",
		// entirely non-ASCII after folding, or still mixed
		"\u65e5\u672c \u30c6\u30b9\u30c8": "non-ascii", "\u0440\u0435\u043b\u0438\u0437": "mixed-script", "\u043b\u0438\u0437": "non-ascii", "Rel\u05d0ase": "mixed-script",
	} {
		if got := ReleaseLane(name); got != want {
			t.Errorf("ReleaseLane(%q) = %q, want %q", name, got, want)
		}
	}
}
