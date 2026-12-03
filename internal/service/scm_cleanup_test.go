package service

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

func TestSCMUninstallFinishesEverythingButBusyProfileAndRetries(t *testing.T) {
	busy := errors.New("profile hive is loaded")
	var calls []string
	var attempts, waits int
	loaded := true
	step := func(name string) func() error {
		return func() error {
			calls = append(calls, name)
			return nil
		}
	}
	cleanup := scmCleanup{
		removeRights: step("rights"), removeAccount: step("account"),
		removeHome: step("home"), removeBinary: step("binary"), finish: step("record"),
		removeProfile: func() error {
			calls = append(calls, "profile")
			attempts++
			if loaded {
				return busy
			}
			return nil
		},
		profileBusy: func(err error) bool { return errors.Is(err, busy) },
		wait:        func() { waits++ },
	}

	err := cleanup.run()
	if cliutil.Code(err) != scmProfileBusyExit || attempts != 6 || waits != 5 {
		t.Fatalf("busy cleanup: %v, %d attempts, %d waits", err, attempts, waits)
	}
	for _, want := range []string{"service account profile", "installation record", "Reboot", "agentsmith service uninstall agent"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q is missing %q", err, want)
		}
	}
	if want := []string{"rights", "account", "profile", "profile", "profile", "profile", "profile", "profile", "home", "binary"}; !slices.Equal(calls, want) {
		t.Fatalf("first run = %v, want %v", calls, want)
	}

	loaded = false
	calls = nil
	if err := cleanup.run(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"rights", "account", "profile", "home", "binary", "record"}; !slices.Equal(calls, want) {
		t.Fatalf("retry = %v, want %v", calls, want)
	}
}
