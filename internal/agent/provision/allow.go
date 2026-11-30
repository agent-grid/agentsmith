// Package provision is the agent side of "Run a repo on the fleet"
// (SPEC.md §3.5): the root-owned allowlist that opts a machine in, and the
// executor for the provision orders a server sends in heartbeat responses.
package provision

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/runnername"
)

// Path is the root-owned allowlist. Only a person at the machine writes it
// (sudo agentsmith agent provision allow, or the installer); the agent
// account, and so any job on its runners, cannot. Tests point it elsewhere.
var Path = defaultPath()

func defaultPath() string {
	if runtime.GOOS == "darwin" {
		return "/Library/Application Support/agentsmith/provision.json"
	}
	return "/etc/agentsmith/provision.json"
}

// MaxEntries caps the allowlist.
const MaxEntries = 100

const maxFileSize = 64 << 10

// checkPath enforces the root rule: the file and every directory on its
// path are owned by root, not writable by group or others, with no foreign
// ACL write (config.Trust with EUID 0). Tests replace it.
var checkPath = func(path string) error {
	t := config.SystemTrust()
	t.EUID = 0
	return t.CheckPath(path)
}

// euid is the effective user id; tests replace it.
var euid = os.Geteuid

type file struct {
	Allow []string `json:"allow"`
	// Roles: the role labels the machine accepts from orders, per allow
	// entry. Absent for an entry: runnername.DefaultRole only. Written only
	// for entries with other roles, so a file without them still reads on
	// older agents.
	Roles map[string][]string `json:"roles,omitempty"`
}

var (
	ownerRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	repoRE  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

// ValidEntry reports whether e is "owner" or "owner/repo" as GitHub allows.
func ValidEntry(e string) bool {
	owner, repo, hasRepo := strings.Cut(e, "/")
	if !ownerRE.MatchString(owner) {
		return false
	}
	if !hasRepo {
		return true
	}
	return repoRE.MatchString(repo) && repo != "." && repo != ".."
}

// ValidRepo reports whether repo is a valid "owner/repo".
func ValidRepo(repo string) bool {
	return strings.Contains(repo, "/") && ValidEntry(repo)
}

// normalize lowercases, checks and de-duplicates entries, sorted.
func normalize(entries []string) ([]string, error) {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		e = strings.ToLower(strings.TrimSpace(e))
		if !ValidEntry(e) {
			return nil, fmt.Errorf("%q is not an owner or owner/repo", e)
		}
		if !slices.Contains(out, e) {
			out = append(out, e)
		}
	}
	if len(out) > MaxEntries {
		return nil, fmt.Errorf("at most %d allowlist entries", MaxEntries)
	}
	slices.Sort(out)
	return out, nil
}

// Load reads the allowlist. A missing file is an error wrapping
// os.ErrNotExist: provisioning is off. A file that fails the root rule, or
// does not parse, is an error too, and also means off.
func Load() ([]string, error) {
	f, err := loadFile()
	return f.Allow, err
}

// LoadRoles reads the role labels the machine accepts, per allow entry,
// with DefaultRole filled in for entries that name none.
func LoadRoles() (map[string][]string, error) {
	f, err := loadFile()
	if err != nil {
		return nil, err
	}
	return Resolve(f.Allow, f.Roles), nil
}

// Resolve gives every allow entry its roles, DefaultRole when it names none.
func Resolve(allow []string, roles map[string][]string) map[string][]string {
	out := make(map[string][]string, len(allow))
	for _, e := range allow {
		if r := roles[e]; len(r) > 0 {
			out[e] = slices.Clone(r)
		} else {
			out[e] = []string{runnername.DefaultRole}
		}
	}
	return out
}

// normalizeRoles checks the roles of each entry (each a valid role label;
// at most 8) and drops entries that are not in allow or name only the
// default.
func normalizeRoles(allow []string, roles map[string][]string) (map[string][]string, error) {
	out := map[string][]string{}
	for e, list := range roles {
		e = strings.ToLower(strings.TrimSpace(e))
		if !slices.Contains(allow, e) {
			continue
		}
		var clean []string
		for _, r := range list {
			if err := runnername.RoleLabel(r); err != nil {
				return nil, fmt.Errorf("role %q for %s: %w", r, e, err)
			}
			if !slices.Contains(clean, r) {
				clean = append(clean, r)
			}
		}
		if len(clean) > 8 {
			return nil, fmt.Errorf("at most 8 roles for %s", e)
		}
		slices.Sort(clean)
		if len(clean) == 0 || (len(clean) == 1 && clean[0] == runnername.DefaultRole) {
			continue
		}
		out[e] = clean
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func loadFile() (file, error) {
	var zero file
	if err := checkPath(Path); err != nil {
		return zero, err
	}
	f, err := os.Open(Path)
	if err != nil {
		return zero, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return zero, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxFileSize {
		return zero, fmt.Errorf("%s: not a regular file of at most 64 KiB", Path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return zero, err
	}
	var parsed file
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&parsed); err != nil {
		return zero, fmt.Errorf("%s: %w", Path, err)
	}
	allow, err := normalize(parsed.Allow)
	if err != nil {
		return zero, err
	}
	roles, err := normalizeRoles(allow, parsed.Roles)
	if err != nil {
		return zero, fmt.Errorf("%s: %w", Path, err)
	}
	return file{Allow: allow, Roles: roles}, nil
}

// Allows reports whether the allowlist names repo, or its owner
// (case-insensitive).
func Allows(allow []string, repo string) bool {
	repo = strings.ToLower(repo)
	if !ValidRepo(repo) {
		return false
	}
	owner, _, _ := strings.Cut(repo, "/")
	return slices.Contains(allow, repo) || slices.Contains(allow, owner)
}

// ErrNotRoot is returned by Write when not running as root.
var ErrNotRoot = errors.New("changing the provisioning allowlist needs root: run it with sudo")

// Write replaces the allowlist with entries and their roles (root only).
// The file is written 0644 in a 0755 directory, both owned by root, through
// a rename, then checked with the root rule. An empty list removes the
// file: provisioning is off.
func Write(entries []string, roles map[string][]string) error {
	if euid() != 0 {
		return ErrNotRoot
	}
	list, err := normalize(entries)
	if err != nil {
		return err
	}
	clean, err := normalizeRoles(list, roles)
	if err != nil {
		return err
	}
	dir := filepath.Dir(Path)
	if len(list) == 0 {
		if err := os.Remove(Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(file{Allow: list, Roles: clean}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".provision-*.json")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, Path); err != nil {
		return err
	}
	return checkPath(Path)
}

// TrustNote is printed when a whole owner is allowed (SPEC.md §3.5).
func TrustNote(entry string) string {
	if strings.Contains(entry, "/") {
		return ""
	}
	return fmt.Sprintf("allowing %s trusts every repo admin in %s; allow single repos (%s/REPO) to trust fewer people", entry, entry, entry)
}
