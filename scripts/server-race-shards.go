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
	"sort"
	"strings"
)

var laneNames = []string{"first", "rest", "third"}

type shard struct {
	names  []string
	weight int
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: server-race-shards WEIGHTS first|rest|third")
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
		sort.Strings(shards[i].names)
		fmt.Printf("^(%s)$\n", strings.Join(shards[i].names, "|"))
		return nil
	}
	return fmt.Errorf("unknown server race lane %q", lane)
}

func partition(input io.Reader, weights map[string]int) ([]shard, error) {
	var known, unknown []string
	seen := make(map[string]bool)
	scanner := bufio.NewScanner(input)
	for scanner.Scan() {
		name := scanner.Text()
		if name == "TestMain" || !token.IsIdentifier(name) || seen[name] ||
			!(strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Fuzz") || strings.HasPrefix(name, "Example")) {
			continue
		}
		seen[name] = true
		if _, ok := weights[name]; ok {
			known = append(known, name)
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
	sort.Slice(known, func(i, j int) bool {
		if a, b := weights[known[i]], weights[known[j]]; a != b {
			return a > b
		}
		return known[i] < known[j]
	})
	// Reserve measured incremental work before assigning server tests.
	// The first lane shares setup with the Go checks; the second shares it
	// with the release snapshot. Values are milliseconds.
	shards := []shard{{weight: 90_000}, {weight: 22_000}, {}}
	for _, name := range known {
		best := 0
		for i := 1; i < len(shards); i++ {
			if shards[i].weight < shards[best].weight {
				best = i
			}
		}
		shards[best].names = append(shards[best].names, regexp.QuoteMeta(name))
		shards[best].weight += weights[name]
	}
	for _, name := range unknown {
		hash := fnv.New32a()
		_, _ = hash.Write([]byte(name))
		i := int(hash.Sum32() % uint32(len(shards)))
		shards[i].names = append(shards[i].names, regexp.QuoteMeta(name))
	}
	return shards, nil
}
