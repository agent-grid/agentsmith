package upgrade

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/service"
)

var (
	buildA = winBuild("v1.0.0", true, false)
	buildB = winBuild("v0.9.0", true, false)
	buildN = winBuild("v1.1.0", true, false)
)

// The whole replace: stage under a protected DACL, verify, release the DACL,
// rename the running binary to .prev.exe, rename the staged file in, then
// stop and start the agent service through SCM and confirm.
func TestWinUpgradeReplaceSequence(t *testing.T) {
	h := newWinHarness(t, buildA)
	h.enroll(false)
	h.serve("v1.1.0", buildN)
	oldPID := h.scm.pid
	if code := h.run(h.server()); code != ExitOK {
		t.Fatalf("exit %d: %s%s", code, h.out.String(), h.err.String())
	}
	h.assertLayout(buildN, buildA)
	want := []string{
		"create <temp>",  // the download, protected DACL
		"release <temp>", // the binary's DACL, after the digest and version check
		"rename agentsmith.exe agentsmith.prev.exe", // the running image is renamed, never replaced
		"rename <temp> agentsmith.exe",
	}
	var got []string
	for _, l := range h.dir.log {
		if l != "create <journal-temp>" {
			got = append(got, l)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("directory steps:\n got %q\nwant %q", got, want)
	}
	if !slices.Equal(h.scm.ops, []string{"stop", "start"}) {
		t.Fatalf("SCM ops = %q, want stop, start", h.scm.ops)
	}
	if h.scm.state != winRunning || h.scm.pid == oldPID || h.scm.alive[oldPID] {
		t.Fatalf("service %v pid %d (old %d)", h.scm.state, h.scm.pid, oldPID)
	}
	if h.dir.data(journalName) != nil || len(h.dir.names()) != 2 {
		t.Fatalf("leftovers: %q", h.dir.names())
	}
	if !strings.Contains(h.out.String(), "restarted as pid") {
		t.Fatalf("output: %s", h.out.String())
	}
	h.assertRunnerUntouched()
	if h.opened != 1 {
		t.Fatalf("OpenService called %d times", h.opened)
	}
}

// An old .prev.exe is held first and dropped; a process still running it
// keeps it on disk until a later run removes it.
func TestWinUpgradeDropsOldPrev(t *testing.T) {
	h := newWinHarness(t, buildA)
	h.enroll(false)
	h.dir.put(winPrev, buildB).running = true // e.g. a co-located process
	h.serve("v1.1.0", buildN)
	if code := h.run(h.server()); code != ExitOK {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	h.assertLayout(buildN, buildA)
	left, _ := h.dir.List(tempPrefix)
	if len(left) != 1 || h.dir.data(left[0]) == nil || sum(h.dir.data(left[0])) != sum(buildB) {
		t.Fatalf("the in-use old prev should be left as a temp entry: %q", h.dir.names())
	}
	h.dir.files[left[0]].running = false
	h.serve("v1.1.0", buildN)
	if code := h.run(h.server()); code != ExitOK {
		t.Fatalf("second run exit %d: %s", code, h.err.String())
	}
	if left, _ := h.dir.List(tempPrefix); len(left) != 0 {
		t.Fatalf("leftover not swept: %q", left)
	}
}

func TestWinUpgradeRefusesWithoutElevation(t *testing.T) {
	h := newWinHarness(t, buildA)
	h.enroll(false)
	h.serve("v1.1.0", buildN)
	h.elevated = false
	for _, args := range [][]string{{h.server()}, {"--rollback"}} {
		code := h.run(args...)
		if code != ExitUsage {
			t.Fatalf("%v: exit %d, want %d", args, code, ExitUsage)
		}
		if !strings.Contains(h.err.String(), "Run as administrator") || !strings.Contains(h.err.String(), `$env:ProgramFiles\agentsmith\agentsmith.exe`) {
			t.Fatalf("no fix in: %s", h.err.String())
		}
	}
	if h.opened != 0 || h.dir.locked || len(h.dir.log) != 0 || len(h.scm.ops) != 0 {
		t.Fatalf("a refused run touched something: opened %d, log %q, ops %q", h.opened, h.dir.log, h.scm.ops)
	}
	h.assertLayout(buildA, nil)
}

func TestWinUpgradeDigestMismatch(t *testing.T) {
	h := newWinHarness(t, buildA)
	h.enroll(false)
	h.serve("v1.1.0", buildN)
	h.body = winBuild("v1.1.9", true, false) // same size, other bytes than the manifest's
	code := h.run(h.server())
	if code != ExitRefused || !strings.Contains(h.err.String(), "does not match the manifest's SHA-256") {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	h.assertLayout(buildA, nil)
	if len(h.dir.names()) != 1 || len(h.scm.ops) != 0 {
		t.Fatalf("left %q, SCM ops %q", h.dir.names(), h.scm.ops)
	}
}

func TestWinUpgradeSHA256Pin(t *testing.T) {
	h := newWinHarness(t, buildA)
	h.enroll(false)
	h.serve("v1.1.0", buildN)
	code := h.run(h.server(), "--sha256="+sum(buildB))
	if code != ExitRefused || !strings.Contains(h.err.String(), "--sha256") {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	h.assertLayout(buildA, nil)
	if code := h.run(h.server(), "--sha256="+strings.ToUpper(sum(buildN))); code != ExitOK {
		t.Fatalf("matching pin: exit %d: %s", code, h.err.String())
	}
}

func TestWinUpgradeServerRules(t *testing.T) {
	h := newWinHarness(t, buildA)
	h.enroll(false)
	h.serve("v1.1.0", buildN)
	// Elevated, like root: agent.json gives no address.
	if code := h.run(); code != ExitUsage || !strings.Contains(h.err.String(), "--server URL is required") {
		t.Fatalf("no --server: exit %d: %s", code, h.err.String())
	}
	// Plain HTTP to a non-loopback host needs --allow-http.
	if code := h.run("--server=http://build-1.example.com"); code != ExitRefused || !strings.Contains(h.err.String(), "--allow-http") {
		t.Fatalf("plain http: exit %d: %s", code, h.err.String())
	}
	// --allow-http needs --server.
	if code := h.run("--allow-http"); code != ExitUsage {
		t.Fatalf("--allow-http alone: exit %d", code)
	}
	// Upgrade follows the enrolled server.
	if code := h.run("--server=https://other.example.com"); code != ExitRefused || !strings.Contains(h.err.String(), "enrolled") {
		t.Fatalf("other server: exit %d: %s", code, h.err.String())
	}
	h.assertLayout(buildA, nil)
}

func TestWinUpgradeDowngrade(t *testing.T) {
	h := newWinHarness(t, buildA)
	h.enroll(false)
	h.serve("v0.9.0", buildB)
	if code := h.run(h.server()); code != ExitRefused || !strings.Contains(h.err.String(), "--allow-downgrade") {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	h.assertLayout(buildA, nil)
	if code := h.run(h.server(), "--allow-downgrade"); code != ExitOK {
		t.Fatalf("--allow-downgrade: exit %d: %s", code, h.err.String())
	}
	h.assertLayout(buildB, buildA)
}

func TestWinUpgradeCheckChangesNothing(t *testing.T) {
	h := newWinHarness(t, buildA)
	h.enroll(false)
	h.serve("v1.1.0", buildN)
	if code := h.run(h.server(), "--check"); code != ExitOK || !strings.Contains(h.out.String(), "would replace") {
		t.Fatalf("exit %d: %s%s", code, h.out.String(), h.err.String())
	}
	h.assertLayout(buildA, nil)
	if len(h.scm.ops) != 0 || len(h.dir.log) != 0 {
		t.Fatalf("--check changed something: %q %q", h.dir.log, h.scm.ops)
	}
}

// The new build never reaches running: the previous binary is restored and
// restarted, exit 3, and the failed build stays as .prev.exe.
func TestWinUpgradeRestoresOnFailedStart(t *testing.T) {
	h := newWinHarness(t, buildA)
	h.enroll(false)
	broken := winBuild("v1.1.0", true, true)
	h.serve("v1.1.0", broken)
	code := h.run(h.server())
	if code != ExitRestored || !strings.Contains(h.err.String(), "OLD version v1.0.0") {
		t.Fatalf("exit %d: %s%s", code, h.out.String(), h.err.String())
	}
	h.assertLayout(buildA, broken)
	// The failed build never ran, so the restore needs no second stop.
	if !slices.Equal(h.scm.ops, []string{"stop", "start", "start"}) {
		t.Fatalf("SCM ops = %q", h.scm.ops)
	}
	if h.scm.state != winRunning {
		t.Fatalf("the old agent is not running: %v", h.scm.state)
	}
	h.assertRunnerUntouched()
}

func TestWinRollback(t *testing.T) {
	h := newWinHarness(t, buildN)
	h.enroll(false)
	h.dir.put(winPrev, buildA)
	if code := h.run("--rollback"); code != ExitOK {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	h.assertLayout(buildA, buildN)
	if !slices.Equal(h.scm.ops, []string{"stop", "start"}) {
		t.Fatalf("SCM ops = %q", h.scm.ops)
	}
	// prev held, live to prev, held to live: no name is ever replaced.
	var renames []string
	for _, l := range h.dir.log {
		if strings.HasPrefix(l, "rename ") {
			renames = append(renames, l)
		}
	}
	want := []string{"rename agentsmith.prev.exe <temp>", "rename agentsmith.exe agentsmith.prev.exe", "rename <temp> agentsmith.exe"}
	if !slices.Equal(renames, want) {
		t.Fatalf("renames %q, want %q", renames, want)
	}
	// And back.
	if code := h.run("--rollback"); code != ExitOK {
		t.Fatalf("second rollback exit %d: %s", code, h.err.String())
	}
	h.assertLayout(buildN, buildA)
	h.assertRunnerUntouched()
}

func TestWinRollbackRefusals(t *testing.T) {
	h := newWinHarness(t, buildN)
	if code := h.run("--rollback"); code != ExitRefused || !strings.Contains(h.err.String(), "no "+fakeDir) {
		t.Fatalf("no prev: exit %d: %s", code, h.err.String())
	}
	h.dir.put(winPrev, buildA).untrusted = true
	if code := h.run("--rollback"); code != ExitRefused || !strings.Contains(h.err.String(), "not trusted") {
		t.Fatalf("untrusted prev: exit %d: %s", code, h.err.String())
	}
	h.assertLayout(buildN, buildA)
	if len(h.scm.ops) != 0 {
		t.Fatalf("SCM ops %q", h.scm.ops)
	}
}

// A stop the agent ignores is forced by ending the agent's own pid, the one
// SCM reports; the runner is never ended.
func TestWinForcedStopEndsOnlyTheAgent(t *testing.T) {
	h := newWinHarness(t, buildA)
	h.enroll(false)
	h.serve("v1.1.0", buildN)
	h.scm.stopHangs = true
	agentPID := h.scm.pid
	if code := h.run(h.server()); code != ExitOK {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	if !slices.Equal(h.killed, []int{agentPID}) {
		t.Fatalf("ended %v, want only the agent pid %d", h.killed, agentPID)
	}
	if !strings.Contains(h.out.String(), "runners are not affected") {
		t.Fatalf("output: %s", h.out.String())
	}
	h.assertRunnerUntouched()
}

// A hung stop is forced only through a handle that was pinned while SCM
// still reported that pid for the service. When the pid cannot be pinned, or
// SCM no longer reports it once the handle is open (the agent exited and the
// number may now be someone else's), nothing is ended.
func TestWinForcedStopNeedsAPinnedProcess(t *testing.T) {
	for name, setup := range map[string]func(h *winHarness){
		"open refused": func(h *winHarness) { h.openErr = errors.New("access denied") },
		"pid moved on": func(h *winHarness) {
			h.afterOpen = func() {
				h.afterOpen = nil // only the first restart races
				h.scm.mu.Lock()
				defer h.scm.mu.Unlock()
				h.scm.alive[h.scm.pid] = false
				h.scm.pid = 999 // SCM no longer reports the pinned number
				h.scm.alive[999] = true
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newWinHarness(t, buildA)
			h.enroll(false)
			h.serve("v1.1.0", buildN)
			h.scm.stopHangs = true
			agentPID := h.scm.pid
			setup(h)
			if code := h.run(h.server()); code == ExitOK {
				t.Fatalf("a stop that could not be forced reported success: %s", h.out.String())
			}
			// Only a pid SCM reported while it was pinned may be ended
			// (here: the restore's restart of pid 999, which SCM owns).
			if slices.Contains(h.killed, agentPID) || h.openErr != nil && len(h.killed) != 0 {
				t.Fatalf("ended %v without a pinned agent process (agent pid %d)", h.killed, agentPID)
			}
			h.assertRunnerUntouched()
		})
	}
}

func TestWinPreflight(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  winServiceConfig
		want string
	}{
		"unquoted":    {winServiceConfig{BinaryPathName: fakeBin + ` agent run`, OwnProcess: true}, "unquoted"},
		"other exe":   {winServiceConfig{BinaryPathName: `"C:\tools\agentsmith.exe" agent run`, OwnProcess: true}, "does not run"},
		"other args":  {winServiceConfig{BinaryPathName: `"` + fakeBin + `" agent run --debug`, OwnProcess: true}, "does not run"},
		"shared":      {winServiceConfig{BinaryPathName: `"` + fakeBin + `" agent run`}, "own process"},
		"disabled":    {winServiceConfig{BinaryPathName: `"` + fakeBin + `" agent run`, OwnProcess: true, Disabled: true}, "disabled"},
		"quote trick": {winServiceConfig{BinaryPathName: `"` + fakeBin + `"" agent run`, OwnProcess: true}, "unquoted or malformed"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newWinHarness(t, buildA)
			h.enroll(false)
			h.serve("v1.1.0", buildN)
			h.scm.cfg = tc.cfg
			if code := h.run(h.server()); code != ExitRefused || !strings.Contains(h.err.String(), tc.want) {
				t.Fatalf("exit %d: %s", code, h.err.String())
			}
			h.assertLayout(buildA, nil)
		})
	}
	// Case and separators do not matter to NTFS.
	h := newWinHarness(t, buildA)
	h.enroll(false)
	h.serve("v1.1.0", buildN)
	h.scm.cfg.BinaryPathName = `"c:/program files/AGENTSMITH/agentsmith.EXE" agent run`
	if code := h.run(h.server()); code != ExitOK {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
}

func TestWinFlagRules(t *testing.T) {
	h := newWinHarness(t, buildA)
	h.enroll(false)
	h.serve("v1.1.0", buildN)
	if code := h.run(h.server(), "--user=builder"); code != ExitUsage {
		t.Fatalf("--user: exit %d", code)
	}
	if code := h.run(h.server(), `--binary=C:\temp\agentsmith.exe`); code != ExitRefused {
		t.Fatalf("--binary elsewhere: exit %d: %s", code, h.err.String())
	}
	if code := h.run(h.server(), `--binary=`+strings.ToUpper(fakeBin)); code != ExitOK {
		t.Fatalf("--binary same file: exit %d: %s", code, h.err.String())
	}
}

func TestWinUntrustedLiveRefused(t *testing.T) {
	h := newWinHarness(t, buildA)
	h.enroll(false)
	h.serve("v1.1.0", buildN)
	h.dir.files[winLive].untrusted = true
	if code := h.run(h.server()); code != ExitRefused || !strings.Contains(h.err.String(), "not trusted") {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	if len(h.dir.log) != 0 {
		t.Fatalf("log %q", h.dir.log)
	}
}

// No binary is run to ask about drain: every Windows build supports it, so
// a draining machine upgrades without --force (WinEnv has no way to run one).
func TestWinDrainingNeedsNoProbe(t *testing.T) {
	h := newWinHarness(t, buildA)
	h.enroll(true)
	h.serve("v1.1.0", buildN)
	if code := h.run(h.server()); code != ExitOK {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	h.assertLayout(buildN, buildA)
}

// The download is never run, so its version is first known from agent.state
// once SCM runs it: a build that reports another version than the manifest
// is not confirmed, and the previous binary is restored and confirmed.
func TestWinVersionMismatchAfterRestartRestores(t *testing.T) {
	h := newWinHarness(t, buildA)
	h.enroll(false)
	other := winBuild("v1.2.0", true, false) // the manifest says v1.1.0
	h.serve("v1.1.0", other)
	if code := h.run(h.server()); code != ExitRestored {
		t.Fatalf("exit %d: %s%s", code, h.out.String(), h.err.String())
	}
	h.assertLayout(buildA, other)
	if !strings.Contains(h.err.String(), "OLD version v1.0.0") {
		t.Fatalf("output: %s", h.err.String())
	}
	if h.dir.data(journalName) != nil {
		t.Fatal("the confirmed restore left its journal")
	}
	if !slices.Equal(h.scm.ops, []string{"stop", "start", "stop", "start"}) {
		t.Fatalf("SCM ops %q", h.scm.ops)
	}
	h.assertRunnerUntouched()
}

// The header of the download is read, not run: it must be a Windows
// executable for this machine's architecture, or nothing changes.
func TestWinDownloadMustBeAPEForThisArch(t *testing.T) {
	for name, body := range map[string][]byte{
		"not a PE":  []byte("agentsmith-build v1.1.0 drain"),
		"arm64 PE":  append(fakePE(0xaa64), "agentsmith-build v1.1.0 drain"...),
		"truncated": fakePE(0x8664)[:0x30],
		"PE offset": append(append([]byte{}, fakePE(0x8664)[:0x3c]...), 0xff, 0xff, 0, 0),
	} {
		t.Run(name, func(t *testing.T) {
			h := newWinHarness(t, buildA)
			h.enroll(false)
			h.serve("v1.1.0", body)
			if code := h.run(h.server()); code != ExitRefused || !strings.Contains(h.err.String(), "executable") {
				t.Fatalf("exit %d: %s", code, h.err.String())
			}
			h.assertLayout(buildA, nil)
			if left, _ := h.dir.List(tempPrefix); len(left) != 0 || len(h.scm.ops) != 0 {
				t.Fatalf("left %q, ops %q", left, h.scm.ops)
			}
		})
	}
}

// The downgrade rule takes the installed version from agent.state, written
// by the running agent, not from running the installed binary.
func TestWinDowngradeRuleUsesAgentState(t *testing.T) {
	h := newWinHarness(t, buildA) // agent.state says v1.0.0
	h.enroll(false)
	h.serve("v0.9.0", buildB)
	if code := h.run(h.server()); code != ExitRefused || !strings.Contains(h.err.String(), "older than the installed one (v1.0.0)") {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	h.assertLayout(buildA, nil)
	if code := h.run(h.server(), "--allow-downgrade"); code != ExitOK {
		t.Fatalf("--allow-downgrade: exit %d: %s", code, h.err.String())
	}
	h.assertLayout(buildB, buildA)
}

func TestWinUpToDate(t *testing.T) {
	h := newWinHarness(t, buildN)
	h.enroll(false)
	h.serve("v1.1.0", buildN)
	if code := h.run(h.server()); code != ExitOK || !strings.Contains(h.out.String(), "up to date") {
		t.Fatalf("exit %d: %s%s", code, h.out.String(), h.err.String())
	}
	if len(h.scm.ops) != 0 || len(h.dir.log) != 0 {
		t.Fatalf("ops %q log %q", h.scm.ops, h.dir.log)
	}
	// Stopped agent on the right file: restart only, nothing replaced.
	h.scm.Stop()
	h.scm.ops = nil
	if code := h.run(h.server()); code != ExitOK || !slices.Equal(h.scm.ops, []string{"start"}) {
		t.Fatalf("restart only: exit %d ops %q: %s", code, h.scm.ops, h.err.String())
	}
	h.assertLayout(buildN, nil)
}

func TestWinNoService(t *testing.T) {
	h := newWinHarness(t, buildA)
	h.noService = true
	h.serve("v1.1.0", buildN)
	if code := h.run(h.server()); code != ExitOK || !strings.Contains(h.out.String(), "nothing was restarted") {
		t.Fatalf("exit %d: %s%s", code, h.out.String(), h.err.String())
	}
	h.assertLayout(buildN, buildA)
}

func TestWinLockHeld(t *testing.T) {
	h := newWinHarness(t, buildA)
	h.enroll(false)
	h.serve("v1.1.0", buildN)
	h.dir.locked = true
	if code := h.run(h.server()); code != ExitRefused || !strings.Contains(h.err.String(), "another agentsmith upgrade") {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
}

// A crash at every step of a replace, a rollback and a restore: the next run
// finishes the swap from what is on disk, and no binary is ever lost.
func TestWinCrashAtEveryStep(t *testing.T) {
	type scenario struct {
		name      string
		live      []byte
		prev      []byte
		args      func(h *winHarness) []string
		wantLive  []byte
		wantPrev  []byte
		wantAfter int // exit of the recovering run
	}
	broken := winBuild("v1.1.0", true, true)
	scenarios := []scenario{
		{"replace", buildA, nil, func(h *winHarness) []string { h.serve("v1.1.0", buildN); return []string{h.server()} }, buildN, buildA, ExitOK},
		{"replace over prev", buildA, buildB, func(h *winHarness) []string { h.serve("v1.1.0", buildN); return []string{h.server()} }, buildN, buildA, ExitOK},
		{"rollback", buildN, buildA, func(*winHarness) []string { return []string{"--rollback"} }, buildA, buildN, ExitOK},
		{"restore", buildA, nil, func(h *winHarness) []string { h.serve("v1.1.0", broken); return []string{h.server()} }, buildA, broken, -1},
	}
	for _, sc := range scenarios {
		crashes := 0
		for crashAt := 1; ; crashAt++ {
			h := newWinHarness(t, sc.live)
			h.enroll(false)
			if sc.prev != nil {
				h.dir.put(winPrev, sc.prev)
			}
			steps := 0
			h.hook = func(step string) error {
				steps++
				if steps == crashAt {
					return fmt.Errorf("crash at %s", step)
				}
				return nil
			}
			code := h.run(sc.args(h)...)
			h.hook = nil
			if steps < crashAt {
				// No step left to crash at: the scenario ran through.
				if crashes < 3 {
					t.Fatalf("%s: only %d crash points exercised", sc.name, crashes)
				}
				break
			}
			crashes++
			if code != ExitUnconfirmed {
				t.Fatalf("%s crash %d: exit %d: %s", sc.name, crashAt, code, h.err.String())
			}
			// Every binary is still somewhere in the directory, and every
			// entry left is one `service uninstall agent` removes.
			all := map[string]bool{}
			for _, n := range h.dir.names() {
				all[sum(h.dir.data(n))] = true
				if !service.InstallDirEntryOwned(n) {
					t.Fatalf("%s crash %d left %q, which uninstall would refuse", sc.name, crashAt, n)
				}
			}
			for _, b := range [][]byte{sc.live, sc.prev, sc.wantLive, sc.wantPrev} {
				if b != nil && !all[sum(b)] && !(sc.name == "replace over prev" && sum(b) == sum(buildB)) {
					t.Fatalf("%s crash %d lost a binary; left %q", sc.name, crashAt, h.dir.names())
				}
			}
			// The next run finishes it first.
			args := sc.args(h)
			if sc.name == "rollback" || sc.name == "restore" && h.dir.data(journalName) != nil && strings.Contains(string(h.dir.data(journalName)), opRestore) {
				args = []string{"--rollback"}
			}
			after := h.run(args...)
			if sc.wantAfter >= 0 && after != sc.wantAfter {
				t.Fatalf("%s crash %d: recovering run exit %d: %s%s", sc.name, crashAt, after, h.out.String(), h.err.String())
			}
			if h.dir.data(journalName) != nil {
				t.Fatalf("%s crash %d: journal left: %s%s", sc.name, crashAt, h.out.String(), h.err.String())
			}
			if sc.name != "restore" {
				h.assertLayout(sc.wantLive, sc.wantPrev)
			} else if !(sum(h.dir.data(winLive)) == sum(buildA) || sum(h.dir.data(winPrev)) == sum(buildA)) {
				t.Fatalf("restore crash %d: the previous build is gone: %q", crashAt, h.dir.names())
			}
			h.assertRunnerUntouched()
		}
	}
}

// A run that stops after the swap but before SCM confirms the agent keeps the
// operation recorded: a retried rollback restarts the rolled-back build
// instead of swapping the two binaries back.
func TestWinInterruptedBeforeConfirmIsNotSwappedBack(t *testing.T) {
	h := newWinHarness(t, buildN)
	h.enroll(false)
	h.dir.put(winPrev, buildA)
	h.hook = func(step string) error {
		if step == "swapped" {
			return errors.New("crash after the swap")
		}
		return nil
	}
	if code := h.run("--rollback"); code != ExitUnconfirmed {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	h.hook = nil
	h.assertLayout(buildA, buildN)
	if h.dir.data(journalName) == nil {
		t.Fatal("the rollback was forgotten before SCM confirmed it")
	}
	ops := len(h.scm.ops)
	if code := h.run("--rollback"); code != ExitOK {
		t.Fatalf("retry exit %d: %s%s", code, h.out.String(), h.err.String())
	}
	h.assertLayout(buildA, buildN)
	if !slices.Equal(h.scm.ops[ops:], []string{"stop", "start"}) || h.dir.data(journalName) != nil {
		t.Fatalf("retry: SCM ops %q, journal %q", h.scm.ops[ops:], h.dir.data(journalName))
	}
	if !strings.Contains(h.out.String(), "not swapping again") {
		t.Fatalf("output: %s", h.out.String())
	}
}

// install → upgrade → uninstall: everything an upgrade leaves in the binary
// directory (the previous binary, the lock, a journal kept until SCM
// confirms) is an entry uninstall removes.
func TestWinUpgradeLeavesOnlyEntriesUninstallRemoves(t *testing.T) {
	h := newWinHarness(t, buildA)
	h.enroll(false)
	h.serve("v1.1.0", buildN)
	if code := h.run(h.server()); code != ExitOK {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	names := append(h.dir.names(), winLockName, journalName)
	for _, n := range names {
		if !service.InstallDirEntryOwned(n) {
			t.Fatalf("upgrade leaves %q, which uninstall would refuse", n)
		}
	}
	if !slices.Contains(names, winPrev) {
		t.Fatalf("expected %s after an upgrade: %q", winPrev, names)
	}
}

// A rename that fails before it happens (the journal is written, the name
// is not moved) is also finished by the next run.
func TestWinRenameFailureRecovers(t *testing.T) {
	for n := 1; n <= 3; n++ {
		h := newWinHarness(t, buildA)
		h.enroll(false)
		h.dir.put(winPrev, buildB)
		h.serve("v1.1.0", buildN)
		h.dir.failRename = n
		if code := h.run(h.server()); code != ExitUnconfirmed {
			t.Fatalf("rename %d: exit %d: %s", n, code, h.err.String())
		}
		h.dir.failRename = 0
		if code := h.run(h.server()); code != ExitOK {
			t.Fatalf("rename %d: recovering run exit %d: %s", n, code, h.err.String())
		}
		h.assertLayout(buildN, buildA)
	}
}

func TestWinJournalNamesOnlyItsTemps(t *testing.T) {
	d := newFakeWinDir()
	d.put(winLive, buildA)
	for _, bad := range []string{`..\agentsmith.exe`, `C:\x`, "agentsmith.exe", tempPrefix + `x\y`, tempPrefix + "a:b"} {
		d.put(journalName, []byte(`{"op":"replace","live_sha256":"`+sum(buildA)+`","target_sha256":"`+sum(buildA)+`","temps":["`+strings.ReplaceAll(bad, `\`, `\\`)+`"]}`))
		if _, err := winRecover(d, nil); err == nil {
			t.Fatalf("journal naming %q accepted", bad)
		}
	}
}

func TestWinSettleKeepsOnlyCopy(t *testing.T) {
	d := newFakeWinDir()
	d.put(winLive, buildN)
	d.put(winPrev, buildA)
	stray := tempPrefix + "stray.exe"
	d.put(stray, buildB)
	j := &journal{Op: opRollback, Live: sum(buildA), Prev: sum(buildN), Target: sum(buildN), WantPrev: sum(buildA), Temps: []string{stray}}
	err := winSettle(d, j, nil)
	if err == nil || !strings.Contains(err.Error(), "only copy") || d.data(stray) == nil {
		t.Fatalf("err %v; stray kept: %v", err, d.data(stray) != nil)
	}
}

func TestParseServiceCommand(t *testing.T) {
	for in, want := range map[string]string{
		`"C:\Program Files\agentsmith\agentsmith.exe" agent run`: `C:\Program Files\agentsmith\agentsmith.exe|agent,run`,
		`  "C:\a b\x.exe"`: `C:\a b\x.exe|`,
		`C:\Program Files\agentsmith\agentsmith.exe agent run`: "!",
		`"C:\a.exe`:              "!",
		`"C:\a.exe"x agent`:      "!",
		`"C:\a.exe" "agent" run`: "!",
		`""`:                     "!",
	} {
		exe, args, ok := parseServiceCommand(in)
		got := "!"
		if ok {
			got = exe + "|" + strings.Join(args, ",")
		}
		if got != want {
			t.Errorf("parseServiceCommand(%q) = %q, want %q", in, got, want)
		}
	}
}

// The trust rule on DACLs as Windows ships them, and the ones it refuses.
func TestWinTrust(t *testing.T) {
	const (
		users     = "S-1-5-32-545"
		authUsers = "S-1-5-11"
		creator   = "S-1-3-0"
		appPkgs   = "S-1-15-2-1"
		someUser  = "S-1-5-21-1-2-3-1001"
		readExec  = 0x1200a9
		modify    = 0x1301bf
		full      = 0x1f01ff
	)
	allow := func(sid string, mask uint32) winACE { return winACE{Type: aceAllowed, Mask: mask, SID: sid} }
	programFiles := winSecurity{Owner: sidTrustedInstaller, DACL: []winACE{
		allow(sidTrustedInstaller, full), allow(sidSystem, modify), allow(sidAdministrators, modify),
		allow(users, readExec), allow(appPkgs, readExec),
		{Type: aceAllowed, Flags: aceInheritOnly | 0x3, Mask: 0x10000000, SID: creator},
	}}
	driveRoot := winSecurity{Owner: sidTrustedInstaller, DACL: []winACE{
		allow(sidAdministrators, full), allow(sidSystem, full), allow(users, readExec),
		allow(authUsers, rightAppendData), // create folders: this folder only
		{Type: aceAllowed, Flags: aceInheritOnly | 0x3, Mask: modify, SID: authUsers},
	}}
	for name, tc := range map[string]struct {
		sec      winSecurity
		ancestor bool
		ok       bool
	}{
		"Program Files":                 {programFiles, false, true},
		"drive root as ancestor":        {driveRoot, true, true},
		"drive root as the binary dir":  {driveRoot, false, false},
		"binary DACL":                   {winSecurity{Owner: sidAdministrators, DACL: []winACE{allow(sidSystem, full), allow(sidAdministrators, full), allow(users, readExec)}}, false, true},
		"user owner":                    {winSecurity{Owner: someUser, DACL: []winACE{allow(sidSystem, full)}}, false, false},
		"users write":                   {winSecurity{Owner: sidAdministrators, DACL: []winACE{allow(users, modify)}}, false, false},
		"users write as ancestor":       {winSecurity{Owner: sidAdministrators, DACL: []winACE{allow(users, modify)}}, true, false},
		"delete right":                  {winSecurity{Owner: sidAdministrators, DACL: []winACE{allow(someUser, rightDelete)}}, false, false},
		"write DAC":                     {winSecurity{Owner: sidAdministrators, DACL: []winACE{allow(someUser, rightWriteDAC)}}, false, false},
		"generic all":                   {winSecurity{Owner: sidAdministrators, DACL: []winACE{allow(someUser, rightGenericAll)}}, false, false},
		"delete child on ancestor":      {winSecurity{Owner: sidAdministrators, DACL: []winACE{allow(someUser, rightDeleteChild)}}, true, false},
		"null DACL":                     {winSecurity{Owner: sidAdministrators, NullDACL: true}, false, false},
		"deny entry":                    {winSecurity{Owner: sidAdministrators, DACL: []winACE{{Type: aceDenied, Mask: full, SID: users}}}, false, true},
		"object ACE":                    {winSecurity{Owner: sidAdministrators, DACL: []winACE{{Type: 5, Mask: readExec}}}, false, false},
		"callback ACE":                  {winSecurity{Owner: sidAdministrators, DACL: []winACE{{Type: 9, Mask: readExec}}}, false, false},
		"inherit-only foreign full":     {winSecurity{Owner: sidAdministrators, DACL: []winACE{{Type: aceAllowed, Flags: aceInheritOnly, Mask: full, SID: someUser}}}, false, true},
		"empty DACL (nobody but owner)": {winSecurity{Owner: sidSystem}, false, true},
	} {
		err := winTrust(tc.sec, tc.ancestor)
		if (err == nil) != tc.ok {
			t.Errorf("%s: err %v, want ok=%v", name, err, tc.ok)
		}
	}
}

func TestWinSamePath(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{fakeBin, `c:\program files\agentsmith\AGENTSMITH.EXE`, true},
		{fakeBin, `C:/Program Files/agentsmith/agentsmith.exe`, true},
		{fakeBin, `\\?\` + fakeBin, true},
		{fakeBin, fakeBin + `\`, true},
		{fakeBin, `C:\Program Files\agentsmith\agentsmith.prev.exe`, false},
		{fakeBin, `D:\Program Files\agentsmith\agentsmith.exe`, false},
	} {
		if winSamePath(c.a, c.b) != c.same {
			t.Errorf("winSamePath(%q, %q) != %v", c.a, c.b, c.same)
		}
	}
}

func TestManifestName(t *testing.T) {
	if manifestName("windows", "arm64") != "agentsmith-windows-arm64.exe" || manifestName("linux", "amd64") != "agentsmith-linux-amd64" {
		t.Fatal(manifestName("windows", "arm64"))
	}
}

// The agent home comes from install.json, as `service install` writes it.
func TestInstallRecordHome(t *testing.T) {
	rec := func(role, home string) []byte {
		return []byte(`{"agent":{"role":"` + role + `","name":"build-agent","sid":"S-1-5-21-1-2-3-1001"},"home":"` + strings.ReplaceAll(home, `\`, `\\`) + `","machine_id":{"volume":1,"high":0,"low":2}}`)
	}
	if got, err := installRecordHome(rec("agent", fakeHome)); err != nil || got != fakeHome {
		t.Fatalf("home %q, %v", got, err)
	}
	if got, _ := installRecordHome(rec("agent", `D:\asdata\agent\`)); got != `D:\asdata\agent` {
		t.Fatalf("trailing separator kept: %q", got)
	}
	for name, data := range map[string][]byte{
		"other role":    rec("server", fakeHome),
		"relative":      rec("agent", `agentsmith\agent`),
		"UNC":           rec("agent", `\\build-1\share\agent`),
		"device":        rec("agent", `\\?\C:\agent`),
		"stream":        rec("agent", `C:\agent:hidden`),
		"dot-dot":       rec("agent", `C:\ProgramData\..\Users\agent`),
		"forward slash": rec("agent", `C:/ProgramData/agent`),
		"empty":         rec("agent", ""),
		"not JSON":      []byte("home=C:\\x"),
		"too large":     append(rec("agent", fakeHome), make([]byte, maxInstallRecord)...),
	} {
		if got, err := installRecordHome(data); err == nil {
			t.Errorf("%s: accepted %q", name, got)
		}
	}
}

// A record that fails its checks stops the run before anything changes.
func TestWinAgentHomeRefused(t *testing.T) {
	h := newWinHarness(t, buildA)
	h.enroll(false)
	h.serve("v1.1.0", buildN)
	h.homeErr = errors.New("install.json is owned by S-1-5-21-1-2-3-1001, not by SYSTEM or Administrators")
	if code := h.run(h.server()); code != ExitRefused || !strings.Contains(h.err.String(), "agent home") {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	h.assertLayout(buildA, nil)
	if len(h.scm.ops) != 0 || len(h.dir.log) != 0 {
		t.Fatalf("ops %q log %q", h.scm.ops, h.dir.log)
	}
}
