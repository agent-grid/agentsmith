package service

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

func TestSCMUninstallFinishesEverythingButBusyProfileAndRetries(t *testing.T) {
	busy := errors.New("profile hive is loaded")
	var calls []string
	var waits []time.Duration
	now := time.Unix(0, 0)
	start := now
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
			if loaded {
				return busy
			}
			return nil
		},
		profileBusy: func(err error) bool { return errors.Is(err, busy) },
		now:         func() time.Time { return now },
		wait: func(delay time.Duration) {
			waits = append(waits, delay)
			now = now.Add(delay)
		},
	}

	err := cleanup.run()
	if cliutil.Code(err) != scmProfileBusyExit || now.Sub(start) != 2*time.Minute {
		t.Fatalf("busy cleanup: %v after %v", err, now.Sub(start))
	}
	wantWaits := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
	for range 10 {
		wantWaits = append(wantWaits, 10*time.Second)
	}
	wantWaits = append(wantWaits, 4500*time.Millisecond)
	if !slices.Equal(waits, wantWaits) {
		t.Fatalf("retry delays = %v, want %v", waits, wantWaits)
	}
	for _, want := range []string{"service account profile", "installation record", "Reboot", "agentsmith service uninstall agent"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q is missing %q", err, want)
		}
	}
	want := append([]string{"rights", "account"}, slices.Repeat([]string{"profile"}, len(wantWaits)+1)...)
	want = append(want, "home", "binary")
	if !slices.Equal(calls, want) {
		t.Fatalf("first run = %v, want %v", calls, want)
	}

	loaded = false
	calls = nil
	waits = nil
	if err := cleanup.run(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"rights", "account", "profile", "home", "binary", "record"}; !slices.Equal(calls, want) {
		t.Fatalf("retry = %v, want %v", calls, want)
	}
	if len(waits) != 0 {
		t.Fatalf("rerun with an unloaded profile waited %v", waits)
	}
}

func TestSCMProfileRetryStopsWhenProfileUnloads(t *testing.T) {
	busy := errors.New("profile hive is loaded")
	var attempts int
	var waits []time.Duration
	now := time.Unix(0, 0)
	cleanup := scmCleanup{
		removeProfile: func() error {
			attempts++
			if attempts <= 3 {
				return busy
			}
			return nil
		},
		profileBusy: func(err error) bool { return errors.Is(err, busy) },
		now:         func() time.Time { return now },
		wait: func(delay time.Duration) {
			waits = append(waits, delay)
			now = now.Add(delay)
		},
	}
	if err := cleanup.retryProfileRemoval(); err != nil {
		t.Fatal(err)
	}
	if want := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}; attempts != 4 || !slices.Equal(waits, want) {
		t.Fatalf("got %d attempts and waits %v, want 4 attempts and %v", attempts, waits, want)
	}
}

// A leftover that is not a busy profile (a foreign entry, a reparse point,
// an ACL that fails the checks) is listed, keeps the record, and exits 1
// without waiting or asking for a reboot.
func TestSCMUninstallOtherLeftoverKeepsRecordAndExits1(t *testing.T) {
	var calls []string
	step := func(name string, err error) func() error {
		return func() error {
			calls = append(calls, name)
			return err
		}
	}
	cleanup := scmCleanup{
		removeRights: step("rights", nil), removeAccount: step("account", nil), removeProfile: step("profile", nil),
		removeHome:   step("home", errors.New(`unowned entry "notes.txt"`)),
		removeBinary: step("binary", nil), finish: step("record", nil),
		profileBusy: func(error) bool { return false },
		now:         func() time.Time { return time.Unix(0, 0) },
		wait:        func(time.Duration) { t.Fatal("waited without a busy profile") },
	}
	err := cleanup.run()
	if cliutil.Code(err) != cliutil.Failure || strings.Contains(err.Error(), "Reboot") {
		t.Fatalf("other leftover: %v (code %d)", err, cliutil.Code(err))
	}
	for _, want := range []string{"agent home", "notes.txt", "installation record", "agentsmith service uninstall agent"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q is missing %q", err, want)
		}
	}
	if want := []string{"rights", "account", "profile", "home", "binary"}; !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v (the record stays)", calls, want)
	}
}
