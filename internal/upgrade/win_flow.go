package upgrade

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/service"
	"github.com/agent-grid/agentsmith/internal/version"
)

// `agentsmith upgrade` on Windows (SPEC.md §9.1, §3.6 "Upgrade"). It keeps
// the contract of the other platforms: the same manifest and digest checks,
// --sha256, the --allow-http rules, the downgrade rule, the journal and the
// exit codes. What differs:
//
//   - The binary is %ProgramFiles%\agentsmith\agentsmith.exe, which only
//     Administrators, SYSTEM and TrustedInstaller may change, so the command
//     runs elevated only. It never reads the agent's own state (#232): no
//     drain state and no enrolled server to compare, and versions come from
//     the admin-only version record.
//   - A running image cannot be replaced, only renamed: the live binary is
//     renamed agentsmith.prev.exe and the verified staged file, written under
//     a protected DACL in the same directory, is renamed agentsmith.exe. No
//     rename ever replaces an existing name.
//   - The agent service is restarted through SCM: stop, wait until stopped,
//     start, then confirm. Only the agentsmith-agent service is ever
//     controlled; no runner service or process is touched. Managed runners
//     live in job objects that do not kill on close (§3.6), so a stop of the
//     agent leaves them running.
//
// The flow below is platform-neutral so it is tested on every platform with a
// fake directory and a fake SCM; the real calls are in win_windows.go.

// WinServiceName is the agent's service (SPEC.md §3.6, "The agent service").
const WinServiceName = "agentsmith-agent"

// Names in the binary's directory on Windows. They are shared with
// `service uninstall agent`, which removes exactly the entries install and
// upgrade create.
const (
	winLive     = service.WinBinaryName
	winPrev     = service.WinPrevBinaryName
	winLockName = service.UpgradeLockName
	winExeExt   = ".exe" // staged and held files keep it, so they can be run
)

// winState is a service state as SCM reports it.
type winState int

const (
	winStopped winState = iota
	winStartPending
	winStopPending
	winRunning
	winOtherState // paused, continue or pause pending
)

func (s winState) String() string {
	return [...]string{"stopped", "start pending", "stop pending", "running", "paused"}[s]
}

// winStatus is SERVICE_STATUS_PROCESS: the state and the service's pid.
type winStatus struct {
	State winState
	PID   int
}

// winServiceConfig is what QueryServiceConfig shows of the loaded service.
type winServiceConfig struct {
	BinaryPathName string // the command line SCM runs
	OwnProcess     bool   // SERVICE_WIN32_OWN_PROCESS, not shared
	Disabled       bool   // SERVICE_DISABLED
}

// winService is the agent service in SCM, opened with query, start and stop
// rights only.
type winService interface {
	Config() (winServiceConfig, error)
	Status() (winStatus, error)
	Stop() error // SERVICE_CONTROL_STOP; not an error when already stopped
	Start() error
	Close() error
}

// winDir is the binary's directory, opened once and held (so it cannot be
// renamed while the upgrade runs) under the upgrade lock. Names are base
// names inside it.
type winDir interface {
	// Path is the directory's full path, as checked.
	Path() string
	// Hash opens name without following a reparse point, requires a regular
	// file and hashes it from that handle. fs.ErrNotExist when absent.
	Hash(name string) (string, error)
	// Check requires name's owner and DACL to leave the bytes to SYSTEM,
	// Administrators and TrustedInstaller (winTrust), and no reparse point.
	Check(name string) error
	// Create makes a new file (never an existing one) with a protected DACL
	// that grants only SYSTEM and Administrators. Close flushes it.
	Create(name string) (io.WriteCloser, error)
	// Release gives a verified file the binary's DACL: protected, SYSTEM and
	// Administrators full control, Users read and execute.
	Release(name string) error
	// Rename renames within the directory, never over an existing name,
	// written through to disk.
	Rename(from, to string) error
	// Publish renames over an existing name. Only the journal uses it.
	Publish(from, to string) error
	// Remove deletes name. A running image cannot be deleted; that error is
	// the caller's to ignore.
	Remove(name string) error
	// Read reads at most max bytes of name, without following a reparse point.
	Read(name string, max int64) ([]byte, error)
	// List returns the names that start with prefix.
	List(prefix string) ([]string, error)
	Close()
}

