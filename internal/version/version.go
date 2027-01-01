// Package version orders build version strings and checks version strings
// that come from a server (SPEC.md §9.1). internal/api stays types only.
package version

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Relation of an agent build version to a server build version. The values
// are the api.Drift* strings.
const (
	Same      = "current"
	Older     = "behind"
	Newer     = "ahead"
	Different = "different"
	Unknown   = "unknown"
)

// FeatureDrain names support for the persisted drain state of #78. A binary
// lists the features it has with `agentsmith version --features`; the
// upgrader starts a binary on a draining machine only when it lists this.
const FeatureDrain = "drain"

// Features is what this build supports.
var Features = []string{FeatureDrain}

// FeaturesLine is the one line `agentsmith version --features` prints. A
// binary that predates the flag prints its version line instead, which has no
// "features:" prefix and so lists nothing.
func FeaturesLine() string {
	return "features: " + strings.Join(Features, " ")
}

// ParseFeatures reads the output of `<binary> version --features`.
func ParseFeatures(out string) []string {
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	rest, ok := strings.CutPrefix(line, "features:")
	if !ok {
		return nil
	}
	return strings.Fields(rest)
}

// ProtocolLine is the one line `agentsmith version --protocol` prints: the
// agent protocols that this build's server reads. A binary that predates the
// flag prints its version line instead.
func ProtocolLine(oldest, newest int) string { return fmt.Sprintf("protocol: %d-%d", oldest, newest) }

var protocolLine = regexp.MustCompile(`^protocol: ([0-9]{1,6})-([0-9]{1,6})$`)

// ParseProtocol reads the output of `<binary> version --protocol`.
func ParseProtocol(out string) (oldest, newest int, ok bool) {
	m := protocolLine.FindStringSubmatch(strings.TrimSpace(out))
	if m == nil {
		return 0, 0, false
	}
	oldest, _ = strconv.Atoi(m[1])
	newest, _ = strconv.Atoi(m[2])
	return oldest, newest, oldest <= newest
}

// Release reports whether v is the version of a plain release: v1.2.3, with
// nothing after it. A build from a commit past a tag, a dirty one and a
// pre-release are not.
func Release(v string) bool {
	return strings.HasPrefix(v, "v") && !strings.Contains(v, "-") && Orderable(v)
}

// Has reports whether the feature list holds name.
func Has(features []string, name string) bool {
	for _, f := range features {
		if f == name {
			return true
		}
	}
	return false
}

var ordered = regexp.MustCompile(`^v?(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})(?:-([1-9][0-9]{0,8})-g[0-9a-f]{4,40})?(?:-dirty)?$`)

// key is (major, minor, patch, commits past the tag).
type key [4]int

func parse(v string) (key, bool) {
	m := ordered.FindStringSubmatch(v)
	if m == nil {
		return key{}, false
	}
	var k key
	for i := 0; i < 4; i++ {
		if m[i+1] == "" {
			continue
		}
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return key{}, false
		}
		k[i] = n
	}
	return k, true
}

// Orderable reports whether v has the ordered form
// v<major>.<minor>.<patch>[-<n>-g<hex>][-dirty].
func Orderable(v string) bool {
	_, ok := parse(v)
	return ok
}

// Unstamped is the version of a build made without -ldflags (api.Version's
// default). Two unstamped builds say nothing about each other.
const Unstamped = "0.0.0-dev"

// Compare returns the relation of agent to server: Same for identical
// strings (also unordered ones, such as a bare commit deployed with
// VERSION=<sha>), except the empty and the unstamped 0.0.0-dev string; Older
// or Newer by (major, minor, patch, n); Different for equal tuples with
// different strings; and Unknown when either string is not in the ordered
// form (a bare commit, 0.0.0-dev, a pre-release, a snapshot).
// Identical strings say nothing about the bytes; only an equal SHA-256 does.
func Compare(agent, server string) string {
	if agent == server {
		if agent == "" || agent == Unstamped {
			return Unknown
		}
		return Same
	}
	a, okA := parse(agent)
	s, okS := parse(server)
	if !okA || !okS {
		return Unknown
	}
	for i := range a {
		switch {
		case a[i] < s[i]:
			return Older
		case a[i] > s[i]:
			return Newer
		}
	}
	return Different
}

// Invalid is how an untrusted version string that fails the check is shown.
const Invalid = "invalid"

var safe = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,64}$`)

// Untrusted returns v when it is 1 to 64 bytes of [A-Za-z0-9._+-], and
// Invalid otherwise. Use it on every version from a server reply, a 426, info
// or the manifest before it reaches a log, agent.state or the terminal.
func Untrusted(v string) string {
	if safe.MatchString(v) {
		return v
	}
	return Invalid
}
