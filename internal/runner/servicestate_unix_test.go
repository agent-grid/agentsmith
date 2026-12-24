//go:build !windows

package runner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRunnerServiceFile(t *testing.T) {
	root := t.TempDir()
	if _, _, ok := runnerServiceFile(root); ok {
		t.Fatal("a missing .service was read")
	}
	path := filepath.Join(root, ".service")
	if err := os.WriteFile(path, []byte("actions.runner.acme-web.build-1.service\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if name, owner, ok := runnerServiceFile(root); !ok || name != "actions.runner.acme-web.build-1.service" || owner != os.Geteuid() {
		t.Fatalf("%q %d %v", name, owner, ok)
	}
	linked := t.TempDir()
	if err := os.Symlink(path, filepath.Join(linked, ".service")); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := runnerServiceFile(linked); ok {
		t.Fatal("a symbolic link was followed")
	}
}
