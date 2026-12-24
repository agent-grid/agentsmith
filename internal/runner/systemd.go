package runner

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/agent-grid/agentsmith/internal/platform"
)

var systemdSystemDirs = []string{
	"/etc/systemd/system", "/run/systemd/system", "/usr/local/lib/systemd/system",
	"/usr/lib/systemd/system", "/lib/systemd/system",
}

// SystemdUnits maps a runner's RootHash to its system unit
// (actions.runner.….service), for the runners that have one. It reads unit
// files only, never a runner's directory.
func SystemdUnits(local []Local) map[string]string {
	if runtime.GOOS != "linux" {
		return nil
	}
	return systemdUnits(systemdSystemDirs, local)
}

func systemdUnits(dirs []string, local []Local) map[string]string {
	hashes := map[string]string{}
	for _, r := range local {
		if KnownRoot(r.Root) {
			hashes[physicalRoot(r.Root)] = r.RootHash
		}
	}
	out := map[string]string{}
	eachRunnerUnit(dirs, func(unit, _, _, root string) {
		if hash := hashes[root]; hash != "" && out[hash] == "" {
			out[hash] = unit
		}
	})
	return out
}

// runnerUnits maps a runner's RootHash to every unit that runs from its
// directory: a runner set up again there leaves the old one behind. A user
// unit is listed as "", since the system manager can't be asked about it.
func runnerUnits(local []Local) map[string][]string {
	if runtime.GOOS != "linux" {
		return nil
	}
	userDir := ""
	if config, err := os.UserConfigDir(); err == nil {
		userDir = filepath.Join(config, "systemd", "user")
	}
	return unitsByRoot(systemdSystemDirs, userDir, local)
}

func unitsByRoot(systemDirs []string, userDir string, local []Local) map[string][]string {
	hashes := map[string]string{}
	for _, r := range local {
		if KnownRoot(r.Root) {
			hashes[physicalRoot(r.Root)] = r.RootHash
		}
	}
	out := map[string][]string{}
	seen := map[string]bool{} // a name in an earlier directory shadows later ones
	eachRunnerUnit(systemDirs, func(unit, _, _, root string) {
		if hash := hashes[root]; hash != "" && !seen[unit] {
			out[hash] = append(out[hash], unit)
		}
		seen[unit] = true
	})
	if userDir != "" {
		eachRunnerUnit([]string{userDir}, func(_, _, _, root string) {
			if hash := hashes[root]; hash != "" {
				out[hash] = append(out[hash], "")
			}
		})
	}
	return out
}

func systemdIdentities(wanted map[string]bool) map[string]identity {
	if runtime.GOOS != "linux" || len(wanted) == 0 {
		return nil
	}
	dirs := slices.Clone(systemdSystemDirs)
	if userConfig, err := os.UserConfigDir(); err == nil {
		dirs = append(dirs, filepath.Join(userConfig, "systemd", "user"))
	}
	return scanSystemdUnits(dirs, wanted)
}

func scanSystemdUnits(dirs []string, wanted map[string]bool) map[string]identity {
	matches := make(map[string]identity)
	eachRunnerUnit(dirs, func(_, scope, name, root string) {
		if _, exists := matches[root]; wanted[root] && !exists {
			matches[root] = identity{Name: name, Scope: scope}
		}
	})
	return matches
}

// eachRunnerUnit calls fn for every actions.runner.<scope>.<name>.service in
// dirs, in their order of precedence, with its physical working directory.
func eachRunnerUnit(dirs []string, fn func(unit, scope, name, root string)) {
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			base, ok := strings.CutPrefix(entry.Name(), "actions.runner.")
			if !ok || !strings.HasSuffix(base, ".service") {
				continue
			}
			scope, name, ok := strings.Cut(strings.TrimSuffix(base, ".service"), ".")
			if !ok || scope == "" || name == "" {
				continue
			}
			if root := unitWorkingDirectory(filepath.Join(dir, entry.Name())); root != "" {
				fn(entry.Name(), scope, name, root)
			}
		}
	}
}

func unitWorkingDirectory(path string) string {
	f, err := platform.OpenNoFollow(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return ""
	}
	var inService bool
	var root string
	scanner := bufio.NewScanner(io.LimitReader(f, 64<<10))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inService = line == "[Service]"
		}
		key, value, ok := strings.Cut(line, "=")
		if inService && ok && strings.TrimSpace(key) == "WorkingDirectory" {
			root = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(value), "-"))
			if unquoted, err := strconv.Unquote(root); err == nil {
				root = unquoted
			}
		}
	}
	if scanner.Err() != nil || !filepath.IsAbs(root) {
		return ""
	}
	return physicalRoot(root)
}
