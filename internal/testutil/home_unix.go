//go:build !windows

package testutil

import (
	"os"
	"testing"
)

func isolatedHome(check func(string) error) (string, error) {
	return privateDir(check, "agentsmith-test-home-*", append([]string{os.TempDir()}, userDirs()...)...)
}

func isolatedHomeEnv(_ string, env map[string]string) map[string]string { return env }

// RequireDirectAgentState documents a fixture that needs direct agent-state
// I/O, which on Windows requires an unprivileged agent account.
func RequireDirectAgentState(t testing.TB, _ func(string) error) { t.Helper() }
