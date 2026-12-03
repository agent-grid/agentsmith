package service

import (
	"fmt"
	"strings"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

const scmProfileBusyExit = 8

type scmCleanup struct {
	removeRights, removeAccount, removeProfile func() error
	removeHome, removeBinary, finish           func() error
	profileBusy                                func(error) bool
	wait                                       func()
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

	var profileErr error
	for attempt := 0; attempt < 6; attempt++ {
		if attempt != 0 {
			c.wait()
		}
		profileErr = c.removeProfile()
		if profileErr == nil || !c.profileBusy(profileErr) {
			break
		}
	}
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
