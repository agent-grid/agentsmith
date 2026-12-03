//go:build !windows

package upgrade

import (
	"strings"
	"testing"
)

// TestR2F3LaunchdLoadedJobMustAbandonProcessGroup: the loaded job, not only
// the plist on disk, must show "abandon process group" in launchctl print.
func TestR2F3LaunchdLoadedJobMustAbandonProcessGroup(t *testing.T) {
	if err := checkLaunchd(parseLaunchctlPrint(launchctlPrint), macUnit); err != nil {
		t.Fatal(err)
	}
	loaded := strings.Replace(launchctlPrint, "abandon process group | ", "", 1)
	if err := checkLaunchd(parseLaunchctlPrint(loaded), macUnit); err == nil || !strings.Contains(err.Error(), "process group") {
		t.Fatalf("loaded job without abandon process group accepted: %v", err)
	}
}

// TestR2F3SystemdEnvironmentFilesAndUnsetEnvironment: either can change the
// effective AGENTSMITH_HOME or HOME behind Environment=, so either is refused
// with the service install fix.
func TestR2F3SystemdEnvironmentFilesAndUnsetEnvironment(t *testing.T) {
	for _, edit := range [][2]string{
		{"EnvironmentFiles=\n", "EnvironmentFiles=/etc/agentsmith.env (ignore_errors=no)\n"},
		{"UnsetEnvironment=\n", "UnsetEnvironment=AGENTSMITH_HOME\n"},
	} {
		err := checkSystemd(parseShow(strings.Replace(goodShow, edit[0], edit[1], 1)), testUnit, nil)
		if err == nil || !strings.Contains(err.Error(), "service install agent") {
			t.Fatalf("%s accepted or no fix named: %v", edit[1], err)
		}
	}
}
