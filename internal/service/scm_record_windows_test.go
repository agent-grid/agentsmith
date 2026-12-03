package service

import (
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestSCMProgramDataAncestorMask(t *testing.T) {
	const stockProgramData = "O:SYG:SYD:PAI(A;OICIIO;GA;;;CO)(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;BU)(A;CI;DCLCRPCR;;;BU)"
	sd, err := windows.SecurityDescriptorFromString(stockProgramData)
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	var stockWrites uint32
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil {
			t.Fatal(err)
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if sid.IsWellKnown(windows.WinBuiltinUsersSid) {
			stockWrites |= uint32(ace.Mask) & fileMutation
		}
	}
	if stockWrites != 0x116 {
		t.Fatalf("stock Users write mask = %#x, want 0x116", stockWrites)
	}
	if got := stockWrites & scmDirectoryMutationMask(true); got != 0 {
		t.Errorf("stock ProgramData rejected as an ancestor: %#x", got)
	}
	if got := stockWrites & scmDirectoryMutationMask(false); got != stockWrites {
		t.Errorf("accepted stock ProgramData grants on a strict directory: %#x", got)
	}
	const forbiddenAncestorWrites = fileDeleteChild | windows.DELETE | windows.WRITE_DAC | windows.WRITE_OWNER | windows.GENERIC_WRITE
	if got := scmDirectoryMutationMask(true) & forbiddenAncestorWrites; got != forbiddenAncestorWrites {
		t.Errorf("ancestor mask dropped destructive or generic writes: %#x", got)
	}
}
