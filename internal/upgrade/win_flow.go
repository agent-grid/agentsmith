package upgrade

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/service"
	"github.com/agent-grid/agentsmith/internal/version"
)

// `agentsmith upgrade` on Windows (SPEC.md §9.1, §3.6 "Upgrade"). It keeps
// the contract of the other platforms: the same manifest and digest checks,
// --sha256, the --allow-http rules, the downgrade rule, the drain guard, the
// journal and the exit codes. What differs:
//
//   - The binary is %ProgramFiles%\agentsmith\agentsmith.exe, which only
//     Administrators, SYSTEM and TrustedInstaller may change, so the command
//     runs elevated only, and as root does on Unix it takes nothing from
//     agent.json but the drain state and the enrolled server to compare.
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
	// AgentHome is the agent home `service install` recorded: the `home` of
	// <ProgramData>\agentsmith\install.json, which must be a single-link
	// regular file owned and writable only by SYSTEM and Administrators,
	// cross-checked with the service's registry AGENTSMITH_HOME. With no
	// install.json it is the default <ProgramData>\agentsmith\agent. A
	// record that fails its checks, or a registry home that differs, is an
	// error: the run stops before anything changes.
	AgentHome func() (string, error)
	// ReadFile reads an untrusted file (agent.json, agent.state): no reparse
	// point, a regular file, at most max bytes.
	ReadFile func(path string, max int64) ([]byte, error)
	HTTP     func(allowHTTP bool) *http.Client
	Alive    func(pid int) bool
	// ProcExe is the image path of pid.
	ProcExe func(pid int) (string, bool)
	// OpenProcess opens pid for a later forced stop. While the handle is
	// open Windows cannot reuse the pid, so what it ends is the process that
	// was open, never a later one with the same number.
	OpenProcess    func(pid int) (winProcess, error)
	Hook           func(step string) error // crash injection in tests
	Now            func() time.Time
	Sleep          func(time.Duration)
	StopTimeout    time.Duration
	ConfirmTimeout time.Duration
	Out, Err       io.Writer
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
	home       string     // the agent home, for agent.json and agent.state
	cfg        *config.Config
	recovered  string   // the op of recoveredJ, or empty
	recoveredJ *journal // an operation a previous run did not confirm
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

	// An interrupted swap is finished first, before any decision.
	if j, err := winRecover(dir, env.Hook); err != nil {
		return r.fail(ExitUnconfirmed, "%v; nothing else was changed", err)
	} else if j != nil {
		r.recovered, r.recoveredJ = j.Op, j
		r.say("finished an interrupted %s", j.Op)
	}
	if err := r.trusted(winLive); err != nil {
		return r.fail(ExitRefused, "%v", err)
	}
	if env.AgentHome != nil {
		home, err := env.AgentHome()
		if err != nil {
			return r.fail(ExitRefused, "cannot find the agent home: %v; run %s from an elevated prompt, then upgrade again", err, winFixService)
		}
		r.home = home
	}
	r.cfg = r.readConfig()
	if opts.Rollback {
		return r.rollback()
	}
	return r.upgrade()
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

// installRecordName is the record `service install` writes in
// <ProgramData>\agentsmith (the machine directory).
const installRecordName = "install.json"

// maxInstallRecord bounds install.json, as `service install` does.
const maxInstallRecord = 4096

