//go:build ignore

// server-race-shards builds exact-name Go test filters from a race-enabled list:
// one line for each of the lane's processes.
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

var laneNames = []string{"first", "rest", "third", "fourth", "fifth", "sixth", "seventh", "eighth"}

// Each lane runs its server tests in this many processes side by side.
const laneProcesses = 2

// What each lane's job does besides its server tests, in milliseconds, from
// CI runs. All start with a setup of about 30 s. The first also has the Go
// checks. The second checks out the full history (up to 30 s more). It also has
// the release snapshot (30 to 93 s), but few runs need it, so it doesn't count:
// the job must stay under 300 s with it. The fourth has the race tests of the
// packages that no other job runs (about 110 s more; Go takes some of them from
// its cache), the sixth the Windows build and vet (about 60 s more), the
// seventh every case of the killed server updates (about 70 s more, an estimate
// until CI has measured it), and the eighth the race tests of internal/store
// and internal/burst side by side (about 60 s more).
var allowancesMS = []int{70_000, 60_000, 30_000, 140_000, 30_000, 90_000, 100_000, 90_000}

// What a test without a weight counts for. About 92% of the measured tests take
// no longer.
// The timing report names new tests that take longer (race-test-timings.go).
const unmeasuredMS = 3_000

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
		fmt.Fprintln(os.Stderr, "usage: server-race-shards WEIGHTS first|rest|third|fourth|fifth|sixth|seventh|eighth")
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
		for _, shard := range shards[i*laneProcesses:][:laneProcesses] {
			if len(shard.names) == 0 {
				fmt.Println("^$")
				continue
			}
			names := shard.names
			sort.Strings(names)
			for j, test := range names {
				names[j] = regexp.QuoteMeta(test)
			}
			fmt.Printf("^(%s)$\n", strings.Join(names, "|"))
		}
		return nil
	}
	return fmt.Errorf("unknown server race lane %q", lane)
}

// partition returns one shard per process, each lane's side by side.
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
			} else if weight, ok := weights[name]; ok {
				sharedPerf.weight += weight
			} else {
				sharedPerf.weight += unmeasuredMS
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
	// Reserve each job's other work before assigning server tests. Both of a
	// lane's processes start after it.
	shards := make([]weightedTests, len(laneNames)*laneProcesses)
	for i := range shards {
		shards[i].weight = allowancesMS[i/laneProcesses]
	}
	// Place the tests without a weight first, by a stable hash, so that the
	// measured ones even out what these are likely to take.
	for _, name := range unknown {
		hash := fnv.New32a()
		_, _ = hash.Write([]byte(name))
		i := int(hash.Sum32() % uint32(len(shards)))
		shards[i].names = append(shards[i].names, name)
		shards[i].weight += unmeasuredMS
	}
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
	return shards, nil
}

// TestMain is run by Go for each shard rather than selected by the regex.
func isTestName(name string) bool {
	return name != "TestMain" && token.IsIdentifier(name) &&
		(strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Fuzz") || strings.HasPrefix(name, "Example"))
}
