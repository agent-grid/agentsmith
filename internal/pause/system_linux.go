package pause

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/runner"
)

const (
	systemctl  = "/usr/bin/systemctl"
	busctl     = "/usr/bin/busctl"
	systemdRun = "/usr/bin/systemd-run"
	sudo       = "/usr/bin/sudo"
	idProgram  = "/usr/bin/id"

	cgroups     = "/sys/fs/cgroup"
	commandTime = 15 * time.Second // for one of these programs
	gateTime    = 10 * time.Second // for the owner's
	lockTime    = 30 * time.Second
	maxGate     = 64 << 20
)

// cleanEnv is all that any program started here gets.
var cleanEnv = []string{"LC_ALL=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin"}

var procfs = os.DirFS("/proc")

// linux is the real machine.
type linux struct{ store }

func newLinux() linux {
	trust := config.SystemTrust()
	trust.EUID = 0
	return linux{store{dir: stateDir, run: holdDir, trust: trust, wait: lockTime}}
}

// run starts one of the programs above, without a shell. What it prints on an
// error may name units or accounts, so it is not in the error. Nothing that it
// leaves behind is waited for: the lock is held all the time.
func run(program string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandTime)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Env, cmd.Dir, cmd.WaitDelay = cleanEnv, "/", time.Second
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("%s: %w", filepath.Base(program), errors.Join(err, ctx.Err()))
	}
	return string(out), nil
}

func (linux) Boot() string          { return runner.BootHash() }
func (linux) Now() time.Time        { return time.Now() }
func (linux) Sleep(d time.Duration) { time.Sleep(d) }

func (linux) Uptime() (time.Duration, error) {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, err
	}
	s, err := readUptime(data)
	return time.Duration(s * float64(time.Second)), err
}

func (l linux) Owner() (owner, error) {
	data, err := readOwned(l.trust, ownerPath, maxOwnerFile)
	if err != nil {
		return owner{}, err
	}
	return parseOwner(data)
}

func (linux) Version() (int, error) {
	out, err := run(systemctl, "show", "--property=Version")
	if err != nil {
		return 0, err
	}
	return parseVersion(out)
}

func (linux) Units(listed ...string) (map[string]unit, error) {
	out, err := run(systemctl, append([]string{"show", "--all", "--no-pager", "--property=" + unitProperties, "*.service"}, listed...)...)
	if err != nil {
		return nil, err
	}
	units, err := parseUnits([]byte(out))
	if err != nil {
		return nil, err
	}
	// All services, not only those of runners: asked for a pattern, systemctl
	// fails when nothing matches, and that must not look like a real failure.
	out, err = run(systemctl, "list-unit-files", "--type=service", "--full", "--no-legend", "--no-pager", "--plain")
	if err != nil {
		return nil, err
	}
	addInstalled(units, out)
	return units, nil
}

func (linux) Show(names ...string) (map[string]unit, error) {
	// After the two dashes a name such as -.mount is no option.
	out, err := run(systemctl, append([]string{"show", "--all", "--no-pager", "--property=" + unitProperties, "--"}, names...)...)
	if err != nil {
		return nil, err
	}
	return parseUnits([]byte(out))
}

func (linux) Procs() ([]proc, error) { return readProcs(procfs) }

func (linux) Frozen(cgroup string) (bool, error) {
	return readEvent(os.DirFS(cgroups), cgroup, "frozen")
}

func (linux) Alive(cgroup string) (bool, error) {
	return readEvent(os.DirFS(cgroups), cgroup, "populated")
}

// Kill needs Linux 5.14.
func (linux) Kill(cgroup string) error { return kill(cgroups, cgroup) }

func kill(root, cgroup string) error {
	f, err := os.OpenFile(filepath.Join(root, cgroup, "cgroup.kill"), os.O_WRONLY, 0)
	if err == nil {
		_, err = f.WriteString("1")
		err = errors.Join(err, f.Close())
	}
	var in *fs.PathError
	if errors.As(err, &in) { // the path names the service
		return fmt.Errorf("cgroup.kill: %w", in.Err)
	}
	return err
}

func (linux) Account(name string, gids []int) (account, error) {
	if !accountRE.MatchString(name) {
		return account{}, errors.New("not a plain account name")
	}
	uid, err := run(idProgram, "-u", name)
	if err != nil {
		return account{}, err
	}
	groups, err := run(idProgram, "-G", name)
	if err != nil {
		return account{}, err
	}
	names, err := run(idProgram, "-Gn", name)
	if err != nil {
		return account{}, err
	}
	a := account{GIDs: gids, Groups: strings.Fields(names)}
	if a.UID, err = strconv.Atoi(strings.TrimSpace(uid)); err != nil {
		return account{}, errors.New("id: not in the known form")
	}
	for _, field := range strings.Fields(groups) {
		gid, err := strconv.Atoi(field)
		if err != nil {
			return account{}, errors.New("id: not in the known form")
		}
		a.GIDs = append(a.GIDs, gid)
	}
	for _, gid := range gids {
		if g, err := user.LookupGroupId(strconv.Itoa(gid)); err == nil {
			a.Groups = append(a.Groups, g.Name)
		}
	}
	// Its exit code differs between versions, what it says does not. A program
	// that could not run has said nothing, which is an error too.
	out, _ := run(sudo, "-n", "-l", "-U", name)
	a.Sudo, a.Rules, err = parseSudo(out)
	return a, err
}

