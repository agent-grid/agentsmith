package service

import (
	"fmt"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

const scmProfileBusyExit = 8

const (
	scmProfileRetryWindow = 2 * time.Minute
	scmProfileFirstDelay  = 500 * time.Millisecond
	scmProfileMaxDelay    = 10 * time.Second
)

type scmCleanup struct {
	removeRights, removeAccount, removeProfile func() error
	removeHome, removeBinary, finish           func() error
	profileBusy                                func(error) bool
	now                                        func() time.Time
	wait                                       func(time.Duration)
}

func (c scmCleanup) run() error {
	var left []string
	do := func(name string, cleanup func() error) {
		if err := cleanup(); err != nil {
			left = append(left, fmt.Sprintf("%s (%v)", name, err))
		}
	}
	do("service account rights", c.removeRights)
	do("service account", c.removeAccount)

	profileErr := c.retryProfileRemoval()
	if profileErr != nil {
		left = append(left, fmt.Sprintf("service account profile (%v)", profileErr))
	}
	do("agent home", c.removeHome)
	do("installation directory", c.removeBinary)
	if len(left) == 0 {
		return c.finish()
	}

	left = append(left, "installation record and its parent directory")
	retry := "run `agentsmith service uninstall agent` again using a verified copy of agentsmith.exe"
	message := "Windows agent uninstall left " + strings.Join(left, ", ")
	if c.profileBusy(profileErr) {
		return cliutil.Errorf(scmProfileBusyExit, "%s. Reboot, then %s.", message, retry)
	}
	return fmt.Errorf("%s. Resolve the reported errors, then %s.", message, retry)
}

func (c scmCleanup) retryProfileRemoval() error {
	deadline := c.now().Add(scmProfileRetryWindow)
	delay := scmProfileFirstDelay
	for {
		err := c.removeProfile()
		if err == nil || !c.profileBusy(err) {
			return err
		}
		remaining := deadline.Sub(c.now())
		if remaining <= 0 {
			return err
		}
		c.wait(min(delay, remaining))
		delay = min(2*delay, scmProfileMaxDelay)
	}
}
