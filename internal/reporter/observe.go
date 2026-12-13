package reporter

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/provcmd"
	"github.com/agent-grid/agentsmith/internal/redact"
	"github.com/agent-grid/agentsmith/internal/runner"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/mem"
)

var errSelection = errors.New("select a runner using owner/repo:registration-ID=absolute-root")

// Only this local type contains paths. Neither runner files nor legacy
// agent state are opened, even when the reporting user has access.
type selection struct {
	Repo string `json:"repo"`
	ID   int64  `json:"id"`
	Root string `json:"root"`
}

func parseSelection(s string) (selection, error) {
	key, root, ok := strings.Cut(s, "=")
	repo, n, colon := strings.Cut(key, ":")
	id, err := strconv.ParseInt(n, 10, 64)
	if !ok || !colon || err != nil || strconv.FormatInt(id, 10) != n {
		return selection{}, errSelection
	}
	return selection{Repo: repo, ID: id, Root: root}, nil
}

func validRoot(path string) bool {
	if !utf8.ValidString(path) || strings.IndexFunc(path, unicode.IsControl) >= 0 || !filepath.IsAbs(path) ||
		filepath.Clean(path) != path || filepath.Dir(path) == path {
		return false
	}
	if runtime.GOOS == "windows" {
		volume := filepath.VolumeName(path)
		if len(volume) != 2 || volume[1] != ':' || !filepath.IsLocal(path[3:]) || strings.ContainsAny(path[2:], `:*?"<>|`) {
			return false
		}
	}
	return true
}

func rootKey(s string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(s)
	}
	return s
}

func validateSelections(runners []selection) error {
	ids := make(map[string]bool)
	roots := make(map[string]bool)
	for _, r := range runners {
		if !provcmd.ValidRepo(strings.ToLower(r.Repo)) || redact.String(r.Repo) != r.Repo || secretLike.MatchString(r.Repo) ||
			r.ID <= 0 || r.ID > 1<<53-1 || !validRoot(r.Root) {
			return errSelection
		}
		id := strings.ToLower(r.Repo) + ":" + strconv.FormatInt(r.ID, 10)
		root := rootKey(r.Root)
		if ids[id] || roots[root] {
			return errors.New("select each registration and local runner root only once")
		}
		ids[id], roots[root] = true, true
	}
	return nil
}

func listProcesses(ctx context.Context) ([]runner.Process, error) {
	scan, err := runner.ScanProcesses(ctx)
	if err != nil {
		return nil, err
	}
	if !runner.Visible(scan, runner.CurrentUserNames(), runner.ProcHidden) {
		return nil, errors.New("incomplete process visibility")
	}
	return scan.Processes, nil
}

// Match only live listeners. A stopped service may have a registration in
// the Windows SCM but no PID. Do not infer a live runner from that row.
func observed(selected []selection, ps []runner.Process) ([]api.ReportRunner, bool) {
	listeners := map[string]int{}
	parents := map[int]string{}
	busy := map[string]bool{}
	for _, p := range ps {
		if p.PID <= 0 || p.Worker {
			continue
		}
		if !runner.KnownRoot(p.Root) {
			return nil, false
		}
		root := rootKey(p.Root)
		parents[p.PID] = root
		if listeners[root] != 0 {
			listeners[root] = -1
		} else {
			listeners[root] = p.PID
		}
	}
	for _, p := range ps {
		if !p.Worker {
			continue
		}
		key := parents[p.PPID]
		if key == "" {
			key = rootKey(p.Root)
		}
		if listeners[key] > 0 {
			busy[key] = true
		}
	}
	var out []api.ReportRunner
	for _, r := range selected {
		key := rootKey(r.Root)
		if listeners[key] < 0 {
			return nil, false
		}
		if listeners[key] > 0 {
			out = append(out, api.ReportRunner{Repo: r.Repo, ID: r.ID, Busy: busy[key]})
		}
	}
	return out, true
}

func percent(n float64) *float64 {
	if math.IsNaN(n) || n < 0 || n > 100 {
		return nil
	}
	return &n
}

// Measure only the three allowed system-wide percentages. Unavailable
// counters stay absent and do not discard the other observations.
func measure(ctx context.Context, dir string) (processor, memory, volume *float64) {
	if p, err := cpu.PercentWithContext(ctx, 250*time.Millisecond, false); err == nil && len(p) == 1 {
		processor = percent(p[0])
	}
	if m, err := mem.VirtualMemoryWithContext(ctx); err == nil && m.Total != 0 && m.Available <= m.Total {
		memory = percent(100 * float64(m.Total-m.Available) / float64(m.Total))
	}
	if d, err := disk.UsageWithContext(ctx, dir); err == nil && d.Total != 0 {
		volume = percent(100 * float64(d.Used) / float64(d.Total))
	}
	return
}

func (c *cli) sample(ctx context.Context, cfg config) api.ReportHeartbeat {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	h := api.ReportHeartbeat{Discovery: "unknown"}
	h.CPUPct, h.MemPct, h.DiskPct = c.metrics(ctx, c.dir)
	if cfg.Mode == "ci" {
		if len(cfg.Runners) == 0 {
			h.Discovery = "known"
		} else if ps, err := c.processes(ctx); err == nil {
			if runners, ok := observed(cfg.Runners, ps); ok {
				h.Discovery = "known"
				h.Runners = runners
			}
		}
	}
	h.SentAt = c.now().Unix()
	return h
}