func (linux) Freeze(service string) error { return control("freeze", service) }
func (linux) Thaw(service string) error   { return control("thaw", service) }
func (linux) Start(service string) error  { return control("start", service) }

func (linux) Off(service string) error {
	return errors.Join(control("stop", service), control("reset-failed", service))
}

func control(verb, unit string) error {
	_, err := run(systemctl, "--quiet", verb, unit)
	return err
}

func timerUnit(id string) string { return Name + "-" + id }

func (l linux) SetTimer(p pause, after time.Duration) error {
	// The timer runs that file as root, so it must be this program and root's.
	if exe, err := os.Executable(); err != nil || exe != Path || l.trust.CheckPath(Path) != nil {
		return errors.New("this program is not at its place, or not root's alone")
	}
	seconds := func(d time.Duration) string { return strconv.Itoa(int(d.Seconds())) + "s" }
	_, err := run(systemdRun, "--quiet", "--collect", "--unit="+timerUnit(p.ID), "--description="+Name+" "+expireArg+" "+p.ID,
		"--on-active="+seconds(after), "--on-unit-inactive="+seconds(retryEvery), "--timer-property=AccuracySec=1s",
		Path, expireArg, p.forTimer())
	return err
}

func (linux) StopTimer(id string) error { return control("stop", timerUnit(id)+".timer") }

func (l linux) GateSum(program string) (string, error) {
	f, sum, err := l.gate(program)
	if err != nil {
		return "", err
	}
	return sum, f.Close()
}

func (l linux) gate(program string) (*os.File, string, error) {
	f, err := openOwned(l.trust, program, maxGate)
	if err != nil {
		return nil, "", errors.New("the program is missing or not root's alone")
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		f.Close()
		return nil, "", err
	}
	return f, hex.EncodeToString(h.Sum(nil)), nil
}

func (l linux) Gate(program, sum, verb, id string) (string, error) {
	f, now, err := l.gate(program)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if now != sum {
		return "", errors.New("the program is not the one from the beginning of the pause")
	}
	return runGate(f, gateTime, verb, id)
}

// runGate runs the opened file itself, not what has its name by now. It gets
// no shell, no input and no environment. When its time is over, or when it
// leaves something behind that keeps its output open, its whole process group
// is killed.
func runGate(f *os.File, limit time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/proc/self/fd/3", args...) // the first of ExtraFiles
	cmd.ExtraFiles = []*os.File{f}
	cmd.Env, cmd.Dir = cleanEnv, "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	kill := func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Cancel, cmd.WaitDelay = kill, time.Second
	var out short
	cmd.Stdout = &out
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		_ = kill()
	}
	if err != nil {
		return "", fmt.Errorf("the owner's program: %w", errors.Join(err, ctx.Err()))
	}
	return string(out), nil
}

// short takes no more than an answer can have.
type short []byte

func (s *short) Write(p []byte) (int, error) {
	if len(*s)+len(p) > 128 {
		return 0, errors.New("it says too much")
	}
	*s = append(*s, p...)
	return len(p), nil
}

// pin is a process held by the pidfd that the os package opens for it.
type pin struct{ p *os.Process }

func (linux) Pin(pid int) (pinned, error) {
	p, err := os.FindProcess(pid)
	if err != nil {
		return nil, err
	}
	if err := p.Signal(syscall.Signal(0)); errors.Is(err, os.ErrProcessDone) {
		return nil, errGone
	}
	// Without a pidfd the os package would fall back to the bare pid.
	if err := p.WithHandle(func(uintptr) {}); err != nil {
		return nil, errors.New("this kernel has no pidfd")
	}
	return pin{p}, nil
}

func (p pin) Start() (uint64, error) {
	_, _, start, err := readStat(procfs, strconv.Itoa(p.p.Pid))
	return start, goneIf(err)
}

func (p pin) Stop() error     { return goneIf(p.p.Signal(syscall.SIGSTOP)) }
func (p pin) Continue() error { return goneIf(p.p.Signal(syscall.SIGCONT)) }
func (p pin) Close()          { _ = p.p.Release() }

func goneIf(err error) error {
	if errors.Is(err, os.ErrProcessDone) || ended(err) {
		return errGone
	}
	return err
}
