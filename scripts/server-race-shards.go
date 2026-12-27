//go:build ignore

// server-race-shards builds an exact-name Go test filter from a race-enabled list.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"go/token"
	"hash/fnv"
	"io"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
)

var laneNames = []string{"first", "rest", "third", "fourth"}

// sharedPerfServer builds its database once per test process. Keep its users
// together and budget one cold initialization, rather than splitting that cost
// across shards or counting the initializer's historical timing twice.
const sharedPerfSetupMS = 12_000

var sharedPerfUsers = []string{
	"TestSharedSamplesSameResults",
	"TestRequestMemoSameResults",
	"TestEarlierOutsideJobsSame",
	"TestSlowRequestLogsSteps",
	"TestOverviewLongWindows",
	"TestOverviewQueueTrendPopulation",
}

type weightedTests struct {
	names  []string
	weight int
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: server-race-shards WEIGHTS first|rest|third|fourth")
		os.Exit(2)
	}
	if err := printPattern(os.Stdin, os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func printPattern(input io.Reader, weightsPath, lane string) error {
	data, err := os.ReadFile(weightsPath)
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
		return errors.New("missing server race weights")
	}
	for name, weight := range file.Weights {
		if !token.IsIdentifier(name) || weight < 0 {
			return fmt.Errorf("invalid weight for %q", name)
		}
	}
	shards, err := partition(input, file.Weights)
	if err != nil {
		return err
	}
	for i, name := range laneNames {
		if name != lane {
			continue
		}
		if len(shards[i].names) == 0 {
			fmt.Println("^$")
			return nil
		}
		names := shards[i].names
		sort.Strings(names)
		for j, test := range names {
			names[j] = regexp.QuoteMeta(test)
		}
		fmt.Printf("^(%s)$\n", strings.Join(names, "|"))
		return nil
	}
	return fmt.Errorf("unknown server race lane %q", lane)
}

func partition(input io.Reader, weights map[string]int) ([]weightedTests, error) {
	var known []weightedTests
	var unknown []string
	var sharedPerf weightedTests
	seen := make(map[string]bool)
	scanner := bufio.NewScanner(input)
	for scanner.Scan() {
		name := scanner.Text()
		if !isTestName(name) || seen[name] {
			continue
		}
		seen[name] = true
		if slices.Contains(sharedPerfUsers, name) {
			// Go lists tests in execution order. The first matching user
			// pays the setup, so replace its measured elapsed time.
			if len(sharedPerf.names) == 0 {
				sharedPerf.weight = sharedPerfSetupMS
			} else {
				sharedPerf.weight += weights[name]
			}
			sharedPerf.names = append(sharedPerf.names, name)
		} else if weight, ok := weights[name]; ok {
			known = append(known, weightedTests{names: []string{name}, weight: weight})
		} else {
			unknown = append(unknown, name)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(seen) == 0 {
		return nil, errors.New("no top-level server race tests found")
	}
	if len(sharedPerf.names) != 0 {
		known = append(known, sharedPerf)
	}
	sort.Slice(known, func(i, j int) bool {
		if a, b := known[i].weight, known[j].weight; a != b {
			return a > b
		}
		return known[i].names[0] < known[j].names[0]
	})
	// Reserve each job's other work before assigning server tests. The first lane
	// also has the Go checks, the second the release snapshot, the third this
	// planner's own tests, the fourth the other packages' race tests. Each
	// allowance is the job's time minus its server test binary's, in milliseconds:
	// the median of seven or eight CI runs with Go 1.27.5 on warm, quiet machines.
	// Go took most of the other packages' results from its cache in those runs, so
	// the fourth job takes longer when a change reaches more of them. The second
	// job is shorter on pull requests that skip the snapshot.
	shards := []weightedTests{{weight: 85_000}, {weight: 40_000}, {weight: 75_000}, {weight: 245_000}}
	for _, tests := range known {
		best := 0
		for i := 1; i < len(shards); i++ {
			if shards[i].weight < shards[best].weight {
				best = i
			}
		}
		shards[best].names = append(shards[best].names, tests.names...)
		shards[best].weight += tests.weight
	}
	for _, name := range unknown {
		hash := fnv.New32a()
		_, _ = hash.Write([]byte(name))
		i := int(hash.Sum32() % uint32(len(shards)))
		shards[i].names = append(shards[i].names, name)
	}
	return shards, nil
}

// TestMain is run by Go for each shard rather than selected by the regex.
func isTestName(name string) bool {
	return name != "TestMain" && token.IsIdentifier(name) &&
		(strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Fuzz") || strings.HasPrefix(name, "Example"))
}
