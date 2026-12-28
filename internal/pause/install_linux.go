package pause

import (
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

const visudo = "/usr/sbin/visudo"

// Setup is `agentsmith pause check`, `install` and `uninstall`.
func Setup(args []string, stdout, stderr io.Writer) error {
	verb := ""
	if len(args) > 0 {
		verb = args[0]
	}
	flags := flag.NewFlagSet("agentsmith pause "+verb, flag.ContinueOnError)
	asJSON := false
	switch verb {
	case "check":
		flags.BoolVar(&asJSON, "json", false, "print the report as JSON")
	case "install", "uninstall":
	default:
		return cliutil.Usagef("use `agentsmith pause check [--json]`, `install` or `uninstall`")
	}
	if err := cliutil.Parse(flags, args[1:], stdout, stderr); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return cliutil.Usagef("agentsmith pause %s takes no arguments", verb)
	}
	if os.Geteuid() != 0 {
		return errors.New("run this as root, for example with sudo: only root can see all that counts")
	}
	syscall.Umask(0o077)
	return setup(newLinux(), verb, asJSON, stdout)
}

func (l linux) MakeFolder() error { return makeFolder(l.trust, l.dir, 0o700) }

// Copy takes the program that runs, not what has its name by now.
func (l linux) Copy() (string, error) {
	if exe, err := os.Executable(); err != nil || l.trust.CheckPath(exe) != nil {
		return "", errors.New("this program is not root's alone; run one that is, such as /usr/local/bin/agentsmith")
	}
	data, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		return "", err
	}
	if err := makeFolder(l.trust, filepath.Dir(Path), 0o755); err != nil {
		return "", err
	}
	return hash(data), place(l.trust, Path, data, 0o755, nil)
}

func (l linux) Allow(rule string) error {
	return place(l.trust, rulePath, []byte(rule), 0o440, func(path string) error {
		_, err := run(visudo, "-cf", path)
		return err
	})
}

// Guard writes files that everybody can read, as those of systemd are.
func (l linux) Guard(service string) error {
	file := dropInFile(service)
	if err := makeFolder(l.trust, filepath.Dir(file), 0o755); err != nil {
		return err
	}
	return place(l.trust, file, []byte(dropIn), 0o644, nil)
}

func (linux) Reload() error {
	_, err := run(systemctl, "daemon-reload")
	return err
}

func (linux) Remove(name string) error { return remove(name) }
