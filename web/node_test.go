package web

import (
	"os"
	"os/exec"
	"testing"
)

// nodePath returns the Node binary that runs the UI tests. Without Node they
// skip on a developer machine and fail in GitHub Actions, where a skip would
// let UI changes merge untested.
func nodePath(t *testing.T) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err == nil {
		return node
	}
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		t.Fatalf("CI must run the web UI tests, but node is not on PATH (%v): fetch it with scripts/ci-tool.sh node", err)
	}
	t.Skip("node is not installed")
	return ""
}
