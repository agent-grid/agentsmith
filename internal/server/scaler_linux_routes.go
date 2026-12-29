package server

import (
	"slices"
	"strings"

	"github.com/agent-grid/agentsmith/internal/routing"
)

// These qualifiers refine a request but are never a reason to wake a host.
func linuxQualifier(l string) bool {
	switch l {
	case "self-hosted", "linux", "posix", "x64", "arm64", "arm", "x86":
		return true
	}
	return false
}

func linuxWorkLabel(l string) bool {
	if l == "" || strings.ContainsAny(l, ",:") || linuxQualifier(l) || routing.Reserved([]string{l}) {
		return false
	}
	for _, word := range strings.FieldsFunc(l, func(r rune) bool { return strings.ContainsRune("-_./ ", r) }) {
		switch word {
		case "windows", "macos", "darwin", "hold", "quarantine":
			return false
		}
	}
	return true
}

// A request still needs to fit one runner with verified repo access. The
// allowlist is an additional restriction on power, not on matching.
func (n need) linuxWake(allowed []string) bool {
	work := false
	for _, l := range n.labels {
		if linuxQualifier(l) {
			continue
		}
		if !slices.Contains(allowed, l) {
			return false
		}
		work = true
	}
	return work && n.repo != ""
}
