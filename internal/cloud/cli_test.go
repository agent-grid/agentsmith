package cloud

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

func TestCloudCLIHelpAndUsage(t *testing.T) {
	src, out := historyFiles(t, historyEmpty)
	for _, args := range [][]string{
		nil, {"serve"}, {"backup"}, {"restore"}, {"history"},
		{"serve", "--config"}, {"backup", "--verify", src, "--key-file", src},
		{"restore", "--in", src, "--current-dir", filepath.Dir(src), "--key-file", src, "--data-dir", out},
		{"history", "--file", src, "--out", out},
	} {
		for _, h := range []string{"-h", "--help"} {
			err := Main(append(args, h))
			if !errors.Is(err, flag.ErrHelp) || cliutil.Code(err) != cliutil.OK {
				t.Fatal("help did not stop the command")
			}
		}
	}
	for _, args := range [][]string{
		nil, {"private-value"}, {"serve"}, {"serve", "--config", ""},
		{"serve", "--config", "--private-value"}, {"serve", "--config", src, "--config", "private-value"},
		{"backup", "--private-value"}, {"backup", "--storage-budget-bytes=private-value"},
		{"restore", "--in", "private-value"}, {"restore", "--key-file", src, "--current-dir", src},
		{"history", "--file", src, "--out", out, "private-value"}, {"history", "--help=private-value"},
		{"history", "--file", src, "--out", out, "--out", out},
	} {
		err := Main(args)
		if cliutil.Code(err) != cliutil.Usage || strings.Contains(err.Error(), "private-value") || strings.Contains(err.Error(), src) {
			t.Fatal("expected a safe usage error")
		}
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("help or invalid arguments created output")
	}
	if err := Main([]string{"history", "--file", out, "--out", out}); cliutil.Code(err) != cliutil.Failure {
		t.Fatal("unreadable history is an operational failure")
	}
	if runtime.GOOS == "windows" {
		if cliutil.Code(Main([]string{"serve", "--config", src})) != cliutil.Usage ||
			cliutil.Code(Main([]string{"backup", "--verify", src, "--key-file", src})) != cliutil.Failure {
			t.Fatal("Windows service or offline operation behavior changed")
		}
	}
}
