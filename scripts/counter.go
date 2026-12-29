//go:build ignore

// counter takes out one rule of #974 at a time and wants the test that watches it to
// fail, with the words that the list expects. It belongs to a draft that is never merged.
//
//	go run scripts/counter.go first|rest|third|fourth|fifth|sixth|seventh|eighth
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Each race lane takes its share of the list, one rule after another: a build of the
// server's tests uses all the cores that a job may.
var lanes = []string{"first", "rest", "third", "fourth", "fifth", "sixth", "seventh", "eighth"}

type rule struct {
	Name, Test string
	Want       []string
	Edits      [][3]string
}

const (
	red   = "RED AS EXPECTED"
	green = "STAYED GREEN"
	fault = "FAULT"
)

func main() {
	lane := slices.Index(lanes, strings.Join(os.Args[1:], " "))
	raw, err := os.ReadFile("scripts/counter.json")
	var all, mine []rule
	if err == nil {
		err = json.Unmarshal(raw, &all)
	}
	if lane < 0 || err != nil || len(all) == 0 {
		fmt.Println("no such lane, or no list:", os.Args[1:], err)
		os.Exit(2)
	}
	var tests []string
	for i, r := range all {
		if i%len(lanes) == lane {
			mine, tests = append(mine, r), append(tests, r.Test)
		}
	}

	// First the kit itself. Unless each of these comes out as it has to, its lines say
	// nothing. The first one also shows that the tests are green without an edit.
	const file, old = "stop_hold_read.go", "return z.need > z.most }"
	proven := true
	for _, p := range []struct {
		rule
		how string
	}{
		{rule{"an edit that changes nothing", strings.Join(tests, "|"), []string{"--- FAIL: "}, [][3]string{{file, old, old}}}, green},
		{rule{"an old text that is not there", "^TestLookSize$", []string{"--- FAIL: "}, [][3]string{{file, "no such text", ""}}}, fault},
		{rule{"an edit that does not compile", "^TestLookSize$", []string{"--- FAIL: "}, [][3]string{{file, old, "return notThere }"}}}, fault},
		{rule{"a test that is not there", "^TestNotThere$", []string{"--- FAIL: "}, [][3]string{{file, old, old}}}, fault},
		{rule{"red, but with other words", "^TestLookSize$", []string{"no test says this"}, [][3]string{{file, old, "return z.need >= z.most }"}}}, fault},
		{rule{"red with the words", "^TestLookSize$", []string{"288 requests fit in 288"}, [][3]string{{file, old, "return z.need >= z.most }"}}}, red},
	} {
		start := time.Now()
		how, what, _ := check(p.rule)
		fmt.Printf("KIT %s | %s | has to be: %s | %.0f s | %s\n", p.Name, how, p.how, time.Since(start).Seconds(), what)
		proven = proven && how == p.how
	}
	if !proven {
		fmt.Println("THE KIT IS BROKEN, no rule was checked")
		os.Exit(3)
	}

	count := map[string]int{}
	var details []string
	for _, r := range mine {
		start := time.Now()
		how, what, more := check(r)
		count[how]++
		fmt.Printf("%s | %s | %.0f s | %s\n", how, r.Name, time.Since(start).Seconds(), what)
		if more != "" {
			details = append(details, "\n== "+r.Name+"\n"+more)
		}
	}
	fmt.Printf("TOTAL of lane %s: %d of the %d rules, %d red as expected, %d stayed green, %d faults\n", lanes[lane], len(mine), len(all), count[red], count[green], count[fault])
	fmt.Println(strings.Join(details, "\n"))
	if count[red] != len(mine) {
		os.Exit(1)
	}
}

// check makes the edits in copies of the files, which go reads instead (-overlay), and
// runs the test. what is one line about it, more the end of the output for a fault.
func check(r rule) (how, what, more string) {
	dir, err := os.MkdirTemp("", "counter-")
	if err != nil {
		return fault, err.Error(), ""
	}
	defer os.RemoveAll(dir)
	texts := map[string]string{}
	for _, e := range r.Edits {
		path := e[0]
		if !strings.Contains(path, "/") {
			path = "internal/server/" + path
		}
		if _, ok := texts[path]; !ok {
			raw, err := os.ReadFile(path)
			if err != nil {
				return fault, err.Error(), ""
			}
			texts[path] = string(raw)
		}
		if n := strings.Count(texts[path], e[1]); n != 1 {
			return fault, fmt.Sprintf("the old text is %d times in %s, not once", n, path), ""
		}
		texts[path] = strings.Replace(texts[path], e[1], e[2], 1)
	}
	replace := map[string]string{}
	for path, text := range texts {
		from, err := filepath.Abs(path)
		to := filepath.Join(dir, filepath.Base(path))
		if err == nil {
			err = os.WriteFile(to, []byte(text), 0o600)
		}
		if err != nil {
			return fault, err.Error(), ""
		}
		replace[from] = to
	}
	overlay, binary := filepath.Join(dir, "overlay.json"), filepath.Join(dir, "server.test")
	raw, err := json.Marshal(map[string]any{"Replace": replace})
	if err == nil {
		err = os.WriteFile(overlay, raw, 0o600)
	}
	if err != nil {
		return fault, err.Error(), ""
	}
	if out, err := run(".", "go", "test", "-c", "-vet=off", "-overlay", overlay, "-o", binary, "./internal/server"); err != nil {
		return fault, "it does not compile", tail(out)
	}
	out, err := run("internal/server", binary, "-test.run", r.Test, "-test.timeout", "4m")
	switch {
	case strings.Contains(out, "no tests to run"):
		return fault, "there is no such test", ""
	case err == nil:
		return green, "no test noticed: " + r.Test, ""
	case strings.Contains(out, "panic: ") || lineWith(out, "--- FAIL: ") == "":
		return fault, "it ended without a test that failed", tail(out)
	}
	var said []string
	for _, words := range r.Want {
		line := lineWith(out, words)
		if line == "" {
			return fault, fmt.Sprintf("red, but it does not say %q", words), tail(out)
		}
		said = append(said, line)
	}
	return red, strings.Join(said, " / "), ""
}

func run(dir, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// lineWith is the first line of out with the words in it, "" for none.
func lineWith(out, words string) string {
	for line := range strings.Lines(out) {
		if strings.Contains(line, words) {
			return short(line)
		}
	}
	return ""
}

// tail is the end of out without the server's own log.
func tail(out string) string {
	var lines []string
	for line := range strings.Lines(out) {
		if !strings.Contains(line, "level=") && !strings.Contains(line, " INFO ") && !strings.Contains(line, " WARN ") {
			lines = append(lines, short(line))
		}
	}
	return strings.Join(lines[max(0, len(lines)-25):], "\n")
}

func short(line string) string {
	line = strings.TrimSpace(line)
	return line[:min(len(line), 240)]
}
