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
)

type event struct {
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
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: race-test-timings REPORT TEST_STATUS")
		os.Exit(2)
	}
	if err := summarize(os.Stdin, os.Args[1], os.Args[2] != "0"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func summarize(input io.Reader, path string, failed bool) error {
	decoder := json.NewDecoder(input)
	result := report{Tests: []timing{}}
	for {
		var e event
		if err := decoder.Decode(&e); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return err
		}
		if failed && e.Output != "" {
			fmt.Print(e.Output)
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
		// Subtest names may contain arbitrary strings. Record only source-level
		// names and use their inclusive timings to account for their subtests.
		if !token.IsIdentifier(e.Test) {
			continue
		}
		switch e.Action {
		case "pass", "fail", "skip":
			result.Tests = append(result.Tests, timing{e.Test, e.Action, e.Elapsed})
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
	}
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0600)
}
