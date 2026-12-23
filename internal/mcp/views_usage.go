package mcp

// View types and schemas for what jobs used (SPEC.md §3.3 "Usage per job").

// JobUsage is what one job used on its runner. Sizes are bytes.
type JobUsage struct {
	StartedAt       Time    `json:"started_at"`
	EndedAt         Time    `json:"ended_at"`
	CPUS            Dec     `json:"cpu_s"`
	AvgCores        Dec     `json:"avg_cores"`
	PeakCores       Dec     `json:"peak_cores"`
	MemPeak         uint64  `json:"mem_peak"`
	MemAvg          uint64  `json:"mem_avg"`
	MemPeakSampled  bool    `json:"mem_peak_sampled,omitempty"`
	SwapPeak        *uint64 `json:"swap_peak,omitempty"`
	SwapPeakSampled bool    `json:"swap_peak_sampled,omitempty"`
	DiskRead        *uint64 `json:"disk_read,omitempty"`
	DiskWritten     *uint64 `json:"disk_written,omitempty"`
	Partial         bool    `json:"partial,omitempty"`
}

// UsageDemand sums up a group's measured jobs.
type UsageDemand struct {
	N              int     `json:"n"`
	AvgCoresP50    Dec     `json:"avg_cores_p50"`
	AvgCoresP95    Dec     `json:"avg_cores_p95"`
	PeakCoresP95   Dec     `json:"peak_cores_p95"`
	MemPeakP95     uint64  `json:"mem_peak_p95"`
	DiskWrittenP50 *uint64 `json:"disk_written_p50,omitempty"`
	DiskWrittenP95 *uint64 `json:"disk_written_p95,omitempty"`
}

// LabelSetDemand is one label set of job_demand.
type LabelSetDemand struct {
	Labels     []string     `json:"labels"`
	MoreLabels int          `json:"more_labels,omitempty"`
	Jobs       int          `json:"jobs"`
	Usage      *UsageDemand `json:"usage,omitempty"`
}

// JobNameDemand is one job (repo, workflow, name) of job_demand.
type JobNameDemand struct {
	Repo     string       `json:"repo"`
	Workflow string       `json:"workflow"`
	Name     string       `json:"name"`
	Jobs     int          `json:"jobs"`
	Usage    *UsageDemand `json:"usage,omitempty"`
}

// JobDemand is job_demand's result.
type JobDemand struct {
	JobsFrozenSince string           `json:"jobs_frozen_since,omitempty"` // first: see jobsFrozenSchema
	AsOf            Time             `json:"as_of"`
	Window          string           `json:"window"`
	LabelSets       []LabelSetDemand `json:"label_sets"`
	Jobs            []JobNameDemand  `json:"jobs"`
	Truncated       bool             `json:"truncated,omitempty"`
}

// Cut implements Pager: the rarest job goes first, then the rarest label set.
func (d *JobDemand) Cut() bool {
	return cutTail(&d.Jobs, &d.Truncated) || cutTail(&d.LabelSets, &d.Truncated)
}

const pageCache = "Includes page cache left by earlier jobs on the same runner, so it can be far above what the job needed."

// JobUsageSchema is get_job's usage.
var JobUsageSchema = Obj(map[string]Schema{
	"started_at": timeS("When the runner's worker process started, on the server's clock."), "ended_at": timeS("Up to 10 s after the job ended."),
	"cpu_s": Num("CPU seconds."), "avg_cores": Num("cpu_s over the interval, whose end is up to 10 s late: reads low for short jobs (up to about 40% for a 15 s job)."), "peak_cores": Num("Busiest 10 s."),
	"mem_peak": Int("Bytes. " + pageCache), "mem_avg": Int("Bytes, mean of 10 s samples. " + pageCache),
	"mem_peak_sampled": Bool("mem_peak is the highest 10 s sample; the true peak may be higher."),
	"swap_peak":        Int("Bytes. Absent: not counted on this runner."), "swap_peak_sampled": Bool("As mem_peak_sampled."),
	"disk_read": Int("Bytes. Absent: not counted on this runner."), "disk_written": Int("Bytes. Absent: not counted on this runner."),
	"partial": Bool("A counter could not be read during the job: the numbers may be too low."),
}, "started_at", "ended_at", "cpu_s", "avg_cores", "peak_cores", "mem_peak", "mem_avg")

var usageDemandSchema = Obj(map[string]Schema{
	"n":             Int("Measured jobs behind the numbers."),
	"avg_cores_p50": Num("A typical job's average cores."), "avg_cores_p95": Num(""), "peak_cores_p95": Num("Of each job's busiest 10 s."),
	"mem_peak_p95": Int("Bytes. " + pageCache), "disk_written_p50": Int("Bytes. Absent: not counted on these runners."), "disk_written_p95": Int("Bytes."),
}, "n", "avg_cores_p50", "avg_cores_p95", "peak_cores_p95", "mem_peak_p95")

// JobDemandSchema is job_demand's outputSchema.
var JobDemandSchema = Obj(map[string]Schema{
	"jobs_frozen_since": jobsFrozenSchema,
	"as_of":             asOfSchema, "window": Str(""),
	"truncated": Bool("Rows with the fewest jobs were left out: narrow the filters."),
	"label_sets": Arr(Obj(map[string]Schema{
		"labels": Arr(Untrusted(""), "At most 8 labels."), "more_labels": Int("Labels left out of labels."),
		"jobs": Int("Finished fleet jobs, measured or not."), "usage": usageDemandSchema,
	}, "labels", "jobs"), "Most jobs first. No usage: none of its jobs was measured."),
	"jobs": Arr(Obj(map[string]Schema{
		"repo": Untrusted("owner/repo."), "workflow": Untrusted(""), "name": Untrusted("Job name; pass as job_name."),
		"jobs": Int("Finished fleet runs of it, measured or not."), "usage": usageDemandSchema,
	}, "repo", "workflow", "name", "jobs"), "Most jobs first."),
}, "as_of", "window", "label_sets", "jobs")
