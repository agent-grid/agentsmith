package runner

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/agent-grid/agentsmith/internal/platform"
)

func systemdIdentities(wanted map[string]bool) map[string]identity {
	if runtime.GOOS != "linux" || len(wanted) == 0 {
		return nil
	}
	dirs := []string{
		"/etc/systemd/system", "/run/systemd/system", "/usr/local/lib/systemd/system",
		"/usr/lib/systemd/system", "/lib/systemd/system",
	}
	if userConfig, err := os.UserConfigDir(); err == nil {
		dirs = append(dirs, filepath.Join(userConfig, "systemd", "user"))
	}
	return scanSystemdUnits(dirs, wanted)
}

func scanSystemdUnits(dirs []string, wanted map[string]bool) map[string]identity {
	matches := make(map[string]identity)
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
			root := unitWorkingDirectory(filepath.Join(dir, entry.Name()))
			if _, exists := matches[root]; wanted[root] && !exists {
				matches[root] = identity{Name: name, Scope: scope}
			}
		}
	}
	return matches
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
