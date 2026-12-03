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
// On macOS and Linux the directory's whole path passes check. Windows
// creates a directory with a protected DACL and uses it for USERPROFILE
// and temporary files too. Tests can still t.Setenv their own values.
func IsolateAgentHome(m *testing.M, check func(string) error) int {
	home, err := isolatedHome(check)
	if err != nil {
		fmt.Fprintln(os.Stderr, "testutil:", err)
		return 1
	}
	defer os.RemoveAll(home)
	env := map[string]string{"HOME": home, "AGENTSMITH_HOME": filepath.Join(home, ".agentsmith")}
	for k, v := range isolatedHomeEnv(home, env) {
		if err := os.Setenv(k, v); err != nil {
			fmt.Fprintln(os.Stderr, "testutil:", err)
			return 1
		}
	}
	return m.Run()
}
