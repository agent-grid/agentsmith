package runner

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

// SYSTEM_MANDATORY_LABEL_ACE_TYPE from winnt.h; x/sys does not expose it.
const adminMandatoryLabelACE = 0x11

// Query the actual connected object, never a name that could resolve to a
// replacement. LABEL_SECURITY_INFORMATION does not request the audit SACL.
func readAdminPipeSecurity(pipe windows.Handle) (adminPipeSecurity, error) {
	sd, err := windows.GetSecurityInfo(pipe, windows.SE_KERNEL_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.LABEL_SECURITY_INFORMATION)
	if err != nil {
		return adminPipeSecurity{}, err
	}
	return decodeAdminPipeSecurity(sd)
}

func decodeAdminPipeSecurity(sd *windows.SECURITY_DESCRIPTOR) (adminPipeSecurity, error) {
	invalid := errors.New("invalid admin pipe security descriptor")
	if sd == nil || !sd.IsValid() {
		return adminPipeSecurity{}, invalid
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !owner.IsValid() {
		return adminPipeSecurity{}, invalid
	}
	sacl, _, err := sd.SACL()
	if err != nil || sacl == nil || sacl.AceCount != 1 {
		return adminPipeSecurity{}, invalid
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if windows.GetAce(sacl, 0, &ace) != nil || ace.Header.AceType != adminMandatoryLabelACE ||
		ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 || ace.Header.AceSize < 20 {
		return adminPipeSecurity{}, invalid
	}
	label := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	if uint32(label.Len()) > uint32(ace.Header.AceSize)-8 || !label.IsValid() {
		return adminPipeSecurity{}, invalid
	}
	return adminPipeSecurity{owner: owner.String(), label: label.String(), policy: uint32(ace.Mask)}, nil
}
