//go:build !windows

package serverupdate

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/upgrade"
)

// Each call of Data, Stop and Start and each write in a folder fails once, or
// from then on for ever (with the race detector, a third of these). A server runs afterwards, or the result says truly why
// none can.
func TestEveryFault(t *testing.T) {
	t.Parallel()
	for _, b := range []build{
		{Version: newVersion, Migrates: true},
		{Version: newVersion, Migrates: true, Broken: "health"},
		{Version: newVersion, Broken: "page"},
		{Version: newVersion, Migrates: true, Broken: "start"},
	} {
		whole := due(t, b)
		var calls []string
		whole.fault = func(name string) error { calls = append(calls, name); return nil }
		ends, _ := whole.round()
		seen := map[string]int{}
		for n, name := range calls {
			// The looks of a check are many and the same.
			if seen[name]++; seen[name] > 25 && name != "sync" {
				continue
			}
			for i, always := range []bool{false, true} {
				if testing.Short() && n%5 != 0 || raceDetector && os.Getenv("AGENTSMITH_KILL_ALL") == "" && n%6 != 3*i {
					continue
				}
				t.Run(fmt.Sprintf("%s/%v/%d %s/always %v", b.Broken, b.Migrates, n, name, always), func(t *testing.T) {
					t.Parallel()
					w := due(t, b)
					at, broken := 0, false
					w.fault = func(got string) error {
						at++
						if broken = broken || at == n+1; at == n+1 || always && broken && got == name {
							return errors.New("injected")
						}
						return nil
					}
					res, _ := w.round()
					if !broken {
						t.Fatal("nothing failed")
					}
					down := w.pid == 0
					if down && res.Outcome != NeedsPerson {
						t.Errorf("no server runs, and the result is %s: %s", res.Outcome, res.Reason)
					}
					if down && !strings.Contains(res.Reason, "no server runs: ") {
						t.Errorf("no server runs, and the result does not say so: %s", res.Reason)
					}
					if !always && (down || res.Outcome == NeedsPerson) {
						t.Errorf("one fault: down %v, %s: %s", down, res.Outcome, res.Reason)
					}
					w.sane(res)
					w.fault = nil
					if res.Outcome == NeedsPerson && strings.Contains(w.openRound(), stStuck) {
						return
					}
					if name == "data tidy" {
						return // what it left is noted, and not looked for again
					}
					// Nothing is broken any more: the next rounds come to an end.
					w.settle()
					w.sound(scene{ends: ends.Outcome})
				})
			}
		}
	}
}

func (w *world) openRound() string {
	data, _ := os.ReadFile(filepath.Join(w.folder, journalFile))
	return string(data)
}

// sane checks that a pair that runs fits, and that no row is lost.
func (w *world) sane(res Result) {
	w.t.Helper()
	w.writeSeen()
	if w.pid != 0 && !strings.Contains(w.programVersion(), w.runs.Version) {
		w.t.Errorf("%s runs, and %s is in place: %s", w.runs.Version, w.programVersion(), res.Reason)
	}
	w.intact(filepath.Join(w.data, databaseName))
}

// A disk that is full shows before anything is stopped, and the round goes on by
// itself when there is room again.
func TestNoRoomToGoBack(t *testing.T) {
	t.Parallel()
	for _, disk := range []string{"data", "bin"} {
		w := due(t, build{Migrates: true, Broken: "health"})
		w.dev = map[string]uint64{"data": 1, "updater": 2, "bin": 3}
		w.onStep = func(s string) {
			if s == "journal going-back: before" {
				w.free[disk] = 10
			}
		}
		for range maxTries + 2 {
			res := w.mustRound(NeedsPerson)
			if w.pid == 0 || w.runs.Version != newVersion || w.stops != 1 || !strings.Contains(res.Reason, "MiB free") || !strings.Contains(res.Reason, newVersion+" runs") {
				t.Fatalf("%s: %d stops, %+v", disk, w.stops, res)
			}
			w.pass(5 * time.Minute)
		}
		w.onStep = nil
		delete(w.free, disk)
		w.mustRound(WentBack)
		w.whole(oldVersion)
		w.sound(scene{ends: WentBack})
	}
}

// The old program is gone, so the new one stays up.
func TestCanNotGoBack(t *testing.T) {
	t.Parallel()
	w := due(t, build{Migrates: true, Broken: "agents"})
	w.onStep = func(s string) {
		if s == "journal going-back: after" {
			os.Remove(filepath.Join(w.folder, oldProgram))
		}
	}
	for i := range maxTries + 1 {
		res, _ := w.round()
		if want := map[bool]string{true: NeedsPerson, false: Failed}[i >= maxTries-1]; res.Outcome != want || w.pid == 0 || w.stops != 1 {
			t.Errorf("round %d: %+v, pid %d, %d stops", i, res, w.pid, w.stops)
		}
		w.pass(5 * time.Minute)
	}
}

