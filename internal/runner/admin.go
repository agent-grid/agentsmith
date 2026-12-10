package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/platform"
)

// The Windows admin path (SPEC.md §3.6): an elevated `runner observe` or
// `runner unobserve` or `runner list` cannot touch agent state, so it sends one request over a
// local pipe to the running agent service, which acts as the agent account.
// This file holds the platform-neutral protocol; admin_windows.go the pipe.

const (
	maxAdminRequest = 4 << 10
	maxAdminReply   = 1 << 20
	adminObserve    = "observe"
	adminList       = "list"
	adminUnobserve  = "unobserve"
)

type adminRequest struct {
	Op      string           `json:"op"`
	Root    string           `json:"root,omitempty"`
	Observe *config.Observed `json:"observe,omitempty"`
}

type adminRemoved struct {
	Name string `json:"name"`
	ID   int64  `json:"github_runner_id"`
}

type adminReply struct {
	Removed *adminRemoved     `json:"removed,omitempty"`
	OK      bool              `json:"ok"`
	Error   string            `json:"error,omitempty"`
	Runners []api.LocalRunner `json:"runners,omitempty"`
	// NoDiscovery: the list comes from agent.json alone (no process data).
	NoDiscovery bool `json:"no_discovery,omitempty"`
	// Usage: the request itself was invalid (exit 2); other refusals and
	// failures exit 1.
	Usage bool `json:"usage,omitempty"`
	// Orders names the runners a provision order created, read by the
	// agent so the elevated CLI never reads the agent home itself.
	Orders []string `json:"orders,omitempty"`
}

// noDiscoveryNote is printed (to stderr) with a list built without process data.
const noDiscoveryNote = "runner process discovery failed or is unavailable; runners listed from agent.json only"

var (
	errAdminServiceDown  = errors.New("the agentsmith-agent service is not running; start the agentsmith-agent service, or run as the agent account")
	errAdminServerIdent  = errors.New("the admin pipe is not served by the agent service; nothing was sent")
	errAdminTooLarge     = errors.New("admin request too large")
	errAdminNotPermitted = errors.New("the agent refused the request: an elevated administrator or SYSTEM is required")
)

// checkAdminServer is the client's server check (SPEC.md §3.6): the pipe
// server must be the process SCM reports for the running agent service,
// running as the agent account. A squatter that took the name while the
// service was down fails it, and the client sends nothing.
func checkAdminServer(serverPID, servicePID uint32, running bool, serverUser, agentUser string) error {
	if !running {
		return errAdminServiceDown
	}
	if serverPID == 0 || serverPID != servicePID || serverUser == "" || serverUser != agentUser {
		return errAdminServerIdent
	}
	return nil
}

// validateObserve holds the observe rules for the CLI and the admin path:
// the scope is validObserveScope's (owner/repo, owner, or none).
func validateObserve(home string, entry config.Observed) error {
	if strings.TrimSpace(entry.Name) == "" || len(entry.Name) > 256 || entry.ID < 0 || !validObserveScope(entry.Repo) {
		return cliutil.Usagef("observe requires --name NAME, an --id of 0 or more and an optional --repo owner/repo | --repo owner (needed for the runner's jobs to be attributed to this machine)")
	}
	return validateObserveRoot(home, entry.Root)
}

func validateObserveRoot(home, root string) error {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return cliutil.Usagef("runner ROOT must be an absolute, clean path")
	}
	if !localRootForm(runtime.GOOS, root) {
		return cliutil.Usagef(`runner ROOT must be a local drive path such as C:\runners\build-1 (no UNC or \\?\ or \\.\ paths)`)
	}
	// No existence check: observe exists for runners whose files the agent
	// cannot read, often not even stat. The state-dir check compares paths
	// (the home as given and resolved) and is best-effort: an 8.3 short name
	// or a junction can get past it. The entry only names a root.
	if home != "" && (within(home, root) || within(physicalRoot(home), root)) {
		return cliutil.Usagef("runner ROOT must not be inside the agent's state directory")
	}
	return nil
}

// localRootForm: on Windows a root is a drive-letter path. UNC (\\host\share),
// \\?\ and \\.\ paths would have the agent reach SMB or device namespaces.
func localRootForm(goos, root string) bool {
	if goos != "windows" {
		return true
	}
	letter := len(root) >= 3 && ('A' <= root[0]&^0x20 && root[0]&^0x20 <= 'Z')
	return letter && root[1] == ':' && (root[2] == '\\' || root[2] == '/')
}