// WinEnv holds every effect `upgrade` has on a Windows machine.
type WinEnv struct {
	GOARCH     string
	Executable string // the running upgrade binary
	// Elevated reports whether this process's token is elevated.
	Elevated func() (bool, error)
	// ProgramFiles and ProgramData are the known folders (never the
	// environment variables, which the caller controls).
	ProgramFiles, ProgramData string
	// OpenDir walks dir from the drive root (winTrust on every component, no
	// reparse point), holds every component open and takes the upgrade lock.
	OpenDir func(dir string, hook func(step string) error) (winDir, error)
	// OpenService opens the agent service; nil, nil when it is not installed.
	OpenService func() (winService, error)
	// There is deliberately no way here to read the agent home: the agent's
	// state belongs to the service account, and an elevated process never
	// opens it (#232). Every file this flow touches is in the binary's
	// directory, through OpenDir.
	HTTP  func(allowHTTP bool) *http.Client
	Alive func(pid int) bool
	// ProcExe is the image path of pid.
	ProcExe func(pid int) (string, bool)
	// ProcImageSum is the SHA-256 of the image pid runs, read through the
	// path the process handle reports.
	ProcImageSum func(pid int) (string, error)
	// OpenProcess opens pid for a later forced stop. While the handle is
	// open Windows cannot reuse the pid, so what it ends is the process that
	// was open, never a later one with the same number.
	OpenProcess    func(pid int) (winProcess, error)
	Hook           func(step string) error // crash injection in tests
	Now            func() time.Time
	Sleep          func(time.Duration)
	StopTimeout    time.Duration
	ConfirmTimeout time.Duration
	// SettleTime is how long the new agent must keep running, as the same
	// pid, before a restart counts as confirmed.
	SettleTime time.Duration
	Out, Err   io.Writer
}

// winProcess is one process, held by handle.
type winProcess interface {
	Exited() bool
	// Terminate ends this process: the agent's own, when it did not stop in
	// time. Never a runner.
	Terminate() error
	Close()
}

