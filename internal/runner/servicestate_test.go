package runner

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
)

const launchdList = `
	disabled services = {
		"com.example.other" => disabled
		"actions.runner.acme-web.build-1" => disabled
		"actions.runner.acme-web.build-2" => enabled
		"actions.runner.acme-web.old-1" => true
		"actions.runner.acme-web.old-2" => false
		"actions.runner.acme-web.odd" => something
	}
	login item associations = {
		"actions.runner.acme-web.build-3" => disabled
	}
`

func TestParseLaunchdDisabled(t *testing.T) {
	for label, want := range map[string]string{
		"actions.runner.acme-web.build-1": api.ServiceDisabled,
		"actions.runner.acme-web.build-2": api.ServiceEnabled,
		"actions.runner.acme-web.old-1":   api.ServiceDisabled,
		"actions.runner.acme-web.old-2":   api.ServiceEnabled,
		"actions.runner.acme-web.odd":     "",
		"actions.runner.acme-web.build":   api.ServiceEnabled, // a prefix is another job
		"actions.runner.acme-web.build-3": api.ServiceEnabled, // only the first section counts
	} {
		if got := parseLaunchdDisabled(launchdList, label); got != want {
			t.Errorf("%s: %q, want %q", label, got, want)
		}
	}
	for _, out := range []string{"", "Could not print cache: 1: Operation not permitted\n", "\tdisabled services = {\n\t\t\"x\" => disabled\n"} {
		if got := parseLaunchdDisabled(out, "x"); got != "" {
			t.Errorf("%q: %q, want not known", out, got)
		}
	}
}

func TestParseSystemdShow(t *testing.T) {
	for out, want := range map[string]string{
		"UnitFileState=disabled\nActiveState=inactive\n":        api.ServiceDisabled,
		"ActiveState=inactive\nUnitFileState=masked\n":          api.ServiceDisabled, // any order
		"UnitFileState=masked-runtime\nActiveState=inactive\n":  api.ServiceDisabled,
		"UnitFileState=disabled\nActiveState=failed\n":          "", // went down by itself
		"UnitFileState=masked\nActiveState=failed\n":            "",
		"UnitFileState=disabled\nActiveState=active\n":          "", // its listener is being restarted
		"UnitFileState=disabled\n":                              "",
		"UnitFileState=enabled\nActiveState=failed\n":           api.ServiceEnabled,
		"UnitFileState=enabled-runtime\nActiveState=inactive\n": api.ServiceEnabled,
		"UnitFileState=static\nActiveState=inactive\n":          "",
		"UnitFileState=\nActiveState=inactive\n":                "", // no such unit
		"":                                                      "",
	} {
		if got := parseSystemdShow(out); got != want {
			t.Errorf("%q: %q, want %q", out, got, want)
		}
	}
}

func TestRunnerServiceNames(t *testing.T) {
	for plist, want := range map[string]string{
		"/home/runner/Library/LaunchAgents/actions.runner.acme-web.build-1.plist":    "user/501 actions.runner.acme-web.build-1",
		"/Library/LaunchDaemons/actions.runner.acme-web.build-1.plist":               "system actions.runner.acme-web.build-1",
		"/Library/LaunchAgents/actions.runner.acme-web.build-1.plist":                " ", // every user's: which list is not known
		"/Library/LaunchDaemons/com.example.other.plist":                             " ",
		"/home/runner/Library/LaunchAgents/../actions.runner.acme-web.build-1.plist": " ",
		"actions.runner.acme-web.build-1.plist":                                      " ",
		"":                                                                           " ",
	} {
		domain, label := launchdRunnerJob(plist, 501)
		if got := domain + " " + label; got != want {
			t.Errorf("%q: %q, want %q", plist, got, want)
		}
	}
	for name, ok := range map[string]bool{
		"actions.runner.acme-web.build-1.service": true,
		"sshd.service": false, "--root=/tmp": false, "": false,
		"actions.runner.a.service\nsshd.service": false, "actions.runner.a b.service": false,
	} {
		if got := systemdRunnerUnit(name) != ""; got != ok {
			t.Errorf("%q: %v", name, got)
		}
	}
}

func down(root string) Local { return Local{Root: root} }

