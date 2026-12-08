//go:build !windows

package service

import (
	"errors"
	"strings"
	"testing"
)

func TestProbe(t *testing.T) {
	cases := []struct {
		name    string
		goos    string
		files   []string
		out     string
		err     error
		want    Probe
		command string
	}{
		{
			name: "launchd system daemon running", goos: "darwin",
			files:   []string{"/Library/LaunchDaemons/dev.agentsmith.agent.plist"},
			out:     "system/dev.agentsmith.agent = {\n\tstate = running\n}",
			want:    Probe{Manager: "launchd", Name: "dev.agentsmith.agent", Installed: true, System: true, Path: "/Library/LaunchDaemons/dev.agentsmith.agent.plist", Running: true},
			command: "/bin/launchctl print system/dev.agentsmith.agent",
		},
		{
			name: "launchd user agent not loaded", goos: "darwin",
			files: []string{"/home/runner/Library/LaunchAgents/dev.agentsmith.agent.plist"},
			out:   "Could not find service \"dev.agentsmith.agent\" in domain for user gui: 501", err: errors.New("exit 113"),
			want:    Probe{Manager: "launchd", Name: "dev.agentsmith.agent", Installed: true, Path: "/home/runner/Library/LaunchAgents/dev.agentsmith.agent.plist", Detail: "the plist exists but launchd has not loaded it"},
			command: "/bin/launchctl print gui/501/dev.agentsmith.agent",
		},
		{
			name: "systemd user unit active", goos: "linux",
			files:   []string{"/home/runner/.config/systemd/user/agentsmith-agent.service"},
			out:     "active\n",
			want:    Probe{Manager: "systemd", Name: "agentsmith-agent.service", Installed: true, Path: "/home/runner/.config/systemd/user/agentsmith-agent.service", Running: true},
			command: "/usr/bin/systemctl --user is-active agentsmith-agent.service",
		},
		{
			name: "systemd system unit failed", goos: "linux",
			files: []string{"/etc/systemd/system/agentsmith-agent.service"},
			out:   "failed\n", err: errors.New("exit 3"),
			want:    Probe{Manager: "systemd", Name: "agentsmith-agent.service", Installed: true, System: true, Path: "/etc/systemd/system/agentsmith-agent.service", Detail: "systemctl reports failed"},
			command: "/usr/bin/systemctl is-active agentsmith-agent.service",
		},
		{
			name: "nothing installed", goos: "linux",
			want: Probe{Manager: "systemd", Name: "agentsmith-agent.service"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			env := probeEnv{
				goos: tc.goos, uid: 501, home: "/home/runner", configDir: "/home/runner/.config",
				exists: func(p string) bool {
					for _, f := range tc.files {
						if f == p {
							return true
						}
					}
					return false
				},
				run: func(name string, args ...string) ([]byte, error) {
					calls = append(calls, name+" "+strings.Join(args, " "))
					return []byte(tc.out), tc.err
				},
			}
			got := probe(env, "agent")
			if got != tc.want {
				t.Fatalf("probe = %+v\nwant  %+v", got, tc.want)
			}
			if tc.command == "" && len(calls) != 0 || tc.command != "" && (len(calls) != 1 || calls[0] != tc.command) {
				t.Fatalf("commands = %q, want only %q", calls, tc.command)
			}
			for _, c := range calls {
				for _, verb := range []string{"bootstrap", "bootout", "kickstart", "restart", "start", "stop", "enable", "disable"} {
					if strings.Contains(c, " "+verb) {
						t.Fatalf("probe ran a state-changing command: %s", c)
					}
				}
			}
		})
	}
}
