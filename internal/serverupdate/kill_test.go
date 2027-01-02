//go:build !windows

package serverupdate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

type scene struct {
	name string
	with build
	set  func(*world)
	ends string // of a round that is not killed
}

var scenes = []scene{
	{"good", build{Version: newVersion, Migrates: true}, nil, Updated},
	{"same schema", build{Version: newVersion, Broken: "page"}, nil, WentBack},
	{"same schema, -wal left", build{Version: newVersion, Broken: "page"}, leavesWAL, WentBack},
	{"broken", build{Version: newVersion, Migrates: true, Broken: "health"}, nil, WentBack},
	{"does not start", build{Version: newVersion, Migrates: true, Broken: "start"}, nil, WentBack},
	{"bad copy", build{Version: newVersion, Migrates: true}, func(w *world) { w.soundBad = true }, Failed},
}

// leavesWAL has a new version that leaves rows only in its -wal. Each look at the
// database would bring them into the file, so there is none while it is down.
func leavesWAL(w *world) {
	w.walRow = "-"
	w.fault = func(name string) error {
		if name == "data "+OpInspect && w.pid == 0 && w.walRow != "-" {
			return errors.New("not now")
		}
		return nil
	}
}

// The number of steps must not depend on the order of a map.
func (s scene) world(t *testing.T) *world {
	w := newWorld(t)
	w.addRelease(s.with)
	w.due()
	if s.set != nil {
		s.set(w)
	}
	w.steps = nil
	return w
}

// kills are the steps worth a kill: every one, but of a long row of the same
// only the first two and the last.
func kills(steps []string) (out []int) {
	for i, s := range steps {
		if i > 1 && i+1 < len(steps) && s == steps[i-1] && s == steps[i-2] && s == steps[i+1] {
			continue
		}
		out = append(out, i+1)
	}
	return out
}

// settle runs rounds until none is open, and checks where that ends.
func (w *world) settle() {
	w.t.Helper()
	for n := 0; ; n++ {
		if n == 8 {
			w.t.Fatal("the round does not come to an end")
		}
		res, dead := w.round()
		w.t.Logf("%s: %s %v", res.Outcome, res.Reason, res.Notes)
		if res.Outcome == NeedsPerson {
			w.t.Fatalf("needs a person: %s %v", res.Reason, res.Notes)
		}
		if _, err := os.Stat(filepath.Join(w.folder, journalFile)); err != nil && !dead {
			break
		}
		w.pass(time.Minute)
	}
}

// intact checks a database with its -wal, as SQLite sees both.
func (w *world) intact(path string) {
	w.t.Helper()
	s, err := sqlOpen(path)
	if err != nil {
		w.t.Fatal(err)
	}
	defer s.Close()
	var says string
	if err := s.QueryRow(`PRAGMA integrity_check(1)`).Scan(&says); err != nil || says != "ok" {
		w.t.Errorf("%s is not sound: %q %v", path, says, err)
	}
}

// sound checks that what runs is whole and that no row is lost but those of a
// version that was taken back.
func (w *world) sound(s scene) {
	w.t.Helper()
	v := w.programVersion()
	w.whole(v)
	if v == newVersion && s.ends != Updated {
		w.t.Error("a bad version stayed")
	}
	live := filepath.Join(w.data, databaseName)
	all := []string{}
	for i := range w.rows {
		all = append(all, fmt.Sprintf("row%04d", i+1))
	}
	w.intact(live)
	got := w.rowNames(live)
	asides, _ := filepath.Glob(filepath.Join(w.data, workName, "aside", "*", databaseName))
	if len(asides) > 0 {
		if v != oldVersion {
			w.t.Error("the new version runs with an old database")
		}
		// The rows of before the update, and the last one, since it was taken back.
		for _, k := range append(slices.Clone(all[:4]), all[len(all)-1]) {
			if !slices.Contains(got, k) {
				w.t.Errorf("%s is lost: %v", k, got)
			}
		}
	}
	// Each of the others is aside, whole, also those that only the -wal had.
	for _, a := range asides {
		w.intact(a)
		got = append(got, w.rowNames(a)...)
	}
	slices.Sort(got)
	if got = slices.Compact(got); !slices.Equal(got, all) {
		w.t.Errorf("rows are lost: %v of %v", got, all)
	}
	if v == oldVersion && w.schema() != realSchema(w.t) {
		w.t.Errorf("the old version has schema %d", w.schema())
	}
	if data, _ := os.ReadFile(filepath.Join(w.data, databaseName+".handsoff")); string(data) != string(template.files[databaseName+".handsoff"]) {
		w.t.Error("the handsoff file was touched")
	}
	// Nothing half done is left.
	for _, pattern := range []string{filepath.Join(w.data, workName, "dist-*"), filepath.Join(w.data, workName, "restore-*"),
		filepath.Join(w.data, workName, "aside", "next-*"), filepath.Join(w.data, workName, "aside", "last-*"),
		filepath.Join(w.folder, ".agentsmith-*"), filepath.Join(filepath.Dir(w.program), ".agentsmith-*")} {
		if left, _ := filepath.Glob(pattern); len(left) > 0 {
			w.t.Errorf("left behind: %v", left)
		}
	}
}

