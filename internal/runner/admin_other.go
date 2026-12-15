//go:build !windows

package runner

import "errors"

// Elevated callers are routed through the agent service on Windows only;
// elsewhere the agent account runs the command itself (sudo -u).
func adminRoute() (bool, error) { return false, nil }

func AdminPipeTakenForReport() bool { return false }

func callAdminService(adminRequest) (adminReply, error) {
	return adminReply{}, errors.New("the admin pipe exists on Windows only")
}
