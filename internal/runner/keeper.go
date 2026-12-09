package runner

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/platform"
)

type Keeper struct {
	now   func() time.Time
	start func(string) error
	list  func(context.Context) ([]Process, error)
	alive func(context.Context, string) (bool, error)
	// wrappers finds a wrapper for the root by its command line, for one
	// whose pid record was never published (an agent stopped between
	// starting it and writing agentsmith.pid). Recognised only; never
	// signalled.
	wrappers func(context.Context, string) (bool, error)
	// euid and trust are seams for the ownership rules (SPEC §4).
	euid       func() int
	trust      func(string) error
	history    map[string]restartHistory
	rootWarned bool
}

type restartHistory struct {
	at        []time.Time
	failing   bool
	untrusted bool
}

func NewKeeper() *Keeper {
	return &Keeper{
		now: time.Now, start: startRunner, list: ListProcesses, alive: wrapperAlive,
		wrappers: wrapperInProcessList,
		euid:     os.Geteuid,
		trust:    func(path string) error { return config.SystemTrust().CheckPath(path) },
		history:  make(map[string]restartHistory),
	}
}

func (k *Keeper) Reconcile(ctx context.Context, home string, roots []Local) {
	// A root agent never executes runner files: they belong to the runner
	// account, and running them as root would cross that account boundary.
	if k.euid() == 0 {
		if !k.rootWarned {
			log.Print("agent runs as root: managed runners are observed only and never started; run the agent as the runner account (agentsmith service install agent --user USER)")
			k.rootWarned = true
		}
		clear(k.history)
		return
	}
	// Keeper off while the stored drain holds the machine (SPEC.md §3.4).
	// An agent.json that cannot be read starts nothing either. The start
	// history is kept through a drain.
	if cfg, err := config.Load(home); err != nil || cfg.Draining() {
		return
	}
	now := k.now()
	managed := make(map[string]bool)
	for i := range roots {
		r := &roots[i]
		root := ManagedRoot(home, filepath.Base(r.Root))
		if !r.Managed || r.Removing || root == "" || physicalRoot(r.Root) != physicalRoot(root) {
			continue
		}
		r.Root = root
		managed[root] = true
		if !r.Listener && ctx.Err() == nil {
			k.keepRunning(ctx, home, r, now)
		}
	}
	for root := range k.history {
		if !managed[root] {
			delete(k.history, root)
		}
	}
}

func (k *Keeper) keepRunning(ctx context.Context, home string, r *Local, now time.Time) {
	// Validate the whole path before creating the lock file beside the root
	// or running anything in it.
	if err := k.trust(r.Root); err != nil {
		r.Failing = true
		if history := k.history[r.Root]; !history.untrusted {
			history.untrusted = true
			k.history[r.Root] = history
			log.Printf("managed runner %s not started: %v", r.RootHash, err)
		}
		return
	}
	if history := k.history[r.Root]; history.untrusted {
		history.untrusted = false
		k.history[r.Root] = history
	}
	lock, err := lockRunner(home, filepath.Base(r.Root))
	if err != nil {
		return
	}
	defer lock.Close()

	// Recheck both sources while locked. Another agent may have started a
	// wrapper or a remove command may have changed the config since the scan.
	cfg, err := config.Load(home)
	if err != nil || cfg.Draining() || !slices.ContainsFunc(cfg.Managed, func(m config.Managed) bool {
		return m.Name == filepath.Base(r.Root) && m.State != config.Removing
	}) {
		return
	}
	if err := validateRunnerDir(r.Root); err != nil {
		return
	}
	alive, err := k.alive(ctx, r.Root)
	if err != nil {
		r.Failing = true
		log.Printf("could not verify managed runner %s", r.RootHash)
		return
	}
	if alive {
		return
	}
	key := physicalRoot(r.Root)
	processes, err := k.list(ctx)
	if err != nil || slices.ContainsFunc(processes, func(p Process) bool {
		return !p.Worker && !p.registration && physicalRoot(p.Root) == key
	}) {
		return
	}
	// A wrapper with no pid record: the previous agent was stopped (a forced
	// stop, a crash) after it started the wrapper and before it published the
	// record. Starting another would run two listeners for one runner.
	if running, err := k.wrappers(ctx, r.Root); err != nil || running {
		if err != nil {
			log.Printf("could not check for an unrecorded wrapper of managed runner %s", r.RootHash)
		}
		return
	}

	history := k.history[r.Root]
	for len(history.at) > 0 && now.Sub(history.at[0]) >= time.Hour {
		history.at = history.at[1:]
	}
	defer func() { k.history[r.Root] = history }()
	if history.failing || len(history.at) >= 5 {
		history.failing = true
		r.Failing = true
		return
	}
	history.at = append(history.at, now)
	if err := k.start(r.Root); err != nil {
		history.failing = len(history.at) == 5
		r.Failing = history.failing
		log.Printf("could not start managed runner %s", r.RootHash)
	}
}

