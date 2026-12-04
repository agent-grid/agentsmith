// Package provcmd is the one builder for the provision commands the
// dashboard shows or copies (sudo agentsmith agent provision allow|deny),
// and the check of the allowlist facts an agent reports in its heartbeat.
//
// Allowlist entries and roles reach the server from the agent, and any job
// on the machine can read the agent's credential and send its own
// heartbeat. So they are validated when they arrive (Sanitize), and again
// whenever a command is built from them: a command holds only a lower-case
// owner/repo (GitHub's name rules) and role labels (runnername.RoleLabel),
// never anything a shell would read as more than one word. A value that
// fails gets no command, only InvalidEntry.
package provcmd

import (
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runnername"
)

// InvalidEntry is shown instead of a command that can't be built safely.
const InvalidEntry = "machine reported an invalid entry"

// ErrInvalid: a part of the command failed validation.
var ErrInvalid = errors.New(InvalidEntry)

// MaxRoles is the most roles one allowlist entry may list.
const MaxRoles = 8

var (
	// The agent's allowlist rules (internal/agent/provision), lower case:
	// an owner is 1-39 of [a-z0-9-] starting with a letter or digit, a repo
	// name 1-100 of [a-z0-9._-], not "." or "..".
	ownerRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,38}$`)
	nameRE  = regexp.MustCompile(`^[a-z0-9._-]{1,100}$`)
)

// ValidEntry reports whether e is a lower-case "owner" or "owner/repo".
func ValidEntry(e string) bool {
	owner, name, hasName := strings.Cut(e, "/")
	if !ownerRE.MatchString(owner) {
		return false
	}
	if !hasName {
		return true
	}
	return nameRE.MatchString(name) && name != "." && name != ".."
}

// ValidRepo reports whether repo is a lower-case "owner/repo".
func ValidRepo(repo string) bool { return strings.Contains(repo, "/") && ValidEntry(repo) }

// ValidRole reports whether r is a role label (runnername.RoleLabel).
func ValidRole(r string) bool { return runnername.RoleLabel(r) == nil }

// Allow is "sudo agentsmith agent provision allow OWNER/REPO [--labels a,b]",
// always the repo form. roles may be empty (no --labels: ci only).
func Allow(repo string, roles []string) (string, error) {
	if !ValidRepo(repo) || len(roles) > MaxRoles {
		return "", ErrInvalid
	}
	cmd := "sudo agentsmith agent provision allow " + repo
	var list []string
	for _, r := range roles {
		if !ValidRole(r) {
			return "", ErrInvalid
		}
		if !slices.Contains(list, r) {
			list = append(list, r)
		}
	}
	if len(list) > 0 {
		cmd += " --labels " + strings.Join(list, ",")
	}
	return cmd, nil
}

// Deny is "sudo agentsmith agent provision deny ENTRY".
func Deny(entry string) (string, error) {
	if !ValidEntry(entry) {
		return "", ErrInvalid
	}
	return "sudo agentsmith agent provision deny " + entry, nil
}

// Sanitize drops from a reported capability every allow entry that isn't a
// lower-case owner or owner/repo, every roles key that isn't one of the
// kept entries, and every role that fails the role-label rule. It returns
// how many values it dropped. The caller logs a fixed code, never a value.
func Sanitize(c *api.ProvisionCapability) int {
	if c == nil {
		return 0
	}
	dropped := 0
	allow := make([]string, 0, len(c.Allow))
	for _, e := range c.Allow {
		if !ValidEntry(e) || slices.Contains(allow, e) {
			dropped++
			continue
		}
		allow = append(allow, e)
	}
	c.Allow = allow
	if c.Roles != nil {
		roles := make(map[string][]string, len(c.Roles))
		for k, list := range c.Roles {
			if !slices.Contains(allow, k) {
				dropped += 1 + len(list)
				continue
			}
			var keep []string
			for _, r := range list {
				if !ValidRole(r) || slices.Contains(keep, r) || len(keep) == MaxRoles {
					dropped++
					continue
				}
				keep = append(keep, r)
			}
			if len(keep) > 0 {
				roles[k] = keep
			}
		}
		c.Roles = roles // non-nil: an agent that reports roles stays one
	}
	return dropped
}
