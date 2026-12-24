//go:build !windows

package runner

import (
	"os"
	"path/filepath"
	"reflect"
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

// A folder set up twice has two units. A name in an earlier directory shadows
// the later one, and a user unit is listed as one that can't be asked about.
func TestUnitsByRoot(t *testing.T) {
	etc, lib, user, a, b := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	for _, u := range [][3]string{
		{etc, "old", a}, {lib, "new", a}, {etc, "moved", b}, {lib, "moved", a}, {user, "own", b},
	} {
		if err := os.WriteFile(filepath.Join(u[0], "actions.runner.acme-web."+u[1]+".service"), []byte("[Service]\nWorkingDirectory="+u[2]+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := unitsByRoot([]string{etc, lib}, user, []Local{
		{Root: a, RunnerState: api.RunnerState{RootHash: "aaaaaaaaaaaa"}},
		{Root: b, RunnerState: api.RunnerState{RootHash: "bbbbbbbbbbbb"}},
	})
	want := map[string][]string{
		"aaaaaaaaaaaa": {"actions.runner.acme-web.old.service", "actions.runner.acme-web.new.service"},
		"bbbbbbbbbbbb": {"actions.runner.acme-web.moved.service", ""},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%q, want %q", got, want)
	}
}