// winJoin joins Windows path parts with a backslash on every platform, so the
// flow and its tests see the same paths.
func winJoin(dir string, names ...string) string {
	out := strings.TrimRight(dir, `\/`)
	for _, n := range names {
		out += `\` + n
	}
	return out
}

// winSamePath compares two Windows paths as NTFS does: case-insensitively,
// either separator, no trailing separator, no \\?\ prefix.
func winSamePath(a, b string) bool {
	norm := func(p string) string {
		p = strings.ReplaceAll(p, "/", `\`)
		p = strings.TrimPrefix(p, `\\?\`)
		return strings.TrimRight(p, `\`)
	}
	return strings.EqualFold(norm(a), norm(b))
}

// winElevatedHint is the command line for an elevated PowerShell.
func winElevatedHint(args string) string {
	return `open PowerShell with "Run as administrator", then run: & "$env:ProgramFiles\agentsmith\agentsmith.exe" upgrade ` + args
}

const winFixService = `agentsmith service install agent --user <agent-user>`

// winRun is one upgrade or rollback on Windows.
type winRun struct {
	ctx        context.Context
	env        *WinEnv
	opts       Options
	binary     string // <ProgramFiles>\agentsmith\agentsmith.exe
	dir        winDir
	svc        winService // nil: no agent service installed
	recoveredJ *journal   // an operation a previous run did not confirm
	// failedSum is the build a recovered restore or rollback took off the
	// machine: an offer of it is reported, never retried.
	failedSum string
}

func (r *winRun) say(format string, a ...any) {
	fmt.Fprintf(r.env.Out, "agentsmith upgrade: "+format+"\n", a...)
}

func (r *winRun) fail(code int, format string, a ...any) int {
	fmt.Fprintf(r.env.Err, "agentsmith upgrade: "+format+"\n", a...)
	return code
}

// RunWindows performs `agentsmith upgrade` on Windows with opts against env.
func RunWindows(ctx context.Context, env *WinEnv, opts Options) int {
	r := &winRun{ctx: ctx, env: env, opts: opts}
	if opts.User != "" {
		return r.fail(ExitUsage, "--user does not apply on Windows: the agent service names its account")
	}
	hintArgs := "--server URL"
	if opts.Rollback {
		hintArgs = "--rollback"
	}
	// SPEC.md §3.6: elevated only, otherwise exit 2 with the fix.
	if ok, err := env.Elevated(); err != nil || !ok {
		return r.fail(ExitUsage, "on Windows the agent binary is in Program Files, which only Administrators can change; %s", winElevatedHint(hintArgs))
	}
	if env.ProgramFiles == "" {
		return r.fail(ExitRefused, "could not find the Program Files folder")
	}
	installDir := winJoin(env.ProgramFiles, "agentsmith")
	r.binary = winJoin(installDir, winLive)
	if opts.Binary != "" && !winSamePath(opts.Binary, r.binary) {
		return r.fail(ExitRefused, "on Windows the agent binary is %s; --binary names another file", r.binary)
	}

	svc, err := env.OpenService()
	if err != nil {
		return r.fail(ExitRefused, "could not open the %s service: %v", WinServiceName, err)
	}
	if svc != nil {
		defer svc.Close()
		if err := r.preflight(svc); err != nil {
			return r.fail(ExitRefused, "%v", err)
		}
		r.svc = svc
	}

	dir, err := env.OpenDir(installDir, env.Hook)
	if err != nil {
		return r.fail(ExitRefused, "%v", err)
	}
	defer dir.Close()
	r.dir = dir

	// --check only reports: it reads the journal and changes nothing, not
	// even the leftovers of a crashed run.
	if opts.Check {
		j, err := winReadJournal(dir)
		if err != nil {
			return r.fail(ExitUnconfirmed, "%v; nothing was changed", err)
		}
		if j != nil {
			return r.reportRecorded(j)
		}
	} else if j, err := winRecover(dir, env.Hook); err != nil {
		return r.fail(ExitUnconfirmed, "%v; nothing else was changed", err)
	} else if j != nil {
		r.recoveredJ = j
		r.say("finished the files of an interrupted %s", j.Op)
	}
	if err := r.trusted(winLive); err != nil {
		return r.fail(ExitRefused, "%v", err)
	}
	// A recovered operation is always finished before any new decision.
	if r.recoveredJ != nil {
		if code, done := r.finishRecovered(); done {
			return code
		}
	}
	if opts.Rollback {
		return r.rollback()
	}
	return r.upgrade()
}

// reportRecorded is --check with a recorded operation: what the next run
// finishes first. Nothing is renamed or removed.
func (r *winRun) reportRecorded(j *journal) int {
	what := map[string]string{
		opReplace:  "restart the agent on the new build and confirm it, or restore the previous build",
		opRestore:  "restart the agent on the restored build and confirm it; the build that did not start is not retried",
		opRollback: "restart the agent on the rolled-back build and confirm it; it is never swapped back",
	}[j.Op]
	r.say("an interrupted %s is recorded in %s; the next run without --check first finishes its files, then will %s. Nothing was changed",
		j.Op, winJoin(r.dir.Path(), journalName), what)
	return ExitOK
}

// finishRecovered finishes the recovered operation: the build it left at the
// binary is restarted and confirmed (or, for a replace, restored). done means
// the run ends here with code.
func (r *winRun) finishRecovered() (code int, done bool) {
	j := r.recoveredJ
	r.recoveredJ = nil
	switch j.Op {
	case opRollback, opRestore:
		r.say("the interrupted %s put %s back; restarting it, never swapping back", j.Op, label(r.recordedVersion(j.Target), j.Target))
		if code := r.confirmBuild(j.Target, r.recordedVersion(j.Target)); code != ExitOK {
			return r.fail(ExitUnconfirmed, "the agent on the build the interrupted %s restored (%s) did not confirm; it stays on disk", j.Op, label(r.recordedVersion(j.Target), j.Target)), true
		}
		if r.opts.Rollback {
			r.say("the interrupted %s is the rollback; not swapping again", j.Op)
			return ExitOK, true
		}
		r.failedSum = j.WantPrev
		return 0, false
	case opReplace:
		ver := r.recordedVersion(j.Target)
		r.say("the interrupted replace left %s unconfirmed; restarting it", label(ver, j.Target))
		if code := r.confirmBuild(j.Target, ver); code != ExitOK {
			if r.svc == nil || j.WantPrev == "" {
				return code, true
			}
			return r.restore(j.Target, j.WantPrev, r.recordedVersion(j.WantPrev)), true
		}
		return 0, false
	}
	return r.fail(ExitUnconfirmed, "the upgrade journal names an unknown operation %q", j.Op), true
}

// confirmBuild confirms the build at the binary: a restart through SCM, or
// on disk when no agent service is installed.
func (r *winRun) confirmBuild(sum, ver string) int {
	if r.svc == nil {
		return r.confirmDisk(sum, ver, "no agent service is installed; nothing was restarted")
	}
	return r.restartAndConfirm(sum, ver)
}

// preflight checks the service as SCM has it loaded: it runs this binary,
// quoted, as `agent run`, in its own process, and can be started.
func (r *winRun) preflight(svc winService) error {
	c, err := svc.Config()
	if err != nil {
		return fmt.Errorf("could not read the %s service from SCM", WinServiceName)
	}
	fail := func(what string) error {
		return fmt.Errorf("the %s service %s; run %s from an elevated prompt, then upgrade again", WinServiceName, what, winFixService)
	}
	exe, args, ok := parseServiceCommand(c.BinaryPathName)
	if !ok {
		return fail("has an unquoted or malformed binary path")
	}
	if !winSamePath(exe, r.binary) || len(args) != 2 || args[0] != "agent" || args[1] != "run" {
		return fail(`does not run "` + r.binary + `" agent run`)
	}
	if !c.OwnProcess {
		return fail("does not run in its own process")
	}
	if c.Disabled {
		return fail("is disabled")
	}
	return nil
}

// parseServiceCommand reads `"<exe>" arg…`. SCM's command line must quote the
// path (SPEC.md §3.6): an unquoted path with a space is ambiguous.
func parseServiceCommand(cmd string) (string, []string, bool) {
	cmd = strings.TrimSpace(cmd)
	if !strings.HasPrefix(cmd, `"`) {
		return "", nil, false
	}
	end := strings.IndexByte(cmd[1:], '"')
	if end <= 0 {
		return "", nil, false
	}
	exe, rest := cmd[1:1+end], cmd[2+end:]
	if rest != "" && rest[0] != ' ' {
		return "", nil, false
	}
	if strings.ContainsAny(rest, `"`) {
		return "", nil, false
	}
	return exe, strings.Fields(rest), true
}