// The old version has to stay on the newer database, which it can read. What it
// writes then is not replaced by a later round.
func TestOldVersionOnTheNewerDatabase(t *testing.T) {
	t.Parallel()
	w := due(t, build{Broken: "page"})
	w.broken[OpBack] = errors.New("no")
	res := w.mustRound(NeedsPerson)
	if w.pid == 0 || w.runs.Version != oldVersion || !strings.Contains(res.Reason, "with the database of "+newVersion) {
		t.Fatalf("%+v", res)
	}
	delete(w.broken, OpBack)
	w.addRows(2)
	w.mustRound(NeedsPerson)
	if got := w.rowNames(filepath.Join(w.data, databaseName)); len(got) != w.rows {
		t.Errorf("%d of %d rows", len(got), w.rows)
	}
	// With another schema it can't run, and is not started.
	w = due(t, build{Migrates: true, Broken: "page"})
	w.broken[OpBack] = errors.New("no")
	starts := 0
	w.onStep = func(s string) {
		if s == "start: before" && w.programVersion() == oldVersion {
			starts++
		}
	}
	if res = w.mustRound(NeedsPerson); w.pid != 0 || starts > 0 || !strings.Contains(res.Reason, "can't read the database of "+newVersion) {
		t.Errorf("%d starts, %+v", starts, res)
	}
	delete(w.broken, OpBack)
	w.mustRound(WentBack)
	w.whole(oldVersion)
}

// A server that is not well, or that somebody stopped, is not touched.
func TestLooksBeforeTheStop(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(w *world){
		"address":      func(w *world) { w.broken[OpAddress] = errors.New("no") },
		"stopped":      func(w *world) { w.Stop(t.Context()); w.stops = 0 },
		"unhealthy":    func(w *world) { w.runs.Broken = "health" },
		"page":         func(w *world) { w.runs.Broken = "page" },
		"version":      func(w *world) { w.runs.Version = "v0.1.0" },
		"another file": func(w *world) { w.runs.Broken = "other file" },
	} {
		t.Run(name, func(t *testing.T) {
			w := due(t, build{Migrates: true})
			runs := w.runs
			set(w)
			pid, starts := w.pid, w.starts
			res := w.mustRound(Waiting)
			if w.stops != 0 || w.starts != starts || w.pid != pid || !strings.Contains(res.Reason, "not well") {
				t.Errorf("%d stops, %d starts, %+v", w.stops, w.starts-starts, res)
			}
			w.pass(25 * time.Hour)
			if res := w.mustRound(Waiting); !res.WaitingLong {
				t.Error("not reported")
			}
			if st := w.state(); len(st.Bad) > 0 || w.openRound() != "" {
				t.Errorf("bad %v, round %s", st.Bad, w.openRound())
			}
			if delete(w.broken, OpAddress); w.pid == 0 {
				w.boots()
			} else {
				w.runs = runs
			}
			w.mustRound(Updated)
		})
	}
	t.Run("one blip", func(t *testing.T) {
		w := due(t, build{})
		w.broken[OpAddress] = errors.New("no")
		w.onStep = func(s string) {
			if s == "sleep" {
				delete(w.broken, OpAddress)
			}
		}
		w.mustRound(Updated)
	})
}

func (w *world) state() (st state) {
	w.t.Helper()
	data, err := os.ReadFile(filepath.Join(w.folder, stateFile))
	if err != nil || json.Unmarshal(data, &st) != nil {
		w.t.Fatal("no state", err)
	}
	return st
}

// wrongLooks lets the looks with these numbers fail, counted from the first
// one later than 10 minutes after the start of the new version.
func (w *world) wrongLooks(wrong func(n int) bool) {
	n := 0
	w.onStep = func(s string) {
		if s != "sleep" {
			return
		}
		delete(w.broken, OpAddress)
		if w.pid != 0 && w.runs.Version == newVersion && w.up-w.began > firstGood {
			if n++; wrong(n) {
				w.broken[OpAddress] = errors.New("blip")
			}
		}
	}
}

func TestBlips(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		wrong func(n int) bool
		ends  string
	}{
		"one":             {func(n int) bool { return n == 1 }, Updated},
		"two in a row":    {func(n int) bool { return n <= 2 }, Updated},
		"three in a row":  {func(n int) bool { return n <= 3 }, WentBack},
		"two, one, two":   {func(n int) bool { return n <= 5 && n != 3 }, Updated},
		"never 5 minutes": {func(n int) bool { return n%20 == 0 }, WentBack},
	} {
		t.Run(name, func(t *testing.T) {
			w := due(t, build{Broken: "late"}) // right for the first time after 9 minutes
			w.exact = true
			w.wrongLooks(tc.wrong)
			var began, over time.Duration
			inner := w.onStep
			w.onStep = func(s string) {
				inner(s)
				switch s {
				case "journal watching: after":
					began = w.up
				case "journal going-back: before":
					over = w.up
				}
			}
			w.mustRound(tc.ends)
			if over-began > lastLook+2*time.Minute {
				t.Errorf("the check took %s", over-began)
			}
		})
	}
}

