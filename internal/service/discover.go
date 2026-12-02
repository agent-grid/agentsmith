package service

import (
	"bufio"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/agent-grid/agentsmith/internal/platform"
)

// AgentUnit is an installed agent service as `service install agent` wrote
// it (SPEC.md §9.1). The unit file is the source of the binary path, the
// service account and the agent home.
type AgentUnit struct {
	Manager     string // "systemd" or "launchd"
	System      bool   // system unit (root) rather than a user unit
	Path        string // the unit file
	Binary      string // symlink-resolved at service install
	Account     string // the account the agent runs as
	AccountUID  uint32
	AccountGID  uint32
	AccountHome string // HOME in the unit
	Home        string // AGENTSMITH_HOME in the unit
}

// Domain is the launchd domain (system or gui/<uid>) of a launchd unit.
func (u AgentUnit) Domain() string {
	if u.System {
		return "system"
	}
	return fmt.Sprintf("gui/%d", u.AccountUID)
}

// Label is the launchd label; UnitName the systemd unit name.
func (u AgentUnit) Label() string    { return "dev.agentsmith.agent" }
func (u AgentUnit) UnitName() string { return "agentsmith-agent.service" }

// Args is what the manager must run: the binary with `agent run`.
func (u AgentUnit) Args() []string { return []string{u.Binary, "agent", "run"} }

// Errors from FindAgent.
var (
	ErrAmbiguousUnit = errors.New("both a system and a user agent service are installed; remove one with agentsmith service uninstall agent")
	ErrForeignUnit   = errors.New("the agent service is not in the form `agentsmith service install agent` writes; reinstall it with that command")
)

// FindOptions selects where FindAgent looks. Zero values mean this machine.
type FindOptions struct {
	GOOS string
	// Caller is the account whose user unit is considered: the invoking
	// account, or for root the --user/SUDO_USER account. Nil: no user unit.
	Caller *user.User
	// SystemPath and UserPath override the unit locations (tests).
	SystemPath, UserPath string
	// SystemOwner is the uid a system unit must belong to (0).
	SystemOwner uint32
	LookupUser  func(name string) (*user.User, error)
}

// FindAgent returns the installed agent service: the system unit, else the
// caller's user unit. It returns (nil, nil) when neither exists, and
// ErrAmbiguousUnit when both do. Unit files are untrusted input: opened
// without following links and without blocking, required to be regular files
// of the expected owner with no group or other write, bounded in size, and
// never printed. A unit that does not round-trip through the renderer of
// `service install` is ErrForeignUnit.
func FindAgent(opts FindOptions) (*AgentUnit, error) {
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	if opts.LookupUser == nil {
		opts.LookupUser = user.Lookup
	}
	var manager string
	switch opts.GOOS {
	case "windows":
		return findSCMAgent()
	case "darwin":
		manager = "launchd"
		if opts.SystemPath == "" {
			opts.SystemPath = "/Library/LaunchDaemons/dev.agentsmith.agent.plist"
		}
		if opts.UserPath == "" && opts.Caller != nil {
			opts.UserPath = filepath.Join(opts.Caller.HomeDir, "Library", "LaunchAgents", "dev.agentsmith.agent.plist")
		}
	case "linux":
		manager = "systemd"
		if opts.SystemPath == "" {
			opts.SystemPath = "/etc/systemd/system/agentsmith-agent.service"
		}
		if opts.UserPath == "" && opts.Caller != nil {
			opts.UserPath = filepath.Join(opts.Caller.HomeDir, ".config", "systemd", "user", "agentsmith-agent.service")
		}
	default:
		return nil, errors.New("service management is supported on macOS and Linux")
	}

	sys, err := readUnit(manager, opts.SystemPath, true, opts.SystemOwner, nil, opts.LookupUser)
	if err != nil {
		return nil, err
	}
	var usr *AgentUnit
	if opts.Caller != nil && opts.UserPath != "" {
		uid, err := strconv.ParseUint(opts.Caller.Uid, 10, 32)
		if err != nil {
			return nil, errors.New("invalid service user ID")
		}
		usr, err = readUnit(manager, opts.UserPath, false, uint32(uid), opts.Caller, opts.LookupUser)
		if err != nil {
			return nil, err
		}
	}
	switch {
	case sys != nil && usr != nil:
		return nil, ErrAmbiguousUnit
	case sys != nil:
		return sys, nil
	default:
		return usr, nil
	}
}

const maxUnitSize = 64 << 10