// trusted checks an entry of the binary's directory: a regular file, not a
// reparse point, that only SYSTEM, Administrators and TrustedInstaller can
// change. A file that fails is never run, kept or swapped.
func (r *winRun) trusted(name string) error {
	if err := r.dir.Check(name); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return fmt.Errorf("%s: %v; it is not trusted as a binary to run or keep. Reinstall it from an elevated prompt", winJoin(r.dir.Path(), name), err)
	}
	return nil
}

// No agentsmith binary is ever run by this elevated process: not the
// download, not the installed binary, not agentsmith.prev.exe. And nothing
// in the agent home is read: it belongs to the service account (#232). A
// build's identity is its SHA-256: pinned by the manifest (and --sha256)
// before the swap, and after the restart it is the digest of the image SCM's
// new agent process runs. Versions come only from the version record below.

// The version record is <binary dir>\.agentsmith-versions.json, written only
// by elevated install and upgrade, created with a protected DACL for SYSTEM
// and Administrators: {"versions": {sha256: version}}. It is trusted only
// when its owner and DACL pass the same check as the binary.
const winVersionsName = service.UpgradeVersionsName

// recordedVersion is the version the record holds for sum, or "".
func (r *winRun) recordedVersion(sum string) string {
	rec, ok := r.readVersions()
	if !ok {
		return ""
	}
	v := version.Untrusted(rec[sum])
	if v == version.Invalid {
		return ""
	}
	return v
}

func (r *winRun) readVersions() (map[string]string, bool) {
	if r.dir.Check(winVersionsName) != nil {
		return nil, false
	}
	data, err := r.dir.Read(winVersionsName, 64<<10)
	if err != nil {
		return nil, false
	}
	rec, err := service.ParseVersionRecord(data)
	return rec, err == nil
}

// recordVersion adds sum → ver to the record once that build is confirmed.
// Entries for builds no longer at the binary or .prev are dropped. A failure
// is reported and changes nothing else.
func (r *winRun) recordVersion(sum, ver string) {
	if ver == "" || ver == version.Unknown {
		return
	}
	keep := map[string]bool{sum: true}
	for _, name := range []string{winLive, winPrev} {
		if h, err := r.dir.Hash(name); err == nil {
			keep[h] = true
		}
	}
	old, _ := r.readVersions()
	data, err := service.VersionRecord(old, keep, sum, ver)
	if err == nil {
		tmp := randomName(journalTemp)
		var f io.WriteCloser
		if f, err = r.dir.Create(tmp); err == nil {
			_, err = f.Write(data)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err == nil {
				err = r.dir.Publish(tmp, winVersionsName)
			}
			if err != nil {
				r.dir.Remove(tmp)
			}
		}
	}
	if err != nil {
		r.say("note: could not update the version record (%v); the downgrade rule will see this build as unknown", err)
	}
}