// The copy must be that of the database which was live.
func TestCopyIsCompared(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*store.UpdateFacts){
		"schema":   func(f *store.UpdateFacts) { f.Schema-- },
		"machines": func(f *store.UpdateFacts) { f.Machines-- },
		"jobs":     func(f *store.UpdateFacts) { f.Jobs++ },
	} {
		w := due(t, build{})
		w.facts = func(q Request, f *store.UpdateFacts) {
			if q.Copy {
				change(f)
			}
		}
		if res := w.mustRound(Failed); !strings.Contains(res.Reason, "not complete") || w.programVersion() != oldVersion {
			t.Errorf("%s: %+v", name, res)
		}
	}
}

// The database is read whole once more at the end of the check.
func TestSoundAtTheEnd(t *testing.T) {
	t.Parallel()
	w := due(t, build{})
	n := 0
	w.facts = func(q Request, f *store.UpdateFacts) {
		if q.Sound && !q.Copy && w.runs.Version == newVersion {
			if n++; n == 2 {
				f.Sound = "row 3 missing"
			}
		}
	}
	if res := w.mustRound(WentBack); !strings.Contains(res.Reason, "not sound") {
		t.Errorf("%+v", res)
	}
}

// A note that can't be written must not leave the server down.
func TestStartedWithoutTheNote(t *testing.T) {
	t.Parallel()
	w := due(t, build{})
	at := ""
	w.onStep = func(s string) { at = s }
	w.fault = func(name string) error {
		if name == "sync" && at == "journal watching: before" {
			return errors.New("disk full")
		}
		return nil
	}
	if res := w.mustRound(Failed); w.pid == 0 || w.runs.Version != newVersion {
		t.Errorf("pid %d, %+v", w.pid, res)
	}
	w.fault = nil
	w.mustRound(Updated)
}

// The old version must find exactly its own schema: after going back, and when
// nothing was installed.
func TestOldSchemaIsExact(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		b    build
		slow bool
	}{{build{Migrates: true, Broken: "health"}, false}, {build{}, true}} {
		w := due(t, tc.b)
		w.soundBad = tc.slow
		w.facts = func(q Request, f *store.UpdateFacts) {
			if !q.Copy && w.pid != 0 && w.runs.Version == oldVersion && w.stops > 0 {
				f.Schema++
			}
		}
		if res := w.mustRound(NeedsPerson); !strings.Contains(res.Reason, "has schema") {
			t.Errorf("%+v", res)
		}
	}
}

func TestStageChecksTheDigest(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	f, err := upgrade.OpenFolder(filepath.Dir(w.program), quickTrust())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, _ := os.Stat(w.program)
	if name, err := f.Stage(strings.NewReader("other"), sumOf([]byte("expected")), info); err == nil {
		t.Errorf("%s was staged", name)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(w.program), ".agentsmith-*")); len(left) > 0 {
		t.Errorf("left %v", left)
	}
}

// Only a release whose signature was read in this round goes in.
func TestSignatureNotReadNow(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.addRelease(build{Version: "v0.2.1"})
	w.addRelease(build{Version: "v0.2.2"})
	w.due()
	hold := filepath.Join(w.data, HoldFile)
	w.write(hold, nil, 0600)
	w.mustRound(Waiting) // the time of both is counted and over
	os.Remove(hold)
	newest := w.releases["v0.2.2"]["checksums.txt"]
	delete(w.releases["v0.2.2"], "checksums.txt")
	if res := w.mustRound(Updated); res.To != "v0.2.1" {
		t.Errorf("%+v", res)
	}
	res := w.mustRound(Waiting)
	if !strings.Contains(res.Reason, "could not be read") {
		t.Errorf("%+v", res)
	}
	w.pass(25 * time.Hour)
	if res := w.mustRound(Waiting); !res.WaitingLong {
		t.Error("not reported")
	}
	w.releases["v0.2.2"]["checksums.txt"] = newest // its time was kept
	if res := w.mustRound(Updated); res.To != "v0.2.2" {
		t.Errorf("%+v", res)
	}
}

func TestBadSignatureIsToldOf(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.addRelease(build{Version: newVersion})
	w.sign(newVersion, w.releases[newVersion], 2)
	if res := w.mustRound(Waiting); !strings.Contains(res.Reason, newVersion+" is out") {
		t.Errorf("%+v", res)
	}
	if p := w.updater().Check(t.Context()); !strings.Contains(p.Would, newVersion+" is out") {
		t.Errorf("%+v", p)
	}
	w.pass(25 * time.Hour)
	if res := w.mustRound(Waiting); !res.WaitingLong {
		t.Error("not reported")
	}
}

