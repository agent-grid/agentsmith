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
				u := unit{role: role, binary: "/opt/agentsmith", accountHome: "/home/runner", home: "/home/runner/state", dataDir: "/home/runner/data", system: true, accounts: func(serviceControl) error { return nil }}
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
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("uninstall kept the definition")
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
		{"install", "watch", "--dev"},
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
	for _, role := range roles {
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

	for name, c := range map[string]struct {
		uid, sudo string
		file      string // in the account's home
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
	} {
		home := t.TempDir()
		if c.file != "" {
			path := filepath.Join(home, ".agentsmith", c.file)
			if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, nil, 0o600)); err != nil {
				t.Fatal(err)
			}
		}
		if err := keeperAlone(&user.User{Username: "keeper", Uid: c.uid, HomeDir: home}, c.sudo); (err == nil) != c.good {
			t.Errorf("%s: %v", name, err)
		}
	}

	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		return
	}
	// The command itself asks. As anybody but root it can touch no system service.
	for args, want := range map[string]string{
		"install keeper --user keeper": "run this as root", "status keeper": "run this as root", "uninstall keeper": "run this as root",
		"install keeper --user keeper --data-dir /data": "usage:",
		"install watch --user watch --data-dir /data":   "usage:",
		"install watch --user watch":                    "run this as root", "status watch": "run this as root", "uninstall watch": "run this as root",
	} {
		if err := Main(strings.Fields(args)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", args, err)
		}
	}
}

func fakeLookup(name string) (*user.User, error) {
	if uid := map[string]string{"keeper": "501", "Alias": "501", "runner": "502"}[name]; uid != "" {
		return &user.User{Username: name, Uid: uid}, nil
	}
	return nil, errors.New("unknown")
}

// Which account a service has is what systemd says after it read all
// definitions, not what one file says. When it doesn't fit, nothing is started
// and the definition of before is back.
func TestAccountInEffect(t *testing.T) {
	for _, own := range []string{"keeper", "watch"} {
		t.Run(own, func(t *testing.T) { testAccountInEffect(t, own) })
	}
}

func testAccountInEffect(t *testing.T, own string) {
	target := &user.User{Username: "keeper", Uid: "501"}
	const absent = "LoadState=not-found\nUser=\n"
	other := map[string]string{"keeper": "watch", "watch": "keeper"}[own]
	loaded := func(user string) string { return "LoadState=loaded\nUser=" + user + "\n" }
	for name, c := range map[string]struct {
		own, server, agent string
		good               bool
		other              string // of the keeper and the watch the other one; "" is absent
	}{
		"alone on the host":          {loaded("keeper"), absent, absent, true, ""},
		"beside others":              {loaded("keeper"), loaded("runner"), loaded("502"), true, ""},
		"the agent runs as root":     {loaded("keeper"), absent, loaded(""), true, ""},
		"by its number":              {loaded("501"), absent, absent, true, ""},
		"the keeper has another one": {loaded("runner"), absent, absent, false, ""},
		"the keeper has root":        {loaded(""), absent, absent, false, ""},
		"the keeper isn't loaded":    {absent, absent, absent, false, ""},
		"the dashboard runs as it":   {loaded("keeper"), loaded("keeper"), absent, false, ""},
		"the agent, by an alias":     {loaded("keeper"), absent, loaded("Alias"), false, ""},
		"the agent, by number":       {loaded("keeper"), absent, loaded("0501"), false, ""},
		"the agent has an unknown":   {loaded("keeper"), absent, loaded("nobody-knows"), false, ""},
		"the agent's can't be read":  {loaded("keeper"), absent, "LoadState=bad-setting\nUser=\n", false, ""},
		"systemd says nothing of it": {loaded("keeper"), "", absent, false, ""},
		"systemd names no account":   {loaded("keeper"), absent, "LoadState=loaded\n", false, ""},
		"the reload fails":           {"reload", absent, absent, false, ""},
		"systemd doesn't answer":     {loaded("keeper"), "fail", absent, false, ""},
		"beside the other one":       {loaded("keeper"), absent, absent, true, loaded("runner")},
		"the other one runs as it":   {loaded("keeper"), absent, absent, false, loaded("Alias")},
	} {
		if c.other == "" {
			c.other = absent
		}
		for _, previous := range []string{"", "private", "link"} {
			dir := t.TempDir()
			path := filepath.Join(dir, "unit")
			var err error
			switch previous {
			case "private":
				err = os.WriteFile(path, []byte(previous), 0o600)
			case "link":
				if runtime.GOOS != "linux" {
					continue // systemd is only there, and another link() can follow
				}
				err = os.Symlink("nowhere", path)
			}
			if err != nil {
				t.Fatal(err)
			}
			before, _ := os.Lstat(path)
			var calls []string
			ctl := func(args ...string) ([]byte, error) {
				if args[0] != "show" {
					calls = append(calls, args[0])
					if c.own == "reload" { // also the one after it is put back
						return nil, errors.New("fixture")
					}
					return nil, nil
				}
				if len(calls) != 1 {
					t.Errorf("%s: asked after %v, not right after the reload", name, calls)
				}
				if want := []string{"show", "--property=LoadState", "--property=User"}; !reflect.DeepEqual(args[:len(args)-1], want) {
					t.Errorf("asked %v", args)
				}
				says := map[string]string{"agentsmith-" + own + ".service": c.own, "agentsmith-" + other + ".service": c.other, "agentsmith-server.service": c.server, "agentsmith-agent.service": c.agent}[args[len(args)-1]]
				if says == "fail" {
					return nil, errors.New("fixture")
				}
				return []byte(says), nil
			}
			u := unit{role: own, system: true, account: "keeper", binary: "/opt/agentsmith", accounts: systemdAccounts(own, target, fakeLookup)}
			err = applySystemd(ctl, "install", path, u, io.Discard)
			want := []string{"daemon-reload", "enable", "restart"}
			if !c.good {
				want = []string{"daemon-reload", "daemon-reload"}
			}
			if (err == nil) != c.good || !reflect.DeepEqual(calls, want) {
				t.Errorf("%s, before %q: %v, %v", name, previous, err, calls)
			}
			after, statErr := os.Lstat(path)
			left, _ := os.ReadDir(dir)
			if c.good {
				if data, err := os.ReadFile(path); err != nil || string(data) != string(renderSystemd(u)) || len(left) != 1 {
					t.Errorf("%s, before %q: %q %v, %d files", name, previous, data, err, len(left))
				}
			} else if previous == "" {
				if !errors.Is(statErr, os.ErrNotExist) || len(left) != 0 {
					t.Errorf("%s: %v, %d files", name, statErr, len(left))
				}
			} else if statErr != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() || len(left) != 1 {
				t.Errorf("%s, before %q: not the same file: %v, %d files", name, previous, statErr, len(left))
			}
		}
	}
}

