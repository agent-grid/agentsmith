//go:build !windows

package serverupdate

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

func TestRunIsRefusedForNow(t *testing.T) {
	dir := t.TempDir()
	home := func(string) (string, error) { return dir, nil }
	for _, args := range [][]string{{"run"}, {"run", "--repaired"}} {
		var out bytes.Buffer
		err := Main(append(args, "--updater-dir", dir), &out, &out, home)
		if err == nil || cliutil.Code(err) != cliutil.Failure || !strings.Contains(err.Error(), "can't install updates yet") {
			t.Errorf("%v: %v", args, err)
		}
	}
	for _, args := range [][]string{nil, {"install"}, {"run", "x"}, {"run", "--check", "--repaired"}, {"status", "--check"}} {
		var out bytes.Buffer
		if err := Main(args, &out, &out, home); cliutil.Code(err) != cliutil.Usage {
			t.Errorf("%v: %v", args, err)
		}
	}
	if left, _ := os.ReadDir(dir); len(left) > 0 {
		t.Errorf("made %v", left)
	}
}

func TestStatus(t *testing.T) {
	status := func(w *world, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := Main(append([]string{"status", "--updater-dir", w.folder}, args...), &out, &out, nil); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	w := newWorld(t)
	if s := status(w); !strings.Contains(s, "none yet") {
		t.Error(s)
	}
	w.addRelease(build{Version: newVersion, Broken: "health"})
	w.due()
	if s := status(w); !strings.Contains(s, newVersion+": first seen") || !strings.Contains(s, "last round: ") {
		t.Error(s)
	}
	w.mustRound(WentBack)
	w.mustRound(Nothing)
	if s := status(w); !strings.Contains(s, "not tried again") || !strings.Contains(s, "last update: ") {
		t.Error(s)
	}
	var s Status
	if err := json.Unmarshal([]byte(status(w, "--json")), &s); err != nil || s.Bad[newVersion] == "" || s.DelayS != 43200 {
		t.Errorf("%v %+v", err, s)
	}
}

// --check changes nothing at all, whatever it finds.
func TestCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		set  func(w *world)
		want string
	}{
		"nothing newer": {func(*world) {}, "no newer release"},
		"not seen yet":  {func(w *world) { w.addRelease(build{Version: newVersion}) }, "waited long enough"},
		"ready":         {func(w *world) { w.addRelease(build{Version: newVersion}); w.due() }, "install " + newVersion},
		"hold": {func(w *world) {
			w.addRelease(build{Version: newVersion})
			w.due()
			w.write(filepath.Join(w.data, HoldFile), nil, 0600)
		}, "wait with " + newVersion},
		"open round": {func(w *world) {
			w.addRelease(build{Version: newVersion})
			w.due()
			w.onStep = func(s string) {
				if s == "copy: after" {
					w.killIn = 1
				}
			}
			w.round()
			w.onStep = nil
		}, "finish or undo"},
		"main build": {func(w *world) { w.write(w.program, build{Version: "v0.2.0-3-gabc1234"}.bytes(), 0755) }, "not a release"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			tc.set(w)
			w.writeSeen()
			base := filepath.Dir(w.folder)
			before, sent := tree(t, base), len(w.sent)
			u := w.updater()
			p := u.Check(t.Context())
			if !strings.Contains(p.Would, tc.want) {
				t.Errorf("would %q", p.Would)
			}
			if after := tree(t, base); after != before || len(w.sent) != sent {
				t.Errorf("something changed:\n%s\nwas\n%s", after, before)
			}
			u.Data = nil // as root
			u.Check(t.Context())
		})
	}
	w := newWorld(t)
	w.addRelease(build{Version: newVersion})
	w.sign(newVersion, w.releases[newVersion], 2)
	if p := w.updater().Check(t.Context()); len(p.Releases) != 1 || p.Releases[0].Problem == "" {
		t.Errorf("%+v", p)
	}
	w.pass(time.Hour)
}