// The bad one is named in the reason also while an older one waits.
func TestBadNewerIsNamed(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.addRelease(build{Version: "v0.2.1"})
	w.addRelease(build{Version: "v0.2.2"})
	w.sign("v0.2.2", w.releases["v0.2.2"], 2)
	named := func(when, s string) {
		t.Helper()
		if strings.Count(s, "v0.2.2 is out, but it can't go in") != 1 {
			t.Errorf("%s: %s", when, s)
		}
	}
	res := w.mustRound(Waiting)
	if named("delay", res.Reason); !strings.Contains(res.Reason, "v0.2.1 goes in after") {
		t.Errorf("%+v", res)
	}
	named("--check", w.updater().Check(t.Context()).Would)
	w.pass(defaultDelay)
	w.write(filepath.Join(w.data, HoldFile), nil, 0600)
	named("hold", w.mustRound(Waiting).Reason)
	// An older one that is bad says nothing about the newer one.
	w = newWorld(t)
	w.addRelease(build{Version: "v0.2.1"})
	w.addRelease(build{Version: "v0.2.2"})
	w.sign("v0.2.1", w.releases["v0.2.1"], 2)
	if res := w.mustRound(Waiting); strings.Contains(res.Reason, "v0.2.1") {
		t.Errorf("%+v", res)
	}
}

func TestFetchFailsForLong(t *testing.T) {
	t.Parallel()
	w := due(t, build{})
	w.noGet = "install.sh"
	w.mustRound(Failed)
	w.pass(25 * time.Hour)
	if res := w.mustRound(Failed); !res.WaitingLong || res.Last != nil {
		t.Errorf("%+v", res)
	}
}

func TestSettingsAreChecked(t *testing.T) {
	t.Parallel()
	w := due(t, build{})
	path := filepath.Join(w.folder, settingsFile)
	for _, s := range []string{`{"delay_s":18446744074}`, `{"delay_s":9223372036854775807}`, `{"delay_s":2592001}`, `{"delay_s":-1}`, `{"delay":1}`} {
		w.write(path, []byte(s), 0600)
		if w.mustRound(Failed); w.stops > 0 {
			t.Fatalf("%s: stopped", s)
		}
	}
	// An open round does not need them.
	os.Remove(path)
	w.onStep = func(s string) {
		if s == "stop: after" {
			w.onStep, w.killIn = nil, 1
		}
	}
	if _, dead := w.round(); !dead || w.pid != 0 {
		t.Fatal("not killed with the server down")
	}
	w.write(path, []byte(`{"delay":1}`), 0600)
	if p := w.updater().Check(t.Context()); !strings.Contains(p.Would, "open round") {
		t.Errorf("%+v", p)
	}
	w.mustRound(Failed)
	w.whole(oldVersion)
	w.write(path, []byte(`{"delay_s":2592000}`), 0600)
	w.mustRound(Waiting)
}

// Somebody put the old program back while the new version was checked, and the
// old server has written since.
func TestOldProgramPutBackByHand(t *testing.T) {
	t.Parallel()
	w := due(t, build{})
	w.killAt("check: right")
	w.write(w.program, build{Version: oldVersion}.bytes(), 0755)
	w.boots()
	w.addRows(2)
	stops := w.stops
	res := w.mustRound(NeedsPerson)
	if w.stops != stops || w.pid == 0 || w.runs.Version != oldVersion || !strings.Contains(res.Reason, "put the old program back") {
		t.Errorf("%+v", res)
	}
	if got := w.rowNames(filepath.Join(w.data, databaseName)); len(got) != w.rows {
		t.Errorf("%d of %d rows", len(got), w.rows)
	}
}

// --repaired keeps the other dist/ unless the live one is of the program.
func TestRepairedKeepsDist(t *testing.T) {
	t.Parallel()
	for _, known := range []bool{true, false} {
		w := due(t, build{})
		w.killAt("check: right")
		old := build{Version: oldVersion}.bytes()
		w.write(w.program, old, 0755) // dist/ is still that of the new version
		w.boots()
		w.mustRound(NeedsPerson)
		if known {
			w.write(filepath.Join(w.data, "dist", "checksums.txt"), []byte(sumOf(old)+"  agentsmith-linux-amd64\n"), 0644)
		}
		res := w.run(true)
		kept, _ := filepath.Glob(filepath.Join(w.data, workName, "dist-old-*"))
		if res.Outcome != Nothing || len(kept) != map[bool]int{true: 0, false: 1}[known] || strings.Contains(strings.Join(res.Notes, " "), "was kept") == known {
			t.Errorf("known %v: kept %v, %+v", known, kept, res)
		}
	}
}