// ReadUntrusted reads a file that another account may control: no link is
// followed, opening never blocks (a FIFO cannot hang root), and the file must
// be a regular file owned by owner, without group or other write, and at most
// max bytes. os.ErrNotExist is returned as is.
func ReadUntrusted(path string, owner uint32, max int64) ([]byte, error) {
	file, err := platform.OpenNoFollow(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		return nil, fmt.Errorf("%s cannot be opened safely", filepath.Base(path))
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	uid, ok := platform.FileUID(info)
	if !info.Mode().IsRegular() || !ok || uid != owner || info.Mode().Perm()&0022 != 0 || info.Size() > max {
		return nil, fmt.Errorf("%s must be a regular file owned by uid %d, without group or other write, and at most %d bytes", filepath.Base(path), owner, max)
	}
	data, err := io.ReadAll(io.LimitReader(file, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("%s is too large", filepath.Base(path))
	}
	return data, nil
}

func readUnit(manager, path string, system bool, owner uint32, caller *user.User, lookup func(string) (*user.User, error)) (*AgentUnit, error) {
	data, err := ReadUntrusted(path, owner, maxUnitSize)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var u unit
	if manager == "systemd" {
		u, err = parseSystemd(data, system)
	} else {
		u, err = parsePlist(data, system)
	}
	if err != nil {
		return nil, ErrForeignUnit
	}
	if !system {
		u.account = caller.Username
	}
	var rendered []byte
	if manager == "systemd" {
		rendered = renderSystemd(u)
	} else {
		rendered = renderPlist(u)
	}
	if !bytes.Equal(rendered, data) || u.role != "agent" || !validPath(u.binary) || !validPath(u.home) || !validPath(u.accountHome) {
		return nil, ErrForeignUnit
	}
	account := caller
	if system {
		if !accountName.MatchString(u.account) {
			return nil, ErrForeignUnit
		}
		account, err = lookup(u.account)
		if err != nil {
			return nil, errors.New("could not look up the agent service account")
		}
	}
	uid, err1 := strconv.ParseUint(account.Uid, 10, 32)
	gid, err2 := strconv.ParseUint(account.Gid, 10, 32)
	if err1 != nil || err2 != nil {
		return nil, errors.New("invalid service account ID")
	}
	if account.HomeDir != u.accountHome {
		return nil, ErrForeignUnit
	}
	return &AgentUnit{
		Manager: manager, System: system, Path: path, Binary: u.binary,
		Account: account.Username, AccountUID: uint32(uid), AccountGID: uint32(gid),
		AccountHome: u.accountHome, Home: u.home,
	}, nil
}

// parseSystemd extracts what renderSystemd needs; the caller re-renders and
// compares bytes, so anything not in the written form is rejected there.
func parseSystemd(data []byte, system bool) (unit, error) {
	u := unit{system: system}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "User="):
			u.account = strings.TrimPrefix(line, "User=")
		case strings.HasPrefix(line, "ExecStart=:"):
			args, err := splitSystemd(strings.TrimPrefix(line, "ExecStart=:"))
			if err != nil || len(args) != 3 {
				return u, errors.New("bad ExecStart")
			}
			u.binary, u.role = args[0], args[1]
		case strings.HasPrefix(line, "Environment="):
			args, err := splitSystemd(strings.TrimPrefix(line, "Environment="))
			if err != nil || len(args) != 1 {
				return u, errors.New("bad Environment")
			}
			k, v, _ := strings.Cut(args[0], "=")
			switch k {
			case "HOME":
				u.accountHome = v
			case "AGENTSMITH_HOME":
				u.home = v
			}
		}
	}
	return u, sc.Err()
}

// splitSystemd reads the double-quoted words writeSystemdArg writes.
func splitSystemd(s string) ([]string, error) {
	var out []string
	for len(s) > 0 {
		if s[0] == ' ' {
			s = s[1:]
			continue
		}
		if s[0] != '"' {
			return nil, errors.New("unquoted word")
		}
		var b strings.Builder
		i := 1
		for ; i < len(s); i++ {
			c := s[i]
			if c == '\\' && i+1 < len(s) {
				i++
				b.WriteByte(s[i])
				continue
			}
			if c == '%' && i+1 < len(s) && s[i+1] == '%' {
				i++
				b.WriteByte('%')
				continue
			}
			if c == '"' {
				break
			}
			b.WriteByte(c)
		}
		if i >= len(s) {
			return nil, errors.New("unterminated word")
		}
		out = append(out, b.String())
		s = s[i+1:]
	}
	return out, nil
}

// parsePlist extracts what renderPlist needs from a flat launchd plist.
func parsePlist(data []byte, system bool) (unit, error) {
	u := unit{system: system}
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	var stack []string
	var key, text string
	var args []string
	inEnv := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return u, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			stack = append(stack, t.Name.Local)
			text = ""
			if t.Name.Local == "dict" && len(stack) == 3 && key == "EnvironmentVariables" {
				inEnv = true
			}
		case xml.CharData:
			text += string(t)
		case xml.EndElement:
			name := t.Name.Local
			depth := len(stack)
			stack = stack[:len(stack)-1]
			switch {
			case name == "key":
				key = text
			case name == "dict" && depth == 3:
				inEnv = false
			case name == "string" && depth == 4 && key == "ProgramArguments":
				args = append(args, text)
			case name == "string" && depth == 4 && inEnv:
				switch key {
				case "HOME":
					u.accountHome = text
				case "AGENTSMITH_HOME":
					u.home = text
				}
			case name == "string" && depth == 3 && key == "UserName":
				u.account = text
			}
		}
	}
	if len(args) != 3 {
		return u, errors.New("bad ProgramArguments")
	}
	u.binary, u.role = args[0], args[1]
	return u, nil
}
