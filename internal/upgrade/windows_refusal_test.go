package upgrade

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// Until the Windows upgrade flow ships, upgrade on Windows refuses with one
// line and no sudo hint, before it looks for a service or a binary.
func TestUpgradeRefusesOnWindowsWithOneLine(t *testing.T) {
	var out, errOut bytes.Buffer
	env := &Env{GOOS: "windows", Out: &out, Err: &errOut}
	if code := Run(context.Background(), env, Options{Server: "https://dash.example.com"}); code != ExitRefused {
		t.Fatalf("exit %d", code)
	}
	msg := errOut.String()
	if !strings.Contains(msg, "not available on Windows yet") || strings.Contains(msg, "sudo") || strings.Count(strings.TrimSpace(msg), "\n") != 0 {
		t.Fatalf("message %q", msg)
	}
}
