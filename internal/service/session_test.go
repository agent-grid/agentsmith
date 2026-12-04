//go:build !windows

package service

import "testing"

// The logs-directory step run as the service account starts in a new
// session, so it never holds root's controlling terminal (no TIOCSTI back
// into it), and drops to the account's user and group only.
func TestMkdirAsAccountHasNoTerminal(t *testing.T) {
	cmd := mkdirAsAccount("/home/runner/.agentsmith/logs", 1234, 5678)
	a := cmd.SysProcAttr
	if a == nil || !a.Setsid {
		t.Fatalf("not a new session: %+v", a)
	}
	c := a.Credential
	if c == nil || c.Uid != 1234 || c.Gid != 5678 || len(c.Groups) != 1 || c.Groups[0] != 5678 {
		t.Fatalf("credential: %+v", c)
	}
	if cmd.Stdin != nil || cmd.Stdout != nil || cmd.Stderr != nil {
		t.Fatal("the step must not inherit the caller's terminal descriptors")
	}
}
