// Package historyview renders a self-contained offline report. It has no
// dependency on the export format, the Cloud service or the hosted UI.
package historyview

import (
	_ "embed"
	"fmt"
	"html/template"
	"io"
	"iter"
	"time"
)

type Report struct {
	Workspace  string
	ExportedAt int64
	Devices    []Device
	GitHub     GitHub
}

type Device struct {
	ID, Alias, Mode, OS, Arch string
	Online                    bool
	LastSeen                  int64
	CPU, Memory, Disk         *float64
	BusyCount, RunnerCount    *int
	SampleCount               int
	Samples                   iter.Seq[Sample]
}

type Sample struct {
	At                int64
	CPU, Memory, Disk *float64
}

type GitHub struct {
	Connected, Stale bool
	Problem          string
	LastSync         int64
	Repos            []Repository
	Jobs             []Job
}

type Repository struct {
	ID   int64
	Name string
}

type Job struct {
	ID, RunnerID, Queued, Started, Completed int64
	Repo, Status, Conclusion                 string
}

func (r Report) OnlineCount() int {
	n := 0
	for _, d := range r.Devices {
		if d.Online {
			n++
		}
	}
	return n
}

// An unverified provider returns empty lists even when history exists.
// Connected snapshots can still carry authorized, stale rows.
func (g GitHub) Unavailable() bool {
	return !g.Connected && (g.Stale || g.Problem != "")
}

func utc(t int64) string {
	if t == 0 {
		return "—"
	}
	return time.Unix(t, 0).UTC().Format(time.DateTime)
}

func percent(v *float64) string {
	if v == nil {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", *v)
}

//go:embed report.html
var source string

var page = template.Must(template.New("history").Funcs(template.FuncMap{
	"utc": utc,
	"pct": percent,
}).Parse(source))

// Render writes directly to the caller's writer so size limits apply
// during execution, including while iterating long series.
func Render(w io.Writer, report Report) error {
	return page.Execute(w, report)
}
