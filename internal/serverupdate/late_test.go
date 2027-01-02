//go:build !windows

package serverupdate

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// copiedAt notes the uptime at which the copy is made.
func (w *world) copiedAt() *time.Duration {
	at, before := new(time.Duration), w.onStep
	w.onStep = func(s string) {
		if before != nil {
			before(s)
		}
		if s == "copy: before" {
			*at = w.up
		}
	}
	return at
}

// killAfter kills the round after step, and the service manager starts what is
// in place. It returns when the copy was made.
func (w *world) killAfter(step string, reboot bool) time.Duration {
	w.t.Helper()
	at := w.copiedAt()
	before := w.onStep
	w.onStep = func(s string) {
		before(s)
		if s == step {
			w.onStep, w.killIn = nil, 1
		}
	}
	if _, dead := w.round(); !dead {
		w.t.Fatalf("not killed after %q", step)
	}
	if reboot {
		w.boot++
		w.up = time.Minute
	}
	w.boots()
	w.addRows(2)
	return *at
}

func (w *world) stays(version string) {
	w.t.Helper()
	stops := w.stops
	for range 2 { // and so does the next round
		res := w.mustRound(NeedsPerson)
		if w.stops != stops || w.pid == 0 || w.runs.Version != version || w.programVersion() != version ||
			!strings.Contains(res.Reason, "a person must choose") || !strings.Contains(res.Reason, "was made at 20") || !strings.Contains(res.Reason, version+" runs") {
			w.t.Errorf("%d stops, pid %d, %+v", w.stops-stops, w.pid, res)
		}
	}
	if got := w.rowNames(filepath.Join(w.data, databaseName)); len(got) != w.rows {
		w.t.Errorf("%d of %d rows", len(got), w.rows)
	}
}

func (w *world) wentBack(minutes string) {
	w.t.Helper()
	res := w.mustRound(WentBack)
	if all := strings.Join(res.Notes, "; "); !strings.Contains(all, "a copy made "+minutes+" before") || strings.Count(all, "a copy made") != 1 {
		w.t.Errorf("not %q in the notes: %q", minutes, all)
	}
	w.whole(oldVersion)
	w.sound(scene{ends: WentBack})
}

