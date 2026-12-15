package cloud

import (
	"io"
	"iter"

	"github.com/agent-grid/agentsmith/internal/cloud/historyview"
)

// Preserve the reader's Execute boundary and stream to its bounded writer.
// Only validated display fields cross into the standalone report.
type historyRenderer struct{}

var historyTemplate historyRenderer

func (historyRenderer) Execute(w io.Writer, h historyExport) error {
	report := historyview.Report{
		Workspace: h.Workspace, ExportedAt: h.ExportedAt,
		Devices: make([]historyview.Device, len(h.Devices)),
		GitHub: historyview.GitHub{
			Connected: h.Connected, Stale: h.Stale, Problem: h.Problem, LastSync: h.LastSync,
			Repos: make([]historyview.Repository, len(h.Repos)),
			Jobs:  make([]historyview.Job, len(h.Jobs)),
		},
	}
	for i, d := range h.Devices {
		report.Devices[i] = historyview.Device{
			ID: d.ID, Alias: d.Alias, Mode: d.Mode, OS: d.OS, Arch: d.Arch,
			Online: d.Online, LastSeen: d.LastSeen,
			CPU: d.CPU, Memory: d.Memory, Disk: d.Disk,
			BusyCount: d.BusyCount, RunnerCount: d.RunnerCount,
			SampleCount: len(d.Samples), Samples: historySamples(d.Samples),
		}
	}
	for i, r := range h.Repos {
		report.GitHub.Repos[i] = historyview.Repository{ID: r.ID, Name: r.Name}
	}
	for i, j := range h.Jobs {
		report.GitHub.Jobs[i] = historyview.Job{
			ID: j.ID, Repo: j.Repo, RunnerID: j.RunnerID,
			Status: j.Status, Conclusion: j.Conclusion,
			Queued: j.Queued, Started: j.Started, Completed: j.Completed,
		}
	}
	return historyview.Render(w, report)
}

// A week of minute samples per device can dominate the export. Avoid
// allocating a second copy of every series just for presentation.
func historySamples(rows []historySample) iter.Seq[historyview.Sample] {
	return func(yield func(historyview.Sample) bool) {
		for _, s := range rows {
			if !yield(historyview.Sample{At: s.At, CPU: s.CPU, Memory: s.Memory, Disk: s.Disk}) {
				return
			}
		}
	}
}
