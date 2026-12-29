//go:build ignore

// race-test-timings extracts timing data from a single server race test run.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/token"
	"io"
	"os"
	"sort"
	"strings"
	"time"
)

type event struct {
	Time    time.Time
	Action  string
	Package string
	Test    string
	Output  string
	Elapsed float64
}

type timing struct {
	Test    string  `json:"test"`
	Outcome string  `json:"outcome"`
	Seconds float64 `json:"seconds"`
}

type report struct {
	Package string   `json:"package"`
	Outcome string   `json:"outcome"`
	Seconds float64  `json:"seconds"`
	Cached  bool     `json:"cached"`
	Tests   []timing `json:"tests"`
}

func main() {
	if len(os.Args) != 3 && len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "usage: race-test-timings REPORT TEST_STATUS [WEIGHTS]")
		os.Exit(2)
	}
	weights := ""
	if len(os.Args) == 4 {
		weights = os.Args[3]
	}
	if err := summarize(os.Stdin, os.Args[1], os.Args[2] != "0", weights); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func summarize(input io.ReadSeeker, path string, failed bool, weights string) error {
	decoder := json.NewDecoder(input)
	result := report{Tests: []timing{}}
	failedTests := make(map[string]bool)
	running := make(map[string]bool)
	started, paused := make(map[string]time.Time), make(map[string]bool)
	last := make(map[string]string) // each test's latest log line
	var skipped []string
	for {
		var e event
		if err := decoder.Decode(&e); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return err
		}
		if failed && e.Test != "" {
			output := strings.TrimSpace(e.Output)
			if e.Action == "fail" || strings.HasPrefix(output, "panic:") ||
				strings.HasPrefix(output, "fatal error:") || strings.HasPrefix(output, "WARNING: DATA RACE") {
				failedTests[e.Test] = true
			}
		}
		if e.Test == "" {
			switch e.Action {
			case "pass", "fail", "skip":
				result.Package, result.Outcome, result.Seconds = e.Package, e.Action, e.Elapsed
			case "output":
				fields := strings.Fields(e.Output)
				if len(fields) >= 3 && fields[0] == "ok" && fields[1] == e.Package && fields[2] == "(cached)" {
					result.Cached = true
				}
			}
			continue
		}
		switch e.Action {
		case "run":
			running[e.Test] = true
		case "pass", "fail", "skip":
			delete(running, e.Test)
		}
		switch e.Action {
		case "output":
			if line := strings.TrimSpace(e.Output); line != "" && !strings.HasPrefix(line, "=== ") && !strings.HasPrefix(line, "--- ") {
				last[e.Test] = line
			}
		case "skip":
			skipped = append(skipped, e.Test+": "+last[e.Test])
		case "pause":
			paused[e.Test] = true
			if parent, _, sub := strings.Cut(e.Test, "/"); sub {
				paused[parent+"/"] = true
			}
		}
		// Subtest names may contain arbitrary strings. Record only source-level
		// names and use their inclusive timings to account for their subtests.
		if !token.IsIdentifier(e.Test) {
			continue
		}
		switch e.Action {
		case "run":
			started[e.Test] = e.Time
		case "pass", "fail", "skip":
			seconds := e.Elapsed
			// Go's elapsed time leaves out subtests that run in parallel. Take
			// the clock's, unless the test itself waited for others.
			if from, ok := started[e.Test]; ok && paused[e.Test+"/"] && !paused[e.Test] {
				seconds = max(seconds, e.Time.Sub(from).Round(10*time.Millisecond).Seconds())
			}
			result.Tests = append(result.Tests, timing{e.Test, e.Action, seconds})
		}
	}
	if failed {
		// A killed test binary ends none of the tests it was running.
		for test := range running {
			failedTests[test] = true
		}
		if err := printFailureLogs(input, failedTests); err != nil {
			return err
		}
	}
	if result.Outcome == "" {
		return errors.New("no package result in Go test output")
	}
	if result.Cached {
		result.Tests = result.Tests[:0]
		fmt.Printf("ok\t%s\t(cached)\n", result.Package)
	} else {
		if !failed {
			fmt.Printf("ok\t%s\t%.3fs\n", result.Package, result.Seconds)
		}
		sort.SliceStable(result.Tests, func(i, j int) bool {
			return result.Tests[i].Seconds > result.Tests[j].Seconds
		})
		fmt.Println("Slowest top-level tests (including subtests)")
		for _, test := range result.Tests[:min(20, len(result.Tests))] {
			fmt.Printf("%8.3fs  %s (%s)\n", test.Seconds, test.Test, test.Outcome)
		}
		if weights != "" {
			// Only a note: without it the report is still worth having.
			if err := noteUnmeasured(result.Tests, weights); err != nil {
				fmt.Fprintln(os.Stderr, "could not look for tests without a weight:", err)
			}
		}
	}
	// Nothing is left out silently: name each skipped test and case, and why.
	if len(skipped) != 0 {
		fmt.Println("Skipped tests")
		for _, test := range skipped {
			fmt.Printf("  %s\n", test)
		}
	}
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0600)
}

// unmeasuredSeconds is what the planner counts for a test without a weight
// (unmeasuredMS in server-race-shards.go).
const unmeasuredSeconds = 3

// noteUnmeasured prints a GitHub notice that names the tests that have no
// weight and take longer than the planner assumes. It fails nothing.
func noteUnmeasured(tests []timing, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var file struct {
		Weights map[string]int `json:"weights_ms"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return err
	}
	if file.Weights == nil {
		return errors.New("no weights_ms in " + path)
	}
	var slow []string
	for _, test := range tests {
		if _, ok := file.Weights[test.Test]; !ok && test.Outcome == "pass" && test.Seconds > unmeasuredSeconds {
			slow = append(slow, fmt.Sprintf("%s (%.2f s)", test.Test, test.Seconds))
		}
	}
	if len(slow) != 0 {
		fmt.Printf("::notice title=Slow server tests without a race weight::%s. The race lanes count each as %d s (12 s for the first test that uses sharedPerf). Refresh scripts/server-race-weights.json (SPEC.md, Ordinary CI).\n",
			strings.Join(slow, ", "), unmeasuredSeconds)
	}
	return nil
}

// Go's JSON mode records verbose output even from passing tests. On failure,
// replay only package diagnostics and the output of failed and unfinished tests.
func printFailureLogs(input io.ReadSeeker, failedTests map[string]bool) error {
	if _, err := input.Seek(0, io.SeekStart); err != nil {
		return err
	}
	decoder := json.NewDecoder(input)
	for {
		var e event
		if err := decoder.Decode(&e); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if e.Test == "" || failedTests[e.Test] {
			fmt.Print(e.Output)
		}
	}
}