// An older database goes back by itself for an hour. Later it must not go over
// what a server may have written.
func TestOneHourToGoBack(t *testing.T) {
	t.Parallel()
	const inPlace = "program back: after" // but not yet the database
	same, migrated := build{Broken: "page"}, build{Migrates: true, Broken: "page"}
	for _, late := range []time.Duration{0, time.Second} {
		name := map[bool]string{false: "within", true: "over"}[late > 0]
		t.Run("killed/"+name, func(t *testing.T) {
			w := due(t, same)
			w.pass(w.killAfter(inPlace, false) + backWithin + late - w.up)
			if late > 0 {
				w.stays(oldVersion)
			} else {
				w.wentBack("60 minutes")
			}
		})
		t.Run("reboot/"+name, func(t *testing.T) {
			w := due(t, same)
			w.killAfter(inPlace, true)
			var j journal
			if err := json.Unmarshal([]byte(w.openRound()), &j); err != nil || j.Copied.Sum < firstGood {
				t.Fatal(err, j.Copied)
			}
			w.pass(backWithin + late - j.Copied.Sum - w.up) // what was counted before, and this boot
			if late > 0 {
				w.stays(oldVersion)
			} else {
				w.wentBack("at least 60 minutes")
			}
		})
		t.Run("no room/"+name, func(t *testing.T) {
			w := due(t, migrated)
			w.onStep = func(s string) {
				if s == "journal going-back: before" {
					w.free["data"] = 10
				}
			}
			at := w.copiedAt()
			w.mustRound(NeedsPerson)
			w.onStep = nil
			w.pass(*at + backWithin + late - w.up)
			if late > 0 {
				w.addRows(2)
				w.stays(newVersion) // with too little room still
				delete(w.free, "data")
				w.stays(newVersion)
			} else {
				delete(w.free, "data")
				w.wentBack("60 minutes")
			}
		})
	}
	t.Run("a pair that does not fit", func(t *testing.T) {
		w := due(t, migrated)
		at := w.copiedAt()
		before := w.onStep
		w.onStep = func(s string) {
			before(s)
			if s == inPlace {
				w.onStep, w.killIn = nil, 1
			}
		}
		if _, dead := w.round(); !dead {
			t.Fatal("not killed")
		}
		if w.boots(); w.pid != 0 {
			t.Fatal("the old version runs on the newer database")
		}
		w.pass(*at + 50*time.Hour - w.up)
		w.wentBack("3000 minutes")
	})
	t.Run("the database is back already", func(t *testing.T) {
		w := due(t, same)
		w.killAfter("database back: after", false)
		w.pass(50 * time.Hour)
		res := w.mustRound(WentBack)
		if all := strings.Join(res.Notes, "; "); strings.Contains(all, "3000") || !strings.Contains(all, "minutes before") {
			t.Errorf("notes %q", all)
		}
		w.whole(oldVersion)
		if got := w.rowNames(filepath.Join(w.data, databaseName)); got[len(got)-1] != w.lastRow() {
			t.Errorf("rows %v", got)
		}
	})
	t.Run("time not known", func(t *testing.T) {
		w := due(t, same)
		w.killAfter(inPlace, false)
		w.noBoot = true
		w.stays(oldVersion)
	})
	t.Run("time not known when it was copied", func(t *testing.T) {
		w := due(t, same)
		before := w.copiedAt()
		inner := w.onStep
		w.onStep = func(s string) {
			inner(s)
			switch s {
			case "stop: before":
				w.noBoot = true
			case "copy: after":
				w.noBoot = false
			}
		}
		if w.mustRound(NeedsPerson); w.pid == 0 || w.runs.Version != newVersion || *before == 0 {
			t.Errorf("%s runs, pid %d", w.runs.Version, w.pid)
		}
	})
}

// hourly kills the first round right after "watching" is noted, and the next one
// begins an hour after it, as the job will.
func (w *world) hourly(reboot bool) {
	w.t.Helper()
	began := w.up
	w.onStep = func(s string) {
		if s == "journal watching: after" {
			w.onStep, w.killIn = nil, 1
		}
	}
	if _, dead := w.round(); !dead {
		w.t.Fatal("not killed")
	}
	if !reboot {
		w.pass(began + time.Hour - w.up)
		return
	}
	w.boot++
	w.up = 0
	w.boots()
	w.pass(time.Hour)
}

// Over the hour, and no server works with the newer database: it goes back.
func TestHourlyRounds(t *testing.T) {
	t.Parallel()
	for _, broken := range []string{"start", "dies", "loop"} {
		for _, migrates := range []bool{false, true} {
			for _, reboot := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/migrates %v/reboot %v", broken, migrates, reboot), func(t *testing.T) {
					w := due(t, build{Migrates: migrates, Broken: broken})
					w.hourly(reboot)
					res := w.mustRound(WentBack)
					if all := strings.Join(res.Notes, "; "); !strings.Contains(all, "a copy made ") || reboot != strings.Contains(all, "at least ") {
						t.Errorf("notes %q", all)
					}
					w.whole(oldVersion)
					w.sound(scene{ends: WentBack})
				})
			}
		}
	}
	t.Run("runs and is not healthy", func(t *testing.T) {
		w := due(t, build{Migrates: true, Broken: "health"})
		w.hourly(false)
		w.stays(newVersion)
	})
	t.Run("a good one", func(t *testing.T) {
		w := due(t, build{Migrates: true})
		w.hourly(false)
		w.mustRound(Updated)
	})
	// It is not known that nothing runs.
	for _, broken := range []string{"start", "health"} {
		t.Run("can't be asked/"+broken, func(t *testing.T) {
			w := due(t, build{Migrates: true, Broken: broken})
			w.hourly(false)
			w.runErr = func() error { return errors.New("no answer") }
			stops := w.stops
			for range 2 {
				res := w.mustRound(NeedsPerson)
				if w.stops != stops || w.programVersion() != newVersion || !strings.Contains(res.Reason, "can't be asked") || strings.Contains(res.Reason, "no server runs") {
					t.Errorf("%d stops, %+v", w.stops-stops, res)
				}
			}
		})
	}
	t.Run("can't be asked once", func(t *testing.T) {
		w := due(t, build{Migrates: true, Broken: "start"})
		w.hourly(false)
		late, n := false, 0
		w.onStep = func(s string) { late = late || s == "save state: after" }
		w.runErr = func() error {
			if late {
				if n++; n == 2 {
					return errors.New("no answer")
				}
			}
			return nil
		}
		w.mustRound(WentBack)
		w.whole(oldVersion)
	})
}