func within(parent, child string) bool {
	if runtime.GOOS == "windows" {
		parent, child = strings.ToLower(parent), strings.ToLower(child)
	}
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// applyObserve validates and writes one entry; the same root replaces.
func applyObserve(home string, entry config.Observed) error {
	if err := validateObserve(home, entry); err != nil {
		return err
	}
	key := physicalRoot(entry.Root)
	return config.Update(home, func(cfg *config.Config) error {
		for i := range cfg.Observe {
			if physicalRoot(cfg.Observe[i].Root) == key {
				cfg.Observe[i] = entry
				return nil
			}
		}
		cfg.Observe = append(cfg.Observe, entry)
		return nil
	})
}

var (
	errObserveMissing   = errors.New("no observe entry matches that root")
	errObserveAmbiguous = errors.New("more than one observe entry matches that root; use the exact stored root")
	errObserveManaged   = errors.New("that root is a managed runner; use runner remove")
)

// applyUnobserve checks managed roots and removes one entry under the config
// lock. Root resolution is identity-only, as in applyObserve.
func applyUnobserve(home, root string) (config.Observed, error) {
	var removed config.Observed
	if err := validateObserveRoot("", root); err != nil {
		return removed, err
	}
	key := physicalRoot(root)
	err := config.Update(home, func(cfg *config.Config) error {
		for _, m := range cfg.Managed {
			if managed := ManagedRoot(home, m.Name); managed != "" && physicalRoot(managed) == key {
				return errObserveManaged
			}
		}
		index, matches := -1, 0
		for i, entry := range cfg.Observe {
			if entry.Root == root {
				index, matches = i, 1
				break
			}
			if physicalRoot(entry.Root) == key {
				index = i
				matches++
			}
		}
		if matches == 0 {
			return errObserveMissing
		}
		if matches > 1 {
			return errObserveAmbiguous
		}
		removed = cfg.Observe[index]
		cfg.Observe = append(cfg.Observe[:index], cfg.Observe[index+1:]...)
		return nil
	})
	return removed, err
}

// serveAdmin handles one connection: one bounded request, an admin check
// on the client, one reply. Logs carry no paths or principals.
//
// isAdmin returns an error only when the caller's thread is unusable (it
// could not stop impersonating); serveAdmin then refuses and returns it, and
// the caller must stop serving on that goroutine.
func serveAdmin(conn io.ReadWriter, home string, isAdmin func() (bool, error), list func(context.Context) (runnerList, error), logf func(string, ...any)) error {
	reply := func(r adminReply) { _ = writeLine(conn, r) }
	line, err := readLine(conn, maxAdminRequest)
	if err != nil {
		logf("admin request dropped: %s", adminReadReason(err))
		reply(adminReply{Error: "incomplete or oversized request"})
		return nil
	}
	admin, err := isAdmin()
	if err != nil {
		logf("admin request refused: could not check the client")
		reply(adminReply{Error: "the agent could not check the client; retry"})
		return err
	}
	if !admin {
		logf("admin request refused: the client is not an administrator")
		reply(adminReply{Error: errAdminNotPermitted.Error()})
		return nil
	}
	var req adminRequest
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&req) != nil {
		reply(adminReply{Error: "invalid request"})
		return nil
	}
	switch {
	case req.Op == adminObserve && req.Observe != nil && req.Root == "":
		if err := applyObserve(home, *req.Observe); err != nil {
			usage := cliutil.Code(err) == cliutil.Usage
			if !usage {
				err = errors.New("the agent could not write agent.json; see the agent log")
				logf("observe admin request failed to write agent state")
			}
			reply(adminReply{Error: err.Error(), Usage: usage})
			return nil
		}
		logf("observe entry added via admin request: name %q id %d", printable(req.Observe.Name), req.Observe.ID)
		reply(adminReply{OK: true})
	case req.Op == adminUnobserve && req.Observe == nil && req.Root != "":
		removed, err := applyUnobserve(home, req.Root)
		if err != nil {
			usage := cliutil.Code(err) == cliutil.Usage
			if !usage && !errors.Is(err, errObserveMissing) && !errors.Is(err, errObserveManaged) && !errors.Is(err, errObserveAmbiguous) {
				err = errors.New("the agent could not write agent.json; see the agent log")
				logf("unobserve admin request failed to write agent state")
			}
			reply(adminReply{Error: err.Error(), Usage: usage})
			return nil
		}
		logf("observe entry removed: name %q id %d", printable(removed.Name), removed.ID)
		reply(adminReply{OK: true, Removed: &adminRemoved{Name: removed.Name, ID: removed.ID}})
	case req.Op == adminList && req.Observe == nil && req.Root == "":
		listed, err := list(context.Background())
		if err != nil {
			reply(adminReply{Error: "the agent could not list its runners"})
			return nil
		}
		reply(adminReply{OK: true, Runners: listed.Runners, NoDiscovery: listed.NoDiscovery, Orders: listed.Orders})
	default:
		reply(adminReply{Error: "invalid request"})
	}
	return nil
}

