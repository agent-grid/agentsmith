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
// real agent home (#127). Use it from TestMain:
//
//	func TestMain(m *testing.M) { os.Exit(testutil.IsolateAgentHome(m)) }
//
// The directory sits where the agent's path trust rule accepts it: the temp
// dir when nobody else can write it (macOS), else the user's cache directory
// (Ubuntu's /tmp is sticky and world-writable). Tests can still t.Setenv
// their own values on top.
func IsolateAgentHome(m *testing.M) int {
	base := os.TempDir()
	if info, err := os.Stat(base); err != nil || info.Mode().Perm()&0o022 != 0 {
		cache, err := os.UserCacheDir()
		if err != nil {
			fmt.Fprintln(os.Stderr, "testutil: no private directory for HOME:", err)
			return 1
		}
		if err := os.MkdirAll(cache, 0o700); err != nil {
			fmt.Fprintln(os.Stderr, "testutil:", err)
			return 1
		}
		base = cache
	}
	home, err := os.MkdirTemp(base, "agentsmith-test-home-*")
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
