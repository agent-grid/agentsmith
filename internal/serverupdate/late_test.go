//go:build !windows

package serverupdate

import (
	"encoding/json"
	"path/filepath"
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
	stops, rows := w.stops, w.rows
	for range 2 { // and so does the next round
		res := w.mustRound(NeedsPerson)
		if w.stops != stops || w.pid == 0 || w.runs.Version != version || w.programVersion() != version ||
			!strings.Contains(res.Reason, "a person must choose") || !strings.Contains(res.Reason, "was made at 20") || !strings.Contains(res.Reason, version+" runs") {
			w.t.Errorf("%d stops, pid %d, %+v", w.stops-stops, w.pid, res)
		}
	}
	if got := w.rowNames(filepath.Join(w.data, databaseName)); len(got) != rows {
		w.t.Errorf("%d of %d rows", len(got), rows)
	}
}

func (w *world) wentBack(minutes string) {
	w.t.Helper()
	res := w.mustRound(WentBack)
	if all := strings.Join(res.Notes, "; "); !strings.Contains(all, "wrote in the "+minutes+" after the copy") || strings.Count(all, "after the copy") != 1 {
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
		if all := strings.Join(res.Notes, "; "); strings.Contains(all, "3000") || !strings.Contains(all, "minutes after the copy") {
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
