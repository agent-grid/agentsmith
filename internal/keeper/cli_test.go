package keeper

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

func TestCheckCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		if err := Main([]string{"check"}, &bytes.Buffer{}, &bytes.Buffer{}); cliutil.Code(err) != cliutil.Usage {
			t.Fatal(err)
		}
		return
	}
	oldPath, oldCheck := path, checkPath
	t.Cleanup(func() { path, checkPath = oldPath, oldCheck })
	path = filepath.Join(t.TempDir(), "keeper.json")
	checkPath = func(string) error { return nil }
	run := func(args ...string) (string, int) {
		var out bytes.Buffer
		err := Main(args, &out, &bytes.Buffer{})
		return out.String(), cliutil.Code(err)
	}
	if out, code := run("check"); code != cliutil.NotConfigured || out != "" {
		t.Fatalf("no list: %d %q", code, out)
	}
	if err := os.WriteFile(path, []byte(goodFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, code := run("check"); code != cliutil.OK || !strings.Contains(out, "2 machines, 3 runners") {
		t.Fatalf("%d %q", code, out)
	}
	out, code := run("check", "--json")
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != cliutil.OK {
		t.Fatalf("%d %v %q", code, err, out)
	}
	want := map[string]any{"ok": true, "machines": 2.0, "runners": 3.0, "hold_label": "stop-hold", "max_held": 1.0, "lead_s": 7200.0}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
	if out, code := run("check", "-h"); code != cliutil.OK || !strings.Contains(out, "json") {
		t.Fatalf("help: %d %q", code, out)
	}
	if os.Geteuid() != 0 {
		// Off by default: the list alone switches nothing on.
		if err := Main([]string{"run"}, &bytes.Buffer{}, &bytes.Buffer{}); cliutil.Code(err) != cliutil.NotConfigured || !strings.Contains(err.Error(), "switched off") {
			t.Fatalf("ran without act: %v", err)
		}
	}
	if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, code := run("check"); code != cliutil.CheckFailed || out != "" {
		t.Fatalf("an invalid list: %d %q", code, out)
	}
	for _, args := range [][]string{nil, {"hold"}, {"run", "--online"}, {"run", "--json"}, {"check", "--watch-only"}, {"check", "x"}, {"check", "--file", "x"}} {
		if _, code := run(args...); code != cliutil.Usage {
			t.Errorf("%q: exit %d", args, code)
		}
	}
}
