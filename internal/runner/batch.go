package runner

import (
	"errors"
	"regexp"
	"strings"

	"github.com/agent-grid/agentsmith/internal/runnername"
)

var windowsBatchDirectory = regexp.MustCompile(`^[a-zA-Z]:[\\a-zA-Z0-9._ -]+$`)
var windowsBatchValue = regexp.MustCompile(`^[A-Za-z0-9._/:\\-]+$`)
var systemDrive = regexp.MustCompile(`^[A-Za-z]:$`)

func windowsConfigArgs(args []string, drive string) ([]string, error) {
	if len(args) == 1 && args[0] == "remove" {
		return args, nil
	}
	invalid := errors.New("invalid Windows runner configuration arguments")
	if len(args) != 9 || args[0] != "--unattended" || args[1] != "--url" || args[3] != "--name" || args[5] != "--work" || args[6] != "_work" || args[7] != "--labels" || !systemDrive.MatchString(drive) {
		return nil, invalid
	}
	repo, ok := strings.CutPrefix(args[2], "https://github.com/")
	if !ok || !validRepo(repo) || !windowsBatchValue.MatchString(args[2]) || !runnername.Valid(args[4]) || !strings.HasPrefix(args[4], "windows-") {
		return nil, invalid
	}
	labels := strings.Split(args[8], ",")
	if err := runnername.ValidateLabels(labels); err != nil {
		return nil, invalid
	}
	for _, label := range labels {
		if !windowsBatchValue.MatchString(label) {
			return nil, invalid
		}
	}
	args = append([]string(nil), args...)
	args[6] = drive + `\asw\` + args[4][strings.LastIndexByte(args[4], '-')+1:]
	return args, nil
}

func isolatedAccount(sameUser, privileged, restricted bool, runnerIL, agentIL uint32) bool {
	return !sameUser && !privileged && restricted && runnerIL < agentIL
}
