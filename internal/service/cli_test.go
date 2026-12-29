package service

import (
	"errors"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestServiceReinstallAndIdempotentUninstall(t *testing.T) {
	for _, role := range []string{"agent", "server", "keeper"} {
		for _, platform := range []string{"launchd", "systemd"} {
			t.Run(platform+"/"+role, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "unit")
				u := unit{role: role, binary: "/opt/agentsmith", accountHome: "/home/runner", home: "/home/runner/state", dataDir: "/home/runner/data"}
				var calls []string
				var absent bool
				ctl := func(args ...string) ([]byte, error) {
					calls = append(calls, strings.Join(args, " "))
					if absent && (args[0] == "bootout" || args[0] == "disable") {
						return []byte("Unit not loaded"), errors.New("fixture absent service")
					}
					return nil, nil
				}
				apply := func(action string) error {
					if platform == "launchd" {
						return applyLaunchd(ctl, func(args ...string) ([]byte, error) {
							calls = append(calls, args[0])
							if data, err := os.ReadFile(args[1]); err != nil || !strings.Contains(string(data), "/opt/agentsmith") {
								t.Fatal("lint did not receive the replacement plist")
							}
							return nil, nil
						}, action, "system", path, u)
					}
					return applySystemd(ctl, action, path, u, io.Discard)
				}
				if err := os.WriteFile(path, []byte("old definition"), 0644); err != nil {
					t.Fatal(err)
				}
				if err := apply("install"); err != nil {
					t.Fatal(err)
				}
				want := []string{"-lint", "bootout system/dev.agentsmith." + role, "bootstrap system " + path}
				if platform == "systemd" {
					want = []string{"daemon-reload", "enable agentsmith-" + role + ".service", "restart agentsmith-" + role + ".service"}
				}
				if !reflect.DeepEqual(calls, want) {
					t.Fatalf("reinstall calls = %v, want %v", calls, want)
				}
				data, err := os.ReadFile(path)
				if err != nil || !strings.Contains(string(data), "/opt/agentsmith") {
					t.Fatal("reinstall did not save the replacement definition")
				}
				calls = nil
				if err := apply("uninstall"); err != nil {
					t.Fatal(err)
				}
				want = []string{"bootout system/dev.agentsmith." + role}
				if platform == "systemd" {
					want = []string{"disable --now agentsmith-" + role + ".service", "daemon-reload"}
				}
				if !reflect.DeepEqual(calls, want) {
					t.Fatalf("uninstall calls = %v, want %v", calls, want)
				}
				if err := os.WriteFile(path, []byte("left over"), 0644); err != nil {
					t.Fatal(err)
				}
				absent = true
				if err := apply("uninstall"); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("uninstall kept the inactive service definition")
				}
				if err := apply("uninstall"); err != nil {
					t.Fatal("repeated uninstall returned an error")
				}
				if err := apply("install"); err != nil {
					t.Fatal("install refused an absent service")
				}
			})
		}
	}
}

func TestServiceMkdirCreatesPrivateParents(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the launchd and systemd mkdir fixture runs a POSIX shell")
	}
	base := t.TempDir()
	paths := []string{filepath.Join(base, "new"), filepath.Join(base, "new", "state"), filepath.Join(base, "new", "state", "logs")}
	// Run the same mkdir command used after dropping privileges for system install.
	if err := privateMkdir(paths[len(paths)-1]).Run(); err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0700 {
			t.Fatal("service install did not make every created path private")
		}
	}
}

func TestLaunchdLeavesCurrentJobOnLintFailureAndRestoresOnBootstrapFailure(t *testing.T) {
	for _, failure := range []string{"lint", "bootstrap"} {
		t.Run(failure, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "unit.plist")
			const previous = "previous service definition"
			if err := os.WriteFile(path, []byte(previous), 0644); err != nil {
				t.Fatal(err)
			}
			activationErr := errors.New("fixture activation failure")
			var calls []string
			lint := func(args ...string) ([]byte, error) {
				calls = append(calls, "lint")
				if failure == "lint" {
					return nil, activationErr
				}
				return nil, nil
			}
			ctl := func(args ...string) ([]byte, error) {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				calls = append(calls, args[0])
				if args[0] == "bootout" && string(data) != previous {
					t.Fatal("working definition was replaced before bootout")
				}
				if args[0] == "bootstrap" && string(data) != previous {
					return nil, activationErr
				}
				return nil, nil
			}
			u := unit{role: "agent", binary: "/opt/agentsmith"}
			if err := applyLaunchd(ctl, lint, "install", "system", path, u); !errors.Is(err, activationErr) {
				t.Fatalf("expected activation failure, got %v", err)
			}
			want := []string{"lint"}
			if failure == "bootstrap" {
				want = []string{"lint", "bootout", "bootstrap", "bootstrap"}
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != previous || !reflect.DeepEqual(calls, want) {
				t.Fatalf("previous service was not preserved or restored: calls %v", calls)
			}
		})
	}
}

