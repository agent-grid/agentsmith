//go:build !windows

package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/service"
)

// ---------------------------------------------------------------------------
// F2: protected path before any privileged copy, hash or exec.

func TestF2WritableOriginalIsNotTrusted(t *testing.T) {
	// A 0777 original is refused, not normalised into a trusted .prev.
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	os.Chmod(h.binary, 0777)
	if code := h.run(); code != ExitRefused || h.digest("agentsmith.prev") != "" || h.mgr.restarts != 0 {
		t.Fatalf("writable original accepted: %d", code)
	}
	if !strings.Contains(h.out.String(), "writable by another account") {
		t.Fatal(h.out.String())
	}
}

func TestF2WrongOwnerIsNotTrusted(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	h.env.Owner = h.uid + 1 // root expects uid 0; the file belongs to someone else
	if code := h.run(); code != ExitRefused || h.digest("agentsmith") != sum(oldBin) {
		t.Fatal(code)
	}
}

func TestF2WritablePrevIsNotARollbackCandidate(t *testing.T) {
	h := newHarness(t, newBin, "v0.4.0", newBin)
	prev := filepath.Join(filepath.Dir(h.binary), "agentsmith.prev")
	writeExec(t, prev, oldBin, 0757)
	if code := h.run("--rollback"); code != ExitRefused || h.digest("agentsmith") != sum(newBin) {
		t.Fatalf("writable .prev used: %d", code)
	}
}

func TestF2SetuidOriginalIsStripped(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	if err := os.Chmod(h.binary, 0755|os.ModeSetuid); err != nil {
		t.Skip("cannot set setuid here")
	}
	if code := h.run(); code != ExitOK {
		t.Fatal(code)
	}
	info, _ := os.Stat(filepath.Join(filepath.Dir(h.binary), "agentsmith.prev"))
	live, _ := os.Stat(h.binary)
	if info.Mode()&os.ModeSetuid != 0 || info.Mode().Perm() != 0755 || live.Mode() != 0755 {
		t.Fatalf(".prev %v live %v", info.Mode(), live.Mode())
	}
}

func TestF2Ancestry(t *testing.T) {
	me := uint32(os.Geteuid())
	trusted := trustAs(int(me))
	base := trustedTempDir(t)
	good := filepath.Join(base, "a", "b")
	os.MkdirAll(good, 0755)
	os.Chmod(filepath.Join(base, "a"), 0755)
	if _, _, err := checkAncestry(good, trusted); err != nil {
		t.Fatalf("good dir refused: %v", err)
	}
	// A group-writable ancestor.
	os.Chmod(filepath.Join(base, "a"), 0775)
	if _, _, err := checkAncestry(good, trusted); err == nil {
		t.Fatal("group-writable ancestor accepted")
	}
	os.Chmod(filepath.Join(base, "a"), 0755)
	// A sticky world-writable directory such as /tmp.
	sticky := filepath.Join(base, "tmp")
	os.Mkdir(sticky, 0755)
	os.Chmod(sticky, 0777|os.ModeSticky)
	if _, _, err := checkAncestry(sticky, trusted); err == nil {
		t.Fatal("sticky world-writable dir accepted")
	}
	// As root, a directory owned by an ordinary account fails.
	if _, _, err := checkAncestry(good, trustAs(0)); err == nil && me != 0 {
		t.Fatal("user-owned ancestry accepted for root")
	}
	// Symlinks are resolved first; the physical path is what is checked.
	link := filepath.Join(base, "link")
	os.Symlink(good, link)
	phys, _, err := checkAncestry(link, trusted)
	if err != nil || !strings.HasSuffix(phys, "/a/b") {
		t.Fatalf("symlink: %s %v", phys, err)
	}
}

