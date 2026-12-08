package runner

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/agent/config"
)

func TestParsePS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Darwin and Linux ps fixtures use Unix paths")
	}
	for _, tc := range []struct {
		name, busyRoot string
		n              int
	}{
		{"darwin", "/home/runner/build one", 3},
		{"linux", "/home/runner/build-1", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("testdata", "ps-"+tc.name+".txt"))
			if err != nil {
				t.Fatal(err)
			}
			p := ParsePS(data)
			if len(p) != tc.n || p[0].Root != tc.busyRoot {
				t.Fatalf("unexpected processes: %#v", p)
			}
			roots := Snapshot(t.TempDir(), config.Config{}, p)
			if len(roots) != 2 || roots[0].Root != "/home/other/build-1" ||
				!roots[0].Listener || roots[0].Busy || roots[1].Root != tc.busyRoot ||
				!roots[1].Listener || !roots[1].Busy {
				t.Fatalf("unexpected runners: %#v", roots)
			}
		})
	}
}

func TestParseIdentity(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want identity
		ok   bool
	}{
		{"\ufeff{\"agentId\":42,\"agentName\":\"build-1\",\"gitHubUrl\":\"https://github.com/acme/web/\",\"extra\":true}", identity{42, "build-1", "acme/web"}, true},
		{`{"gitHubUrl":"https://github.com/acme"}`, identity{Scope: "acme"}, true},
		{`{"gitHubUrl":"https://example.com/acme/web"}`, identity{}, true},
		{`{}`, identity{}, true},
		{`{`, identity{}, false},
	} {
		got, ok := parseIdentity([]byte(tc.raw))
		if got != tc.want || ok != tc.ok {
			t.Fatalf("parseIdentity(%q) = %#v, %t", tc.raw, got, ok)
		}
	}
}

func TestIdentityPrecedence(t *testing.T) {
	root := t.TempDir()
	cfg := config.Config{Observe: []config.Observed{{Root: root, Name: "fallback", Repo: "acme/web"}}}
	snapshot := Snapshot(t.TempDir(), cfg, nil)
	if len(snapshot) != 1 || snapshot[0].Name != "fallback" || snapshot[0].Managed {
		t.Fatal("observe mapping not applied")
	}
	if err := os.WriteFile(filepath.Join(root, ".runner"), []byte(`{"agentId":42,"agentName":"build-1"}`), 0600); err != nil {
		t.Fatal(err)
	}
	snapshot = Snapshot(t.TempDir(), cfg, nil)
	if snapshot[0].Name != "build-1" || snapshot[0].GitHubRunnerID != 42 || snapshot[0].Scope != "acme/web" ||
		len(snapshot[0].RootHash) != 12 || snapshot[0].Listener {
		t.Fatal("runner identity was not merged with its mapping")
	}
}

func TestSystemdIdentity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("systemd unit WorkingDirectory uses a Unix path")
	}
	dir := t.TempDir()
	data, err := os.ReadFile(filepath.Join("testdata", "service-unit.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "actions.runner.acme.build-1.service"), data, 0600); err != nil {
		t.Fatal(err)
	}
	key := physicalRoot("/home/runner/build one")
	got := scanSystemdUnits([]string{dir}, map[string]bool{key: true})
	if got[key] != (identity{Name: "build-1", Scope: "acme"}) {
		t.Fatalf("unexpected systemd identity: %#v", got)
	}
}

func TestPhysicalRunnerIdentity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the legacy Unix runner accepts aliased paths and starts run.sh")
	}
	base := t.TempDir()
	physicalHome := filepath.Join(base, "physical")
	aliasHome := filepath.Join(base, "alias")
	const name = "build-1-abcd"
	root := ManagedRoot(physicalHome, name)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(physicalHome, aliasHome); err != nil {
		t.Fatal(err)
	}
	configured := ManagedRoot(aliasHome, name)
	cfg := config.Config{
		Managed: []config.Managed{{Name: name}},
		Observe: []config.Observed{{Root: configured, Name: "observe"}},
	}
	p := []Process{{PID: 11, Root: root}, {PID: 12, PPID: 99, Root: configured, Worker: true}}
	got := Snapshot(aliasHome, cfg, p)
	if len(got) != 1 || got[0].Root != configured || !got[0].Managed || !got[0].Listener || !got[0].Busy {
		t.Fatal("symlink spellings did not merge into a single busy managed runner")
	}
	if want := Snapshot(physicalHome, cfg, p); got[0].RootHash != want[0].RootHash {
		t.Fatal("aliased roots generated different wire keys")
	}
	if !isWrapperCommand(configured, "/bin/bash "+filepath.Join(root, "run.sh")) {
		t.Fatal("wrapper verification rejected the physical path")
	}

	observerHome := filepath.Join(base, "observer")
	for _, path := range []string{root, configured} {
		if err := observe(observerHome, []string{path, "--name", "build-1"}); err != nil {
			t.Fatal(err)
		}
	}
	observed, err := config.Load(observerHome)
	if err != nil || len(observed.Observe) != 1 || observed.Observe[0].Root != configured {
		t.Fatal("observe duplicated an alias or discarded the configured spelling")
	}

	unit := "[Service]\nWorkingDirectory=" + configured + "\n"
	if err := os.WriteFile(filepath.Join(base, "actions.runner.acme.build-1.service"), []byte(unit), 0600); err != nil {
		t.Fatal(err)
	}
	key := physicalRoot(root)
	if got := scanSystemdUnits([]string{base}, map[string]bool{key: true}); got[key].Name != "build-1" {
		t.Fatal("systemd WorkingDirectory alias did not match the runner")
	}
}

func TestObserveScope(t *testing.T) {
	root := t.TempDir()
	for _, scope := range []string{"acme", "acme/web", ""} {
		home := filepath.Join(t.TempDir(), "home")
		args := []string{root, "--name", "build-1"}
		if scope != "" {
			args = append(args, "--repo", scope)
		}
		if err := observe(home, args); err != nil {
			t.Fatalf("--repo %q: %v", scope, err)
		}
		cfg, err := config.Load(home)
		if err != nil || len(cfg.Observe) != 1 || cfg.Observe[0].Repo != scope {
			t.Fatalf("--repo %q stored as %#v", scope, cfg.Observe)
		}
	}
	for _, scope := range []string{"a/b/c", "/x", "x/", "/", "acme web", "acme/w@b", ".acme", strings.Repeat("a", 257)} {
		if err := observe(filepath.Join(t.TempDir(), "home"), []string{root, "--name", "build-1", "--repo", scope}); err == nil {
			t.Errorf("--repo %q accepted", scope)
		}
	}
	snapshot := Snapshot(t.TempDir(), config.Config{Observe: []config.Observed{{Root: root, Name: "build-1", Repo: "acme"}}}, nil)
	if len(snapshot) != 1 || snapshot[0].Scope != "acme" || snapshot[0].Managed {
		t.Fatalf("owner-only observe scope not reported: %#v", snapshot)
	}
}