// installRecordHome reads the agent home from install.json: an agent role and
// an absolute path on a local drive, nothing else trusted from it.
func installRecordHome(data []byte) (string, error) {
	if len(data) > maxInstallRecord {
		return "", errors.New("install.json is larger than 4 KiB")
	}
	var rec struct {
		Agent struct {
			Role string `json:"role"`
		} `json:"agent"`
		Home string `json:"home"`
	}
	if json.Unmarshal(data, &rec) != nil || rec.Agent.Role != "agent" {
		return "", errors.New("install.json is not an agent installation record")
	}
	if !winLocalAbs(rec.Home) {
		return "", errors.New("install.json names no absolute local agent home")
	}
	return strings.TrimRight(rec.Home, `\`), nil
}

// winLocalAbs: X:\… with no other colon (no stream name), no UNC or device
// path, no . or .. component.
func winLocalAbs(p string) bool {
	if len(p) < 3 || p[1] != ':' || p[2] != '\\' || strings.ContainsAny(p[2:], ":/*?\"<>|") {
		return false
	}
	c := p[0] | 0x20
	if c < 'a' || c > 'z' {
		return false
	}
	for _, part := range strings.Split(p[3:], `\`) {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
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

func (r *winRun) readConfig() *config.Config {
	if r.home == "" || r.env.ReadFile == nil {
		return nil
	}
	data, err := r.env.ReadFile(winJoin(r.home, "agent.json"), 1<<20)
	if err != nil {
		return nil
	}
	var cfg config.Config
	if json.Unmarshal(data, &cfg) != nil {
		return nil
	}
	return &cfg
}

// draining reads agent.json again on every call (design review R2/F5).
// Without a service nothing starts; an unreadable file counts as draining.
func (r *winRun) draining() bool {
	if r.svc == nil || r.home == "" {
		return false
	}
	data, err := r.env.ReadFile(winJoin(r.home, "agent.json"), 1<<20)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	var cfg config.Config
	if err != nil || json.Unmarshal(data, &cfg) != nil {
		return true
	}
	return cfg.Draining()
}

// No agentsmith binary is ever run by this elevated process: not the
// download, not the installed binary, not agentsmith.prev.exe. A binary's
// identity is its SHA-256, pinned by the manifest (and --sha256) before the
// swap; its version is what the agent itself reports in agent.state after
// SCM has started it as the service account. Every Windows build supports
// drain and writes agent.state (both predate the Windows agent), so the
// drain guard and the agent.state confirmation need no probe here.

// installedVersion is the version the running agent reports in agent.state,
// when agent.state names the pid SCM reports for the service; otherwise
// version.Unknown, and the order of the two builds is not checked.
func (r *winRun) installedVersion() string {
	if r.svc == nil || r.home == "" {
		return version.Unknown
	}
	st, err := r.svc.Status()
	if err != nil || st.State != winRunning || st.PID <= 0 {
		return version.Unknown
	}
	pid, ver, ok := r.agentState()
	if !ok || pid != st.PID {
		return version.Unknown
	}
	return ver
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
	base, allowHTTP, ref := pickServer(opts, true, r.cfg, "on Windows --server URL is required: the elevated prompt takes no address from agent.json")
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
	if liveSum == o.want {
		return r.restartOnly(o.version)
	}
	installed := r.installedVersion()
	if ref := checkOrder(installed, o.version, r.binary, opts, r.draining, func(s string) { r.say("%s", s) }); ref != nil {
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
		return r.confirmDisk(o.want, "no agent service is installed; nothing was restarted")
	}
	if code := r.restartAndConfirm(o.want, o.version); code == ExitOK {
		return ExitOK
	}
	return r.restore(o.want, liveSum, installed)
}

// stage writes the server's build to a new file under a protected DACL in the
// binary's directory, verifies its digest, runs its `version`, and only then
// gives it the binary's DACL.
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
	// and its version is confirmed from agent.state once SCM runs it.
	if err := checkPEHeader(head.b, r.env.GOARCH); err != nil {
		discard()
		return "", r.fail(ExitRefused, "%v; nothing changed", err)
	}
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
		if err := winDone(r.dir); err != nil {
			return r.fail(ExitUnconfirmed, "could not remove the finished upgrade journal: %v", err)
		}
		r.say("%s is already the server's build %s; no agent service is installed", r.binary, serverVersion)
		return ExitOK
	}
	// After a recovered operation the running agent may still be the image
	// from before the swap, renamed but reported under the live path: only a
	// confirmed restart finishes that operation.
	if st, err := r.svc.Status(); r.recovered == "" && err == nil && st.State == winRunning && st.PID > 0 {
		if exe, ok := r.env.ProcExe(st.PID); ok && winSamePath(exe, r.binary) {
			r.say("up to date: the agent already runs the server's build %s", serverVersion)
			return ExitOK
		}
	}
	if r.opts.Check {
		r.say("%s is already the server's build %s; would restart the agent", r.binary, serverVersion)
		return ExitOK
	}
	want, err := r.dir.Hash(winLive)
	if err != nil {
		return r.fail(ExitRefused, "cannot read %s", r.binary)
	}
	if code := r.restartAndConfirm(want, serverVersion); code != ExitOK {
		// A recovered replace that does not confirm is restored, as the
		// interrupted run would have done.
		if j := r.recoveredJ; j != nil && j.Op == opReplace && j.Target == want && j.WantPrev != "" {
			return r.restore(want, j.WantPrev, "")
		}
		return r.fail(ExitUnconfirmed, "the agent did not confirm a restart; the binary was not touched (restart only)")
	}
	return ExitOK
}

func (r *winRun) confirmDisk(want, note string) int {
	if sum, err := r.dir.Hash(winLive); err != nil || sum != want {
		return r.fail(ExitUnconfirmed, "%s does not have the expected SHA-256 after the swap", r.binary)
	}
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

// restartAndConfirm restarts only the agent service and waits for the new
// agent: SCM reports it running as a pid other than the old one, the old pid
// is gone, that pid's image is the live path, the live file has the intended
// digest, and (for this design or later) agent.state names that pid and the
// intended version.
func (r *winRun) restartAndConfirm(want, wantVersion string) int {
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
	deadline := r.env.Now().Add(r.env.ConfirmTimeout)
	for {
		st, err := r.svc.Status()
		if err == nil && st.State == winRunning && st.PID > 0 && st.PID != oldPID && oldGone() {
			exeOK := true
			if exe, ok := r.env.ProcExe(st.PID); ok {
				exeOK = winSamePath(exe, r.binary)
			}
			if exeOK && r.agentStateMatches(st.PID, wantVersion) {
				if sum, err := r.dir.Hash(winLive); err == nil && sum == want {
					// Confirmed: the recorded operation, if any, is done.
					if err := winDone(r.dir); err != nil {
						r.fail(ExitUnconfirmed, "the agent restarted, but the finished upgrade journal could not be removed: %v", err)
						return ExitUnconfirmed
					}
					_, ver, _ := r.agentState()
					r.say("the agent restarted as pid %d, version %s", st.PID, ver)
					return ExitOK
				}
				return ExitUnconfirmed
			}
		}
		if r.env.Now().After(deadline) || r.ctx.Err() != nil {
			return ExitUnconfirmed
		}
		r.env.Sleep(500 * time.Millisecond)
	}
}

// agentState reads agent.state from the agent home: the pid and version the
// running agent wrote, as the service account. The file is untrusted: read
// without following a reparse point, size-bounded, the version checked.
func (r *winRun) agentState() (pid int, ver string, ok bool) {
	if r.home == "" {
		return 0, "", false
	}
	data, err := r.env.ReadFile(winJoin(r.home, "agent.state"), 64<<10)
	if err != nil {
		return 0, "", false
	}
	var st struct {
		PID     int    `json:"pid"`
		Version string `json:"version"`
	}
	if json.Unmarshal(data, &st) != nil {
		return 0, "", false
	}
	return st.PID, version.Untrusted(st.Version), true
}

// agentStateMatches: agent.state names pid and, when wantVersion is given,
// that version. A rollback or restore has no version to want (no binary is
// run to ask): its build is pinned by digest and the agent must still name
// its pid.
func (r *winRun) agentStateMatches(pid int, wantVersion string) bool {
	got, ver, ok := r.agentState()
	return ok && got == pid && (wantVersion == "" || ver == wantVersion)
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
	if code := r.restartAndConfirm(oldSum, oldVersion); code != ExitOK {
		return r.fail(ExitUnconfirmed, "the new agent did not start; the previous binary (%s) is back on disk but its restart was not confirmed", label(oldVersion, oldSum))
	}
	return r.fail(ExitRestored, "the new agent did not start; this machine runs the OLD version %s again", label(oldVersion, oldSum))
}

// rollback swaps agentsmith.exe and agentsmith.prev.exe, restarts and
// confirms. It needs no network and restores nothing by itself if that
// binary fails.
func (r *winRun) rollback() int {
	if r.recovered == opRollback || r.recovered == opRestore {
		return r.finishRecoveredRollback()
	}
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
	r.say("rolled back %s to %s", r.binary, label("", prevSum))
	if r.svc == nil {
		return r.confirmDisk(prevSum, "no agent service is installed; nothing was restarted")
	}
	if code := r.restartAndConfirm(prevSum, ""); code != ExitOK {
		return r.fail(ExitUnconfirmed, "the rolled-back agent did not confirm; %s is %s on disk", r.binary, label("", prevSum))
	}
	return ExitOK
}

// finishRecoveredRollback: this run finished an interrupted rollback or
// restore; that swap is the rollback asked for, so it never swaps again.
func (r *winRun) finishRecoveredRollback() int {
	sum, err := r.dir.Hash(winLive)
	if err != nil {
		return r.fail(ExitUnconfirmed, "cannot read %s", r.binary)
	}
	r.say("the interrupted %s is the rollback: %s is %s; not swapping again", r.recovered, r.binary, label("", sum))
	if r.svc == nil {
		return r.confirmDisk(sum, "no agent service is installed; nothing was restarted")
	}
	if code := r.restartAndConfirm(sum, ""); code != ExitOK {
		return r.fail(ExitUnconfirmed, "the rolled-back agent did not confirm; %s is %s on disk", r.binary, label("", sum))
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