func TestServiceStatesFill(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var asked []string
	reply := map[string]string{}
	fail := false
	units := map[string]string{}
	s := &ServiceStates{goos: "linux",
		units: func([]Local) map[string]string { return units },
		run: func(ctx context.Context, name string, args ...string) (string, error) {
			if d, ok := ctx.Deadline(); !ok || time.Until(d) > serviceStateBudget {
				t.Error("no time limit on the command")
			}
			asked = append(asked, name+" "+strings.Join(args, " "))
			if fail {
				return "UnitFileState=disabled\nActiveState=inactive\n", errors.New("failed")
			}
			return reply[args[len(args)-1]], nil
		},
		service: func(root string) (string, int, bool) {
			return "actions.runner.acme-web." + filepath.Base(root) + ".service", 501, filepath.Base(root) != "none"
		},
	}
	fill := func(at time.Duration, local ...Local) []string {
		t.Helper()
		asked = nil
		s.Fill(t.Context(), now.Add(at), local)
		var out []string
		for _, r := range local {
			out = append(out, r.ServiceState)
		}
		return out
	}
	same := func(got []string, want ...string) {
		t.Helper()
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("%q, want %q", got, want)
		}
	}
	reply["actions.runner.acme-web.a.service"] = "UnitFileState=disabled\nActiveState=inactive\n"
	reply["actions.runner.acme-web.b.service"] = "UnitFileState=enabled\nActiveState=inactive\n"

	// Listening and managed runners, and ones without a .service, cost nothing.
	up, managed := down("/srv/a"), down("/srv/a")
	up.Listener, managed.Managed = true, true
	same(fill(0, up, managed, down("/srv/none"), down(unknownRootPrefix+"listeners")), "", "", "", "")
	same(asked)

	same(fill(0, down("/srv/a"), down("/srv/b")), "disabled", "enabled")
	same(asked, "/usr/bin/systemctl show -p UnitFileState -p ActiveState actions.runner.acme-web.a.service", "/usr/bin/systemctl show -p UnitFileState -p ActiveState actions.runner.acme-web.b.service")

	// An answer is used for a minute, then asked again.
	reply["actions.runner.acme-web.a.service"] = "UnitFileState=enabled\nActiveState=inactive\n"
	same(fill(50*time.Second, down("/srv/a")), "disabled")
	same(asked)
	same(fill(time.Minute, down("/srv/a")), "enabled")
	if len(asked) != 1 {
		t.Fatalf("asked %q", asked)
	}
	// A failure is not known, and is not retried every tick either.
	fail = true
	same(fill(3*time.Minute, down("/srv/a")), "")
	same(fill(3*time.Minute+10*time.Second, down("/srv/a")), "")
	same(asked)

	// The unit systemd runs from the root wins over what .service says.
	fail = false
	reply["actions.runner.acme-web.real.service"] = "UnitFileState=enabled\nActiveState=inactive\n"
	reply["actions.runner.acme-web.a.service"] = "UnitFileState=disabled\nActiveState=inactive\n"
	units["aaaaaaaaaaaa"] = "actions.runner.acme-web.real.service"
	a := down("/srv/a")
	a.RootHash = "aaaaaaaaaaaa"
	same(fill(10*time.Minute, a), "enabled")
	same(asked, "/usr/bin/systemctl show -p UnitFileState -p ActiveState actions.runner.acme-web.real.service")
	none := down("/srv/none") // no .service at all
	none.RootHash = "aaaaaaaaaaaa"
	same(fill(20*time.Minute, none), "enabled")

	// Without a unit of its own, .service must not name another runner's.
	thief := down("/srv/a")
	thief.RootHash = "bbbbbbbbbbbb"
	units["aaaaaaaaaaaa"] = "actions.runner.acme-web.a.service"
	same(fill(30*time.Minute, thief), "")
	same(asked)

	// macOS: one list serves every runner of that user.
	s = &ServiceStates{goos: "darwin", run: func(_ context.Context, name string, args ...string) (string, error) {
		asked = append(asked, name+" "+strings.Join(args, " "))
		return launchdList, nil
	}, service: func(root string) (string, int, bool) {
		return "/home/runner/Library/LaunchAgents/actions.runner.acme-web." + filepath.Base(root) + ".plist", 501, true
	}}
	same(fill(0, down("/srv/build-1"), down("/srv/build-2")), "disabled", "enabled")
	same(asked, "/bin/launchctl print-disabled user/501")

	var off *ServiceStates
	off.Fill(t.Context(), now, []Local{down("/srv/a")})
}

// Windows: the start type of the SCM registration reaches the runner, only
// while it is down; a second, enabled registration of the root wins.
func TestWindowsServiceState(t *testing.T) {
	home := t.TempDir()
	root := func(name string) string { return filepath.Join(home, name) }
	services := []windowsRunnerService{
		{name: "actions.runner.acme-web.off", root: root("off"), state: api.ServiceDisabled},
		{name: "actions.runner.acme-web.down", root: root("down"), state: api.ServiceEnabled},
		{name: "actions.runner.acme-web.up", root: root("up"), pid: 10, queriedAt: 500, state: api.ServiceDisabled},
		{name: "actions.runner.acme-web.two-a", root: root("two"), state: api.ServiceDisabled},
		{name: "actions.runner.acme-web.two-b", root: root("two"), state: api.ServiceEnabled},
		{name: "actions.runner.acme-web.hidden", restricted: true},
	}
	table := []windowsProcess{
		{pid: 10, image: "RunnerService.exe", created: 100},
		{pid: 11, ppid: 10, image: "Runner.Listener.exe", created: 200},
	}
	got := map[string]string{}
	for _, r := range snapshot(home, config.Config{}, matchWindowsRunners(table, services).Processes, nil) {
		got[r.Name] = r.ServiceState
		if r.StoppedOnPurpose() != (r.Name == "off") {
			t.Errorf("%s: stopped on purpose %v", r.Name, r.StoppedOnPurpose())
		}
	}
	for name, want := range map[string]string{"off": "disabled", "down": "enabled", "up": "", "two-a": "enabled", "hidden": ""} {
		if state, ok := got[name]; !ok || state != want {
			t.Errorf("%s: %q (listed %v), want %q", name, state, ok, want)
		}
	}
}
