//go:build !windows

package serverupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/release"
	"github.com/agent-grid/agentsmith/internal/upgrade"
)

// due is a world in which a release may go in at once.
func due(t *testing.T, b build) *world {
	w := newWorld(t)
	if b.Version == "" {
		b.Version = newVersion
	}
	w.addRelease(b)
	w.due()
	return w
}

func TestUpdate(t *testing.T) {
	t.Parallel()
	w := makeWorld(t, true)
	w.addRelease(build{Version: newVersion, Migrates: true})
	w.due()
	if len(w.sent) != 1 || !strings.Contains(w.sent[0], newVersion) || !strings.Contains(w.sent[0], "about 12 hours") || !strings.Contains(w.sent[0], testCommit[:12]) {
		t.Errorf("sent %q", w.sent)
	}
	res := w.mustRound(Updated)
	if res.From != oldVersion || res.To != newVersion || res.Last == nil || res.Code() != CodeOK {
		t.Errorf("%+v", res)
	}
	w.whole(newVersion)
	own, _ := os.ReadFile(filepath.Join(w.folder, ownProgram))
	if sumOf(own) != sumOf(w.releases[newVersion]["agentsmith-linux-amd64"]) {
		t.Error("the updater's own copy was not renewed")
	}
	var saved Result
	data, _ := os.ReadFile(filepath.Join(w.folder, resultFile))
	if json.Unmarshal(data, &saved) != nil || saved.Outcome != Updated {
		t.Errorf("result.json: %s", data)
	}
	w.mustRound(Nothing)
	if w.stops != 1 || len(w.sent) != 1 {
		t.Errorf("%d stops, %d messages", w.stops, len(w.sent))
	}
}

func TestGoesBack(t *testing.T) {
	t.Parallel()
	for _, why := range []string{"start", "health", "page", "version", "other file", "agents", "own", "restarts", "jobs", "too late", "breaks later"} {
		t.Run(why, func(t *testing.T) {
			w := due(t, build{Migrates: true, Broken: why})
			res := w.mustRound(WentBack)
			if res.Code() != CodeWentBack || res.Reason == "" {
				t.Errorf("%+v", res)
			}
			w.whole(oldVersion)
			w.sound(scene{ends: WentBack})
			// Never again, but the next version is tried.
			w.pass(48 * time.Hour)
			w.mustRound(Nothing)
			w.addRelease(build{Version: "v0.2.2"})
			w.due()
			w.mustRound(Updated)
			w.whole("v0.2.2")
			if kept, _ := filepath.Glob(filepath.Join(w.data, workName, "aside", "*", databaseName)); len(kept) != 1 {
				t.Errorf("the newer database was not kept: %v", kept)
			}
		})
	}
}

// The twins of TestGoesBack: this much is allowed.
func TestStays(t *testing.T) {
	t.Parallel()
	for _, why := range []string{"late", "half"} {
		t.Run(why, func(t *testing.T) {
			w := due(t, build{Broken: why})
			w.mustRound(Updated)
			w.whole(newVersion)
		})
	}
	t.Run("no agents before", func(t *testing.T) {
		w := due(t, build{})
		w.noAgents = true
		w.pass(time.Minute)
		w.mustRound(Updated)
	})
}

// Healthy in every way, but the wrong version or the wrong file.
func TestWrongVersionOrFileNeverStays(t *testing.T) {
	t.Parallel()
	for why, reason := range map[string]string{"version": "names another version", "other file": "runs another program"} {
		w := due(t, build{Broken: why})
		if res := w.mustRound(WentBack); !strings.Contains(res.Reason, reason) {
			t.Errorf("%s: %s", why, res.Reason)
		}
		if w.programVersion() != oldVersion {
			t.Errorf("%s: it stayed", why)
		}
	}
}

