package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/agent/config"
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
