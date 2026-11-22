package runner

import (
	"strings"
	"testing"
)

// A managed runner, and so every job on it, gets only the allowlisted
// environment: nothing of the agent's own (#127). HOME stays: it is the
// account's, which jobs need.
func TestRunnerEnvKeepsAgentStateOut(t *testing.T) {
	for k, v := range map[string]string{
		"AGENTSMITH_HOME":         "/home/runner/.agentsmith",
		"AGENTSMITH_JOIN_TOKEN":   "asj_TESTTOKEN",
		"AGENTSMITH_RUNNER_TOKEN": "TESTTOKEN",
		"AGENTSMITH_DEV_UI":       "/home/runner/ui",
		"INVOCATION_ID":           "abc",
		"HOME":                    "/home/runner",
		"PATH":                    "/usr/bin:/bin",
		"LC_ALL":                  "C.UTF-8",
	} {
		t.Setenv(k, v)
	}
	got := map[string]string{}
	for _, e := range runnerEnv() {
		k, v, _ := strings.Cut(e, "=")
		got[k] = v
	}
	for k := range got {
		if strings.HasPrefix(k, "AGENTSMITH_") || k == "INVOCATION_ID" {
			t.Errorf("%s reached the runner's environment", k)
		}
	}
	if got["HOME"] != "/home/runner" || got["PATH"] != "/usr/bin:/bin" || got["LC_ALL"] != "C.UTF-8" {
		t.Fatalf("allowlisted variables missing: %v", got)
	}
}
