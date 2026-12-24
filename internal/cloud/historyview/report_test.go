package historyview

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func render(t *testing.T, r Report) string {
	t.Helper()
	var out strings.Builder
	if err := Render(&out, r); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestGitHubStates(t *testing.T) {
	for _, tc := range []struct {
		name         string
		github       GitHub
		want, reject []string
	}{
		{
			"disconnected", GitHub{},
			[]string{"Disconnected at export", "No jobs in this export"},
			[]string{"unavailable at export", "stale at export"},
		},
		{
			"unverified", GitHub{Stale: true, Problem: "github_unavailable"},
			[]string{"GitHub unavailable at export", "github_unavailable", "<dt>Jobs</dt><dd>—", "<dt>Repositories</dt><dd>—"},
			[]string{"Disconnected", "No jobs", "Last sync"},
		},
		{
			"unverified without code", GitHub{Stale: true},
			[]string{"GitHub unavailable at export"},
			[]string{"Disconnected", "No jobs"},
		},
		{
			"empty", GitHub{Connected: true},
			[]string{"<dt>Jobs</dt><dd>0", "No jobs in this export", "Last sync —"},
			[]string{"Disconnected", "unavailable at export", "1970-"},
		},
		{
			"stale with retained history", GitHub{
				Connected: true, Stale: true, Problem: "rate_limited", LastSync: 1700000000,
				Repos: []Repository{{ID: 7, Name: "acme/web"}},
				Jobs:  []Job{{ID: 42, Repo: "acme/web", Status: "queued"}},
			},
			[]string{"GitHub data was stale at export", "rate_limited", "Last sync 2023-11-14 22:13:20",
				"acme/web", "<dt>Jobs</dt><dd>1", "queued", "<td>—</td>"},
			[]string{"GitHub unavailable", "No jobs", "1970-"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := render(t, Report{GitHub: tc.github})
			for _, s := range tc.want {
				if !strings.Contains(page, s) {
					t.Errorf("missing %q", s)
				}
			}
			for _, s := range tc.reject {
				if strings.Contains(page, s) {
					t.Errorf("unexpected %q", s)
				}
			}
		})
	}
}

func TestDeviceReadings(t *testing.T) {
	zero := 0
	page := render(t, Report{Devices: []Device{
		{Mode: "ci", Online: true, CPU: new(float64), BusyCount: &zero, RunnerCount: &zero},
		{Mode: "ci"},
	}})
	for _, s := range []string{
		"<dt>Online at export</dt><dd>1", "Offline at export", "CPU 0.0%", "CPU —",
		"Busy runners 0 of 0", "Busy runners —", "Last seen —",
	} {
		if !strings.Contains(page, s) {
			t.Errorf("missing %q", s)
		}
	}
}

func TestReportStopsAtWriterLimit(t *testing.T) {
	// Stop inside the sample loop, not just in the static page header.
	var seen int
	device := Device{SampleCount: 1000, Samples: func(yield func(Sample) bool) {
		for range 1000 {
			seen++
			if !yield(Sample{At: 1700000000}) {
				return
			}
		}
	}}
	w := &limitedWriter{remaining: len(render(t, Report{Devices: []Device{{}}})) + 1024}
	err := Render(w, Report{Devices: []Device{device}})
	if !errors.Is(err, io.ErrShortWrite) || seen == 0 || seen == device.SampleCount {
		t.Fatalf("expected early stop in sample series, saw %d samples", seen)
	}
}

type limitedWriter struct{ remaining int }

func (w *limitedWriter) Write(p []byte) (int, error) {
	if len(p) > w.remaining {
		return 0, io.ErrShortWrite
	}
	w.remaining -= len(p)
	return len(p), nil
}
