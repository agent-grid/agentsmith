package runner

import (
	"os/exec"
	"testing"
	"time"
)

func TestProcessStarted(t *testing.T) {
	before := time.Now()
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	got, err := ProcessStarted(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if off := got.Sub(before); off < -time.Second || off > 5*time.Second {
		t.Fatalf("started %v after it was", off)
	}
}