func TestNeitherComesUp(t *testing.T) {
	t.Parallel()
	w := due(t, build{Migrates: true, Broken: "health"})
	w.onStep = func(s string) {
		if s == "program back: after" { // the old one is broken as well
			w.write(w.program, build{Version: oldVersion}.bytes(), 0755)
			w.broken[OpAddress] = errors.New("server.json is gone")
		}
	}
	res := w.mustRound(NeedsPerson)
	if res.Code() != CodeNeedsPerson {
		t.Errorf("code %d", res.Code())
	}
	starts, stops := w.starts, w.stops
	w.pass(time.Hour)
	w.mustRound(NeedsPerson)
	if w.starts != starts || w.stops != stops {
		t.Error("a later round went on trying")
	}
	// --repaired ends it only when the server is well.
	if res := w.run(true); res.Outcome != NeedsPerson {
		t.Errorf("repaired, but it is not: %+v", res)
	}
	delete(w.broken, OpAddress)
	if res := w.run(true); res.Outcome != Nothing {
		t.Errorf("repaired: %+v", res)
	}
	w.whole(oldVersion)
	w.mustRound(Nothing)
	if res := w.run(true); !strings.Contains(res.Reason, "no round needs") {
		t.Errorf("%+v", res)
	}
}

func TestSignature(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(w *world, files map[string][]byte)
		good   bool
	}{
		"good":             {func(*world, map[string][]byte) {}, true},
		"missing":          {func(_ *world, f map[string][]byte) { delete(f, release.SignatureFile) }, false},
		"of another key":   {func(w *world, f map[string][]byte) { w.sign(newVersion, f, 2) }, false},
		"of older release": {func(w *world, f map[string][]byte) { w.sign("v0.1.9", f, 1); w.releases[newVersion] = f }, false},
		"list changed":     {func(_ *world, f map[string][]byte) { f["checksums.txt"] = append(f["checksums.txt"], '\n') }, false},
		"list too large":   {func(_ *world, f map[string][]byte) { f["checksums.txt"] = make([]byte, maxChecksums+1) }, false},
		"too large": {func(_ *world, f map[string][]byte) {
			f[release.SignatureFile] = append(f[release.SignatureFile], make([]byte, maxSignature)...)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.addRelease(build{Version: newVersion})
			tc.change(w, w.releases[newVersion])
			delete(w.releases, "v0.1.9")
			w.round()
			w.pass(13 * time.Hour)
			w.round()
			if got := w.programVersion() == newVersion; got != tc.good || !tc.good && (len(w.sent) > 0 || w.stops > 0) {
				t.Errorf("installed %v, %d messages, %d stops", got, len(w.sent), w.stops)
			}
		})
	}
}

// A file that is not what the signed list says is never run and never put in.
func TestFiles(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(w *world, f map[string][]byte){
		"program changed":   func(_ *world, f map[string][]byte) { f["agentsmith-linux-amd64"][3]++ },
		"other one changed": func(_ *world, f map[string][]byte) { f["agentsmith-darwin-arm64"][0]++ },
		"installer changed": func(_ *world, f map[string][]byte) { f["install.sh"][0]++ },
		"one is missing":    func(_ *world, f map[string][]byte) { delete(f, "agentsmith-windows-arm64.exe") },
		"not in the list":   func(w *world, f map[string][]byte) { delete(f, "install.ps1"); w.sign(newVersion, f, 1) },
		"installer large": func(w *world, f map[string][]byte) {
			f["install.sh"] = make([]byte, maxInstaller+1)
			w.sign(newVersion, f, 1)
		},
		"names another": func(w *world, f map[string][]byte) {
			f["agentsmith-linux-amd64"] = build{Version: newVersion, Says: "v0.2.2"}.bytes()
			w.sign(newVersion, f, 1)
		},
		"the installed one": func(w *world, f map[string][]byte) {
			b := build{Version: oldVersion, Says: oldVersion}
			f["agentsmith-linux-amd64"] = b.bytes()
			w.sign(newVersion, f, 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.addRelease(build{Version: newVersion})
			change(w, w.releases[newVersion])
			w.due()
			res := w.mustRound(Failed)
			if w.stops > 0 || w.programVersion() != oldVersion || res.Code() != CodeFailed {
				t.Errorf("stopped %d times; %+v", w.stops, res)
			}
		})
	}
}