// A round is killed at every step, with and without a reboot after it, and a
// third time the next round is killed too. The end is always the new version,
// whole, or the old one with its rows.
//
// With the race detector, which makes this many times slower, every step is
// still killed, but with only one of the three, in turn. All of them run without
// it, which CI does in race-server-seventh, or with AGENTSMITH_KILL_ALL=1.
func TestKilledAtEveryStep(t *testing.T) {
	t.Parallel()
	inTurn := raceDetector && os.Getenv("AGENTSMITH_KILL_ALL") == ""
	for _, s := range scenes {
		whole := s.world(t)
		if res, _ := whole.round(); res.Outcome != s.ends {
			t.Fatalf("%s: %+v", s.name, res)
		}
		whole.sound(s)
		for i, n := range kills(whole.steps) {
			for j, after := range []string{"", "reboot", "second kill"} {
				if testing.Short() && i%5 != 0 || inTurn && i%3 != j {
					continue
				}
				t.Run(fmt.Sprintf("%s/%d %s/%s", s.name, n, whole.steps[n-1], after), func(t *testing.T) {
					t.Parallel()
					w := s.world(t)
					w.killIn = n
					if _, dead := w.round(); !dead {
						t.Fatal("the round was not killed")
					}
					if after != "" {
						w.boot++
						w.up = time.Minute
						w.boots()
					}
					if after == "second kill" {
						w.killIn = i*7%31 + 1
						w.round()
						w.killIn = 0
						if i%2 == 0 {
							w.boots()
						}
					}
					w.settle()
					w.sound(s)
				})
			}
		}
	}
}

// killAt kills the next round right after step, and lets the computer start
// again with what is in place.
func (w *world) killAt(step string) {
	w.t.Helper()
	w.onStep = func(s string) {
		if s == step {
			w.onStep = nil
			w.killIn = 1
		}
	}
	if _, dead := w.round(); !dead {
		w.t.Fatalf("not killed at %q", step)
	}
	w.boot++
	w.up = time.Minute
	w.boots()
	w.addRows(3)
}

// The old server wrote rows after the copy was made and before anything was
// replaced. They must stay, and the version is not to blame.
func TestKilledBeforeTheProgramWentIn(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"journal copied: after", "journal swapping: after"} {
		w := due(t, build{Migrates: true})
		w.killAt(step)
		w.mustRound(Failed)
		w.sound(scene{ends: Failed})
		if asides, _ := filepath.Glob(filepath.Join(w.data, workName, "aside", "*")); len(asides) > 0 {
			t.Errorf("%s: the database was replaced", step)
		}
		w.pass(24 * time.Hour)
		w.mustRound(Updated)
	}
}

// The old database was put back and is in use, but that was not noted. It must
// not be put back a second time.
func TestKilledAfterTheDatabaseWentBack(t *testing.T) {
	t.Parallel()
	w := due(t, build{Migrates: true, Broken: "health"})
	w.killAt("database back: after")
	now := w.rowNames(filepath.Join(w.data, databaseName))
	w.mustRound(WentBack)
	got := w.rowNames(filepath.Join(w.data, databaseName))
	for _, k := range now {
		if !slices.Contains(got, k) {
			t.Errorf("%s is lost", k)
		}
	}
	w.whole(oldVersion)
}