func startRunner(root string) error {
	script := filepath.Join(root, "run.sh")
	if info, err := os.Lstat(script); err != nil || !info.Mode().IsRegular() {
		return errors.New("managed runner script is missing or invalid")
	}
	// Every directory on the way and the script itself are owned by this
	// account or root, with no foreign write access, so nobody else can swap
	// what the path below resolves to between this check and exec.
	if err := config.SystemTrust().CheckPath(script); err != nil {
		return err
	}

	output, err := platform.OpenNoFollow(filepath.Join(root, "agentsmith-run.log"),
		os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return err
	}
	defer output.Close()
	if info, err := output.Stat(); err != nil || !info.Mode().IsRegular() {
		return errors.New("managed runner log is not a regular file")
	}
	record, err := os.CreateTemp(root, ".agentsmith-pid-*")
	if err != nil {
		return err
	}
	defer record.Close()
	defer os.Remove(record.Name())

	cmd := exec.Command(script)
	cmd.Dir = root
	cmd.Env = runnerEnv()
	if err := platform.NewSession(cmd); err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = output, output
	// A nil Stdin connects the child to the null device.
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() {
		go func() { _ = cmd.Wait() }()
	}()
	// From here the record is published whatever happens to the agent's
	// context: startRunner takes none, and a SIGTERM only ends the loop
	// between ticks. Only a forced stop can land in this gap; the next keeper
	// then finds the wrapper by its command line (wrapperInProcessList).
	if publishHook != nil {
		if err := publishHook(cmd); err != nil {
			return err
		}
	}
	return saveWrapperPID(cmd, record, filepath.Join(root, pidFile))
}

// publishHook runs between starting a wrapper and publishing its pid record.
// Tests use it to stop there; it is nil otherwise.
var publishHook func(*exec.Cmd) error

// wrapperInProcessList reports whether ps shows a process whose command is
// root's run.sh or run-helper.sh (isWrapperCommand), whether or not its pid was
// recorded.
func wrapperInProcessList(ctx context.Context, root string) (bool, error) {
	out, err := platform.PSOutput(ctx, "-A", "-ww", "-o", "args=")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if isWrapperCommand(root, strings.TrimSpace(line)) {
			return true, nil
		}
	}
	return false, nil
}

func saveWrapperPID(cmd *exec.Cmd, record *os.File, path string) (err error) {
	defer func() {
		if err != nil && !errors.Is(err, syscall.ESRCH) {
			_ = killStartedGroup(cmd)
		}
	}()
	pid := cmd.Process.Pid
	info, err := kernelProcess(pid)
	if err != nil {
		return err
	}
	if err := json.NewEncoder(record).Encode(wrapperPID{PID: pid, Start: info.start}); err != nil {
		return err
	}
	if err := record.Close(); err != nil {
		return err
	}
	return os.Rename(record.Name(), path)
}

func runnerEnv() []string {
	env := make([]string, 0)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "HOME", "USER", "LOGNAME", "PATH", "LANG", "LANGUAGE", "TZ", "TMPDIR",
			"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
			"SSL_CERT_FILE", "SSL_CERT_DIR":
			env = append(env, entry)
		default:
			if strings.HasPrefix(key, "LC_") {
				env = append(env, entry)
			}
		}
	}
	return env
}