func TestWhichRelease(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		installed string
		offered   []string
		want      string // "" for none
	}{
		"newer":              {"v0.2.0", []string{"v0.2.1"}, "v0.2.1"},
		"newest of several":  {"v0.2.0", []string{"v0.2.1", "v0.10.0", "v0.3.0"}, "v0.10.0"},
		"same":               {"v0.2.0", []string{"v0.2.0"}, ""},
		"older":              {"v0.2.0", []string{"v0.1.9"}, ""},
		"pre-release":        {"v0.2.0", []string{"v0.2.1-rc.1"}, ""},
		"over a main build":  {"v0.2.0-3-gabc1234", []string{"v0.2.1"}, ""},
		"over a dirty build": {"v0.2.0-dirty", []string{"v0.2.1"}, ""},
		"over a bare commit": {"abc1234", []string{"v0.2.1"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.write(w.program, build{Version: tc.installed}.bytes(), 0755)
			w.boots()
			for _, v := range tc.offered {
				w.addRelease(build{Version: v})
			}
			w.round()
			w.pass(13 * time.Hour)
			w.round()
			want := tc.want
			if want == "" {
				want = tc.installed
			}
			if got := w.programVersion(); got != want {
				t.Errorf("%s is installed", got)
			}
		})
	}
	t.Run("of a package manager", func(t *testing.T) {
		w := due(t, build{})
		w.packaged = true
		w.mustRound(Nothing)
		w.packaged = false
		w.mustRound(Updated)
	})
}

// The delay counts from the first look at these very files.
func TestDelay(t *testing.T) {
	t.Parallel()
	install := func(w *world) bool { w.round(); return w.programVersion() != oldVersion }
	setting := func(w *world, s string) { w.write(filepath.Join(w.folder, settingsFile), []byte(s), 0600) }
	t.Run("12 hours", func(t *testing.T) {
		w := newWorld(t)
		w.addRelease(build{Version: newVersion})
		w.mustRound(Waiting)
		w.pass(12*time.Hour - time.Second)
		if install(w) {
			t.Error("too early")
		}
		w.pass(time.Second)
		if !install(w) {
			t.Error("not after 12 hours")
		}
	})
	t.Run("none", func(t *testing.T) {
		w := newWorld(t)
		setting(w, `{"delay_s":0}`)
		w.addRelease(build{Version: newVersion})
		if !install(w) || len(w.sent) != 1 {
			t.Errorf("not at once, or nobody was told: %v", w.sent)
		}
	})
	t.Run("negative", func(t *testing.T) {
		w := newWorld(t)
		setting(w, `{"delay_s":-1}`)
		w.addRelease(build{Version: newVersion})
		w.mustRound(Failed)
	})
	t.Run("other files", func(t *testing.T) {
		w := newWorld(t)
		w.addRelease(build{Version: newVersion})
		w.mustRound(Waiting)
		w.pass(11 * time.Hour)
		w.addRelease(build{Version: newVersion, Pad: 1})
		w.mustRound(Waiting)
		if len(w.sent) != 2 || !strings.Contains(w.sent[1], "OTHER FILES") {
			t.Errorf("sent %q", w.sent)
		}
		w.pass(11 * time.Hour)
		if install(w) {
			t.Error("the time of the old files counted")
		}
		w.pass(time.Hour)
		if !install(w) {
			t.Error("never")
		}
	})
	t.Run("nobody told", func(t *testing.T) {
		w := newWorld(t)
		w.sendErr = errors.New("no channel")
		w.addRelease(build{Version: newVersion})
		w.mustRound(Waiting)
		w.pass(48 * time.Hour)
		if install(w) {
			t.Error("installed without a message")
		}
		w.sendErr = nil
		if w.mustRound(Waiting); len(w.sent) != 1 {
			t.Error("not sent again")
		}
		w.pass(11 * time.Hour)
		if install(w) {
			t.Error("the time before the message counted")
		}
		w.pass(time.Hour)
		if !install(w) {
			t.Error("never")
		}
	})
	t.Run("no message needed", func(t *testing.T) {
		w := newWorld(t)
		setting(w, `{"no_message_needed":true}`)
		w.sendErr = errors.New("no channel")
		w.addRelease(build{Version: newVersion})
		w.mustRound(Waiting)
		w.pass(12 * time.Hour)
		if !install(w) {
			t.Error("not installed")
		}
	})
	t.Run("killed before the message was noted", func(t *testing.T) {
		w := newWorld(t)
		w.addRelease(build{Version: newVersion})
		w.killIn = 2
		if _, dead := w.round(); !dead || len(w.sent) != 1 {
			t.Fatalf("dead %v, sent %d", dead, len(w.sent))
		}
		w.pass(12 * time.Hour)
		if install(w) {
			t.Error("time counted that was never noted")
		}
	})
}

