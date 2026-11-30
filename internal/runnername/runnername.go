// Package runnername holds the capability rules for new managed runners
// (SPEC.md §3.2, §3.5): names are <os>-<arch>-<n> from the machine's own
// platform, and the only label a new runner may add is the closed rule label
// as-<slug> (agentsmith is still accepted from old servers). Nothing here
// ever puts a host, machine or repository name into a runner name or label.
//
// It applies to runners being created. Runners already registered, and
// their saved records, are never checked against it: they keep their names
// and labels.
package runnername

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// MaxIndex bounds n in <os>-<arch>-<n>.
const MaxIndex = 9999

var (
	nameRE      = regexp.MustCompile(`^(linux|macos)-(x64|arm64)-([1-9][0-9]{0,3})$`)
	ruleLabelRE = regexp.MustCompile(`^as-[a-z0-9-]{1,32}$`)
	roleLabelRE = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)
)

// Legacy is the label servers before capability runners added to every
// order. New agents still accept it, so mixed versions work.
const Legacy = "agentsmith"

// defaultLabels are GitHub's default runner labels, lower case: a role
// label may not repeat them.
var defaultLabels = map[string]bool{
	"self-hosted": true, "linux": true, "macos": true, "windows": true,
	"x64": true, "arm64": true, "arm": true,
}

// roleWords may appear nowhere in a role label: such a label would reach
// for release, signing or deploy jobs, which never share these runners.
var roleWords = []string{"release", "sign", "deploy", "publish"}

// Prefix is "<os>-<arch>" for a Go GOOS/GOARCH pair, in GitHub's default
// label words, lower case: linux-x64, linux-arm64, macos-x64, macos-arm64.
func Prefix(goos, goarch string) (string, bool) {
	var os, arch string
	switch strings.ToLower(goos) {
	case "linux":
		os = "linux"
	case "darwin":
		os = "macos"
	default:
		return "", false
	}
	switch strings.ToLower(goarch) {
	case "amd64":
		arch = "x64"
	case "arm64":
		arch = "arm64"
	default:
		return "", false
	}
	return os + "-" + arch, true
}

// Name is prefix-n.
func Name(prefix string, n int) string { return prefix + "-" + strconv.Itoa(n) }

// Valid reports whether name is a capability name.
func Valid(name string) bool { return nameRE.MatchString(name) }

// Index is n when name (any case) is prefix-n.
func Index(prefix, name string) (int, bool) {
	m := nameRE.FindStringSubmatch(strings.ToLower(name))
	if m == nil || m[1]+"-"+m[2] != prefix {
		return 0, false
	}
	n, err := strconv.Atoi(m[3])
	return n, err == nil
}

// Next returns count free indexes for prefix, the smallest first, skipping
// every index a taken name (any case) already uses.
func Next(prefix string, taken []string, count int) ([]int, error) {
	used := map[int]bool{}
	for _, t := range taken {
		if n, ok := Index(prefix, t); ok {
			used[n] = true
		}
	}
	return NextFree(used, count)
}

// NextFree returns count indexes not in used, the smallest first, and marks
// them used.
func NextFree(used map[int]bool, count int) ([]int, error) {
	var out []int
	for n := 1; n <= MaxIndex && len(out) < count; n++ {
		if !used[n] {
			used[n] = true
			out = append(out, n)
		}
	}
	if len(out) < count {
		return nil, errors.New("no free runner index left")
	}
	return out, nil
}

// ValidIndexes reports whether idx holds count distinct indexes in range.
func ValidIndexes(idx []int, count int) bool {
	if len(idx) != count {
		return false
	}
	seen := map[int]bool{}
	for _, n := range idx {
		if n < 1 || n > MaxIndex || seen[n] {
			return false
		}
		seen[n] = true
	}
	return true
}

// Label reports whether a new runner may carry l on its own: a rule label
// as-<slug>, the legacy agentsmith, or a valid role label.
func Label(l string) bool { return l == Legacy || ruleLabelRE.MatchString(l) || RoleLabel(l) == nil }

// RoleLabel checks the one optional capability/role label a new runner may
// carry besides rule labels (e.g. overflow-ci). It is validated, never free
// text: ^[a-z][a-z0-9-]{1,31}$, not a default label, containing none of
// release, sign, deploy or publish. The server also refuses machine and
// repo names and reserved runners' labels, which only it knows.
func RoleLabel(l string) error {
	low := strings.ToLower(l)
	switch {
	case !roleLabelRE.MatchString(l):
		return errors.New("an extra label must be 2 to 32 characters: a lower-case letter, then lower-case letters, digits or '-'")
	case ruleLabelRE.MatchString(l) || l == Legacy:
		return errors.New("that label is a rule label, not an extra label")
	case defaultLabels[low]:
		return fmt.Errorf("%q is one of GitHub's default labels, which every runner already has", l)
	}
	for _, w := range roleWords {
		if strings.Contains(low, w) {
			return fmt.Errorf("an extra label may not contain %q: release, signing, deploy and publish jobs never run on shared runners", w)
		}
	}
	return nil
}

// ValidateLabels checks the labels a new runner adds to GitHub's defaults:
// any number of rule labels as-<slug> (at most 8 labels in all), the legacy
// agentsmith, and at most one role label.
func ValidateLabels(labels []string) error {
	if len(labels) > 8 {
		return errors.New("at most 8 runner labels")
	}
	roles, seen := 0, map[string]bool{}
	for _, l := range labels {
		if seen[l] {
			return fmt.Errorf("label %q is given twice", l)
		}
		seen[l] = true
		if l == Legacy || ruleLabelRE.MatchString(l) {
			continue
		}
		if err := RoleLabel(l); err != nil {
			return fmt.Errorf("label %q: %w", l, err)
		}
		if roles++; roles > 1 {
			return errors.New("at most one extra label besides as-<slug> rule labels")
		}
	}
	return nil
}
