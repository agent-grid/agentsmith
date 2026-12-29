package cloud

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Keep the portable v1 schema independent of the live dashboard. In
// particular, exports contain aggregate counts but no runner mappings.
type historyExport struct {
	Version          int
	Workspace        string
	ExportedAt       int64
	Devices          []historyDevice
	Connected, Stale bool
	LastSync         int64
	Problem          string
	Repos            []historyRepo
	Jobs             []historyJob
}

func (h *historyExport) fields() historyRecord {
	return historyRecord{
		"version": &h.Version, "workspace": &h.Workspace, "exported_at": &h.ExportedAt,
		"fleet": historyRecord{"devices": historyRows(&h.Devices, (*historyDevice).fields)},
		"github": historyRecord{
			"connected": &h.Connected, "stale": &h.Stale, "last_sync": &h.LastSync, "error": &h.Problem,
			"repos": historyRows(&h.Repos, (*historyRepo).fields),
			"jobs":  historyRows(&h.Jobs, (*historyJob).fields),
		},
	}
}

type historyDevice struct {
	ID, Alias, Mode, OS, Arch, Discovery string
	Online                               bool
	LastSeen                             int64
	CPU, Memory, Disk                    *float64
	Busy                                 *bool
	RunnerCount, BusyCount               *int
	Samples                              []historySample
}

func (v *historyDevice) fields() historyRecord {
	return historyRecord{
		"id": &v.ID, "alias": &v.Alias, "mode": &v.Mode, "os": &v.OS, "arch": &v.Arch,
		"online": &v.Online, "last_seen": &v.LastSeen,
		"cpu_pct": &v.CPU, "mem_pct": &v.Memory, "disk_pct": &v.Disk,
		"discovery": &v.Discovery, "busy": &v.Busy, "runner_count": &v.RunnerCount,
		"busy_count": &v.BusyCount, "runners": historyNoRunners,
		"samples": historyRows(&v.Samples, (*historySample).fields),
	}
}

type historySample struct {
	At                int64
	CPU, Memory, Disk *float64
}

func (p *historySample) fields() historyRecord {
	return historyRecord{"at": &p.At, "cpu_pct": &p.CPU, "mem_pct": &p.Memory, "disk_pct": &p.Disk}
}

type historyRepo struct {
	ID      int64
	Name    string
	Enabled bool
}

func (r *historyRepo) fields() historyRecord {
	return historyRecord{"id": &r.ID, "name": &r.Name, "enabled": &r.Enabled}
}

type historyJob struct {
	ID, RunnerID, Queued, Started, Completed int64
	Repo, Status, Conclusion                 string
}

func (j *historyJob) fields() historyRecord {
	return historyRecord{
		"id": &j.ID, "repo": &j.Repo, "runner_id": &j.RunnerID,
		"status": &j.Status, "conclusion": &j.Conclusion, "queued_at": &j.Queued,
		"started_at": &j.Started, "completed_at": &j.Completed,
		"url": new(string), // Never carry a remote URL into the offline view.
	}
}

var (
	historyDeviceID   = regexp.MustCompile(`^[a-f0-9]{32}$`)
	historyAlias      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9 ._-]{0,63}$`)
	historyRepository = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*/[a-zA-Z0-9_.-]+$`)
	historyCode       = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
)

func historyTime(t int64) bool { return t >= 0 && t <= 253402300799 } // through 9999 UTC
func historyID(id int64) bool  { return id > 0 && id <= 1<<53-1 }

// Zero denotes an unknown time, even for a completed job. Compare the
// remaining events in order, including queue to completion without a start.
func (j historyJob) validTimes() bool {
	var previous int64
	for _, at := range [...]int64{j.Queued, j.Started, j.Completed} {
		if at == 0 {
			continue
		}
		if !historyTime(at) || at < previous {
			return false
		}
		previous = at
	}
	return true
}

func historyPercentages(values ...*float64) bool {
	for _, p := range values {
		if p != nil && (*p < 0 || *p > 100) {
			return false
		}
	}
	return true
}

func (v *historyDevice) valid() bool {
	if !historyDeviceID.MatchString(v.ID) || !historyAlias.MatchString(v.Alias) ||
		strings.TrimSpace(v.Alias) != v.Alias || (v.Mode != "ci" && v.Mode != "personal") ||
		(v.OS != "linux" && v.OS != "darwin" && v.OS != "windows") ||
		(v.Arch != "amd64" && v.Arch != "arm64") || !historyTime(v.LastSeen) ||
		(v.LastSeen == 0 && v.Online) || !historyPercentages(v.CPU, v.Memory, v.Disk) {
		return false
	}
	var previous int64
	for _, p := range v.Samples {
		if p.At <= previous || !historyTime(p.At) || !historyPercentages(p.CPU, p.Memory, p.Disk) {
			return false
		}
		previous = p.At
	}
	if v.Discovery == "unknown" {
		return v.Busy == nil && v.BusyCount == nil && v.RunnerCount == nil
	}
	return v.Mode == "ci" && v.Discovery == "known" && v.Busy != nil &&
		v.BusyCount != nil && v.RunnerCount != nil && *v.BusyCount >= 0 &&
		*v.BusyCount <= *v.RunnerCount && *v.Busy == (*v.BusyCount > 0)
}

func (h *historyExport) valid() bool {
	if h.Version != 1 || h.ExportedAt == 0 || !historyTime(h.ExportedAt) ||
		h.Workspace == "" || strings.TrimSpace(h.Workspace) != h.Workspace ||
		utf8.RuneCountInString(h.Workspace) > 80 ||
		strings.IndexFunc(h.Workspace, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 ||
		!historyTime(h.LastSync) || (h.Problem != "" && !historyCode.MatchString(h.Problem)) {
		return false
	}
	devices := make(map[string]bool)
	for i := range h.Devices {
		v := &h.Devices[i]
		if !v.valid() || devices[v.ID] {
			return false
		}
		devices[v.ID] = true
	}
	repos := make(map[string]bool)
	ids := make(map[int64]bool)
	for _, r := range h.Repos {
		if !h.Connected || !r.Enabled || !historyID(r.ID) || ids[r.ID] ||
			!historyRepository.MatchString(r.Name) || strings.HasSuffix(r.Name, "/.") ||
			strings.HasSuffix(r.Name, "/..") || repos[r.Name] {
			return false
		}
		ids[r.ID], repos[r.Name] = true, true
	}
	type jobKey struct {
		repo string
		id   int64
	}
	jobs := make(map[jobKey]bool)
	for _, j := range h.Jobs {
		key := jobKey{j.Repo, j.ID}
		if !repos[j.Repo] || !historyID(j.ID) || jobs[key] ||
			(j.RunnerID != 0 && !historyID(j.RunnerID)) || !historyCode.MatchString(j.Status) ||
			(j.Conclusion != "" && !historyCode.MatchString(j.Conclusion)) ||
			!j.validTimes() {
			return false
		}
		jobs[key] = true
	}
	return true
}