// The hour can end while the copies are made.
func TestHourEndsBeforeTheStop(t *testing.T) {
	t.Parallel()
	w := due(t, build{Migrates: true, Broken: "health"})
	at := w.killAfter("check: before", false)
	w.slow[OpReady] = 45 * time.Minute // and the check has its 10 minutes
	w.pass(at + 10*time.Minute - w.up)
	w.stays(newVersion)
}

// What is said to run is what runs, each time anew.
func TestSaysWhatRuns(t *testing.T) {
	t.Parallel()
	w := due(t, build{})
	w.killAt("check: right")
	w.write(w.program, build{Version: oldVersion}.bytes(), 0755) // and not started again
	if res := w.mustRound(NeedsPerson); !strings.Contains(res.Reason, newVersion+" runs, while "+oldVersion+" is in place") {
		t.Errorf("%+v", res)
	}
	w.Stop(t.Context())
	w.pass(time.Hour)
	res := w.mustRound(NeedsPerson)
	if !strings.Contains(res.Reason, "no server runs") || strings.Contains(res.Reason, newVersion+" runs") || !strings.Contains(res.Reason, "put the old program back") || w.pid != 0 {
		t.Errorf("pid %d, %+v", w.pid, res)
	}
	w.boots()
	if res := w.mustRound(NeedsPerson); !strings.Contains(res.Reason, oldVersion+" runs") || strings.Count(res.Reason, " runs") != 1 {
		t.Errorf("%+v", res)
	}
	// Nothing was installed, so there is no other database.
	w = due(t, build{})
	w.onStep = func(s string) {
		if s == "copy: after" {
			w.broken[OpAddress], w.soundBad = errors.New("no"), true
		}
	}
	w.mustRound(NeedsPerson)
	if res := w.mustRound(NeedsPerson); !strings.Contains(res.Reason, oldVersion+" runs") || strings.Contains(res.Reason, "database of") {
		t.Errorf("%+v", res)
	}
}

func TestOneMinute(t *testing.T) {
	t.Parallel()
	w := due(t, build{Broken: "page"})
	r := &round{Updater: w.updater(), j: &journal{Round: testRound, Copied: counted{Boot: "boot-1", Up: w.up}}}
	for up, want := range map[time.Duration]string{time.Second: "made 1 minute before", 61 * time.Second: "made 2 minutes before"} {
		r.j.Copied = counted{Boot: "boot-1", Up: w.up - up}
		if got := r.moved(); !strings.Contains(got, want) {
			t.Errorf("%s: %s", up, got)
		}
	}
}

// One answer after many questions that failed does not show that nothing runs.
func TestNothingRunsNeedsTheWholeLook(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.exact = true
	w.Stop(t.Context())
	began := w.up
	w.runErr = func() error {
		switch since := w.up - began; {
		case since <= 100*time.Second:
			return errors.New("no answer")
		case since >= 2*time.Minute && w.pid == 0:
			w.boots()
		}
		return nil
	}
	r := &round{Updater: w.updater(), ctx: t.Context()}
	if _, runs, known, err := r.lasting(false); !runs || !known {
		t.Errorf("runs %v, known %v, %v", runs, known, err)
	}
}

