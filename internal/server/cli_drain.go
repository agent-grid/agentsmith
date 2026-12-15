package server

// `agentsmith server drain` and `server undrain` (SPEC.md §8, §3.4 "The CLI").
// They write the server's database like `server watch`; the running server
// picks the change up at the machine's next heartbeat.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Exit codes of `server drain` (SPEC.md §8). 3 to 6 mean something else here
// than for other commands.
const (
	drainExitDraining = 3 // --wait timed out while still draining
	drainExitPending  = 4 // --wait timed out pending or stale
	drainExitIdle     = 5 // --wait timed out idle: not safe to reboot
	drainExitGaveUp   = 6 // the drain ended, was replaced or overridden, or the machine was revoked
)

// drainPoll is how often --wait reads the state again.
const drainPoll = 2 * time.Second

func (c *cli) clockNow() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *cli) pause(d time.Duration) {
	if c.sleep != nil {
		c.sleep(d)
		return
	}
	time.Sleep(d)
}

// failure turns any error into exit 1 with its one line, keeping usage (2).
func failure(err error) error {
	if err == nil || cliutil.Code(err) == cliutil.Usage {
		return err
	}
	return cliutil.Errorf(cliutil.Failure, "%s", cliutil.Line(err))
}

// openDrainAdmin applies the CLI rules: the effective user owns the data
// directory (so sudo cannot leave root-owned database files behind), and the
// database already exists (never created here).
func openDrainAdmin(dataDir string) (*store.Store, error) {
	dir, err := resolveDataDir(dataDir)
	if err != nil {
		return nil, err
	}
	if err := checkDataDirOwner(dir); err != nil {
		return nil, err
	}
	fi, err := os.Lstat(filepath.Join(dir, dbFileName))
	if err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("no database in %s: run `agentsmith server init` and start the server once (or pass --data-dir)", dir)
	}
	_, st, err := openAdmin(dir)
	return st, err
}

// checkDataDirOwner refuses a data directory the effective user does not
// own, root included.
func checkDataDirOwner(dir string) error {
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("no data directory %s: run `agentsmith server init` first (or pass --data-dir)", dir)
	}
	if err != nil {
		return err
	}
	if uid, ok := ownerUID(fi); ok && uid != os.Geteuid() {
		return fmt.Errorf("%s belongs to another user; run this command as that user (sudo -u), so no file in it changes owner", dir)
	}
	return nil
}

// resolveMachine: an exact id wins; otherwise the name must match exactly
// one machine, case-insensitive. An input that is one machine's id and
// another machine's name is ambiguous.
func resolveMachine(ctx context.Context, st *store.Store, input string) (store.MachineRow, error) {
	rows, err := st.ListMachines(ctx)
	if err != nil {
		return store.MachineRow{}, err
	}
	var byID *store.MachineRow
	var byName []store.MachineRow
	for i, m := range rows {
		if m.ID == input {
			byID = &rows[i]
		}
		if strings.EqualFold(m.DisplayName, input) {
			byName = append(byName, m)
		}
	}
	others := slices.DeleteFunc(slices.Clone(byName), func(m store.MachineRow) bool { return byID != nil && m.ID == byID.ID })
	switch {
	case byID != nil && len(others) == 0:
		return *byID, nil
	case byID != nil:
		return store.MachineRow{}, fmt.Errorf("ambiguous machine: it is the id of %s and the name of %s", listMachines([]store.MachineRow{*byID}), listMachines(others))
	case len(byName) == 1:
		return byName[0], nil
	case len(byName) > 1:
		return store.MachineRow{}, fmt.Errorf("ambiguous machine name; use one of the ids: %s", listMachines(byName))
	}
	return store.MachineRow{}, fmt.Errorf("no machine with that id or name; machines: %s", listMachines(rows))
}

func listMachines(rows []store.MachineRow) string {
	if len(rows) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(rows))
	for i, m := range rows {
		if i == 20 {
			parts = append(parts, fmt.Sprintf("and %d more", len(rows)-20))
			break
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", m.ID, cleanName(m.DisplayName)))
	}
	return strings.Join(parts, ", ")
}