// installedVersion is the record's version for the live digest, whatever the
// service's state; version.Unknown when the record has none.
func (r *winRun) installedVersion(liveSum string) string {
	if v := r.recordedVersion(liveSum); v != "" {
		return v
	}
	return version.Unknown
}

// label names a build for the output: its version when known, else its
// digest.
func label(ver, sum string) string {
	if ver != "" && ver != version.Unknown {
		return ver
	}
	if len(sum) > 12 {
		sum = sum[:12]
	}
	return "the build with SHA-256 " + sum + "…"
}

// peMachine is the PE machine type for each Windows GOARCH.
var peMachine = map[string]uint16{"amd64": 0x8664, "arm64": 0xaa64}

// checkPEHeader reads, never runs, the start of a download: an MZ header
// whose PE header names an executable image for goarch.
func checkPEHeader(head []byte, goarch string) error {
	want, ok := peMachine[goarch]
	if !ok {
		return fmt.Errorf("no PE machine type for %s", goarch)
	}
	if len(head) < 0x40 || head[0] != 'M' || head[1] != 'Z' {
		return errors.New("the download is not a Windows executable")
	}
	off := int(binary.LittleEndian.Uint32(head[0x3c:]))
	if off < 0x40 || off+24 > len(head) || string(head[off:off+4]) != "PE\x00\x00" {
		return errors.New("the download is not a Windows executable")
	}
	machine := binary.LittleEndian.Uint16(head[off+4:])
	characteristics := binary.LittleEndian.Uint16(head[off+22:])
	const executableImage = 0x0002
	if machine != want || characteristics&executableImage == 0 {
		return fmt.Errorf("the download is not a Windows %s executable", goarch)
	}
	return nil
}

func (r *winRun) upgrade() int {
	env, opts := r.env, r.opts
	base, allowHTTP, ref := pickServer(opts, true, nil, "on Windows --server URL is required: the elevated prompt never reads the agent's own state")
	if ref != nil {
		return r.fail(ref.code, "%s", ref.msg)
	}
	o, ref := readOffer(r.ctx, env.HTTP(allowHTTP), base, "windows", env.GOARCH, opts)
	if ref != nil {
		return r.fail(ref.code, "%s", ref.msg)
	}
	liveSum, err := r.dir.Hash(winLive)
	if err != nil {
		return r.fail(ExitRefused, "cannot read %s", r.binary)
	}
	if r.failedSum != "" && o.want == r.failedSum {
		return r.fail(ExitRestored, "the server still offers the build that did not start (%s); this machine runs the restored build %s again, and that build was not retried",
			label(o.version, o.want), label(r.recordedVersion(liveSum), liveSum))
	}
	if liveSum == o.want {
		return r.restartOnly(o.version)
	}
	installed := r.installedVersion(liveSum)
	if installed == version.Unknown {
		// Fail closed: without a record the order of the two builds cannot
		// be checked, so the download may be a downgrade.
		r.say("the installed version is unknown: the version record has no entry for %s's SHA-256 (%s)", r.binary, label("", liveSum))
		if !opts.AllowDowngrade {
			if opts.Check {
				r.say("would refuse: pass --allow-downgrade to replace it with the server's build %s anyway", o.version)
				return ExitOK
			}
			return r.fail(ExitRefused, "the installed version is unknown, so the downgrade rule cannot be checked; pass --allow-downgrade to replace it with the server's build %s anyway. Nothing changed", o.version)
		}
	} else if ref := checkOrder(installed, o.version, r.binary, opts, func() bool { return false }, func(s string) { r.say("%s", s) }); ref != nil {
		return r.fail(ref.code, "%s", ref.msg)
	}
	if opts.Check {
		r.say("would replace %s (%s) with the server's build %s, then restart the agent", r.binary, installed, o.version)
		return ExitOK
	}

	staged, code := r.stage(o)
	if code != ExitOK {
		return code
	}
	prevSum := ""
	if r.trusted(winPrev) == nil {
		prevSum, _ = r.dir.Hash(winPrev)
	}
	j := &journal{Op: opReplace, Live: liveSum, Prev: prevSum, Target: o.want, WantPrev: liveSum, Temps: []string{staged}}
	if err := winSwap(r.dir, j, env.Hook); err != nil {
		return r.fail(ExitUnconfirmed, "the swap stopped: %v. Run agentsmith upgrade again from an elevated prompt to finish it (if agentsmith.exe is missing, run agentsmith.prev.exe upgrade)", err)
	}
	r.say("replaced %s with %s (previous kept as %s)", r.binary, o.version, winPrev)
	if r.svc == nil {
		return r.confirmDisk(o.want, o.version, "no agent service is installed; nothing was restarted")
	}
	if code := r.restartAndConfirm(o.want, o.version); code == ExitOK {
		return ExitOK
	}
	return r.restore(o.want, liveSum, installed)
}

