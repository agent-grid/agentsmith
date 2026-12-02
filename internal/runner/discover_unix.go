//go:build !windows

package runner

import (
	"context"
	"os/exec"
)

func ListProcesses(ctx context.Context) ([]Process, error) {
	out, err := readPS(ctx)
	if err != nil {
		return nil, err
	}
	return ParsePS(out), nil
}

func ScanProcesses(ctx context.Context) (Scan, error) {
	out, err := readPS(ctx)
	if err != nil {
		return Scan{}, err
	}
	return ParseScan(out), nil
}

func readPS(ctx context.Context) ([]byte, error) {
	return exec.CommandContext(ctx, "ps", "-A", "-ww", "-o", "pid=,ppid=,user=,args=").Output()
}