// No setting of the clock makes the wait shorter.
func TestClockJumps(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*world){
		"forward": func(w *world) { w.wall = w.wall.AddDate(1, 0, 0) },
		"back":    func(w *world) { w.wall = w.wall.AddDate(-1, 0, 0) },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.addRelease(build{Version: newVersion})
			w.mustRound(Waiting)
			w.pass(6 * time.Hour)
			change(w)
			if res := w.mustRound(Waiting); !strings.Contains(strings.Join(res.Notes, " "), "the clock was set") {
				t.Errorf("not noted: %v", res.Notes)
			}
			w.pass(6*time.Hour - time.Second)
			w.mustRound(Waiting)
			w.pass(time.Second)
			w.mustRound(Updated)
		})
	}
	t.Run("reboot", func(t *testing.T) {
		w := newWorld(t)
		w.addRelease(build{Version: newVersion})
		w.mustRound(Waiting)
		w.pass(6 * time.Hour)
		w.mustRound(Waiting)
		w.pass(3 * time.Hour) // not seen by any round: lost
		w.boot++
		w.up = 0
		w.boots()
		w.pass(6*time.Hour - time.Second)
		w.mustRound(Waiting)
		w.pass(time.Second)
		w.mustRound(Updated)
	})
	t.Run("uptime not known", func(t *testing.T) {
		w := newWorld(t)
		w.addRelease(build{Version: newVersion})
		w.noBoot = true
		w.mustRound(Waiting)
		w.pass(100 * time.Hour)
		if res := w.mustRound(Waiting); len(res.Notes) == 0 {
			t.Error("not noted")
		}
		w.noBoot = false
		w.mustRound(Waiting)
		w.pass(12 * time.Hour)
		w.mustRound(Updated)
	})
}

// Releases that come faster than the delay must not stop all updates.
func TestManyReleases(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	installed := []string{}
	for h := range 48 {
		if h%3 == 0 {
			w.addRelease(build{Version: fmt.Sprintf("v0.3.%d", h/3)})
		}
		res, _ := w.round()
		if res.Outcome == Updated {
			installed = append(installed, fmt.Sprint(h, " ", res.To))
			if wait := h - 3*atoi(strings.TrimPrefix(res.To, "v0.3.")); wait < 12 {
				t.Errorf("%s went in after %d hours", res.To, wait)
			}
		}
		if h < 12 && len(installed) > 0 || h == 13 && len(installed) == 0 {
			t.Fatalf("hour %d: %v", h, installed)
		}
		w.pass(time.Hour - min(w.up%time.Hour, 59*time.Minute)) // a round takes some minutes itself
	}
	if len(installed) < 8 {
		t.Errorf("installed %v", installed)
	}
	if len(w.sent) != 16 {
		t.Errorf("%d messages for 16 releases", len(w.sent))
	}
}

func atoi(s string) (n int) { fmt.Sscan(s, &n); return n }

func TestSeveralReady(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.addRelease(build{Version: "v0.2.1"})
	w.mustRound(Waiting)
	w.pass(2 * time.Hour)
	w.addRelease(build{Version: "v0.2.2"})
	w.mustRound(Waiting)
	w.pass(6 * time.Hour)
	w.addRelease(build{Version: "v0.2.3"})
	w.mustRound(Waiting)
	w.pass(6 * time.Hour) // 14, 12 and 6 hours
	if res := w.mustRound(Updated); res.To != "v0.2.2" {
		t.Errorf("%s went in", res.To)
	}
	w.pass(6 * time.Hour)
	if res := w.mustRound(Updated); res.To != "v0.2.3" {
		t.Errorf("%s went in", res.To)
	}
	if w.stops != 2 {
		t.Errorf("%d stops", w.stops)
	}
}

func TestWithdrawn(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.addRelease(build{Version: newVersion})
	w.due()
	w.hidden[newVersion] = true
	if w.mustRound(Nothing); w.stops != 0 {
		t.Error("a withdrawn release went in")
	}
	// The list could not be read: nothing goes in, nothing is forgotten.
	w = newWorld(t)
	w.addRelease(build{Version: newVersion})
	w.due()
	w.listErr = errors.New("no network")
	w.mustRound(Failed)
	w.listErr = nil
	w.mustRound(Updated)
	// Public again: its time begins again.
	w = newWorld(t)
	w.addRelease(build{Version: newVersion})
	w.due()
	w.hidden[newVersion] = true
	w.mustRound(Nothing)
	w.hidden[newVersion] = false
	w.mustRound(Waiting)
	w.pass(11 * time.Hour)
	w.mustRound(Waiting)
}

