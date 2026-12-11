package runner

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestDecodeAdminPipeSecurity(t *testing.T) {
	for _, sddl := range []string{"O:SYS:(ML;;NWNR;;;HI)", "O:SYS:(ML;;NW;;;HI)", "O:SYS:(ML;;NWNR;;;ME)", "O:SY", "S:(ML;;NWNR;;;HI)"} {
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			t.Fatal(err)
		}
		security, err := decodeAdminPipeSecurity(sd)
		valid := err == nil && security.owner == "S-1-5-18" && security.highReadWrite()
		if valid != (sddl == "O:SYS:(ML;;NWNR;;;HI)") {
			t.Fatalf("descriptor acceptance %q: %v", sddl, err)
		}
	}
}
