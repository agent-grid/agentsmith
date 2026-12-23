package testutil

import (
	"os"
	"os/exec"
	"testing"
)

// NodePath returns the Node binary for a test that runs the dashboard's
// JavaScript. Without Node the test skips on a developer machine and fails in
// GitHub Actions, where a skip would let UI changes merge untested.
func NodePath(t testing.TB) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err == nil {
		return node
	}
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		t.Fatalf("CI must run the tests that need Node, but it is not on PATH (%v): fetch it with scripts/ci-tool.sh node", err)
	}
	t.Skip("node is not installed")
	return ""
}