func TestAtMostTenSeen(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	for i := range 14 {
		w.addRelease(build{Version: fmt.Sprintf("v0.3.%d", i)})
	}
	w.mustRound(Waiting)
	var st state
	data, _ := os.ReadFile(filepath.Join(w.folder, stateFile))
	if err := json.Unmarshal(data, &st); err != nil || len(st.Seen) != maxSeen || st.find("v0.3.13") == nil || st.find("v0.3.3") != nil {
		t.Errorf("%v %+v", err, st.Seen)
	}
}

func TestHold(t *testing.T) {
	t.Parallel()
	w := due(t, build{})
	hold := filepath.Join(w.data, HoldFile)
	w.write(hold, nil, 0600)
	if res := w.mustRound(Waiting); w.stops != 0 || !strings.Contains(res.Reason, HoldFile) {
		t.Errorf("%+v", res)
	}
	w.pass(25 * time.Hour)
	if res := w.mustRound(Waiting); !res.WaitingLong {
		t.Error("more than 24 hours are not told")
	}
	os.Remove(hold)
	if res := w.mustRound(Updated); res.WaitingLong {
		t.Error("still waiting")
	}
	// It can't be looked for.
	w = due(t, build{})
	w.broken[OpHold] = errors.New("no")
	w.mustRound(Waiting)

	// Put there when the copy is ready: nothing goes in.
	w = due(t, build{})
	w.onStep = func(s string) {
		if s == "journal copied: after" {
			w.write(filepath.Join(w.data, HoldFile), nil, 0600)
		}
	}
	w.mustRound(Failed)
	w.whole(oldVersion)
	// Put there after the swap: the round ends as it would.
	for broken, end := range map[string]string{"": Updated, "health": WentBack} {
		w = due(t, build{Broken: broken})
		w.onStep = func(s string) {
			if s == "program in: after" {
				w.write(filepath.Join(w.data, HoldFile), nil, 0600)
			}
		}
		w.mustRound(end)
	}
}

func TestPowerWaits(t *testing.T) {
	t.Parallel()
	w := due(t, build{})
	s := w.store()
	w.exec(s, `INSERT INTO scaler_actions(at,machine_id,action,kind) VALUES(1,'m1','start','auto')`)
	s.Close()
	if res := w.mustRound(Waiting); w.stops != 0 || !strings.Contains(res.Reason, "scaler") {
		t.Errorf("%+v", res)
	}
	s = w.store()
	w.exec(s, `UPDATE scaler_actions SET ended_at=2`)
	s.Close()
	w.mustRound(Updated)
}

// The scaler was switched on and its inventory changed while the new version
// was checked. It goes back all the same, and says so.
func TestPowerDuringTheCheck(t *testing.T) {
	t.Parallel()
	w := due(t, build{Migrates: true, Broken: "breaks later"})
	w.onStep = func(s string) {
		if s == "check: before" && w.runs.Version == newVersion {
			db := w.store()
			w.exec(db, `UPDATE settings SET value_json=json_set(value_json,'$.start_enabled',json('true')) WHERE key='scaler'`)
			db.Close()
			data := strings.Replace(string(template.files[databaseName+".handsoff"]), "1 ", "2 ", 1)
			w.write(filepath.Join(w.data, databaseName+".handsoff"), []byte(data), 0600)
		}
	}
	res := w.mustRound(WentBack)
	if all := strings.Join(res.Notes, "; "); !strings.Contains(all, "may start or stop machines") || !strings.Contains(all, "checkpoint") {
		t.Errorf("notes %q", all)
	}
	if w.pid == 0 || w.runs.Version != oldVersion {
		t.Error("the old server does not run")
	}
}

func TestProtocol(t *testing.T) {
	t.Parallel()
	for protocol, want := range map[string]string{"1-2": Updated, "2-3": Updated, "3-4": Waiting, "1-1": Waiting, "none": Waiting} {
		w := due(t, build{Protocol: protocol})
		if w.mustRound(want); want == Waiting && w.stops > 0 {
			t.Errorf("%s: stopped", protocol)
		}
	}
	// Agents that are off, or refused already, do not count.
	w := due(t, build{Protocol: "3-4"})
	w.noAgents = true
	w.pass(time.Minute)
	w.mustRound(Updated)
	w = due(t, build{Protocol: "3-4"})
	s := w.store()
	w.exec(s, `UPDATE machines SET rejected_reason='agent_too_old'`)
	s.Close()
	w.mustRound(Updated)
}

