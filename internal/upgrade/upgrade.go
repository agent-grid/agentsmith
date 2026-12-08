// Package upgrade implements `agentsmith upgrade` (SPEC.md §9.1): make the
// agent binary on this machine the server's own build, then restart only the
// agent service. It never enrolls and never writes agent.json.
package upgrade

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/platform"
	"github.com/agent-grid/agentsmith/internal/service"
	"github.com/agent-grid/agentsmith/internal/version"
)

// Exit codes (SPEC.md §9.1).
const (
	ExitOK          = 0 // upgraded, restarted or already up to date, and confirmed
	ExitRefused     = 1 // refused, or failed before anything changed
	ExitUsage       = 2
	ExitRestored    = 3 // the new binary did not start; the previous one is restored and confirmed
	ExitUnconfirmed = 4 // not confirmed and not restored, or the restore could not be confirmed
)

const maxBinary = 256 << 20

const usage = `usage: agentsmith upgrade [--server URL [--allow-http]] [--check] [--allow-downgrade] [--sha256 HEX] [--force] [--binary PATH] [--user USER]
       agentsmith upgrade --rollback [--force] [--binary PATH] [--user USER]`

// Options are the command-line flags.
type Options struct {
	Server         string
	AllowHTTP      bool
	Check          bool
	AllowDowngrade bool
	SHA256         string
	Force          bool
	Binary         string
	User           string
	Rollback       bool
}