// stage writes the server's build to a new file under a protected DACL in the
// binary's directory, verifies its digest and reads (never runs) its PE
// header, and only then gives it the binary's DACL.
func (r *winRun) stage(o *offer) (string, int) {
	name := randomName(tempPrefix) + winExeExt
	f, err := r.dir.Create(name)
	if err != nil {
		return "", r.fail(ExitRefused, "could not create a staged file in %s", r.dir.Path())
	}
	discard := func() { r.dir.Remove(name) }
	src, err := r.source(o)
	if err != nil {
		f.Close()
		discard()
		return "", r.fail(ExitRefused, "%v; nothing changed", err)
	}
	head := &headBuffer{max: 4096}
	n, err := io.Copy(io.MultiWriter(f, head), io.LimitReader(src, o.file.Size+1))
	src.Close()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil || n != o.file.Size {
		discard()
		return "", r.fail(ExitRefused, "the download is not %d bytes; nothing changed", o.file.Size)
	}
	if sum, err := r.dir.Hash(name); err != nil || sum != o.want {
		discard()
		return "", r.fail(ExitRefused, "the download does not match the manifest's SHA-256; nothing changed")
	}
	// The download is never run here: its bytes are pinned by the digest,
	// and after the restart SCM's process must run an image with that digest.
	if err := checkPEHeader(head.b, r.env.GOARCH); err != nil {
		discard()
		return "", r.fail(ExitRefused, "%v; nothing changed", err)
	}
	// The record maps this pinned digest to the manifest's version from now
	// on, so a later run knows it even if this one stops before confirming.
	r.recordVersion(o.want, o.version)
	if err := r.dir.Release(name); err != nil {
		discard()
		return "", r.fail(ExitRefused, "could not set the permissions of the new binary; nothing changed")
	}
	if err := r.trusted(name); err != nil {
		discard()
		return "", r.fail(ExitRefused, "%v; nothing changed", err)
	}
	// The bytes are read once more after the DACL change: what is swapped in
	// is what was verified.
	if sum, err := r.dir.Hash(name); err != nil || sum != o.want {
		discard()
		return "", r.fail(ExitRefused, "the staged binary changed; nothing changed")
	}
	return name, ExitOK
}

// source is the running upgrade binary when it already has the digest, else
// the download.
func (r *winRun) source(o *offer) (io.ReadCloser, error) {
	if r.env.Executable != "" {
		if exe, err := os.Open(r.env.Executable); err == nil {
			h := sha256.New()
			_, copyErr := io.Copy(h, io.LimitReader(exe, maxBinary+1))
			exe.Close()
			if copyErr == nil && hex.EncodeToString(h.Sum(nil)) == o.want {
				// The staged file is hashed again before anything uses it.
				return os.Open(r.env.Executable)
			}
		}
	}
	return get(r.ctx, o.client, o.base, "/dl/"+o.file.Name)
}

// restartOnly: the installed file already has the manifest's digest. Nothing
// is replaced, and this run owns no backup.
func (r *winRun) restartOnly(serverVersion string) int {
	if r.svc == nil {
		r.say("%s is already the server's build %s; no agent service is installed", r.binary, serverVersion)
		return ExitOK
	}
	// Any recovered operation was finished (and confirmed) before this, so
	// an agent running the live image's digest runs this build.
	want, err := r.dir.Hash(winLive)
	if err != nil {
		return r.fail(ExitRefused, "cannot read %s", r.binary)
	}
	if st, err := r.svc.Status(); err == nil && st.State == winRunning && st.PID > 0 && r.imageIs(st.PID, want) {
		r.say("up to date: the agent already runs the server's build %s", serverVersion)
		return ExitOK
	}
	if r.opts.Check {
		r.say("%s is already the server's build %s; would restart the agent", r.binary, serverVersion)
		return ExitOK
	}
	if code := r.restartAndConfirm(want, serverVersion); code != ExitOK {
		return r.fail(ExitUnconfirmed, "the agent did not confirm a restart; the binary was not touched (restart only)")
	}
	return ExitOK
}