func TestRoom(t *testing.T) {
	t.Parallel()
	size := func(w *world) uint64 {
		r, err := LocalData{Dir: w.data}.Do(t.Context(), Request{Op: OpSpace})
		if err != nil {
			t.Fatal(err)
		}
		return uint64(r.Size)
	}
	program := uint64(len(build{Version: oldVersion}.bytes()))
	program += program / 4
	for name, tc := range map[string]struct {
		disk string
		need func(w *world) uint64
		one  bool // all on one disk
	}{
		"data":    {"data", func(w *world) uint64 { return 3*size(w) + 7*program }, false},
		"updater": {"updater", func(*world) uint64 { return 10 * program }, false},
		"bin":     {"bin", func(*world) uint64 { return 2 * program }, false},
		"one":     {"bin", func(w *world) uint64 { return 3*size(w) + 19*program }, true},
	} {
		t.Run(name, func(t *testing.T) {
			w := due(t, build{})
			if !tc.one {
				w.dev = map[string]uint64{"data": 1, "updater": 2, "bin": 3}
			}
			w.free[tc.disk] = tc.need(w) - 1
			if res := w.mustRound(Waiting); w.stops != 0 || !strings.Contains(res.Reason, "free") {
				t.Errorf("%+v", res)
			}
			w.free[tc.disk] = tc.need(w) + 1<<20 // the -wal may have grown a little
			w.mustRound(Updated)
		})
	}
}

// The server must not be down for more than 8 minutes before the swap.
func TestTooLongDown(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"stop", OpCopy} {
		w := due(t, build{})
		w.slow[op] = maxDown - time.Second
		w.mustRound(Updated)

		w = due(t, build{})
		w.slow[op] = maxDown + time.Second
		down := w.up
		res := w.mustRound(Failed)
		if w.programVersion() != oldVersion || w.pid == 0 || !strings.Contains(res.Reason, "8 minutes") || w.began-down > maxDown+time.Minute {
			t.Errorf("%s: %+v, started after %s", op, res, w.began-down)
		}
		w.whole(oldVersion)
		// Then a day of rest, for a newer release as well.
		delete(w.slow, op)
		w.addRelease(build{Version: "v0.2.2"})
		w.mustRound(Waiting)
		stops := w.stops
		w.pass(23 * time.Hour)
		if w.mustRound(Waiting); w.stops != stops {
			t.Error("stopped again too early")
		}
		w.pass(time.Hour)
		w.mustRound(Updated)
	}
}

// What goes wrong before the swap ends with the old server and its rows.
func TestCopyFails(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(*world){
		"disk full":    func(w *world) { w.broken[OpCopy] = errors.New("database or disk is full") },
		"not sound":    func(w *world) { w.soundBad = true },
		"does not end": func(w *world) { w.stopErr = errors.New("it does not stop") },
	} {
		t.Run(name, func(t *testing.T) {
			w := due(t, build{Migrates: true})
			set(w)
			w.mustRound(Failed)
			w.sound(scene{ends: Failed})
			if copies, _ := filepath.Glob(filepath.Join(w.data, workName, "copies", "*")); len(copies) > 0 {
				t.Errorf("left %v", copies)
			}
		})
	}
}

func TestKeepsThreeCopies(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	for i := range 5 {
		w.addRelease(build{Version: fmt.Sprintf("v0.3.%d", i)})
		w.due()
		w.mustRound(Updated)
	}
	if copies, _ := filepath.Glob(filepath.Join(w.data, workName, "copies", "*.db")); len(copies) != 3 {
		t.Errorf("%d copies", len(copies))
	}
}

func TestSecondRoundEndsQuietly(t *testing.T) {
	t.Parallel()
	for _, dir := range []string{"updater", "bin"} {
		w := due(t, build{})
		path := w.folder
		if dir == "bin" {
			path = filepath.Dir(w.program)
		}
		f, err := upgrade.OpenFolder(path, config.SystemTrust())
		if err != nil {
			t.Fatal(err)
		}
		w.locked = true
		if res := w.mustRound(Nothing); res.Code() != CodeOK || w.stops != 0 {
			t.Errorf("%+v", res)
		}
		f.Close()
		w.locked = false
		w.mustRound(Updated)
	}
}

