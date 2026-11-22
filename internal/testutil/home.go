package testutil

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// IsolateAgentHome runs a package's tests with HOME and AGENTSMITH_HOME set to
// a fresh private directory, so no test reads or writes the agent state of the
// machine it runs on. On an enrolled machine a managed runner's job runs as
// the agent's account with that account's HOME, so ~/.agentsmith there is the
// real agent home (#127). Use it from TestMain with the agent's trust rule:
//
//	func TestMain(m *testing.M) {
//		os.Exit(testutil.IsolateAgentHome(m, config.SystemTrust().CheckPath))
//	}
//
// The directory's whole path passes check, as agent state must: under the
// temp dir when it does (macOS), else under the user's cache or home
// directory (Ubuntu's /tmp, or a TMPDIR below it, does not). Tests can still
// t.Setenv their own values on top.
func IsolateAgentHome(m *testing.M, check func(string) error) int {
	home, err := isolatedHome(check)
	if err != nil {
		fmt.Fprintln(os.Stderr, "testutil:", err)
		return 1
	}
	defer os.RemoveAll(home)
	for k, v := range map[string]string{"HOME": home, "AGENTSMITH_HOME": filepath.Join(home, ".agentsmith")} {
		if err := os.Setenv(k, v); err != nil {
			fmt.Fprintln(os.Stderr, "testutil:", err)
			return 1
		}
	}
	return m.Run()
}

// isolatedHome makes the private directory IsolateAgentHome points HOME at.
func isolatedHome(check func(string) error) (string, error) {
	return privateDir(check, "agentsmith-test-home-*", append([]string{os.TempDir()}, userDirs()...)...)
}
