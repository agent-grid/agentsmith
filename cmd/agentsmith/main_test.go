package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

func TestRunExitCodesAndErrors(t *testing.T) {
	t.Setenv("AGENTSMITH_HOME", filepath.Join(t.TempDir(), "agent"))
	cases := []struct {
		args     []string
		code     int
		jsonCode string
	}{
		{[]string{"version"}, 0, ""},
		{[]string{"help"}, 0, ""},
		{[]string{"join", "-h"}, 0, ""},
		{[]string{"agent", "-h"}, 0, ""},
		{[]string{"runner", "-h"}, 0, ""},
		{[]string{"service", "-h"}, 0, ""},
		{[]string{"status", "-h"}, 0, ""},
		{[]string{"doctor", "--json", "-h"}, 0, ""},
		{[]string{"bogus"}, 2, ""},
		{[]string{"status", "--bogus"}, 2, ""},
		{[]string{"status"}, 3, ""},
		{[]string{"status", "--json"}, 3, "not_configured"},
		{[]string{"runner", "list", "--bogus", "--json"}, 2, "usage"},
		{[]string{"server", "token", "create", "--json", "--data-dir", filepath.Join(t.TempDir(), "none")}, 3, "not_configured"},
		{[]string{"server", "nope"}, 2, ""},
		{[]string{"service", "nope", "agent"}, 2, ""},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			if tc.code == 3 && tc.args[0] == "status" {
				testutil.RequireDirectAgentState(t, config.SystemTrust().CheckPath)
			}
			if runtime.GOOS == "windows" && tc.args[0] == "server" && tc.code == 3 {
				t.Skip("the server CLI is supported on macOS and Linux")
			}
			var stdout, stderr bytes.Buffer
			if got := run(tc.args, &stdout, &stderr); got != tc.code {
				t.Fatalf("exit %d, want %d; stderr: %s", got, tc.code, &stderr)
			}
			if tc.code == 0 {
				return
			}
			if lines := strings.Count(stderr.String(), "\n"); lines != 1 || !strings.HasPrefix(stderr.String(), "agentsmith: error: ") {
				t.Fatalf("stderr is not one error line: %q", &stderr)
			}
			if tc.jsonCode == "" {
				if stdout.Len() != 0 {
					t.Fatalf("unexpected stdout: %q", &stdout)
				}
				return
			}
			var obj struct {
				Error struct{ Code, Message string } `json:"error"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &obj); err != nil || obj.Error.Code != tc.jsonCode || obj.Error.Message == "" {
				t.Fatalf("stdout = %q, want an error object with code %q", &stdout, tc.jsonCode)
			}
		})
	}
}

func TestWindowsUsageDescribesTheBuiltJoin(t *testing.T) {
	u := usageFor("windows")
	if !strings.Contains(u, "agentsmith join <server-url> (- | --join-token-file F) [--allow-http]   # elevated: runs service enroll agent") ||
		strings.Contains(u, "AGENTSMITH_JOIN_TOKEN") || !strings.Contains(u, "service install|enroll|uninstall|status agent") {
		t.Fatalf("Windows usage:\n%s", u)
	}
	if usageFor("linux") != usage {
		t.Fatal("the Unix usage changed")
	}
}

// On Windows the commands that change the runner-order allowlist or create
// or remove a managed runner answer one line and exit 2 (SPEC.md §8, #350).
// `agent provision list` and every other command pass, and macOS and Linux
// refuse nothing here.
func TestWindowsWatchOnlyCommands(t *testing.T) {
	const line = "managed runners are not available on Windows yet: this machine is watch-only (see https://github.com/agent-grid/agentsmith/issues/227)"
	for _, argv := range [][]string{
		{"agent", "provision", "allow", "acme/web", "--labels", "size-s"},
		{"agent", "provision", "deny", "acme/web"},
		{"agent", "provision"},
		{"runner", "add", "--repo", "acme/web", "--token", "-"},
		{"runner", "remove", "linux-x64-1"},
		{"runners", "add", "--json"},
	} {
		err := watchOnly("windows", argv[0], argv[1:])
		if cliutil.Code(err) != cliutil.Usage || err == nil || cliutil.Line(err) != line {
			t.Errorf("windows %v: exit %d, %v", argv, cliutil.Code(err), err)
		}
		for _, goos := range []string{"linux", "darwin"} {
			if err := watchOnly(goos, argv[0], argv[1:]); err != nil {
				t.Errorf("%s %v refused: %v", goos, argv, err)
			}
		}
	}
	for _, argv := range [][]string{
		{"agent", "provision", "list"}, {"agent", "run"}, {"agent", "undrain"}, {"agent"}, {"agent", "-h"},
		{"runner", "list", "--json"}, {"runner", "observe", "/home/runner/actions-runner"}, {"runner"}, {"status"},
	} {
		if err := watchOnly("windows", argv[0], argv[1:]); err != nil {
			t.Errorf("windows %v refused: %v", argv, err)
		}
	}

	// Through run on this OS: the one line on Windows, the Unix usage elsewhere
	// (no subcommand, so nothing on this machine is read).
	want := "agentsmith: error: usage: sudo agentsmith agent provision allow OWNER|OWNER/REPO [--labels size-s,size-m] | deny OWNER|OWNER/REPO, or agentsmith agent provision list\n"
	if runtime.GOOS == "windows" {
		want = "agentsmith: error: " + line + "\n"
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"agent", "provision"}, &stdout, &stderr); code != cliutil.Usage || stderr.String() != want || stdout.Len() != 0 {
		t.Errorf("agent provision: exit %d, stderr %q, stdout %q", code, &stderr, &stdout)
	}
}

// A copy of this binary named agentsmith-pause is that command only: it takes
// none of agentsmith's, and agentsmith does not take it as one.
func TestPauseIsACommandOfItsOwn(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := start([]string{"/usr/local/libexec/agentsmith-pause", "version"}, strings.NewReader(""), &stdout, &stderr)
	if code == cliutil.OK || stdout.Len() > 0 || !strings.HasPrefix(stderr.String(), "agentsmith-pause: error: ") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, &stdout, &stderr)
	}
	stderr.Reset()
	if code := start([]string{"/usr/local/bin/agentsmith", "agentsmith-pause"}, strings.NewReader(""), &stdout, &stderr); code != cliutil.Usage {
		t.Fatalf("exit %d, stderr %q", code, &stderr)
	}
}