func (r *winRun) confirmDisk(want, ver, note string) int {
	if sum, err := r.dir.Hash(winLive); err != nil || sum != want {
		return r.fail(ExitUnconfirmed, "%s does not have the expected SHA-256 after the swap", r.binary)
	}
	r.recordVersion(want, ver)
	if err := winDone(r.dir); err != nil {
		return r.fail(ExitUnconfirmed, "could not remove the finished upgrade journal: %v", err)
	}
	r.say("%s", note)
	return ExitOK
}

// restartService stops the agent service through SCM, waits until SCM
// reports it stopped, and starts it. It controls the agentsmith-agent service
// only. When the agent does not stop within StopTimeout, its own process is
// ended, as systemd and launchd force a stop; runners are never signalled or
// ended. That process is pinned by handle before the stop, and only while SCM
// still reports it as the service's process: a pid that cannot be pinned is
// never ended, and neither is anything after the run was cancelled.
// old, when not nil, is the pinned process; the caller closes it.
func (r *winRun) restartService() (old winProcess, oldPID int, forced bool, err error) {
	st, err := r.svc.Status()
	if err != nil {
		return nil, 0, false, fmt.Errorf("could not query the %s service", WinServiceName)
	}
	oldPID = st.PID
	if st.State != winStopped {
		old = r.pinServiceProcess(st.PID)
		if st.State != winStopPending {
			if err := r.svc.Stop(); err != nil {
				return old, oldPID, false, fmt.Errorf("could not stop the %s service", WinServiceName)
			}
		}
		stopped := r.waitStopped(r.env.StopTimeout)
		if !stopped && old != nil && r.ctx.Err() == nil && !old.Exited() {
			forced = true
			_ = old.Terminate()
			stopped = r.waitStopped(10 * time.Second)
		}
		if !stopped {
			return old, oldPID, forced, fmt.Errorf("the %s service did not stop", WinServiceName)
		}
	}
	if err := r.svc.Start(); err != nil {
		return old, oldPID, forced, fmt.Errorf("could not start the %s service", WinServiceName)
	}
	return old, oldPID, forced, nil
}

// pinServiceProcess opens pid, then asks SCM again: the handle is kept only
// when SCM still reports pid for the service and the process has not exited,
// so the handle is the service's process and not a reuse of its number.
func (r *winRun) pinServiceProcess(pid int) winProcess {
	if pid <= 0 || r.env.OpenProcess == nil {
		return nil
	}
	p, err := r.env.OpenProcess(pid)
	if err != nil {
		return nil
	}
	if st, err := r.svc.Status(); err != nil || st.PID != pid || st.State == winStopped || p.Exited() {
		p.Close()
		return nil
	}
	return p
}

func (r *winRun) waitStopped(timeout time.Duration) bool {
	deadline := r.env.Now().Add(timeout)
	for {
		if st, err := r.svc.Status(); err == nil && st.State == winStopped {
			return true
		}
		if r.env.Now().After(deadline) || r.ctx.Err() != nil {
			return false
		}
		r.env.Sleep(250 * time.Millisecond)
	}
}

// restartAndConfirm restarts only the agent service and confirms the new
// agent from SCM and the process alone (nothing in the agent home is read):
// SCM reports the service running as a pid other than the old one, the old
// process is gone, the new pid's image is the binary's path and hashes to
// want, and it stays running as that same pid for SettleTime. Then the
// recorded operation is done, and the version record learns want → ver.
func (r *winRun) restartAndConfirm(want, ver string) int {
	old, oldPID, forced, err := r.restartService()
	if old != nil {
		defer old.Close()
	}
	oldGone := func() bool {
		if old != nil {
			return old.Exited()
		}
		return oldPID <= 0 || !r.env.Alive(oldPID)
	}
	if forced {
		r.say("the agent did not stop within %s; its process was ended (runners are not affected)", r.env.StopTimeout)
	}
	if err != nil {
		r.fail(ExitUnconfirmed, "%v", err)
		return ExitUnconfirmed
	}
	deadline := r.env.Now().Add(r.env.ConfirmTimeout + r.env.SettleTime)
	settled, since := 0, time.Time{}
	for {
		st, err := r.svc.Status()
		ok := err == nil && st.State == winRunning && st.PID > 0 && st.PID != oldPID && oldGone() && r.imageIs(st.PID, want)
		switch {
		case ok && settled != st.PID:
			settled, since = st.PID, r.env.Now()
		case !ok && settled != 0:
			r.say("the new agent (pid %d) stopped running within %s of starting", settled, r.env.SettleTime)
			return ExitUnconfirmed
		}
		if ok && !r.env.Now().Before(since.Add(r.env.SettleTime)) {
			if sum, err := r.dir.Hash(winLive); err != nil || sum != want {
				return ExitUnconfirmed
			}
			r.recordVersion(want, ver)
			// Confirmed: the recorded operation, if any, is done.
			if err := winDone(r.dir); err != nil {
				r.fail(ExitUnconfirmed, "the agent restarted, but the finished upgrade journal could not be removed: %v", err)
				return ExitUnconfirmed
			}
			r.say("the agent restarted as pid %d running %s", st.PID, label(ver, want))
			return ExitOK
		}
		if r.env.Now().After(deadline) || r.ctx.Err() != nil {
			return ExitUnconfirmed
		}
		r.env.Sleep(500 * time.Millisecond)
	}
}