func adminReadReason(err error) string {
	if errors.Is(err, errAdminTooLarge) {
		return "oversized"
	}
	return "incomplete"
}

// exchangeAdmin is the client half: write one request, read one reply.
func exchangeAdmin(conn io.ReadWriter, req adminRequest) (adminReply, error) {
	if err := writeLine(conn, req); err != nil {
		return adminReply{}, fmt.Errorf("send the admin request: %w", err)
	}
	line, err := readLine(conn, maxAdminReply)
	if err != nil {
		return adminReply{}, errors.New("the agent service did not reply; check the agent log")
	}
	var reply adminReply
	if json.Unmarshal(line, &reply) != nil {
		return adminReply{}, errors.New("invalid reply from the agent service")
	}
	if !reply.OK {
		err := errors.New(printable(reply.Error))
		if reply.Usage {
			return reply, cliutil.Wrap(cliutil.Usage, err)
		}
		return reply, err
	}
	return reply, nil
}

func writeLine(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(data, '\n'))
	return err
}

// readLine reads up to the first newline, refusing more than limit bytes.
// EOF or a read error before the newline is an incomplete request.
func readLine(r io.Reader, limit int) ([]byte, error) {
	var buf []byte
	chunk := make([]byte, 4096)
	for {
		n, err := r.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if i := bytes.IndexByte(buf, '\n'); i >= 0 && i <= limit {
			return buf[:i], nil
		}
		if len(buf) > limit {
			return nil, errAdminTooLarge
		}
		if err != nil {
			return nil, io.ErrUnexpectedEOF
		}
	}
}

type runnerList struct {
	Runners     []api.LocalRunner
	Local       []Local
	NoDiscovery bool
	Orders      []string // runner names a provision order created (orders.json)
}

// localRunners is `runner list`, shared by the CLI and the agent's admin
// path. When process listing is unsupported, or fails on Windows (an
// incomplete service or process scan), the list comes from agent.json alone
// and says so; elsewhere a failed ps stays an error.
func localRunners(ctx context.Context, home string, ps func(context.Context) ([]Process, error)) (runnerList, error) {
	cfg, err := config.Load(home)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return runnerList{}, err
	}
	processes, err := boundedList(ctx, ps, listTimeout)
	fallback := listFallback(runtime.GOOS, err)
	if err != nil && !fallback {
		return runnerList{}, errors.New("runner discovery failed: `ps` did not run; check that ps is on PATH")
	}
	if fallback {
		processes = nil
	}
	local := Snapshot(home, cfg, processes)
	// On the admin path this runs in the agent service, as the agent
	// account: the only process that reads orders.json for the list.
	return runnerList{Runners: ToAPI(local), Local: local, NoDiscovery: fallback, Orders: orderRunners(home)}, nil
}

// adminStop is what the pipe server returns when it stops accepting
// connections: nil when ctx ended (shutdown), otherwise an error carrying the
// Windows error code only, so superviseAdmin logs it and restarts the server.
func adminStop(ctx context.Context, code uintptr) error {
	if ctx.Err() != nil {
		return nil
	}
	return fmt.Errorf("admin pipe stopped accepting connections (error %d)", code)
}

func listFallback(goos string, err error) bool {
	return err != nil && (goos == "windows" || errors.Is(err, platform.ErrNotOnWindows) || errors.Is(err, errListTimeout))
}

// listTimeout bounds the process scan for `runner list`, as the agent loop
// bounds its own (5 s). The admin pipe serves one client at a time, so a
// slow scan must not hold it.
var listTimeout = 5 * time.Second

var errListTimeout = errors.New("runner process scan timed out")

// boundedList runs ps with a deadline and stops waiting at the deadline even
// if ps ignores ctx; its late result is dropped.
func boundedList(ctx context.Context, ps func(context.Context) ([]Process, error), limit time.Duration) ([]Process, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	type result struct {
		processes []Process
		err       error
	}
	done := make(chan result, 1)
	go func() {
		processes, err := ps(ctx)
		done <- result{processes, err}
	}()
	select {
	case r := <-done:
		return r.processes, r.err
	case <-ctx.Done():
		return nil, errListTimeout
	}
}

// fromAPI turns the agent's reply back into rows for PrintTable.
func fromAPI(runners []api.LocalRunner) []Local {
	local := make([]Local, 0, len(runners))
	for _, r := range runners {
		local = append(local, Local{Root: r.Root, Removing: r.State == api.LocalRemoving, RunnerState: r.RunnerState})
	}
	return local
}