// cleanName strips control characters (C0 with ESC, DEL and C1) from an
// attacker-influenced name before it reaches a terminal.
func cleanName(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return -1
		}
		return r
	}, s)
}

func (c *cli) drain(args []string) error {
	fs := c.flagSet("drain")
	dataDir := fs.String("data-dir", "", "data directory")
	until := fs.String("until", "", "reboot or undrain: how the drain ends")
	wait := fs.Bool("wait", false, "wait until the machine is drained")
	timeout := fs.Duration("timeout", 30*time.Minute, "with --wait: give up after this long (0 checks once)")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	switch {
	case len(pos) != 1:
		return cliutil.Usagef("usage: agentsmith server drain <machine> --until reboot|undrain [--wait] [--timeout 30m]")
	case *until != api.UntilReboot && *until != api.UntilUndrain:
		return cliutil.Usagef("--until must be reboot or undrain")
	case *timeout < 0:
		return cliutil.Usagef("--timeout must not be negative")
	}
	st, err := openDrainAdmin(*dataDir)
	if err != nil {
		return failure(err)
	}
	defer st.Close()
	ctx := context.Background()
	m, err := resolveMachine(ctx, st, pos[0])
	if err != nil {
		return failure(err)
	}
	s := Server{Store: st, Now: c.clockNow}
	change, err := s.startDrain(ctx, m.ID, *until, store.DrainActor{Actor: store.ActorCLI})
	if err != nil {
		return failure(err)
	}
	md, err := c.drainState(ctx, st, m.ID)
	if err != nil {
		return failure(err)
	}
	fmt.Fprintln(c.stdout, drainLine(md, false))
	if !*wait {
		return nil
	}
	deadline := c.clockNow().Add(*timeout)
	for {
		row, err := st.MachineDrain(ctx, m.ID)
		if err != nil {
			return failure(err)
		}
		if row.Revoked {
			return cliutil.Errorf(drainExitGaveUp, "gave up: the machine was revoked")
		}
		md, err := c.drainState(ctx, st, m.ID)
		if err != nil {
			return failure(err)
		}
		switch {
		case md == nil || md.Rev != change.Rev:
			return cliutil.Errorf(drainExitGaveUp, "gave up: the drain was ended or replaced")
		case md.State == api.DrainOverridden:
			return cliutil.Errorf(drainExitGaveUp, "gave up: the drain was overridden on the machine (agentsmith agent undrain)")
		case md.State == api.DrainDrained && !md.Stale && md.ObservedJobs == 0:
			fmt.Fprintln(c.stdout, drainLine(md, false))
			return nil
		}
		if !c.clockNow().Before(deadline) {
			return waitTimeout(md)
		}
		c.pause(drainPoll)
	}
}

// drainState is the same view the dashboard shows.
func (c *cli) drainState(ctx context.Context, st *store.Store, id string) (*api.MachineDrain, error) {
	row, err := st.GetMachine(ctx, id)
	if err != nil {
		return nil, err
	}
	now := c.clockNow()
	md, _, err := drainView(ctx, st, id, row.Current(now), now)
	return md, err
}

func waitTimeout(md *api.MachineDrain) error {
	line := drainLine(md, false)
	switch {
	case md.State == api.DrainPending || md.Stale:
		return cliutil.Errorf(drainExitPending, "timed out: %s", line)
	case md.State == api.DrainIdle, md.State == api.DrainDrained:
		// Drained with an observed runner mid-job: not safe to reboot.
		return cliutil.Errorf(drainExitIdle, "timed out, not safe to reboot: %s", line)
	}
	var waiting []string
	for _, r := range md.Runners {
		if !r.Managed {
			continue // only watched: never waited for (#122)
		}
		switch r.State {
		case api.RunnerJob, api.RunnerStopping, api.RunnerStuck, api.RunnerUncertain:
			name := cleanName(r.Name)
			if name == "" {
				name = "unnamed runner " + cleanName(r.RootHash)
			}
			waiting = append(waiting, fmt.Sprintf("%s (%s)", name, r.State))
		}
	}
	if len(waiting) == 0 {
		return cliutil.Errorf(drainExitDraining, "timed out: %s", line)
	}
	return cliutil.Errorf(drainExitDraining, "timed out: %s; waiting for %s", line, strings.Join(waiting, ", "))
}