// imageIs: pid runs the binary's path, and the image it runs hashes to want.
// Anything that cannot be read is not a match (fail closed).
func (r *winRun) imageIs(pid int, want string) bool {
	exe, ok := r.env.ProcExe(pid)
	if !ok || !winSamePath(exe, r.binary) || r.env.ProcImageSum == nil {
		return false
	}
	sum, err := r.env.ProcImageSum(pid)
	return err == nil && sum == want
}

// restore puts the previous binary back after the new one did not confirm.
// The failed build stays as agentsmith.prev.exe: a running image cannot be
// deleted, and both binaries stay identifiable by digest.
func (r *winRun) restore(newSum, oldSum, oldVersion string) int {
	if err := r.trusted(winPrev); err != nil {
		return r.fail(ExitUnconfirmed, "the new agent did not start and %s is not trusted, so nothing was restored. %s is the new build; check whether an agent is running", winPrev, r.binary)
	}
	if sum, err := r.dir.Hash(winPrev); err != nil || sum != oldSum {
		return r.fail(ExitUnconfirmed, "the new agent did not start and %s is not the previous binary, so nothing was restored. %s is the new build; check whether an agent is running", winPrev, r.binary)
	}
	j := &journal{Op: opRestore, Live: newSum, Prev: oldSum, Target: oldSum, WantPrev: newSum}
	if err := winSwap(r.dir, j, r.env.Hook); err != nil {
		return r.fail(ExitUnconfirmed, "restoring the previous binary stopped: %v; run agentsmith upgrade --rollback from an elevated prompt", err)
	}
	if oldVersion == version.Unknown {
		oldVersion = ""
	}
	if code := r.confirmBuild(oldSum, oldVersion); code != ExitOK {
		return r.fail(ExitUnconfirmed, "the new agent did not start; the previous binary (%s) is back on disk but its restart was not confirmed", label(oldVersion, oldSum))
	}
	return r.fail(ExitRestored, "the new agent did not start; this machine runs the OLD version %s again", label(oldVersion, oldSum))
}

// rollback swaps agentsmith.exe and agentsmith.prev.exe, restarts and
// confirms. It needs no network and restores nothing by itself if that
// binary fails.
func (r *winRun) rollback() int {
	if err := r.trusted(winPrev); errors.Is(err, fs.ErrNotExist) {
		return r.fail(ExitRefused, "there is no %s to roll back to", winJoin(r.dir.Path(), winPrev))
	} else if err != nil {
		return r.fail(ExitRefused, "%v", err)
	}
	prevSum, err := r.dir.Hash(winPrev)
	if err != nil {
		return r.fail(ExitRefused, "cannot read %s", winPrev)
	}
	liveSum, err := r.dir.Hash(winLive)
	if err != nil {
		return r.fail(ExitRefused, "cannot read %s", r.binary)
	}
	j := &journal{Op: opRollback, Live: liveSum, Prev: prevSum, Target: prevSum, WantPrev: liveSum}
	if err := winSwap(r.dir, j, r.env.Hook); err != nil {
		return r.fail(ExitUnconfirmed, "the rollback stopped: %v; run agentsmith upgrade --rollback again to finish it", err)
	}
	prevVersion := r.recordedVersion(prevSum)
	r.say("rolled back %s to %s", r.binary, label(prevVersion, prevSum))
	if code := r.confirmBuild(prevSum, prevVersion); code != ExitOK {
		return r.fail(ExitUnconfirmed, "the rolled-back agent did not confirm; %s is %s on disk", r.binary, label(prevVersion, prevSum))
	}
	return ExitOK
}

// headBuffer keeps the first max bytes written to it.
type headBuffer struct {
	b   []byte
	max int
}

func (h *headBuffer) Write(p []byte) (int, error) {
	if room := h.max - len(h.b); room > 0 {
		h.b = append(h.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}