// Without the look at the accounts there is no keeper and no watch.
func TestNoServiceWithoutTheLook(t *testing.T) {
	for _, own := range []string{"keeper", "watch"} {
		testWithoutTheLook(t, own)
	}
}

func testWithoutTheLook(t *testing.T, own string) {
	path := filepath.Join(t.TempDir(), "unit")
	var calls []string
	ctl := func(args ...string) ([]byte, error) { calls = append(calls, args[0]); return nil, nil }
	err := applySystemd(ctl, "install", path, unit{role: own, system: true, binary: "/opt/agentsmith"}, io.Discard)
	if err == nil || !reflect.DeepEqual(calls, []string{"daemon-reload", "daemon-reload"}) {
		t.Errorf("%v %v", err, calls)
	}
}

func TestAccountLaunchd(t *testing.T) {
	for _, own := range []string{"keeper", "watch"} {
		t.Run(own, func(t *testing.T) { testAccountLaunchd(t, own) })
	}
}

func testAccountLaunchd(t *testing.T, own string) {
	other := map[string]string{"keeper": "watch", "watch": "keeper"}[own]
	target := &user.User{Username: "keeper", Uid: "501"}
	for name, c := range map[string]struct {
		role, says string
		good       bool
	}{
		"alone":              {"", "", true},
		"another one":        {"agent", "runner\n", true},
		"the dashboard":      {"server", "keeper\n", false},
		"the agent":          {"agent", "keeper\n", false},
		"its own of before":  {own, "keeper\n", true},
		"the other one":      {other, "keeper\n", false},
		"by an alias":        {"agent", "Alias\n", false},
		"by number":          {"agent", "501\n", false},
		"unknown":            {"agent", "nobody-knows\n", false},
		"names none, or bad": {"agent", "", false},
	} {
		dir := t.TempDir()
		if c.role != "" {
			if err := os.WriteFile(filepath.Join(dir, "dev.agentsmith."+c.role+".plist"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		err := launchdAccounts(own, dir, target, fakeLookup)(func(args ...string) ([]byte, error) {
			if want := []string{"-extract", "UserName", "raw", "-o", "-", filepath.Join(dir, "dev.agentsmith."+c.role+".plist")}; !reflect.DeepEqual(args, want) {
				t.Errorf("asked %v", args)
			}
			if c.says == "" {
				return nil, errors.New("fixture")
			}
			return []byte(c.says), nil
		})
		if (err == nil) != c.good {
			t.Errorf("%s: %v", name, err)
		}
	}
}