// A process that begins within the look gets its 30 seconds.
func TestOneThatBeginsLateMayLast(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.exact = true
	w.Stop(t.Context())
	began := w.up
	w.runErr = func() error {
		if w.up-began >= 80*time.Second && w.pid == 0 {
			w.boots()
		}
		return nil
	}
	r := &round{Updater: w.updater(), ctx: t.Context()}
	if _, runs, known, err := r.lasting(false); !runs || !known {
		t.Errorf("runs %v, known %v, %v", runs, known, err)
	}
}

// The last answer is good, but too late to show anything.
func TestSaysWhyItCanNotBeAsked(t *testing.T) {
	t.Parallel()
	w := due(t, build{})
	w.exact = true
	w.killAt("check: right")
	began := w.up
	w.runErr = func() error {
		if w.up-began < askFor {
			return errors.New("no answer")
		}
		return nil
	}
	r := &round{Updater: w.updater(), ctx: t.Context(), live: "agentsmith", j: &journal{}}
	if l := r.leaveAs(newVersion, left{fits: true}, false); l.runs || l.down || !strings.HasSuffix(l.says, "can't be asked: no answer") {
		t.Errorf("%+v", l)
	}
}

// justKill kills a round after step, and nothing else happens.
func (w *world) justKill(step string) {
	w.t.Helper()
	w.onStep = func(s string) {
		if s == step {
			w.onStep, w.killIn = nil, 1
		}
	}
	if _, dead := w.round(); !dead {
		w.t.Fatalf("not killed after %q", step)
	}
}

// Only renames are missing, so a full disk is no reason to stay down.
func TestBackWithoutRoomForASecondCopy(t *testing.T) {
	t.Parallel()
	w := due(t, build{Migrates: true, Broken: "page"})
	w.justKill("program back: after")
	if w.boots(); w.pid != 0 {
		t.Fatal("the old version runs on the newer database")
	}
	w.free["data"], w.steps = 10, nil
	w.mustRound(WentBack)
	if slices.Contains(w.steps, "data: saved a file aside") {
		t.Error("the newer database was copied again")
	}
	w.whole(oldVersion)
	w.sound(scene{ends: WentBack})
}

// The database file grows by what is in the -wal.
func TestRoomForTheWAL(t *testing.T) {
	t.Parallel()
	for lacks, outcome := range []string{WentBack, NeedsPerson} {
		w := due(t, build{Migrates: true, Broken: "page"})
		w.justKill("program back: after")
		w.leaveWAL()
		r, err := LocalData{Dir: w.data}.Do(t.Context(), Request{Op: OpSpace})
		if err != nil || r.WAL == 0 || r.WAL >= r.Size {
			t.Fatalf("%+v %v", r, err)
		}
		w.free["data"] = uint64(r.Size + r.WAL - int64(lacks)) // a copy aside, and the growth
		if res := w.mustRound(outcome); lacks == 1 && !strings.Contains(res.Reason, "MiB free") {
			t.Errorf("%+v", res)
		}
		if lacks == 0 {
			w.whole(oldVersion)
			w.sound(scene{ends: WentBack})
		}
	}
}

// The old program is on the newer database and does not stay up either: nobody
// writes, so the rounds go on for as long as it takes.
func TestDownIsNeverStuck(t *testing.T) {
	t.Parallel()
	for _, migrates := range []bool{false, true} {
		w := due(t, build{Migrates: migrates, Broken: "page"})
		w.broken[OpBack] = errors.New("no")
		w.fault = func(name string) error {
			if name == "start" && w.programVersion() == oldVersion {
				return errors.New("no")
			}
			return nil
		}
		for range maxTries + 2 {
			if res := w.mustRound(NeedsPerson); w.pid != 0 || !strings.Contains(res.Reason, "the next round goes on") {
				t.Fatalf("pid %d, %+v", w.pid, res)
			}
			w.pass(time.Hour)
		}
		w.onStep = func(s string) { // it still can't run on the newer one
			if s == "database back: after" {
				w.fault = nil
			}
		}
		delete(w.broken, OpBack)
		w.mustRound(WentBack)
		w.whole(oldVersion)
		w.sound(scene{ends: WentBack})
	}
}
