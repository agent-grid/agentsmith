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

func TestParseSystemdEnabled(t *testing.T) {
	for out, want := range map[string]string{
		"disabled\n": api.ServiceDisabled, "masked\n": api.ServiceDisabled, "masked-runtime\n": api.ServiceDisabled,
		"enabled\n": api.ServiceEnabled, "enabled-runtime\n": api.ServiceEnabled,
		"static\n": "", "linked\n": "", "not-found\n": "", "": "",
	} {
		if got := parseSystemdEnabled(out); got != want {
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
	s := &ServiceStates{goos: "linux",
		run: func(ctx context.Context, name string, args ...string) (string, error) {
			if d, ok := ctx.Deadline(); !ok || time.Until(d) > serviceStateBudget {
				t.Error("no time limit on the command")
			}
			asked = append(asked, name+" "+strings.Join(args, " "))
			if fail {
				return "disabled\n", errors.New("failed")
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
	reply["actions.runner.acme-web.a.service"] = "disabled\n"
	reply["actions.runner.acme-web.b.service"] = "enabled\n"

	// Listening and managed runners, and ones without a .service, cost nothing.
	up, managed := down("/srv/a"), down("/srv/a")
	up.Listener, managed.Managed = true, true
	same(fill(0, up, managed, down("/srv/none"), down(unknownRootPrefix+"listeners")), "", "", "", "")
	same(asked)

	same(fill(0, down("/srv/a"), down("/srv/b")), "disabled", "enabled")
	same(asked, "/usr/bin/systemctl is-enabled actions.runner.acme-web.a.service", "/usr/bin/systemctl is-enabled actions.runner.acme-web.b.service")

	// An answer is used for a minute, then asked again.
	reply["actions.runner.acme-web.a.service"] = "enabled\n"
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

	// macOS: one list serves every runner of that user.
	s = &ServiceStates{goos: "darwin", run: func(_ context.Context, name string, args ...string) (string, error) {
		asked = append(asked, name+" "+strings.Join(args, " "))
		return launchdList, nil
	}, service: func(root string) (string, int, bool) {
		return "/home/runner/Library/LaunchAgents/actions.runner.acme-web." + filepath.Base(root) + ".plist", 501, true
	}}
	same(fill(0, down("/srv/build-1"), down("/srv/build-2")), "disabled", "enabled")
	same(asked, "/bin/launchctl print-disabled user/501")

	var none *ServiceStates
	none.Fill(t.Context(), now, []Local{down("/srv/a")})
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