func TestF2StableDirectoryIdentity(t *testing.T) {
	me := uint32(os.Geteuid())
	trusted := trustAs(int(me))
	base := trustedTempDir(t)
	dir := filepath.Join(base, "bin")
	os.Mkdir(dir, 0755)
	d, err := openProtected(dir, trusted, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	// The directory is swapped for another one at the same path.
	os.Rename(dir, filepath.Join(base, "moved"))
	os.Mkdir(dir, 0755)
	if err := d.recheck(); err == nil {
		t.Fatal("swapped directory not detected")
	}
	if err := d.rename("a", "b"); err == nil {
		t.Fatal("rename through a swapped directory")
	}
}

func TestF2SymlinkedBinaryEntryIsNotFollowed(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	other := filepath.Join(trustedTempDir(t), "agentsmith-real")
	writeExec(t, other, oldBin, 0755)
	os.Remove(h.binary)
	os.Symlink(other, h.binary)
	// The unit names the link: the entry is never opened through it, so
	// nothing is hashed, run or replaced.
	if code := h.run(); code != ExitRefused {
		t.Fatalf("symlinked binary followed: %d", code)
	}
	if fi, _ := os.Lstat(h.binary); fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("link replaced")
	}
	if data, _ := os.ReadFile(other); sum(data) != sum(oldBin) {
		t.Fatal("link target written")
	}
}

// ---------------------------------------------------------------------------
// F3: the loaded service's effective account, home and stop behaviour.

var testUnit = &service.AgentUnit{Manager: "systemd", System: true, Binary: "/usr/local/bin/agentsmith", Account: "runner", AccountUID: 1001, AccountHome: "/home/runner", Home: "/home/runner/.agentsmith"}

const goodShow = `LoadState=loaded
KillMode=process
ExecStart={ path=/usr/local/bin/agentsmith ; argv[]=/usr/local/bin/agentsmith agent run ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }
User=runner
ExecStop=
ExecStopPost=
NeedDaemonReload=no
EnvironmentFiles=
UnsetEnvironment=
Environment=HOME=/home/runner AGENTSMITH_HOME=/home/runner/.agentsmith
KillSignal=15
Restart=always
TimeoutStopUSec=1min 30s
MainPID=4242
`

