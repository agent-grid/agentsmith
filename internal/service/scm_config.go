package service

import (
	"errors"
	"strings"
)

func checkSCMAccount(sid string, memberships func() (admin, remoteDesktop bool, err error), observed func() ([]string, error)) error {
	admin, remoteDesktop, err := memberships()
	switch {
	case err != nil:
		return errors.New("could not verify the local service account's group memberships")
	case admin:
		return errors.New("the service account belongs to Administrators")
	case remoteDesktop:
		return errors.New("the service account belongs to Remote Desktop Users")
	}
	accounts, err := observed()
	if err != nil {
		return errors.New("could not verify the accounts of observed runners")
	}
	for _, account := range accounts {
		if strings.EqualFold(account, sid) {
			return errors.New("the service account owns an observed runner")
		}
	}
	return nil
}

type installAccount struct {
	Role string `json:"role"`
	Name string `json:"name"`
	SID  string `json:"sid"`
}

func (a installAccount) matches(name, sid string) bool {
	return a.Role == "agent" && a.SID != "" && a.SID == sid && strings.EqualFold(a.Name, name)
}
