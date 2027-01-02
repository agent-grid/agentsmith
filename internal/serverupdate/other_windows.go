package serverupdate

import (
	"os"
	"time"

	"github.com/agent-grid/agentsmith/internal/platform"
)

// The server does not run on Windows; this only lets the program build.

func freeBytes(*os.File) (uint64, error) { return 0, platform.ErrNotOnWindows }

func sinceBoot() (string, time.Duration, error) { return "", 0, platform.ErrNotOnWindows }
