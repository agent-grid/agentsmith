package service

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Probe is what `doctor` learns about an installed service. Read-only: it
// stats unit files and asks launchctl/systemctl for state, nothing else.
type Probe struct {
	Manager   string // "launchd", "systemd" or "scm"; "" on other systems
	Name      string // service identifier
	Installed bool
	System    bool   // system (root) service rather than a per-user one
	Path      string // the plist or unit file found
	Running   bool
	Detail    string // why running could not be determined, if so
}

// probeEnv holds the probe's inputs so tests can fake them.
type probeEnv struct {
	goos      string
	uid       int
	home      string
	configDir string
	exists    func(string) bool
	run       func(name string, args ...string) ([]byte, error)
}

// ProbeService inspects the service for role ("agent" or "server") on this
// machine, as the current user sees it.
func ProbeService(ctx context.Context, role string) Probe {
	home, _ := os.UserHomeDir()
	configDir, _ := os.UserConfigDir()
	env := probeEnv{
		goos: runtime.GOOS, uid: os.Geteuid(), home: home, configDir: configDir,
		exists: func(p string) bool {
			fi, err := os.Stat(p)
			return err == nil && fi.Mode().IsRegular()
		},
		run: func(name string, args ...string) ([]byte, error) {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, name, args...)
			cmd.Env = append(os.Environ(), "LC_ALL=C")
			return cmd.CombinedOutput()
		},
	}
	return probe(env, role)
}

func probe(env probeEnv, role string) Probe {
	u := unit{role: role}
	switch env.goos {
	case "windows":
		if role == "agent" {
			return probeSCMAgent()
		}
		return Probe{Detail: "Windows SCM supports the agent only"}
	case "darwin":
		p := Probe{Manager: "launchd", Name: u.launchLabel()}
		candidates := []struct {
			path, domain string
			system       bool
		}{
			{filepath.Join("/Library/LaunchDaemons", u.launchLabel()+".plist"), "system", true},
			{filepath.Join(env.home, "Library", "LaunchAgents", u.launchLabel()+".plist"), "gui/" + strconv.Itoa(env.uid), false},
		}
		for _, c := range candidates {
			if env.home == "" && !c.system {
				continue
			}
			if !env.exists(c.path) {
				continue
			}
			p.Installed, p.System, p.Path = true, c.system, c.path
			out, err := env.run("/bin/launchctl", "print", c.domain+"/"+u.launchLabel())
			switch {
			case err == nil:
				p.Running = strings.Contains(string(out), "state = running")
			case serviceAbsent(out, "could not find service", "not loaded", "no such process"):
				p.Detail = "the plist exists but launchd has not loaded it"
			default:
				p.Detail = "launchctl print failed"
			}
			return p
		}
		return p
	case "linux":
		p := Probe{Manager: "systemd", Name: u.unitName()}
		candidates := []struct {
			path   string
			system bool
		}{
			{filepath.Join("/etc/systemd/system", u.unitName()), true},
			{filepath.Join(env.configDir, "systemd", "user", u.unitName()), false},
		}
		for _, c := range candidates {
			if env.configDir == "" && !c.system {
				continue
			}
			if !env.exists(c.path) {
				continue
			}
			p.Installed, p.System, p.Path = true, c.system, c.path
			args := []string{"is-active", u.unitName()}
			if !c.system {
				args = append([]string{"--user"}, args...)
			}
			out, _ := env.run("/usr/bin/systemctl", args...)
			state := strings.TrimSpace(string(out))
			p.Running = state == "active"
			if !p.Running && state != "" {
				p.Detail = "systemctl reports " + firstLine(state)
			}
			return p
		}
		return p
	}
	return Probe{}
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// RestartHint is the command that restarts an installed service.
func (p Probe) RestartHint() string {
	switch p.Manager {
	case "scm":
		return "run Start-Service -Name " + p.Name + " in an elevated PowerShell"
	case "launchd":
		if p.System {
			return "sudo launchctl kickstart -k system/" + p.Name
		}
		return "launchctl kickstart -k gui/" + strconv.Itoa(os.Geteuid()) + "/" + p.Name
	case "systemd":
		if p.System {
			return "sudo systemctl restart " + p.Name
		}
		return "systemctl --user restart " + p.Name
	}
	return ""
}

// LogHint says where the service logs go.
func (p Probe) LogHint(home string) string {
	switch p.Manager {
	case "scm":
		return filepath.Join(home, "logs", "agent.log")
	case "launchd":
		return filepath.Join(home, "logs", strings.TrimPrefix(p.Name, "dev.agentsmith.")+".log")
	case "systemd":
		if p.System {
			return "journalctl -u " + p.Name
		}
		return "journalctl --user -u " + p.Name
	}
	return ""
}
