package runner

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runnername"
)

type Process struct {
	PID    int
	PPID   int
	Root   string
	Worker bool

	// A Windows SCM registration carries fallback identity even without a listener.
	registration bool
	serviceName  string
	serviceState string // api.Service* of that registration, "" unknown
	// unknownKey is a non-path identity; never probe it or treat it as managed.
	unknownKey      string
	created         int64 // retained locally for future teardown verification
	imageUnreadable bool  // an ancestry match is not image evidence for teardown
}

type Local struct {
	Root     string
	Removing bool
	// WorkerPID is a Runner.Worker of this runner, 0 without one.
	WorkerPID int
	api.RunnerState
}

var processLine = regexp.MustCompile(`^[ \t]*([0-9]+)[ \t]+([0-9]+)[ \t]+\S+[ \t]+(/.*?)/bin(?:\.[^/]+)?/Runner\.(Listener|Worker)(?:[ \t]|$)`)

func ParsePS(data []byte) []Process {
	var processes []Process
	for _, line := range bytes.Split(data, []byte("\n")) {
		fields := processLine.FindSubmatch(line)
		if fields == nil {
			continue
		}
		pid, pidErr := strconv.Atoi(string(fields[1]))
		ppid, ppidErr := strconv.Atoi(string(fields[2]))
		if pidErr != nil || ppidErr != nil || pid <= 0 {
			continue
		}
		processes = append(processes, Process{PID: pid, PPID: ppid, Root: filepath.Clean(string(fields[3])), Worker: string(fields[4]) == "Worker"})
	}
	return processes
}

// managedName: a managed runner's name, which is also its directory under
// runners/. The old form is <host slug>-<4 hex>; new runners are
// <os>-<arch>-<n> (runnername). Both stay valid, so runners created before
// keep serving.
var managedName = managedNameRE{}

type managedNameRE struct{}