func (c *cli) undrain(args []string) error {
	fs := c.flagSet("undrain")
	dataDir := fs.String("data-dir", "", "data directory")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return cliutil.Usagef("usage: agentsmith server undrain <machine>")
	}
	st, err := openDrainAdmin(*dataDir)
	if err != nil {
		return failure(err)
	}
	defer st.Close()
	ctx := context.Background()
	m, err := resolveMachine(ctx, st, pos[0])
	if err != nil {
		return failure(err)
	}
	s := Server{Store: st, Now: c.clockNow}
	change, err := s.undrain(ctx, m.ID, store.DrainActor{Actor: store.ActorCLI})
	if err != nil {
		return failure(err)
	}
	if change.Action == "" {
		fmt.Fprintln(c.stdout, "serving: no drain to end")
		return nil
	}
	fmt.Fprintln(c.stdout, "returning: waiting for agent")
	return nil
}

// drainLine is the one-line state of SPEC.md §3.4, for the terminal.
func drainLine(md *api.MachineDrain, returning bool) string {
	if md == nil {
		if returning {
			return "returning: waiting for agent"
		}
		return "serving"
	}
	count := func(state string) int {
		n := 0
		for _, r := range md.Runners {
			// Runners the agent only observes never hold a drain (#122).
			if r.Managed && r.State == state {
				n++
			}
		}
		return n
	}
	plural := func(n int, one, many string) string {
		if n == 1 {
			return fmt.Sprintf("%d %s", n, one)
		}
		return fmt.Sprintf("%d %s", n, many)
	}
	var line string
	switch md.State {
	case api.DrainPending:
		line = map[string]string{
			api.ReasonOffline:     "pending: drain requested, machine offline",
			api.ReasonUnsupported: "pending: agent too old to drain",
		}[md.Reason]
		if line == "" {
			line = "pending: waiting for agent acknowledgement"
		}
	case api.DrainDraining:
		var parts []string
		if n := count(api.RunnerJob); n > 0 {
			parts = append(parts, plural(n, "job running", "jobs running"))
		}
		if n := count(api.RunnerStopping); n > 0 {
			parts = append(parts, "stopping "+plural(n, "runner", "runners"))
		}
		if n := count(api.RunnerStuck); n > 0 {
			parts = append(parts, plural(n, "runner did not stop", "runners did not stop"))
		}
		if n := count(api.RunnerUncertain); n > 0 {
			parts = append(parts, plural(n, "stop not confirmed", "stops not confirmed"))
		}
		if md.Reason == api.ReasonGitHubJob || len(parts) == 0 {
			parts = append(parts, "GitHub still shows a job")
		}
		line = "draining: " + strings.Join(parts, " · ")
	case api.DrainIdle:
		switch md.Reason {
		case api.ReasonListening:
			line = "idle: stop " + plural(count(api.RunnerListening), "listening runner", "listening runners")
		case api.ReasonWrapper:
			line = "idle: " + plural(count(api.RunnerWrapper), "runner's wrapper still running", "runners' wrappers still running")
		case api.ReasonLimitedView:
			line = "idle as far as visible: cannot see other users' processes"
		case api.ReasonLauncher:
			line = "idle: a runner launcher with no known runner is still running"
		default:
			line = "idle: confirming for 60 s"
		}
	case api.DrainDrained:
		line = "drained: safe to reboot"
		if md.ObservedJobs > 0 {
			line = "drained: 1 runner this agent only watches is running a job; a reboot would interrupt it"
			if md.ObservedJobs > 1 {
				line = "drained: " + plural(md.ObservedJobs, "", "runners this agent only watches are") + " running a job; a reboot would interrupt them"
			}
		}
		if md.Reason == api.ReasonRebooted {
			line = "drained: rebooted, undrain to return"
		}
		if md.Stale {
			line = "drained (last known)"
		}
	case api.DrainOverridden:
		line = "overridden: undrained on the machine"
	default:
		line = md.State
	}
	if md.Stale && md.ReportedAt != nil {
		line += fmt.Sprintf(" · offline, last known %s", md.ReportedAt.UTC().Format("15:04 UTC"))
	}
	return line
}
