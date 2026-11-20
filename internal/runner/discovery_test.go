package runner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/agent-grid/agentsmith/internal/agent/config"
)

func TestParsePS(t *testing.T) {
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
	dir := t.TempDir()
	data, err := os.ReadFile(filepath.Join("testdata", "service-unit.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "actions.runner.acme.build-1.service"), data, 0600); err != nil {
		t.Fatal(err)
	}
	got := scanSystemdUnits([]string{dir}, map[string]bool{"/home/runner/build one": true})
	if got["/home/runner/build one"] != (identity{Name: "build-1", Scope: "acme"}) {
		t.Fatalf("unexpected systemd identity: %#v", got)
	}
}