func TestF3SystemdLoadedService(t *testing.T) {
	var timeout string
	if err := checkSystemd(parseShow(goodShow), testUnit, &timeout); err != nil || timeout != "1min 30s" {
		t.Fatalf("good unit refused: %v %q", err, timeout)
	}
	for name, edit := range map[string][2]string{
		"drop-in KillMode":             {"KillMode=process", "KillMode=control-group"},
		"ExecStop":                     {"ExecStop=\n", "ExecStop={ path=/bin/kill ; argv[]=/bin/kill $MAINPID }\n"},
		"ExecStopPost":                 {"ExecStopPost=\n", "ExecStopPost={ path=/bin/true ; argv[]=/bin/true }\n"},
		"pending daemon reload":        {"NeedDaemonReload=no", "NeedDaemonReload=yes"},
		"other arguments":              {"argv[]=/usr/local/bin/agentsmith agent run", "argv[]=/usr/local/bin/agentsmith agent run --x"},
		"other binary":                 {"argv[]=/usr/local/bin/agentsmith", "argv[]=/opt/agentsmith"},
		"override User, same args":     {"User=runner", "User=root"},
		"override AGENTSMITH_HOME":     {"AGENTSMITH_HOME=/home/runner/.agentsmith", "AGENTSMITH_HOME=/srv/other"},
		"override HOME":                {"HOME=/home/runner ", "HOME=/root "},
		"KillSignal SIGKILL":           {"KillSignal=15", "KillSignal=9"},
		"Restart=no":                   {"Restart=always", "Restart=no"},
		"not loaded":                   {"LoadState=loaded", "LoadState=not-found"},
		"R2: EnvironmentFile drop-in":  {"EnvironmentFiles=\n", "EnvironmentFiles=/etc/agentsmith.env (ignore_errors=no)\n"},
		"R2: UnsetEnvironment drop-in": {"UnsetEnvironment=\n", "UnsetEnvironment=AGENTSMITH_HOME\n"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := checkSystemd(parseShow(strings.Replace(goodShow, edit[0], edit[1], 1)), testUnit, nil); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestF3SystemdQuotedEnvironment(t *testing.T) {
	u := *testUnit
	u.Home = "/home/runner/agent smith"
	show := strings.Replace(goodShow, "AGENTSMITH_HOME=/home/runner/.agentsmith", `"AGENTSMITH_HOME=/home/runner/agent smith"`, 1)
	if err := checkSystemd(parseShow(show), &u, nil); err != nil {
		t.Fatal(err)
	}
}

// launchctlPrint mirrors the layout of `launchctl print` on macOS.
const launchctlPrint = "system/dev.agentsmith.agent = {\n" +
	"\tactive count = 1\n" +
	"\tpath = /Library/LaunchDaemons/dev.agentsmith.agent.plist\n" +
	"\ttype = LaunchDaemon\n" +
	"\tstate = running\n" +
	"\n" +
	"\tprogram = /usr/local/bin/agentsmith\n" +
	"\targuments = {\n" +
	"\t\t/usr/local/bin/agentsmith\n" +
	"\t\tagent\n" +
	"\t\trun\n" +
	"\t}\n" +
	"\n" +
	"\tinherited environment = {\n" +
	"\t\tAGENTSMITH_HOME => /tmp/forged\n" +
	"\t}\n" +
	"\n" +
	"\tdefault environment = {\n" +
	"\t\tPATH => /usr/bin:/bin:/usr/sbin:/sbin\n" +
	"\t}\n" +
	"\n" +
	"\tenvironment = {\n" +
	"\t\tHOME => /Users/runner\n" +
	"\t\tAGENTSMITH_HOME => /Users/runner/.agentsmith\n" +
	"\t\tXPC_SERVICE_NAME => dev.agentsmith.agent\n" +
	"\t}\n" +
	"\n" +
	"\tdomain = system\n" +
	"\tusername = runner\n" +
	"\tgroup = staff\n" +
	"\texit timeout = 20\n" +
	"\tpid = 4242\n" +
	"\tproperties = keepalive | runatload | abandon process group | inferred program\n" +
	"}\n"

var macUnit = &service.AgentUnit{Manager: "launchd", System: true, Binary: "/usr/local/bin/agentsmith", Account: "runner", AccountUID: 501, AccountHome: "/Users/runner", Home: "/Users/runner/.agentsmith"}

func TestF3LaunchdLoadedJob(t *testing.T) {
	job := parseLaunchctlPrint(launchctlPrint)
	if job.pid != 4242 || job.env["AGENTSMITH_HOME"] != "/Users/runner/.agentsmith" || job.username != "runner" {
		t.Fatalf("parse: %+v", job)
	}
	if err := checkLaunchd(job, macUnit); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string][2]string{
		"loaded job with other arguments":          {"\t\tagent\n", "\t\tserver\n"},
		"override username":                        {"username = runner", "username = root"},
		"override AGENTSMITH_HOME":                 {"AGENTSMITH_HOME => /Users/runner/.agentsmith", "AGENTSMITH_HOME => /tmp/x"},
		"override HOME":                            {"HOME => /Users/runner\n", "HOME => /var/root\n"},
		"no keepalive":                             {"keepalive | ", ""},
		"R2: loaded without abandon process group": {"abandon process group | ", ""},
		"other program":                            {"program = /usr/local/bin/agentsmith", "program = /tmp/agentsmith"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := checkLaunchd(parseLaunchctlPrint(strings.Replace(launchctlPrint, edit[0], edit[1], 1)), macUnit); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// A stop that does not finish in time is forced and reported; the confirm
// step then waits until the old pid is gone (a quiescent stop) before it
// accepts a new agent.
func TestF3ForcedStopIsReportedAndOldPIDMustBeGone(t *testing.T) {
	var calls []string
	m := &launchdManager{unit: macUnit, alive: func(int) bool { return true }, sleep: func(time.Duration) {}, stopTimeout: time.Second,
		ctl: func(_ context.Context, args ...string) ([]byte, error) {
			calls = append(calls, strings.Join(args, " "))
			return nil, nil
		}}
	forced, err := m.Restart(context.Background(), 4242)
	if err != nil || !forced {
		t.Fatalf("forced=%v err=%v", forced, err)
	}
	if !slices.Equal(calls, []string{"kill SIGTERM system/dev.agentsmith.agent", "kickstart -k system/dev.agentsmith.agent"}) {
		t.Fatal(calls)
	}
	// Graceful: the old pid exits within the timeout, no kickstart.
	calls = nil
	m.alive = func(int) bool { return false }
	if forced, _ := m.Restart(context.Background(), 4242); forced || len(calls) != 1 {
		t.Fatal(calls)
	}

	// The upgrader does not confirm while the old main pid is still alive.
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	h.env.Alive = func(pid int) bool { return pid == 500 } // never exits
	h.mgr.failN = 0
	if code := h.run(); code == ExitOK {
		t.Fatal("confirmed while the old agent pid is still alive")
	}
}

// ---------------------------------------------------------------------------
// F4: durable swap phases; recovery after a crash at every step.

func TestF4CrashAtEveryStep(t *testing.T) {
	type layout struct{ live, prev []byte }
	prevBin := fakeBinary("v0.2.0", false, false)
	cases := []struct {
		op    string
		setup func(h *harness)
		args  []string
		want  layout
	}{
		{op: "replace", setup: func(h *harness) {
			writeExec(t, filepath.Join(filepath.Dir(h.binary), "agentsmith.prev"), prevBin, 0755)
		}, want: layout{newBin, oldBin}},
		{op: "rollback", args: []string{"--rollback"}, setup: func(h *harness) {
			writeExec(t, filepath.Join(filepath.Dir(h.binary), "agentsmith.prev"), prevBin, 0755)
		}, want: layout{prevBin, oldBin}},
	}
	for _, tc := range cases {
		// Learn the steps of a clean run first.
		h := newHarness(t, oldBin, "v0.4.0", newBin)
		tc.setup(h)
		if code := h.run(tc.args...); code != ExitOK {
			t.Fatalf("%s clean run: %d", tc.op, code)
		}
		steps := slices.Clone(h.steps)
		if len(steps) < 3 {
			t.Fatalf("%s: steps %v", tc.op, steps)
		}
		for i, step := range steps {
			t.Run(tc.op+"/"+step, func(t *testing.T) {
				h := newHarness(t, oldBin, "v0.4.0", newBin)
				tc.setup(h)
				n := 0
				h.env.Hook = func(s string) error {
					if n == i {
						n++
						return errors.New("injected crash after " + s)
					}
					n++
					return nil
				}
				h.run(tc.args...)
				// The path names a complete binary even right after the crash.
				live := h.digest("agentsmith")
				if live != sum(oldBin) && live != sum(newBin) && live != sum(prevBin) {
					t.Fatal("live path does not name a complete binary")
				}
				// Recovery: the next run of any kind finishes the swap first.
				h.env.Hook = nil
				d, err := openProtected(filepath.Dir(h.binary), h.env.Trust, nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := d.recoverSwap("agentsmith"); err != nil {
					t.Fatal(err)
				}
				d.Close()
				if h.digest("agentsmith") != sum(tc.want.live) || h.digest("agentsmith.prev") != sum(tc.want.prev) {
					t.Fatalf("after recovery: live %s prev %s", h.digest("agentsmith")[:8], h.digest("agentsmith.prev")[:8])
				}
				if l := h.leftovers(); len(l) != 0 {
					t.Fatalf("leftovers %v", l)
				}
				// And the next operation works.
				if code := h.run("--rollback"); code != ExitOK || h.digest("agentsmith") != sum(tc.want.prev) {
					t.Fatalf("rollback after recovery: %d", code)
				}
			})
		}
	}
}

func TestF4CrashDuringRestore(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	h.mgr.failN = 99
	crashed := false
	replaceDone := false
	h.env.Hook = func(s string) error {
		if s == "live-published" && !replaceDone {
			replaceDone = true
			return nil
		}
		if replaceDone && s == "journaled" && !crashed {
			crashed = true // restore journaled, nothing moved yet
			return errors.New("crash")
		}
		return nil
	}
	h.run()
	if !crashed || h.digest("agentsmith") != sum(newBin) {
		t.Fatalf("setup: crashed=%v", crashed)
	}
	h.env.Hook = nil
	d, err := openProtected(filepath.Dir(h.binary), h.env.Trust, nil)
	if err != nil {
		t.Fatal(err)
	}
	op, err := d.recoverSwap("agentsmith")
	d.Close()
	if err != nil || op != opRestore {
		t.Fatalf("%q %v", op, err)
	}
	if h.digest("agentsmith") != sum(oldBin) || h.digest("agentsmith.prev") != "" || len(h.leftovers()) != 0 {
		t.Fatal("restore not finished")
	}
}

// The only copy of a binary in a temp entry is never deleted (the review's
// interrupted rollback: .prev consumed, the old live binary only in the temp).
// TestR2F4RetriedRollbackCompletesWithoutSecondSwap: an interruption between
// publishing the rollback target at the live path and publishing the new
// .prev leaves the only copy of the old live binary in a temp entry. A retried
// `upgrade --rollback` finishes that rollback, restarts and confirms it, and
// never swaps again.
func TestR2F4RetriedRollbackCompletesWithoutSecondSwap(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	prevBin := fakeBinary("v0.2.0", false, false)
	writeExec(t, filepath.Join(filepath.Dir(h.binary), "agentsmith.prev"), prevBin, 0755)
	h.env.Hook = func(s string) error {
		if s == "live-published" {
			return errors.New("crash")
		}
		return nil
	}
	h.run("--rollback")
	if h.digest("agentsmith.prev") != "" || len(h.leftovers()) != 2 { // temp + journal
		t.Fatalf("setup: prev %q leftovers %v", h.digest("agentsmith.prev"), h.leftovers())
	}
	h.env.Hook = nil
	if h.mgr.restarts != 0 {
		t.Fatal("restarted after the crash")
	}
	// The retry finishes the interrupted rollback and is that rollback.
	if code := h.run("--rollback"); code != ExitOK {
		t.Fatal(code)
	}
	if h.digest("agentsmith") != sum(prevBin) || h.digest("agentsmith.prev") != sum(oldBin) {
		t.Fatal("the retry swapped again, or the only copy was lost")
	}
	if h.mgr.restarts != 1 || len(h.leftovers()) != 0 {
		t.Fatalf("restarts %d leftovers %v", h.mgr.restarts, h.leftovers())
	}
}

// ---------------------------------------------------------------------------
// F5: the drain guard at every agent start under the upgrader.

const drainingConfig = `{"server_url":"%s","machine_id":"m_1","agent_token":"asa_TESTTOKEN","managed":[],"observe":[],"drain":{"desired":"drain","rev":1}}`

func draining(h *harness, extra string) {
	cfg := strings.Replace(drainingConfig, "%s", h.srv.URL, 1)
	if extra != "" {
		cfg = strings.Replace(cfg, `"rev":1`, `"rev":1,`+extra, 1)
	}
	h.writeConfig(cfg)
}

func TestF5RestartOnlySharedBinaryRolledBack(t *testing.T) {
	// A co-located server rolled back on disk: the shared file is already the
	// manifest's build, so this is restart only, and that build lacks drain.
	h := newHarness(t, newBin, "v0.4.0", newBin)
	draining(h, "")
	if code := h.run(); code != ExitRefused || h.mgr.restarts != 0 {
		t.Fatalf("restart-only started a pre-drain binary: %d", code)
	}
	if code := h.run("--force"); code != ExitOK || h.mgr.restarts != 1 {
		t.Fatalf("--force: %d", code)
	}
}

func TestF5RestartOnlyAfterPackageManager(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	draining(h, "")
	// The package manager replaced the file with the manifest's build.
	writeExec(t, h.binary, newBin, 0755)
	if code := h.run(); code != ExitRefused || h.mgr.restarts != 0 {
		t.Fatal(code)
	}
}

func TestF5ReplaceWithPreDrainStagedBinary(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	draining(h, "")
	if code := h.run(); code != ExitRefused || h.digest("agentsmith") != sum(oldBin) || h.digest("agentsmith.prev") != "" || len(h.leftovers()) != 0 {
		t.Fatalf("refusal changed bytes: %d %v", code, h.leftovers())
	}
}

func TestF5OverrideAndDrainCapableBinaryProceed(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	draining(h, `"override":true`)
	if code := h.run(); code != ExitOK {
		t.Fatalf("override: %d", code)
	}
	drainBin := fakeBinary("v0.4.0", true, true)
	h = newHarness(t, oldBin, "v0.4.0", drainBin)
	draining(h, "")
	if code := h.run(); code != ExitOK {
		t.Fatalf("drain-capable: %d", code)
	}
}

func TestF5RollbackAndDowngradeOnDrainingMachine(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", fakeBinary("v0.4.0", true, true))
	if code := h.run(); code != ExitOK {
		t.Fatal(code)
	}
	draining(h, "")
	if code := h.run("--rollback"); code != ExitRefused {
		t.Fatalf("rollback to a pre-drain binary: %d", code)
	}
	if code := h.run("--rollback", "--force"); code != ExitOK {
		t.Fatalf("--rollback --force: %d", code)
	}
	h2 := newHarness(t, fakeBinary("v0.5.0", true, true), "v0.4.0", fakeBinary("v0.4.0", true, true))
	draining(h2, "")
	if code := h2.run("--allow-downgrade"); code != ExitRefused {
		t.Fatalf("--allow-downgrade while draining: %d", code)
	}
}

func TestF5FailedUpgradeOnDrainingMachineIsNotRestored(t *testing.T) {
	drainBin := fakeBinary("v0.4.0", true, true)
	h := newHarness(t, oldBin, "v0.4.0", drainBin)
	draining(h, "")
	h.mgr.failN = 1
	if code := h.run(); code != ExitUnconfirmed || h.digest("agentsmith") != sum(drainBin) || h.mgr.restarts != 1 {
		t.Fatalf("restored a pre-drain binary: %d", code)
	}
	if !strings.Contains(h.out.String(), "draining") {
		t.Fatal(h.out.String())
	}
}

func TestF5UnreadableDrainFailsClosed(t *testing.T) {
	h := newHarness(t, newBin, "v0.4.0", newBin)
	h.writeConfig(`{"server_url":"` + h.srv.URL + `","drain":"garbage"}`)
	if code := h.run(); code != ExitRefused || h.mgr.restarts != 0 {
		t.Fatal(code)
	}
}

// TestF4JournalMatchingNothingStops: a journal whose target digest is on no
// entry in the directory cannot be settled. The run stops with exit 4 before
// any decision and leaves every file, the journal included, in place.
func TestF4JournalMatchingNothingStops(t *testing.T) {
	h := newHarness(t, oldBin, "v0.4.0", newBin)
	unknown := strings.Repeat("ab", 32)
	data, err := json.Marshal(journal{Op: opReplace, Phase: "linked", Live: sum(oldBin), Target: unknown, WantPrev: sum(oldBin), Temps: []string{tempPrefix + "gone"}})
	if err != nil {
		t.Fatal(err)
	}
	jpath := filepath.Join(filepath.Dir(h.binary), journalName)
	if err := os.WriteFile(jpath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := h.run(); code != ExitUnconfirmed {
		t.Fatalf("exit %d: %s", code, h.out.String())
	}
	if h.digest("agentsmith") != sum(oldBin) || h.mgr.restarts != 0 {
		t.Fatal("a journal that matches nothing changed the binary or restarted the agent")
	}
	if got, err := os.ReadFile(jpath); err != nil || string(got) != string(data) {
		t.Fatalf("journal not left in place: %v", err)
	}
}

// TestR2F5DrainStoredWhileAwaitingConfirmation: the drain decision is read
// again before every swap and start. A drain stored while the new binary
// awaits confirmation stops the automatic restore of a drain-unaware .prev:
// exit 4, the new build stays, and the legacy build is never restarted.
func TestR2F5DrainStoredWhileAwaitingConfirmation(t *testing.T) {
	drainBin := fakeBinary("v0.4.0", true, true)
	h := newHarness(t, oldBin, "v0.4.0", drainBin)
	h.mgr.failN = 99 // the new agent never confirms
	h.mgr.onRestart = func(n int) {
		if n == 1 {
			draining(h, "")
		}
	}
	if code := h.run(); code != ExitUnconfirmed {
		t.Fatalf("exit %d", code)
	}
	if h.digest("agentsmith") != sum(drainBin) || h.digest("agentsmith.prev") != sum(oldBin) {
		t.Fatal("the drain-unaware build was restored")
	}
	if h.mgr.restarts != 1 {
		t.Fatalf("restarts = %d; the legacy build must not be started", h.mgr.restarts)
	}
	if !strings.Contains(h.out.String(), "draining") {
		t.Fatal(h.out.String())
	}
}

// TestR2F5DrainStoredDuringTheRunIsSeenBeforeRestart: agent.json said serve
// when the run started; a drain stored after that (here while the upgrader
// asks the service manager for the main pid) stops the restart of a
// restart-only run. Nothing is cached from the start of the run.
func TestR2F5DrainStoredDuringTheRunIsSeenBeforeRestart(t *testing.T) {
	h := newHarness(t, newBin, "v0.4.0", newBin)
	h.writeConfig(strings.Replace(strings.Replace(drainingConfig, "%s", h.srv.URL, 1), `"desired":"drain"`, `"desired":"serve"`, 1))
	h.mgr.onMainPID = func() { draining(h, "") }
	if code := h.run(); code == ExitOK || h.mgr.restarts != 0 {
		t.Fatalf("restarted a drain-unaware binary: exit %d restarts %d", code, h.mgr.restarts)
	}
}