func TestServiceInstallRefusesDevFlags(t *testing.T) {
	for _, args := range [][]string{
		{"install", "server", "--dev"},
		{"install", "server", "--dev-ui", "/home/runner/src"},
		{"install", "server", "-dev-ui=/home/runner/src"},
		{"install", "server", "--dev-signin-file", "/home/runner/link"},
		{"install", "server", "--data-dir", "/home/runner/data", "--dev=true"},
		{"install", "agent", "--dev"},
		{"install", "keeper", "--dev"},
	} {
		err := Main(args)
		if err == nil || !strings.Contains(err.Error(), "never runs a dev server") {
			t.Errorf("%v: %v", args, err)
		}
	}
	// A flag value that looks like a dev flag is a value (Codex nit).
	for _, args := range [][]string{{"--data-dir", "--dev"}, {"--data-dir", "--dev-ui"}, {"--user", "runner", "--data-dir", "/home/runner/dev"}} {
		if _, _, err := parseFlags("install", "server", args); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
	if _, dir, _ := parseFlags("install", "server", []string{"--data-dir", "--dev"}); dir != "--dev" {
		t.Errorf("data dir %q", dir)
	}
	// The units service install writes never carry a dev flag.
	for _, role := range []string{"server", "agent", "keeper"} {
		u := unit{role: role, binary: "/opt/agentsmith", accountHome: "/home/runner", home: "/home/runner/.agentsmith", dataDir: "/home/runner/data"}
		for _, b := range [][]byte{renderPlist(u), renderSystemd(u)} {
			if strings.Contains(string(b), "--dev") || strings.Contains(string(b), "AGENTSMITH_DEV_UI") {
				t.Errorf("%s unit carries dev mode:\n%s", role, b)
			}
		}
	}
}

// The keeper's rights are worth something only in an account that can't change
// its list, nor read what the dashboard and the agent hold.
func TestKeeperNeedsItsOwnAccount(t *testing.T) {
	for _, c := range []struct {
		system            bool
		action, requested string
		good              bool
	}{
		{true, "install", "keeper", true},
		{true, "install", "", false},
		{false, "install", "keeper", false},
		{false, "status", "", false},
		{true, "status", "", true},
		{true, "uninstall", "", true},
	} {
		if err := keeperAccount(c.system, c.action, c.requested); (err == nil) != c.good {
			t.Errorf("%+v: %v", c, err)
		}
	}

	ids := map[string]string{"keeper": "501", "Alias": "501", "runner": "502"}
	lookup := func(name string) (*user.User, error) {
		if uid := ids[name]; uid != "" {
			return &user.User{Username: name, Uid: uid}, nil
		}
		return nil, errors.New("unknown")
	}
	for name, c := range map[string]struct {
		uid, sudo string
		file      string // in the account's home
		role      string // of a system unit
		runsAs    string
		dropIn    string
		good      bool
	}{
		"own":                          {uid: "501", sudo: "500", good: true},
		"root without sudo":            {uid: "501", good: true},
		"root":                         {uid: "0", sudo: "500"},
		"who called sudo, by an alias": {uid: "501", sudo: "501"},
		"has a dashboard":              {uid: "501", sudo: "500", file: "server/server.json"},
		"has its database":             {uid: "501", sudo: "500", file: "server/agentsmith.db"},
		"has an agent":                 {uid: "501", sudo: "500", file: "agent.json"},
		"another file":                 {uid: "501", sudo: "500", file: "logs/keeper.log", good: true},
		"runs the dashboard":           {uid: "501", sudo: "500", role: "server", runsAs: "keeper"},
		"runs the agent, by an alias":  {uid: "501", sudo: "500", role: "agent", runsAs: "Alias"},
		"runs it, by number":           {uid: "501", sudo: "500", role: "agent", runsAs: "501"},
		"another one runs it":          {uid: "501", sudo: "500", role: "agent", runsAs: "runner", good: true},
		"an unknown one runs it":       {uid: "501", sudo: "500", role: "agent", runsAs: "nobody-knows"},
		"a drop-in names it":           {uid: "501", sudo: "500", role: "agent", runsAs: "runner", dropIn: "[Service]\nUser = Alias\n"},
		"a drop-in for something else": {uid: "501", sudo: "500", role: "agent", runsAs: "runner", dropIn: "[Service]\nNice=5\n", good: true},
	} {
		home := t.TempDir()
		if c.file != "" {
			path := filepath.Join(home, ".agentsmith", c.file)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		u := unit{role: c.role, system: true, account: c.runsAs, binary: "/opt/agentsmith", accountHome: "/home/x", home: "/home/x/.agentsmith", dataDir: "/data"}
		for kind, data := range map[string][]byte{"systemd": renderSystemd(u), "launchd": renderPlist(u)} {
			path := filepath.Join(home, "unit")
			if c.role != "" {
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if c.dropIn != "" {
				if err := errors.Join(os.MkdirAll(path+".d", 0o700), os.WriteFile(filepath.Join(path+".d", "x.conf"), []byte(c.dropIn), 0o600)); err != nil {
					t.Fatal(err)
				}
			}
			err := keeperAlone(&user.User{Username: "keeper", Uid: c.uid, HomeDir: home}, c.sudo, []string{path}, lookup)
			if (err == nil) != c.good {
				t.Errorf("%s, %s: %v", name, kind, err)
			}
		}
	}
}