// Main runs `agentsmith upgrade` and returns the process exit code.
func Main(args []string, stdout, stderr io.Writer) int {
	opts, err := parseFlags(args)
	if err != nil {
		fmt.Fprintln(stderr, usage)
		return ExitUsage
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return Run(ctx, DefaultEnv(stdout, stderr), opts)
}

var hexDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

func parseFlags(args []string) (Options, error) {
	var o Options
	fl := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	fl.StringVar(&o.Server, "server", "", "")
	fl.BoolVar(&o.AllowHTTP, "allow-http", false, "")
	fl.BoolVar(&o.Check, "check", false, "")
	fl.BoolVar(&o.AllowDowngrade, "allow-downgrade", false, "")
	fl.StringVar(&o.SHA256, "sha256", "", "")
	fl.BoolVar(&o.Force, "force", false, "")
	fl.StringVar(&o.Binary, "binary", "", "")
	fl.StringVar(&o.User, "user", "", "")
	fl.BoolVar(&o.Rollback, "rollback", false, "")
	if err := fl.Parse(args); err != nil || fl.NArg() != 0 {
		return o, errors.New("usage")
	}
	o.SHA256 = strings.ToLower(o.SHA256)
	if o.SHA256 != "" && !hexDigest.MatchString(o.SHA256) {
		return o, errors.New("usage")
	}
	if o.Rollback && (o.Server != "" || o.AllowHTTP || o.Check || o.AllowDowngrade || o.SHA256 != "") {
		return o, errors.New("usage")
	}
	if o.AllowHTTP && o.Server == "" {
		return o, errors.New("usage")
	}
	return o, nil
}

// run is one upgrade or rollback.
type run struct {
	ctx       context.Context
	env       *Env
	opts      Options
	unit      *service.AgentUnit
	mgr       Manager
	binary    string // live path
	live      string // base name
	dir       *protectedDir
	cfg       *config.Config // agent.json, when readable
	recovered string         // the journaled op this run finished, if any
}

// packageGuard runs before every change to the binary (replace, restore,
// rollback). Restart-only changes no byte, so a package-owned file at the
// manifest's digest is only restarted (design review R2/F6).
func (r *run) packageGuard() error {
	if r.env.PackageOwned(r.binary) {
		return fmt.Errorf("%s belongs to a package manager; upgrade it with that package manager", r.binary)
	}
	return nil
}

func (r *run) say(format string, a ...any) {
	fmt.Fprintf(r.env.Out, "agentsmith upgrade: "+format+"\n", a...)
}
func (r *run) fail(code int, format string, a ...any) int {
	fmt.Fprintf(r.env.Err, "agentsmith upgrade: "+format+"\n", a...)
	return code
}

// Run performs `agentsmith upgrade` with opts against env.
func Run(ctx context.Context, env *Env, opts Options) int {
	r := &run{ctx: ctx, env: env, opts: opts}
	if env.GOOS == "windows" {
		// The Windows flow (SCM restart, rename swap) is not in this build.
		return r.fail(ExitRefused, "agentsmith upgrade is not available on Windows yet; it arrives with the next release. Nothing changed")
	}
	if code, ok := r.locate(); !ok {
		return code
	}
	dir, err := openProtected(filepath.Dir(r.binary), env.Trust, env.Hook)
	if err != nil {
		return r.fail(ExitRefused, "%v", err)
	}
	defer dir.Close()
	r.dir, r.live = dir, filepath.Base(r.binary)

	// An interrupted swap is finished first, before any decision (F4).
	if op, err := dir.recoverSwap(r.live); err != nil {
		return r.fail(ExitUnconfirmed, "%v; nothing else was changed", err)
	} else if op != "" {
		r.recovered = op
		r.say("finished an interrupted %s", op)
	}
	if _, err := dir.trustedEntry(r.live, env.Owner); err != nil {
		return r.fail(ExitRefused, "%v", err)
	}
	if r.mgr != nil {
		if err := r.mgr.Preflight(ctx); err != nil {
			return r.fail(ExitRefused, "%v", err)
		}
	}
	r.loadAgentConfig()
	if r.opts.Rollback {
		return r.rollback()
	}
	return r.upgrade()
}

// locate finds the binary and the agent service (SPEC §9.1 step 1).
func (r *run) locate() (int, bool) {
	env, opts := r.env, r.opts
	var caller *user.User
	if env.Euid == 0 {
		name := opts.User
		if name == "" {
			name = env.SudoUser
		}
		if name != "" {
			u, err := env.LookupUser(name)
			if err != nil {
				return r.fail(ExitRefused, "could not look up user %q", name), false
			}
			caller = u
		}
	} else {
		u, err := env.CurrentUser()
		if err != nil {
			return r.fail(ExitRefused, "could not look up the current user"), false
		}
		if opts.User != "" && opts.User != u.Username {
			return r.fail(ExitRefused, "selecting another user requires root"), false
		}
		caller = u
	}
	unit, err := env.Find(caller)
	if err != nil {
		return r.fail(ExitRefused, "%v", err), false
	}
	binary := opts.Binary
	if binary != "" {
		resolved, err := filepath.EvalSymlinks(binary)
		if err != nil {
			return r.fail(ExitRefused, "cannot resolve %s", binary), false
		}
		binary = resolved
	}
	switch {
	case unit != nil && unit.System && env.Euid != 0:
		return r.fail(ExitRefused, "the agent runs as a system service; run: sudo agentsmith upgrade --server URL"), false
	case unit != nil && !unit.System && env.Euid == 0:
		// A user unit is written by the account that runs CI jobs, so root
		// never takes the path to replace from it: the path is --binary or
		// this executable, it must be named agentsmith, and the unit must
		// name that same file (SPEC §9.1 step 1). The unit's path is not
		// printed by root.
		if binary == "" {
			binary = env.Executable
			if resolved, err := filepath.EvalSymlinks(binary); err == nil {
				binary = resolved
			}
		}
		if filepath.Base(binary) != "agentsmith" {
			return r.fail(ExitRefused, "as root the binary to replace must be named agentsmith; pass --binary PATH (the installed agentsmith)"), false
		}
		if unit.Binary != binary {
			return r.fail(ExitRefused, "the user's agent service does not run %s; root replaces only the file named with --binary when the user's unit names that same file. Reinstall the service with `agentsmith service install agent`, or run the upgrade as %s", binary, unit.Account), false
		}
		r.unit, r.mgr = unit, env.NewManager(unit)
	case unit != nil:
		if binary != "" && binary != unit.Binary {
			return r.fail(ExitRefused, "--binary names another file than the agent service runs (%s)", unit.Binary), false
		}
		binary = unit.Binary
		r.unit, r.mgr = unit, env.NewManager(unit)
	default:
		if binary == "" {
			binary = env.Executable
		}
		// Without a unit nothing names the installed file, so never guess: a
		// downloaded agentsmith-<os>-<arch> run from a temp dir is not it.
		if filepath.Base(binary) != "agentsmith" {
			if opts.Binary == "" {
				return r.fail(ExitUsage, "no agent service names the binary to replace; pass --binary PATH (the installed agentsmith)"), false
			}
			return r.fail(ExitRefused, "the binary to replace must be named agentsmith"), false
		}
	}
	if env.Euid != 0 {
		if err := platform.Access(filepath.Dir(binary), 0x2 /* W_OK */); err != nil {
			return r.fail(ExitRefused, "%s is not writable; run: sudo agentsmith upgrade --server URL", filepath.Dir(binary)), false
		}
	}
	r.binary = binary
	return 0, true
}

// loadAgentConfig reads agent.json from the service's agent home. As root it
// is untrusted input; an unreadable file counts as draining (fail closed).
func (r *run) loadAgentConfig() {
	home := ""
	owner := r.env.Owner
	switch {
	case r.unit != nil:
		home, owner = r.unit.Home, r.unit.AccountUID
	case r.env.Euid != 0:
		home, _ = config.Home()
	}
	if home == "" {
		return
	}
	data, err := service.ReadUntrusted(filepath.Join(home, "agent.json"), owner, 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var cfg config.Config
	if err == nil && json.Unmarshal(data, &cfg) == nil {
		r.cfg = &cfg
	}
}

// draining reads agent.json again on every call, so a drain stored while the
// upgrade runs is seen before the next swap or start (design review R2/F5).
// Without a service nothing starts, so nothing is draining. An unreadable
// file counts as draining: the guard fails closed.
func (r *run) draining() bool {
	if r.unit == nil {
		return false
	}
	data, err := service.ReadUntrusted(filepath.Join(r.unit.Home, "agent.json"), r.unit.AccountUID, 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	var cfg config.Config
	if err != nil || json.Unmarshal(data, &cfg) != nil {
		return true
	}
	return cfg.Draining()
}

// drainGuard (design review F5) runs before every agent start under the
// upgrader: on a draining machine the binary that will run must support the
// persisted drain, or the operator must pass --force.
func (r *run) drainGuard(bin string) error {
	if r.opts.Force || !r.draining() {
		return nil
	}
	if r.supports(bin, version.FeatureDrain) {
		return nil
	}
	return errors.New("this machine is draining and that binary does not support drain, so it would start runners; undrain first, or pass --force")
}

func (r *run) supports(bin, feature string) bool {
	out, err := r.env.RunBinary(r.ctx, bin, []string{"version", "--features"}, r.unit)
	return err == nil && version.Has(version.ParseFeatures(out), feature)
}

// modern reports whether bin is this design or later (it writes agent.state).
func (r *run) modern(bin string) bool {
	out, err := r.env.RunBinary(r.ctx, bin, []string{"version", "--features"}, r.unit)
	return err == nil && strings.HasPrefix(strings.TrimSpace(out), "features:")
}

func (r *run) installedVersion(bin string) (string, error) {
	out, err := r.env.RunBinary(r.ctx, bin, []string{"version"}, r.unit)
	if err != nil {
		return "", err
	}
	v, ok := strings.CutPrefix(strings.TrimSpace(out), "agentsmith ")
	if !ok {
		return "", errors.New("unexpected version output")
	}
	return version.Untrusted(strings.TrimSpace(v)), nil
}

func (r *run) upgrade() int {
	env, opts := r.env, r.opts
	var serverURL string
	allowHTTP := opts.AllowHTTP
	switch {
	case env.Euid == 0:
		// agent.json is writable by the account that runs CI jobs: root takes
		// neither the address, nor the HTTP approval, nor a digest from it.
		if opts.Server == "" {
			return r.fail(ExitUsage, "as root, --server URL is required")
		}
		serverURL = opts.Server
	case r.cfg != nil:
		serverURL, allowHTTP = r.cfg.ServerURL, r.cfg.AllowHTTP
		if opts.Server != "" {
			allowHTTP = allowHTTP || opts.AllowHTTP
		}
	default:
		serverURL = opts.Server
	}
	if serverURL == "" {
		return r.fail(ExitRefused, "no server: this machine is not enrolled; pass --server URL")
	}
	base, err := serverBase(serverURL, allowHTTP)
	if err != nil {
		return r.fail(ExitRefused, "%v", err)
	}
	if opts.Server != "" {
		given, err := serverBase(opts.Server, allowHTTP)
		if err != nil {
			return r.fail(ExitRefused, "%v", err)
		}
		if r.cfg != nil && r.cfg.ServerURL != "" {
			enrolled, err := serverBase(r.cfg.ServerURL, true)
			if err != nil || !sameServer(given, enrolled) {
				return r.fail(ExitRefused, "--server is not the server this machine is enrolled with; upgrade follows the enrolled server")
			}
		}
		base = given
	}

	client := env.HTTP(allowHTTP)
	m, err := fetchManifest(r.ctx, client, base)
	if err != nil {
		return r.fail(ExitRefused, "%v", err)
	}
	name := "agentsmith-" + env.GOOS + "-" + env.GOARCH
	var file *api.ManifestFile
	for i := range m.Files {
		if m.Files[i].Name == name {
			file = &m.Files[i]
		}
	}
	want := ""
	if file != nil {
		want = strings.ToLower(file.SHA256)
	}
	serverVersion := version.Untrusted(m.Version)
	// --sha256 is checked first, on every path.
	if opts.SHA256 != "" && opts.SHA256 != want {
		return r.fail(ExitRefused, "the server's %s does not have the SHA-256 given with --sha256; nothing changed", name)
	}
	if m.Dist != api.DistCurrent {
		return r.fail(ExitRefused, "the server's dist/ is %s, so it offers no binary to upgrade to; nothing changed", version.Untrusted(m.Dist))
	}
	if file == nil || !hexDigest.MatchString(want) || file.Size <= 0 || file.Size > maxBinary {
		return r.fail(ExitRefused, "the server offers no %s; nothing changed", name)
	}

	liveEntry, err := r.dir.trustedEntry(r.live, env.Owner)
	if err != nil {
		return r.fail(ExitRefused, "%v", err)
	}
	if liveEntry.sha256 == want {
		return r.restartOnly(serverVersion)
	}

	installed, err := r.installedVersion(r.binary)
	if err != nil {
		installed = version.Invalid
	}
	if installed == version.Invalid && !opts.Force {
		// The file did not answer `version` like an agentsmith binary, so it
		// may not be one: no downgrade rule can apply and no flag but an
		// explicit --force replaces it.
		return r.fail(ExitRefused, "%s did not answer `version` like an agentsmith binary; nothing changed. Check that this is the installed agent", r.binary)
	}
	// Only a server build older than the installed one needs
	// --allow-downgrade. Builds stamped with a bare commit cannot be ordered;
	// they proceed, because the bytes are pinned by the manifest's SHA-256
	// (and --sha256 when given).
	rel := version.Compare(installed, serverVersion)
	switch rel {
	case version.Newer:
		if !opts.AllowDowngrade {
			return r.fail(ExitRefused, "the server's build (%s) is older than the installed one (%s); pass --allow-downgrade to install it anyway", serverVersion, installed)
		}
		if r.draining() && !opts.Force {
			return r.fail(ExitRefused, "this machine is draining; --allow-downgrade needs --force here")
		}
	case version.Older:
	default:
		r.say("the order of %s and %s is unknown; the download's integrity is proven by its SHA-256", installed, serverVersion)
	}
	if err := r.packageGuard(); err != nil {
		return r.fail(ExitRefused, "%v", err)
	}
	if opts.Check {
		r.say("would replace %s (%s) with the server's build %s, then restart the agent", r.binary, installed, serverVersion)
		return ExitOK
	}

	staged, code := r.stage(client, base, file, want, serverVersion)
	if code != ExitOK {
		return code
	}
	prevSum := ""
	if e, err := r.dir.trustedEntry(r.live+".prev", env.Owner); err == nil {
		prevSum = e.sha256
	}
	// The old inode becomes agentsmith.prev: strip setuid, setgid and sticky.
	if liveEntry.info.Mode()&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != 0 {
		if err := r.dir.root.Chmod(r.live, 0755); err != nil {
			r.dir.root.Remove(staged)
			return r.fail(ExitRefused, "could not normalise the mode of %s", r.binary)
		}
	}
	if env.Euid == 0 {
		uid, gid, ok := platform.FileOwner(liveEntry.info)
		if !ok {
			r.dir.root.Remove(staged)
			return r.fail(ExitRefused, "could not set the owner of the new binary")
		}
		if err := r.dir.root.Lchown(staged, int(uid), int(gid)); err != nil {
			r.dir.root.Remove(staged)
			return r.fail(ExitRefused, "could not set the owner of the new binary")
		}
	}
	// Drain is read again immediately before the swap.
	if err := r.drainGuard(filepath.Join(r.dir.path, staged)); err != nil {
		r.dir.root.Remove(staged)
		return r.fail(ExitRefused, "%v; nothing changed", err)
	}
	j := &journal{Op: opReplace, Live: liveEntry.sha256, Prev: prevSum, Target: want, WantPrev: liveEntry.sha256, Temps: []string{staged}}
	if err := r.dir.swap(j, r.live); err != nil {
		return r.fail(ExitUnconfirmed, "the swap stopped: %v. %s names a complete binary; run agentsmith upgrade again to finish it", err, r.binary)
	}
	r.say("replaced %s with %s (previous kept as %s.prev)", r.binary, serverVersion, r.live)
	if r.mgr == nil {
		return r.confirmDisk(want, "no agent service is installed; nothing was restarted")
	}
	if code := r.restartAndConfirm(want, serverVersion); code == ExitOK {
		return ExitOK
	}
	return r.restore(want, liveEntry.sha256, installed)
}

// restartOnly: the installed file already has the manifest's digest. Nothing
// is replaced, and this run owns no backup.
func (r *run) restartOnly(serverVersion string) int {
	if r.mgr == nil {
		r.say("%s is already the server's build %s; no agent service is installed", r.binary, serverVersion)
		return ExitOK
	}
	if pid, err := r.mgr.MainPID(r.ctx); err == nil && pid > 0 && r.runsLiveFile(pid) {
		r.say("up to date: the agent already runs the server's build %s", serverVersion)
		return ExitOK
	}
	if err := r.drainGuard(r.binary); err != nil {
		return r.fail(ExitRefused, "%v; nothing changed", err)
	}
	if r.opts.Check {
		r.say("%s is already the server's build %s; would restart the agent", r.binary, serverVersion)
		return ExitOK
	}
	want, err := r.dir.hashEntry(r.live)
	if err != nil {
		return r.fail(ExitRefused, "%v", err)
	}
	if code := r.restartAndConfirm(want.sha256, serverVersion); code != ExitOK {
		return r.fail(ExitUnconfirmed, "the agent did not confirm a restart; the binary was not touched (restart only)")
	}
	return ExitOK
}

// runsLiveFile reports whether pid executes the inode now at the live path.
func (r *run) runsLiveFile(pid int) bool {
	if r.env.GOOS != "linux" {
		return false
	}
	a, err := os.Stat(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return false
	}
	b, err := r.dir.root.Stat(r.live)
	return err == nil && os.SameFile(a, b)
}

// stage downloads (or copies) the binary into a fresh 0600 file in the
// binary's directory, verifies its digest, makes it executable and runs its
// `version`.
func (r *run) stage(client *http.Client, base *url.URL, file *api.ManifestFile, want, serverVersion string) (string, int) {
	name := randomName(tempPrefix)
	f, err := platform.RootOpenNoFollow(r.dir.root, name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", r.fail(ExitRefused, "could not create a staged file in %s", r.dir.path)
	}
	cleanup := func() { f.Close(); r.dir.root.Remove(name) }
	src, err := r.source(client, base, file, want)
	if err != nil {
		cleanup()
		return "", r.fail(ExitRefused, "%v; nothing changed", err)
	}
	n, err := io.Copy(f, io.LimitReader(src, file.Size+1))
	src.Close()
	if err != nil || n != file.Size {
		cleanup()
		return "", r.fail(ExitRefused, "the download is not %d bytes; nothing changed", file.Size)
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return "", r.fail(ExitRefused, "could not write the staged file")
	}
	f.Close()
	e, err := r.dir.hashEntry(name)
	if err != nil || e.sha256 != want {
		r.dir.root.Remove(name)
		return "", r.fail(ExitRefused, "the download does not match the manifest's SHA-256; nothing changed")
	}
	if err := r.dir.root.Chmod(name, 0755); err != nil {
		r.dir.root.Remove(name)
		return "", r.fail(ExitRefused, "could not make the staged file executable")
	}
	if err := r.dir.recheck(); err != nil {
		r.dir.root.Remove(name)
		return "", r.fail(ExitRefused, "%v", err)
	}
	got, err := r.installedVersion(filepath.Join(r.dir.path, name))
	if err != nil || got != serverVersion {
		r.dir.root.Remove(name)
		return "", r.fail(ExitRefused, "the downloaded binary does not report the server's version %s; nothing changed", serverVersion)
	}
	return name, ExitOK
}

// source is the running upgrade binary when it already has the digest (the
// installer's protected copy), else the download.
func (r *run) source(client *http.Client, base *url.URL, file *api.ManifestFile, want string) (io.ReadCloser, error) {
	if exe, err := os.Open(r.env.Executable); err == nil {
		h := sha256.New()
		_, copyErr := io.Copy(h, io.LimitReader(exe, maxBinary+1))
		exe.Close()
		if copyErr == nil && hex.EncodeToString(h.Sum(nil)) == want {
			return os.Open(r.env.Executable)
		}
	}
	return get(r.ctx, client, base, "/dl/"+file.Name)
}

func (r *run) confirmDisk(want, note string) int {
	e, err := r.dir.hashEntry(r.live)
	if err != nil || e.sha256 != want {
		return r.fail(ExitUnconfirmed, "%s does not have the expected SHA-256 after the swap", r.binary)
	}
	r.say("%s", note)
	return ExitOK
}

// restartAndConfirm restarts only the agent service and waits for the new
// agent: a main pid other than the old one, the old pid gone (a quiescent
// stop), its executable the live path where the OS shows it, the live file
// at the intended digest, and for this design or later agent.state with that
// pid and version.
func (r *run) restartAndConfirm(want, wantVersion string) int {
	// Drain is read again immediately before every start.
	if err := r.drainGuard(r.binary); err != nil {
		r.fail(ExitUnconfirmed, "%v; the agent was not restarted", err)
		return ExitUnconfirmed
	}
	oldPID, _ := r.mgr.MainPID(r.ctx)
	forced, err := r.mgr.Restart(r.ctx, oldPID)
	if err != nil {
		r.fail(ExitUnconfirmed, "%v", err)
		return ExitUnconfirmed
	}
	if forced {
		r.say("the agent did not stop within the stop timeout; the stop was forced")
	}
	modern := r.modern(r.binary)
	deadline := r.env.Now().Add(r.env.ConfirmTimeout)
	for {
		pid, err := r.mgr.MainPID(r.ctx)
		if err == nil && pid > 0 && pid != oldPID && (oldPID <= 0 || !r.env.Alive(oldPID)) {
			exeOK := true
			if path, ok := r.env.ProcExe(pid); ok {
				exeOK = path == r.binary
			}
			stateOK := !modern || r.agentStateMatches(pid, wantVersion)
			if exeOK && stateOK {
				e, err := r.dir.hashEntry(r.live)
				if err == nil && e.sha256 == want {
					if !modern {
						r.say("confirmed by the service manager alone (the installed binary predates agent.state)")
					}
					r.say("the agent restarted as pid %d", pid)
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

// agentStateMatches reads <home>/agent.state (keys pid and version) as
// untrusted input.
func (r *run) agentStateMatches(pid int, wantVersion string) bool {
	data, err := service.ReadUntrusted(filepath.Join(r.unit.Home, "agent.state"), r.unit.AccountUID, 64<<10)
	if err != nil {
		return false
	}
	var st struct {
		PID     int    `json:"pid"`
		Version string `json:"version"`
	}
	if json.Unmarshal(data, &st) != nil {
		return false
	}
	return st.PID == pid && version.Untrusted(st.Version) == wantVersion
}

// restore puts the previous binary back after the new one did not confirm.
func (r *run) restore(newSum, oldSum, oldVersion string) int {
	prev := r.live + ".prev"
	e, err := r.dir.trustedEntry(prev, r.env.Owner)
	if err != nil || e.sha256 != oldSum {
		return r.fail(ExitUnconfirmed, "the new agent did not start and %s is not the previous binary, so nothing was restored. %s is the new build; check whether an agent is running", prev, r.binary)
	}
	if err := r.packageGuard(); err != nil {
		return r.fail(ExitUnconfirmed, "the new agent did not start and %v, so nothing was restored", err)
	}
	if !r.opts.Force && r.draining() && !r.supports(filepath.Join(r.dir.path, prev), version.FeatureDrain) {
		return r.fail(ExitUnconfirmed, "the new agent did not confirm and this machine is draining: the previous binary does not support drain, so it was not restored. %s is the new build. Undrain, upgrade again, or run agentsmith upgrade --rollback --force", r.binary)
	}
	j := &journal{Op: opRestore, Live: newSum, Prev: oldSum, Target: oldSum}
	if err := r.dir.swap(j, r.live); err != nil {
		return r.fail(ExitUnconfirmed, "restoring the previous binary stopped: %v; run agentsmith upgrade --rollback", err)
	}
	if code := r.restartAndConfirm(oldSum, oldVersion); code != ExitOK {
		return r.fail(ExitUnconfirmed, "the new agent did not start; the previous binary (%s) is back on disk but its restart was not confirmed", oldVersion)
	}
	return r.fail(ExitRestored, "the new agent did not start; this machine runs the OLD version %s again", oldVersion)
}

// rollback swaps the binary and agentsmith.prev, restarts and confirms. It
// restores nothing by itself if that binary fails.
func (r *run) rollback() int {
	if r.recovered == opRollback || r.recovered == opRestore {
		return r.finishRecoveredRollback()
	}
	if err := r.packageGuard(); err != nil {
		return r.fail(ExitRefused, "%v", err)
	}
	prev := r.live + ".prev"
	pe, err := r.dir.trustedEntry(prev, r.env.Owner)
	if errors.Is(err, fs.ErrNotExist) {
		return r.fail(ExitRefused, "there is no %s to roll back to", filepath.Join(r.dir.path, prev))
	}
	if err != nil {
		return r.fail(ExitRefused, "%v", err)
	}
	if pe.info.Mode().Perm() != 0755 {
		return r.fail(ExitRefused, "%s must have mode 0755", prev)
	}
	le, err := r.dir.trustedEntry(r.live, r.env.Owner)
	if err != nil {
		return r.fail(ExitRefused, "%v", err)
	}
	if r.mgr != nil {
		if err := r.drainGuard(filepath.Join(r.dir.path, prev)); err != nil {
			return r.fail(ExitRefused, "%v; nothing changed", err)
		}
	}
	prevVersion, _ := r.installedVersion(filepath.Join(r.dir.path, prev))
	j := &journal{Op: opRollback, Live: le.sha256, Prev: pe.sha256, Target: pe.sha256, WantPrev: le.sha256}
	if err := r.dir.swap(j, r.live); err != nil {
		return r.fail(ExitUnconfirmed, "the rollback stopped: %v; run agentsmith upgrade --rollback again to finish it", err)
	}
	r.say("rolled back %s to %s", r.binary, prevVersion)
	if r.mgr == nil {
		return r.confirmDisk(pe.sha256, "no agent service is installed; nothing was restarted")
	}
	if code := r.restartAndConfirm(pe.sha256, prevVersion); code != ExitOK {
		return r.fail(ExitUnconfirmed, "the rolled-back agent did not confirm; %s is %s on disk", r.binary, prevVersion)
	}
	return ExitOK
}

// finishRecoveredRollback: this run finished an interrupted rollback (or
// restore) under the lock. That swap is the rollback the operator asked for,
// so it is never swapped again: the agent is restarted on the binary now
// live and confirmed (design review R2/F4).
func (r *run) finishRecoveredRollback() int {
	le, err := r.dir.trustedEntry(r.live, r.env.Owner)
	if err != nil {
		return r.fail(ExitUnconfirmed, "%v", err)
	}
	ver, _ := r.installedVersion(r.binary)
	r.say("the interrupted %s is the rollback: %s is %s; not swapping again", r.recovered, r.binary, ver)
	if r.mgr == nil {
		return r.confirmDisk(le.sha256, "no agent service is installed; nothing was restarted")
	}
	if code := r.restartAndConfirm(le.sha256, ver); code != ExitOK {
		return r.fail(ExitUnconfirmed, "the rolled-back agent did not confirm; %s is %s on disk", r.binary, ver)
	}
	return ExitOK
}
