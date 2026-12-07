//go:build !windows

package service

import "errors"

func windowsService(string, string, []string) error {
	return errors.New("Windows SCM is unavailable")
}

func findSCMAgent() (*AgentUnit, error) {
	return nil, errors.New("Windows SCM is unavailable")
}

func probeSCMAgent() Probe { return Probe{Detail: "Windows SCM is unavailable"} }
