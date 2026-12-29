package reporter

import (
	"errors"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestReporterWindowsACL(t *testing.T) {
	for _, directory := range []bool{false, true} {
		c, _ := mockCLI(t)
		s, err := openStore(c.dir, true)
		if err != nil {
			t.Fatal(err)
		}
		err = s.save(pairedConfig())
		s.close()
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(c.dir, credentialFile)
		if directory {
			path = c.dir
		}
		user, err := windows.GetCurrentProcessToken().GetTokenUser()
		if err != nil {
			t.Fatal("current account")
		}
		sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + user.User.Sid.String() + ")(A;;FR;;;WD)")
		if err != nil {
			t.Fatal("descriptor")
		}
		acl, _, err := sd.DACL()
		if err != nil {
			t.Fatal("DACL")
		}
		if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
			t.Fatal("set DACL")
		}
		if err := c.execute(t.Context(), []string{"run"}); !errors.Is(err, errState) {
			t.Fatal("overbroad DACL accepted")
		}
	}
}