var oldManagedName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*-[a-f0-9]{4}$`)

func (managedNameRE) MatchString(name string) bool {
	return oldManagedName.MatchString(name) || runnername.Valid(name)
}

func ManagedRoot(home, name string) string {
	if !managedName.MatchString(name) {
		return ""
	}
	return filepath.Join(home, "runners", name)
}

const unknownRootPrefix = "\x00windows-observed:"

// KnownRoot reports whether discovery has a filesystem path for this runner.
// Synthetic observed identities contain NUL and must never reach path operations.
func KnownRoot(root string) bool { return root != "" && !strings.ContainsRune(root, 0) }

// physicalRoot is used for identity only. Operations keep the configured path.
func physicalRoot(root string) string {
	if !KnownRoot(root) {
		return root
	}
	root = resolveRoot(root)
	if runtime.GOOS != "windows" {
		return root
	}
	root = strings.ToLower(root)
	if unc, ok := strings.CutPrefix(root, `\\?\unc\`); ok {
		return `\\` + unc
	}
	return strings.TrimPrefix(root, `\\?\`)
}

func resolveRoot(root string) string {
	if !KnownRoot(root) {
		return root
	}
	root = filepath.Clean(root)
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		return resolved
	} else if !os.IsNotExist(err) || filepath.Dir(root) == root {
		return root
	}
	return filepath.Join(resolveRoot(filepath.Dir(root)), filepath.Base(root))
}

func Snapshot(home string, cfg config.Config, processes []Process) []Local {
	return snapshot(home, cfg, processes, observedRunnerACLCheck)
}

func snapshot(home string, cfg config.Config, processes []Process, inspectObserved func(string) []string) []Local {
	byRoot := make(map[string]*Local)
	rootInfo := func(root string) *Local {
		key := physicalRoot(root)
		if byRoot[key] == nil {
			digest := sha256.Sum256([]byte(key))
			byRoot[key] = &Local{Root: root, RunnerState: api.RunnerState{RootHash: hex.EncodeToString(digest[:6])}}
		}
		return byRoot[key]
	}

	for _, observed := range cfg.Observe {
		if filepath.IsAbs(observed.Root) {
			local := rootInfo(filepath.Clean(observed.Root))
			local.Name, local.Scope, local.GitHubRunnerID = observed.Name, observed.Repo, observed.ID
			if observed.Name != "" || observed.Repo != "" || observed.ID != 0 {
				local.IdentitySource = api.RunnerIdentityObserve
			}
		}
	}
	for _, managed := range cfg.Managed {
		if root := ManagedRoot(home, managed.Name); root != "" {
			local := rootInfo(root)
			local.Root = root
			local.Managed, local.Name, local.Scope = true, managed.Name, managed.Repo
			local.IdentitySource = api.RunnerIdentityConfig
			local.Labels, local.NoDefaultLabels, local.Version = managed.Labels, managed.NoDefaultLabels, managed.Version
			local.Removing = managed.State == config.Removing
		}
	}
	serviceIdentities := make(map[*Local]serviceIdentity)
	registered := make(map[*Local]bool)
	listeners := make(map[int]*Local)
	for _, process := range processes {
		if !process.Worker {
			var local *Local
			if process.unknownKey != "" {
				key := unknownRootPrefix + process.unknownKey
				local = byRoot[key]
				if local == nil {
					digest := sha256.Sum256([]byte(key))
					local = &Local{Root: key, RunnerState: api.RunnerState{RootHash: hex.EncodeToString(digest[:6]), Exposed: []string{api.ExposedUnknown}}}
					byRoot[key] = local
				}
			} else {
				local = rootInfo(process.Root)
			}
			if fallback := windowsServiceIdentity(process.serviceName); fallback.name != "" {
				if _, exists := serviceIdentities[local]; !exists {
					serviceIdentities[local] = fallback
				}
			}
			if process.registration {
				if registered[local] {
					local.ServiceState = mergeServiceState(local.ServiceState, process.serviceState)
				} else {
					registered[local], local.ServiceState = true, process.serviceState
				}
				continue
			}
			local.Listener = true
			// PID-less service sightings describe state only; nothing may rely on listeners[0].
			if process.PID != 0 {
				listeners[process.PID] = local
			}
		}
	}
	for _, process := range processes {
		if !process.Worker {
			continue
		}
		local := listeners[process.PPID]
		if local == nil {
			local = byRoot[physicalRoot(process.Root)]
		}
		if local != nil {
			local.WorkerPID = process.PID
			if local.Listener {
				local.Busy = true
			}
		}
	}

	wanted := make(map[string]bool)
	for key, local := range byRoot {
		var found identity
		if !KnownRoot(local.Root) {
			// Synthetic sightings have no directory or identity file to inspect.
		} else if !local.Managed && inspectObserved != nil {
			local.Exposed = inspectObserved(local.Root)
		} else {
			found, _ = readIdentity(local.Root)
		}
		if found.ID != 0 || found.Name != "" || found.Scope != "" {
			local.IdentitySource = api.RunnerIdentityConfig
		}
		if found.ID != 0 {
			local.GitHubRunnerID = found.ID
		}
		if found.Name != "" {
			local.Name = found.Name
		}
		if found.Scope != "" {
			local.Scope = found.Scope
		}
		if local.Name == "" && !local.Managed {
			if fallback, ok := serviceIdentities[local]; ok {
				local.Name = fallback.name
				if local.IdentitySource == "" {
					local.IdentitySource = api.RunnerIdentityService
					local.ServiceScopeHint = fallback.scopeHint
				}
			} else {
				if KnownRoot(local.Root) {
					wanted[key] = true
				}
			}
		}
	}
	for root, identity := range systemdIdentities(wanted) {
		local := byRoot[root]
		local.Name = identity.Name
		if local.Scope == "" {
			local.Scope = identity.Scope
		}
	}
	out := make([]Local, 0, len(byRoot))
	for _, local := range byRoot {
		if local.Managed || local.Listener {
			local.ServiceState = "" // only for an observed runner that is down
		}
		out = append(out, *local)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Root == out[j].Root {
			return out[i].RootHash < out[j].RootHash
		}
		return out[i].Root < out[j].Root
	})
	return out
}

type identity struct {
	ID    int64
	Name  string
	Scope string
}

func readIdentity(root string) (identity, bool) {
	file, err := openRunnerIdentity(filepath.Join(root, ".runner"))
	if err != nil {
		return identity{}, false
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return identity{}, false
	}
	data, err := io.ReadAll(io.LimitReader(file, 64<<10))
	if err != nil {
		return identity{}, false
	}
	return parseIdentity(data)
}

// RegisteredID is the GitHub runner id a managed runner's .runner records,
// 0 when it cannot be read.
func RegisteredID(home, name string) int64 {
	root := ManagedRoot(home, name)
	if root == "" {
		return 0
	}
	id, ok := readIdentity(root)
	if !ok {
		return 0
	}
	return id.ID
}

func parseIdentity(data []byte) (identity, bool) {
	var raw struct {
		ID   int64  `json:"agentId"`
		Name string `json:"agentName"`
		URL  string `json:"gitHubUrl"`
	}
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	if json.Unmarshal(data, &raw) != nil {
		return identity{}, false
	}
	var scope string
	if parsed, err := url.Parse(raw.URL); err == nil && parsed.Scheme == "https" && strings.EqualFold(parsed.Host, "github.com") {
		candidate := strings.Trim(parsed.Path, "/")
		if validRepo(candidate) || repoPart.MatchString(candidate) {
			scope = candidate
		}
	}
	return identity{ID: max(raw.ID, 0), Name: raw.Name, Scope: scope}, true
}

var repoPart = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9_.-]*$`)

func validRepo(repo string) bool {
	owner, name, ok := strings.Cut(repo, "/")
	return ok && repoPart.MatchString(owner) && repoPart.MatchString(name)
}
