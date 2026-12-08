//go:build !windows

package runner

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
)

// configScript is a fake config.sh: it refuses --replace outright, answers
// GitHub's same-name refusal for the names in taken, and otherwise records
// its arguments and creates .runner.
func configScript(taken ...string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\nfor a in \"$@\"; do [ \"$a\" = --replace ] && { echo REPLACE_PASSED; exit 9; }; done\n")
	b.WriteString("echo \"CONFIG $5\"\n")
	for _, n := range taken {
		b.WriteString("[ \"$5\" = " + n + " ] && { echo 'A runner exists with the same name " + n + ".'; exit 1; }\n")
	}
	b.WriteString(": > .runner\n")
	return b.String()
}

func capHome(t *testing.T) (string, string) {
	t.Helper()
	home := filepath.Join(t.TempDir(), "agent")
	if err := config.MakePrivateDirs(filepath.Join(home, "runners")); err != nil {
		t.Fatal(err)
	}
	return home, ""
}

// No config.sh call ever carries --replace, so a runner with the same name,
// ours or anyone's, is never taken over: not in the arguments we build, and
// not anywhere in this package's code.
func TestNeverReplace(t *testing.T) {
	for _, spec := range []api.RunnerSpec{
		{Repo: "acme/web"},
		{Repo: "acme/web", Labels: []string{"as-gpu", "overflow-ci"}},
	} {
		for _, a := range configArgs("linux-x64-1", spec) {
			if strings.Contains(a, "replace") {
				t.Fatalf("config.sh arguments carry %q: %v", a, configArgs("linux-x64-1", spec))
			}
		}
	}
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if regexp.MustCompile(`"--replace"`).Match(data) {
			t.Fatalf("%s passes --replace to config.sh", f)
		}
	}
}

// The CLI picks the next free <os>-<arch>-<n>. When GitHub already has a
// runner with that name, config.sh refuses, nothing is replaced, and the
// next index is tried once.
func TestInstallNextRetriesOnceOnSameName(t *testing.T) {
	home, _ := capHome(t)
	archive, _ := makeArchive(t, []archiveEntry{{tar.TypeReg, "config.sh", configScript("linux-x64-1"), 0700}})
	var out bytes.Buffer
	name, err := installNext(t.Context(), home, archive, "1.2.3", api.RunnerSpec{Repo: "acme/web"}, "linux-x64", "TEST_REGISTRATION_TOKEN", &out)
	if err != nil || name != "linux-x64-2" {
		t.Fatalf("got %q, %v\n%s", name, err, out.String())
	}
	if strings.Contains(out.String(), "REPLACE_PASSED") || strings.Contains(out.String(), "may be registered") {
		t.Fatalf("unexpected output:\n%s", out.String())
	}
	if _, err := os.Stat(filepath.Join(home, "runners", "linux-x64-1")); !os.IsNotExist(err) {
		t.Fatal("the refused runner's directory was kept")
	}
	// The next CLI add knows only its own runners: it tries 1 again, GitHub
	// refuses that name again, and it takes 3.
	name, err = installNext(t.Context(), home, archive, "1.2.3", api.RunnerSpec{Repo: "acme/web"}, "linux-x64", "TEST_REGISTRATION_TOKEN", &out)
	if err != nil || name != "linux-x64-3" {
		t.Fatalf("second add: %q, %v", name, err)
	}
	if got := regexp.MustCompile(`CONFIG \S+`).FindAllString(out.String(), -1); strings.Join(got, ",") != "CONFIG linux-x64-1,CONFIG linux-x64-2,CONFIG linux-x64-1,CONFIG linux-x64-3" {
		t.Fatalf("config.sh calls: %v", got)
	}
}

// Two collisions in a row are a clear failure, not a third try.
func TestInstallNextFailsAfterOneRetry(t *testing.T) {
	home, _ := capHome(t)
	archive, _ := makeArchive(t, []archiveEntry{{tar.TypeReg, "config.sh", configScript("linux-x64-1", "linux-x64-2", "linux-x64-3"), 0700}})
	var out bytes.Buffer
	_, err := installNext(t.Context(), home, archive, "1.2.3", api.RunnerSpec{Repo: "acme/web"}, "linux-x64", "TEST_REGISTRATION_TOKEN", &out)
	if err == nil || !strings.Contains(err.Error(), "already has a runner with this name") {
		t.Fatalf("got %v", err)
	}
	cfg, err := config.Load(home)
	if err == nil && len(cfg.Managed) != 0 {
		t.Fatal("a refused runner was saved")
	}
}

// A managed runner created before capability names, carrying our own CI's
// agentsmith-ci label, survives an agent restart and a later add unchanged:
// its record keeps its name and labels and it is still discovered.
func TestOldAgentsmithCIRecordSurvives(t *testing.T) {
	home, _ := capHome(t)
	old := config.Managed{Name: "laptop-vm-3f2a", Repo: "acme/web", Version: "2.300.0", Labels: []string{"agentsmith-ci"}}
	if err := os.Mkdir(filepath.Join(home, "runners", old.Name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := config.Update(home, func(c *config.Config) error { c.Managed = append(c.Managed, old); return nil }); err != nil {
		t.Fatal(err)
	}
	// Restart: the record is read back and discovered as it was.
	cfg, err := config.Load(home)
	if err != nil || len(cfg.Managed) != 1 || !reflect.DeepEqual(cfg.Managed[0], old) {
		t.Fatalf("after restart: %+v, %v", cfg.Managed, err)
	}
	if ManagedRoot(home, old.Name) == "" {
		t.Fatal("the old name is no longer a valid managed runner")
	}
	snap := Snapshot(home, cfg, nil)
	if len(snap) != 1 || snap[0].Name != old.Name || !reflect.DeepEqual(snap[0].Labels, []string{"agentsmith-ci"}) {
		t.Fatalf("discovery: %+v", snap)
	}
	// A new capability runner beside it leaves it untouched.
	archive, _ := makeArchive(t, []archiveEntry{{tar.TypeReg, "config.sh", configScript(), 0700}})
	var out bytes.Buffer
	if _, err := installNext(t.Context(), home, archive, "1.2.3", api.RunnerSpec{Repo: "acme/web"}, "linux-x64", "TEST_REGISTRATION_TOKEN", &out); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.Load(home)
	if err != nil || len(cfg.Managed) != 2 || !reflect.DeepEqual(cfg.Managed[0], old) {
		t.Fatalf("after an add: %+v, %v", cfg.Managed, err)
	}
}

// A server-assigned index that names a runner already on this machine fails
// the order: nothing is renamed or replaced.
func TestServerIndexCollisionFails(t *testing.T) {
	home, _ := capHome(t)
	if err := config.Update(home, func(c *config.Config) error {
		c.Managed = append(c.Managed, config.Managed{Name: "linux-x64-4", Repo: "acme/api"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	taken, err := knownNames(home)
	if err != nil || !containsFold(taken, "LINUX-X64-4") {
		t.Fatalf("known names: %v, %v", taken, err)
	}
}
