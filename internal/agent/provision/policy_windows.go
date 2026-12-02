package provision

import (
	"errors"
	"golang.org/x/sys/windows"
	"os"
	"path/filepath"
	"unsafe"
)

const privilegeHint = "changing the provisioning allowlist requires an elevated Administrator prompt"

func policyEUID() int {
	if windows.GetCurrentProcessToken().IsElevated() {
		return 0
	}
	return -1
}
func defaultPath() string {
	d, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return ""
	}
	return filepath.Join(d, "agentsmith", "provision.json")
}
func preparePolicyWrite(dir string) error {
	if !filepath.IsAbs(Path) {
		return errors.New("ProgramData unavailable")
	}
	if err := checkPolicyPath(dir); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
func ensurePolicyDir(dir string) error {
	// Security attributes at creation prevent an unprotected first-use window.
	sd, err := windows.SecurityDescriptorFromString("O:BAD:P(A;;FA;;;BA)(A;;FA;;;SY)(A;;FRFX;;;BU)")
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	ptr, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	if err := windows.CreateDirectory(ptr, &sa); err != nil && err != windows.ERROR_ALREADY_EXISTS {
		return err
	}
	return checkPolicyPath(dir)
}
func protectPolicyFile(f *os.File) error {
	// The validated parent prevents replacement while the temp file is secured.
	sd, err := windows.SecurityDescriptorFromString("O:BAD:P(A;;FA;;;BA)(A;;FA;;;SY)(A;;FR;;;BU)")
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(f.Name(), windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, owner, nil, acl, nil)
}
func checkPolicyPath(path string) error {
	if !filepath.IsAbs(path) || len(filepath.VolumeName(path)) != 2 {
		return errors.New("policy needs a local absolute path")
	}
	dir := filepath.Dir(Path)
	var walk func(string) error
	walk = func(p string) error {
		parent := filepath.Dir(p)
		if parent != p {
			if err := walk(parent); err != nil {
				return err
			}
		}
		ptr, err := windows.UTF16PtrFromString(p)
		if err != nil {
			return err
		}
		attr, err := windows.GetFileAttributes(ptr)
		if err != nil {
			return err
		}
		if attr&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return errors.New("reparse point in provisioning policy path")
		}
		sd, err := windows.GetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			return err
		}
		owner, _, err := sd.Owner()
		if err != nil || owner == nil {
			return errors.New("invalid provisioning policy owner")
		}
		protected := p == dir || p == Path
		if !adminSID(owner) && (protected || owner.String() != "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464") {
			return errors.New("untrusted provisioning policy owner")
		}
		ctrl, _, err := sd.Control()
		if err != nil || (protected && ctrl&windows.SE_DACL_PROTECTED == 0) {
			return errors.New("unprotected provisioning policy DACL")
		}
		acl, _, err := sd.DACL()
		if err != nil || acl == nil {
			return errors.New("missing provisioning policy DACL")
		}
		for i := uint32(0); i < uint32(acl.AceCount); i++ {
			var ace *windows.ACCESS_ALLOWED_ACE
			if err := windows.GetAce(acl, i, &ace); err != nil {
				return err
			}
			if ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
				continue
			}
			if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
				return errors.New("unknown provisioning policy ACE")
			}
			sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
			trusted := adminSID(sid) || (!protected && sid.Equals(owner))
			if !policyGrantOK(protected, trusted, ace.Header.AceFlags, uint32(ace.Mask)) {
				return errors.New("foreign write access to provisioning policy")
			}
		}
		return nil
	}
	return walk(path)
}
func adminSID(s *windows.SID) bool {
	return s.IsWellKnown(windows.WinBuiltinAdministratorsSid) || s.IsWellKnown(windows.WinLocalSystemSid)
}
