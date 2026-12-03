package service

import (
	"errors"
	"strings"
)

const defaultRunnerAccount = "agentsmith-runner"

// An omitted name means the recorded account on subsequent enablements.
func runnerAccountName(requested, agent string, recorded *installAccount) (string, error) {
	if recorded != nil {
		if recorded.Role != "runner" || recorded.SID == "" || (requested != "" && !strings.EqualFold(requested, recorded.Name)) {
			return "", errors.New("runner account differs from the installation record")
		}
		requested = recorded.Name
	} else if requested == "" {
		requested = defaultRunnerAccount
	}
	if len(requested) > 20 || !accountName.MatchString(requested) || strings.HasSuffix(requested, ".") || strings.EqualFold(requested, agent) {
		return "", errors.New("choose a distinct local runner account name of at most 20 characters")
	}
	return requested, nil
}
