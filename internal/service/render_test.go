//go:build !windows

package service

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestServiceDefinitions(t *testing.T) {
	const binary = "/opt/Agent Smith & Tools/agentsmith"
	const home = "/home/runner/.agentsmith"
	for _, tc := range []struct {
		golden string
		unit   unit
		render func(unit) []byte
	}{
		{"agent-daemon.plist", unit{role: "agent", binary: binary, account: "runner", home: home, accountHome: "/home/runner", system: true}, renderPlist},
		{"server-launchagent.plist", unit{role: "server", binary: binary, account: "runner", home: home, accountHome: "/home/runner", dataDir: "/home/runner/data <project>"}, renderPlist},
		{"keeper-daemon.plist", unit{role: "keeper", binary: binary, account: "keeper", home: "/home/keeper/.agentsmith", accountHome: "/home/keeper", system: true}, renderPlist},
		{"keeper-system.service", unit{role: "keeper", binary: binary, account: "keeper", home: "/home/keeper/.agentsmith", accountHome: "/home/keeper", system: true}, renderSystemd},
		{"watch-daemon.plist", unit{role: "watch", binary: binary, account: "watch", home: "/home/watch/.agentsmith", accountHome: "/home/watch", system: true}, renderPlist},
		{"watch-system.service", unit{role: "watch", binary: binary, account: "watch", home: "/home/watch/.agentsmith", accountHome: "/home/watch", system: true}, renderSystemd},
		{"agent-user.service", unit{role: "agent", binary: binary, account: "runner", home: home, accountHome: "/home/runner"}, renderSystemd},
		{"server-system.service", unit{role: "server", binary: binary, account: "runner", home: home, accountHome: "/home/runner", dataDir: "/home/runner/data % $project", system: true}, renderSystemd},
	} {
		t.Run(tc.golden, func(t *testing.T) {
			want, err := os.ReadFile(filepath.Join("testdata", tc.golden))
			if err != nil {
				t.Fatal(err)
			}
			got := tc.render(tc.unit)
			if !bytes.Equal(got, want) {
				t.Fatalf("service definition differs from golden:\n%s", got)
			}
		})
	}
}
