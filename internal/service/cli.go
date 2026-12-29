package service

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/platform"
)

const usage = "usage: agentsmith service install|uninstall|status server|agent|keeper [--user USER] [--data-dir DIR]"

var accountName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_.-]*$`)

func Main(args []string) error {
	platformUsage := usage
	if runtime.GOOS == "windows" {
		platformUsage = scmUsage
	}
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		fmt.Println(platformUsage)
		return flag.ErrHelp
	}
	if len(args) < 2 || (args[1] != "server" && args[1] != "agent" && args[1] != "keeper") {
		return cliutil.Usagef("%s", platformUsage)
	}
	action, role := args[0], args[1]
	if runtime.GOOS == "windows" {
		return windowsService(action, role, args[2:])
	}
	if action != "install" && action != "uninstall" && action != "status" {
		return cliutil.Usagef("%s", usage)
	}
	account, dataDir, err := parseFlags(action, role, args[2:])
	if err != nil {
		return err
	}

	system := os.Geteuid() == 0
	if role == "keeper" {
		if err := keeperAccount(system, action, account); err != nil {
			return err
		}
		if action != "install" {
			account = "root" // the system unit is found without its account
		}
	}
	target, err := serviceUser(system, account)
	if err != nil {
		return err
	}
	u := unit{role: role, account: target.Username, system: system}
	uid, err := strconv.ParseUint(target.Uid, 10, 32)
	if err != nil {
		return errors.New("invalid service user ID")
	}
	if role == "keeper" && action == "install" {
		if err := keeperAlone(target, os.Getenv("SUDO_UID"), systemUnits, user.Lookup); err != nil {
			return err
		}
	}
	if action == "install" {
		if err := u.installPaths(target, dataDir); err != nil {
			return err
		}
	}
	switch runtime.GOOS {
	case "darwin":
		return launchd(action, u, target, uint32(uid))
	case "linux":
		return systemd(action, u, target)
	default:
		return errors.New("service management is supported on macOS and Linux")
	}
}

// errDevService refuses the development flags of `server run`.
var errDevService = cliutil.Usagef("--dev, --dev-ui and --dev-signin-file are for `agentsmith server run` on a developer's own machine; a service unit never runs a dev server")

// parseFlags parses the flags after `service ACTION ROLE`. The development
// flags of `server run` are parsed too, so that they are refused by name,
// and a value such as `--data-dir --dev` stays a value.
func parseFlags(action, role string, args []string) (account, dataDir string, err error) {
	flags := flag.NewFlagSet("service", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	user := flags.String("user", "", "")
	dir := flags.String("data-dir", "", "")
	dev := flags.Bool("dev", false, "")
	devUI := flags.String("dev-ui", "", "")
	devSignIn := flags.String("dev-signin-file", "", "")
	if flags.Parse(args) != nil || flags.NArg() != 0 {
		return "", "", cliutil.Usagef("%s", usage)
	}
	if *dev || *devUI != "" || *devSignIn != "" {
		return "", "", errDevService
	}
	if *dir != "" && (action != "install" || role != "server") {
		return "", "", cliutil.Usagef("%s", usage)
	}
	return *user, *dir, nil
}

// keeperAccount: the keeper runs as an account of its own, which must not be
// able to change its list or what the dashboard and the agent hold (SPEC.md §3.12).
func keeperAccount(system bool, action, requested string) error {
	if !system {
		return cliutil.Usagef("the keeper is a system service: run this as root")
	}
	if action == "install" && requested == "" {
		return cliutil.Usagef("the keeper needs an account of its own, without administrator rights: --user USER")
	}
	return nil
}

// systemUnits are the services whose account the keeper must not have.
var systemUnits = []string{
	"/etc/systemd/system/agentsmith-server.service", "/etc/systemd/system/agentsmith-agent.service",
	"/Library/LaunchDaemons/dev.agentsmith.server.plist", "/Library/LaunchDaemons/dev.agentsmith.agent.plist",
}

var unitAccount = regexp.MustCompile(`(?m)^[ \t]*User[ \t]*=[ \t]*(\S+)[ \t]*$|<key>UserName</key>\s*<string>([^<]*)</string>`)

// keeperAlone refuses root, whoever called sudo (by its number: a name can have
// another spelling or an alias), and an account that a dashboard or an agent has.
// Whether it has administrator rights is for the administrator to see.
func keeperAlone(target *user.User, sudoUID string, units []string, lookup func(string) (*user.User, error)) error {
	const own = "the keeper needs an account of its own"
	if target.Uid == "0" {
		return cliutil.Usagef("the keeper does not run as root")
	}
	if target.Uid == sudoUID {
		return cliutil.Usagef("%s, not that of who installs it", own)
	}
	for _, file := range []string{"server/server.json", "server/agentsmith.db", "agent.json"} {
		if _, err := os.Lstat(filepath.Join(target.HomeDir, ".agentsmith", file)); !errors.Is(err, os.ErrNotExist) {
			return cliutil.Usagef("%s: this one holds a dashboard's or an agent's files", own)
		}
	}
	for _, unit := range units {
		more, _ := filepath.Glob(unit + ".d/*.conf") // may name another account
		for i, path := range append([]string{unit}, more...) {
			data, err := os.ReadFile(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return fmt.Errorf("could not see which account another service has: %w", err)
			}
			accounts := unitAccount.FindAllSubmatch(data, -1)
			if i == 0 && len(accounts) == 0 {
				return fmt.Errorf("could not see which account another service has: %s names none", path)
			}
			for _, found := range accounts {
				name := string(found[1]) + string(found[2])
				if name == target.Username || name == target.Uid {
					return cliutil.Usagef("%s: a dashboard or an agent runs as this one", own)
				}
				if _, err := strconv.ParseUint(name, 10, 32); err == nil {
					continue
				}
				if u, err := lookup(name); err != nil {
					return fmt.Errorf("could not see which account another service has: %s names one that can't be looked up", path)
				} else if u.Uid == target.Uid {
					return cliutil.Usagef("%s: a dashboard or an agent runs as this one", own)
				}
			}
		}
	}
	return nil
}

func serviceUser(system bool, requested string) (*user.User, error) {
	if system {
		if requested == "" {
			requested = os.Getenv("SUDO_USER")
		}
		if !accountName.MatchString(requested) {
			return nil, errors.New("root service management requires --user USER or SUDO_USER")
		}
		target, err := user.Lookup(requested)
		if err != nil {
			return nil, errors.New("could not look up service user")
		}
		return target, nil
	}
	target, err := user.LookupId(strconv.Itoa(os.Geteuid()))
	if err != nil {
		return nil, errors.New("could not look up current user")
	}
	if requested != "" && requested != target.Username {
		return nil, errors.New("selecting a different service user requires root")
	}
	return target, nil
}

func (u *unit) installPaths(target *user.User, dataDir string) error {
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	u.binary, err = filepath.EvalSymlinks(binary)
	if err != nil {
		return err
	}
	u.accountHome = target.HomeDir
	u.home = filepath.Join(u.accountHome, ".agentsmith")
	if u.role == "agent" {
		if override := os.Getenv("AGENTSMITH_HOME"); override != "" {
			u.home, err = filepath.Abs(override)
			if err != nil {
				return err
			}
		}
	} else if u.role == "server" {
		if dataDir == "" {
			dataDir = filepath.Join(u.home, "server")
			if target.Uid == "0" {
				dataDir = "/var/lib/agentsmith"
			}
		}
		u.dataDir, err = filepath.Abs(dataDir)
		if err != nil {
			return err
		}
	}

	for _, path := range []string{u.binary, u.home, target.HomeDir} {
		if !validPath(path) {
			return errors.New("service paths must be absolute UTF-8 paths without control characters")
		}
	}
	if u.role == "server" && !validPath(u.dataDir) {
		return errors.New("invalid server data directory")
	}
	return nil
}

func validPath(path string) bool {
	return filepath.IsAbs(path) && utf8.ValidString(path) && !strings.ContainsFunc(path, unicode.IsControl)
}

func launchd(action string, u unit, target *user.User, uid uint32) error {
	domain := "system"
	dir := "/Library/LaunchDaemons"
	if !u.system {
		domain = fmt.Sprintf("gui/%d", uid)
		dir = filepath.Join(target.HomeDir, "Library", "LaunchAgents")
	}
	path := filepath.Join(dir, u.launchLabel()+".plist")
	ctl := serviceCommand("/bin/launchctl")
	if action == "install" {
		if err := makeLogs(u, target, uid); err != nil {
			return err
		}
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	if err := applyLaunchd(ctl, serviceCommand("/usr/bin/plutil"), action, domain, path, u); err != nil {
		return err
	}
	switch action {
	case "install":
		fmt.Printf("Installed %s\n", u.launchLabel())
	case "status":
		fmt.Printf("Loaded %s\n", u.launchLabel())
	}
	return nil
}

func applyLaunchd(ctl, plist serviceControl, action, domain, path string, u unit) error {
	label := domain + "/" + u.launchLabel()
	if action == "status" {
		if _, err := ctl("print", label); err != nil {
			return errors.New("service is unavailable in the selected launchd domain")
		}
		return nil
	}
	if action == "uninstall" {
		if err := bootoutLaunchd(ctl, label); err != nil {
			return err
		}
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	previous, err := os.ReadFile(path)
	hadPrevious := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	staged, err := stageUnit(path, renderPlist(u))
	if err != nil {
		return err
	}
	defer os.Remove(staged)
	if _, err := plist("-lint", staged); err != nil {
		return err
	}
	if err := bootoutLaunchd(ctl, label); err != nil {
		return err
	}
	if err := os.Rename(staged, path); err != nil {
		if hadPrevious {
			_, restartErr := ctl("bootstrap", domain, path)
			return errors.Join(err, restartErr)
		}
		return err
	}
	if _, err := ctl("bootstrap", domain, path); err != nil {
		if !hadPrevious {
			return errors.Join(err, os.Remove(path))
		}
		if restoreErr := writeUnit(path, previous); restoreErr != nil {
			return errors.Join(err, fmt.Errorf("restore previous plist: %w", restoreErr))
		}
		_, restartErr := ctl("bootstrap", domain, path)
		return errors.Join(err, restartErr)
	}
	return nil
}

func bootoutLaunchd(ctl serviceControl, label string) error {
	out, err := ctl("bootout", label)
	if err != nil && !serviceAbsent(out, "no such process", "could not find service", "not loaded") {
		return err
	}
	return nil
}

func makeLogs(u unit, target *user.User, uid uint32) error {
	dir := filepath.Join(u.home, "logs")
	if !u.system || uid == 0 {
		return config.MakePrivateDirs(dir)
	}
	gid, err := strconv.ParseUint(target.Gid, 10, 32)
	if err != nil {
		return errors.New("invalid service user group ID")
	}
	cmd := mkdirAsAccount(dir, uid, uint32(gid))
	if err := cmd.Run(); err != nil {
		return errors.New("could not create service log directory as the service user")
	}
	return nil
}

// mkdirAsAccount is privateMkdir run as the service account, in a new
// session: the step never holds root's controlling terminal, so a job on the
// account cannot push keystrokes into it (TIOCSTI). Go gives it /dev/null for
// stdin, stdout and stderr.
func mkdirAsAccount(dir string, uid, gid uint32) *exec.Cmd {
	cmd := privateMkdir(dir)
	// On Windows neither is supported yet: Run then fails with that error.
	if err := platform.NewSession(cmd); err != nil {
		cmd.Err = err
		return cmd
	}
	if err := platform.RunAs(cmd, uid, gid); err != nil {
		cmd.Err = err
	}
	return cmd
}

func privateMkdir(dir string) *exec.Cmd {
	// mkdir -m with -p applies the explicit mode only to the final component.
	return exec.Command("/bin/sh", "-c", `umask 077; exec /bin/mkdir -p "$1"`, "agentsmith", dir)
}

func systemd(action string, u unit, target *user.User) error {
	dir := "/etc/systemd/system"
	var scope []string
	if !u.system {
		scope = []string{"--user"}
		configDir, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		dir = filepath.Join(configDir, "systemd", "user")
	}
	path := filepath.Join(dir, u.unitName())
	ctl := serviceCommand("/usr/bin/systemctl", scope...)
	if action == "install" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	if err := applySystemd(ctl, action, path, u, os.Stdout); err != nil {
		return err
	}
	if action == "install" {
		fmt.Printf("Installed %s\n", u.unitName())
		if !u.system {
			fmt.Printf("For startup without a login, run loginctl enable-linger %s.\n", target.Username)
		}
	}
	return nil
}

func applySystemd(ctl serviceControl, action, path string, u unit, stdout io.Writer) error {
	name := u.unitName()
	switch action {
	case "status":
		out, err := ctl("is-active", name)
		_, _ = stdout.Write(out)
		return err
	case "uninstall":
		out, err := ctl("disable", "--now", name)
		if err != nil && !serviceAbsent(out, "does not exist", "not loaded", "not found") {
			return err
		}
		if err := os.Remove(path); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		_, err = ctl("daemon-reload")
		return err
	case "install":
		if err := writeUnit(path, renderSystemd(u)); err != nil {
			return err
		}
		if _, err := ctl("daemon-reload"); err != nil {
			return err
		}
		if _, err := ctl("enable", name); err != nil {
			return err
		}
		_, err := ctl("restart", name)
		return err
	}
	return nil
}

type serviceControl func(args ...string) ([]byte, error)

func serviceCommand(binary string, prefix ...string) serviceControl {
	return func(args ...string) ([]byte, error) {
		cmd := exec.Command(binary, append(append([]string(nil), prefix...), args...)...)
		cmd.Env = append(cmd.Environ(), "LC_ALL=C")
		out, err := cmd.CombinedOutput()
		if err != nil {
			return out, fmt.Errorf("%s failed: %w: %s", filepath.Base(binary), err, strings.TrimSpace(string(out)))
		}
		return out, nil
	}
}

func serviceAbsent(out []byte, messages ...string) bool {
	message := strings.ToLower(string(out))
	for _, absent := range messages {
		if strings.Contains(message, absent) {
			return true
		}
	}
	return false
}

func writeUnit(path string, contents []byte) error {
	staged, err := stageUnit(path, contents)
	if err != nil {
		return err
	}
	defer os.Remove(staged)
	return os.Rename(staged, path)
}

func stageUnit(path string, contents []byte) (staged string, err error) {
	file, err := os.CreateTemp(filepath.Dir(path), ".agentsmith-*.tmp")
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			file.Close()
			os.Remove(file.Name())
		}
	}()
	if _, err := file.Write(contents); err != nil {
		return "", err
	}
	if err := file.Chmod(0644); err != nil {
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", err
	}
	return file.Name(), nil
}
