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
	"syscall"
	"unicode"
	"unicode/utf8"
)

const usage = "usage: agentsmith service install|uninstall|status server|agent [--user USER] [--data-dir DIR]"

var accountName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_.-]*$`)

func Main(args []string) error {
	if len(args) < 2 || (args[1] != "server" && args[1] != "agent") {
		return errors.New(usage)
	}
	action, role := args[0], args[1]
	if action != "install" && action != "uninstall" && action != "status" {
		return errors.New(usage)
	}
	flags := flag.NewFlagSet("service", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	account := flags.String("user", "", "")
	dataDir := flags.String("data-dir", "", "")
	if flags.Parse(args[2:]) != nil || flags.NArg() != 0 || (*dataDir != "" && (action != "install" || role != "server")) {
		return errors.New(usage)
	}

	system := os.Geteuid() == 0
	target, err := serviceUser(system, *account)
	if err != nil {
		return err
	}
	u := unit{role: role, account: target.Username, system: system}
	uid, err := strconv.ParseUint(target.Uid, 10, 32)
	if err != nil {
		return errors.New("invalid service user ID")
	}
	if action == "install" {
		if err := u.installPaths(target, *dataDir); err != nil {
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
	u.home = filepath.Join(target.HomeDir, ".agentsmith")
	if u.role == "agent" {
		if override := os.Getenv("AGENTSMITH_HOME"); override != "" {
			u.home, err = filepath.Abs(override)
			if err != nil {
				return err
			}
		}
	} else {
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
	label := domain + "/" + u.launchLabel()
	switch action {
	case "status":
		if err := exec.Command("/bin/launchctl", "print", label).Run(); err != nil {
			return errors.New("service is unavailable in the selected launchd domain")
		}
		fmt.Printf("Loaded %s\n", u.launchLabel())
		return nil
	case "uninstall":
		if err := command("/bin/launchctl", "bootout", label); err != nil {
			return err
		}
		return os.Remove(path)
	case "install":
		if err := makeLogs(u, target, uid); err != nil {
			return err
		}
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
		if err := writeUnit(path, renderPlist(u)); err != nil {
			return err
		}
		if err := command("/bin/launchctl", "bootstrap", domain, path); err != nil {
			return err
		}
		fmt.Printf("Installed %s\n", u.launchLabel())
	}
	return nil
}

func makeLogs(u unit, target *user.User, uid uint32) error {
	dir := filepath.Join(u.home, "logs")
	if !u.system || uid == 0 {
		return os.MkdirAll(dir, 0700)
	}
	gid, err := strconv.ParseUint(target.Gid, 10, 32)
	if err != nil {
		return errors.New("invalid service user group ID")
	}
	cmd := exec.Command("/bin/mkdir", "-p", "-m", "700", dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: uint32(gid), Groups: []uint32{uint32(gid)}}}
	if err := cmd.Run(); err != nil {
		return errors.New("could not create service log directory as the service user")
	}
	return nil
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
	systemctl := func(args ...string) error {
		return command("/usr/bin/systemctl", append(scope, args...)...)
	}
	switch action {
	case "status":
		return systemctl("is-active", u.unitName())
	case "uninstall":
		if err := systemctl("disable", "--now", u.unitName()); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return systemctl("daemon-reload")
	case "install":
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
		if err := writeUnit(path, renderSystemd(u)); err != nil {
			return err
		}
		if err := systemctl("daemon-reload"); err != nil {
			return err
		}
		if err := systemctl("enable", "--now", u.unitName()); err != nil {
			return err
		}
		fmt.Printf("Installed %s\n", u.unitName())
		if !u.system {
			fmt.Printf("For startup without a login, run loginctl enable-linger %s.\n", target.Username)
		}
	}
	return nil
}

func writeUnit(path string, contents []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".agentsmith-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(contents); err != nil {
		file.Close()
		return err
	}
	if err := file.Chmod(0644); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func command(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s failed: %w", name, err)
	}
	return nil
}