// A polite stop is taken only where the server runs.
func TestToldToStop(t *testing.T) {
	t.Parallel()
	for _, at := range []string{"stop: before", "copy: before", "program in: before", "check: right"} {
		w := due(t, build{})
		ctx, stop := context.WithCancel(t.Context())
		w.ctx = ctx
		w.onStep = func(s string) {
			if s == at {
				stop()
			}
		}
		w.round()
		if w.pid == 0 {
			t.Errorf("%s: the server was left down", at)
		}
		w.ctx, w.onStep = t.Context(), nil
		if res, _ := w.round(); res.Outcome != Updated {
			t.Errorf("%s: %+v", at, res)
		}
	}
}

func TestChangedByHand(t *testing.T) {
	t.Parallel()
	w := due(t, build{})
	w.onStep = func(s string) {
		if s == "check: right" {
			w.killIn = 1
		}
	}
	w.round()
	w.onStep = nil
	w.write(w.program, build{Version: "v0.9.0"}.bytes(), 0755)
	w.mustRound(NeedsPerson)
	if w.programVersion() != "v0.9.0" {
		t.Error("it was replaced")
	}
}

// A check that is cut off again and again is no good version.
func TestCutOffThreeTimes(t *testing.T) {
	t.Parallel()
	w := due(t, build{})
	for range 3 {
		w.onStep = func(s string) {
			if s == "check: right" {
				w.onStep = nil
				w.killIn = 1
			}
		}
		if _, dead := w.round(); !dead {
			t.Fatal("not killed")
		}
	}
	w.mustRound(WentBack)
	w.whole(oldVersion)
}

// An older round must be understood, and another format never guessed at.
func TestOtherJournal(t *testing.T) {
	t.Parallel()
	w := due(t, build{})
	w.write(filepath.Join(w.folder, journalFile), []byte(`{"format":2,"round":"0123456789abcdef"}`), 0600)
	if w.mustRound(Failed); w.stops != 0 {
		t.Error("stopped")
	}
}

func TestFoldersMustBeClosed(t *testing.T) {
	t.Parallel()
	for _, dir := range []string{"updater", "bin"} {
		w := due(t, build{})
		path := filepath.Join(filepath.Dir(w.folder), dir)
		os.Chmod(path, 0777)
		if w.mustRound(Failed); w.stops != 0 {
			t.Errorf("%s: stopped", dir)
		}
		os.Chmod(path, 0755)
		w.mustRound(Updated)
	}
}

func TestStepNames(t *testing.T) {
	t.Parallel()
	w := due(t, build{Broken: "health"})
	w.mustRound(WentBack)
	// The state is written before what it names.
	last := -1
	for _, s := range []string{"journal stopping: after", "stop: before", "journal copied: after", "journal swapping: after", "program in: before",
		"data: renamed dist", "journal watching: after", "start: before", "journal going-back: after", "program back: before", "database back: before", "journal old-placed: after"} {
		i := slices.Index(w.steps[last+1:], s)
		if i < 0 {
			t.Fatalf("%q does not come after %q", s, w.steps[max(last, 0)])
		}
		last += i + 1
	}
}

// A program that is not the signed one is not even asked for its version.
func TestOnlyASignedProgramIsRun(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.addRelease(build{Version: newVersion})
	other := build{Version: newVersion, Pad: 1}.bytes()
	w.releases[newVersion]["agentsmith-linux-amd64"] = other
	w.due()
	w.mustRound(Failed)
	if w.ran[sumOf(other)] {
		t.Error("it was run")
	}
	// Changed after it was downloaded: it is downloaded again, and not run.
	w = newWorld(t)
	w.addRelease(build{Version: newVersion, Protocol: "3-4"})
	w.due()
	w.mustRound(Waiting)
	w.write(filepath.Join(w.folder, releaseFolder(newVersion), "agentsmith-linux-amd64"), other, 0755)
	w.mustRound(Waiting)
	if w.ran[sumOf(other)] {
		t.Error("the changed one was run")
	}
}

// Time that counted without a message does not count once one is needed.
func TestMessageNeededAgain(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	path := filepath.Join(w.folder, settingsFile)
	w.write(path, []byte(`{"no_message_needed":true}`), 0600)
	w.addRelease(build{Version: newVersion})
	w.mustRound(Waiting)
	w.pass(11 * time.Hour)
	w.mustRound(Waiting)
	os.Remove(path)
	w.mustRound(Waiting)
	w.pass(11 * time.Hour)
	w.mustRound(Waiting)
	w.pass(time.Hour)
	w.mustRound(Updated)
}
