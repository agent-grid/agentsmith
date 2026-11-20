package stats

import (
	"context"
	"errors"
	"os/exec"
	"regexp"
	"strconv"
)

var idlePercent = regexp.MustCompile(`(?m)^CPU usage:[^\n]*?([0-9]+(?:\.[0-9]+)?)% idle`)

func fallbackCPU(ctx context.Context) (float64, error) {
	out, err := exec.CommandContext(ctx, "/usr/bin/top", "-l", "1", "-n", "0").Output()
	if err != nil {
		return 0, err
	}
	match := idlePercent.FindSubmatch(out)
	if len(match) != 2 {
		return 0, errors.New("top did not report CPU usage")
	}
	idle, err := strconv.ParseFloat(string(match[1]), 64)
	return min(100, max(0, 100-idle)), err
}
