//go:build !windows

package runner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestSystemdUnits(t *testing.T) {
	etc, lib, root := t.TempDir(), t.TempDir(), t.TempDir()
	write := func(dir, name, workDir string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("[Service]\nWorkingDirectory="+workDir+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(etc, "actions.runner.acme-web.build-1.service", root)
	write(lib, "actions.runner.acme-web.shadowed.service", root)
	write(etc, "other.service", filepath.Join(root, "b"))
	got := systemdUnits([]string{etc, lib}, []Local{
		{Root: root, RunnerState: api.RunnerState{RootHash: "aaaaaaaaaaaa"}},
		{Root: filepath.Join(root, "b"), RunnerState: api.RunnerState{RootHash: "bbbbbbbbbbbb"}},
	})
	if len(got) != 1 || got["aaaaaaaaaaaa"] != "actions.runner.acme-web.build-1.service" {
		t.Fatalf("%v", got)
	}
}
