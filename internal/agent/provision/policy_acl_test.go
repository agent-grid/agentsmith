package provision

import "testing"

func TestWindowsAllowlistACLDecisions(t *testing.T) {
	for _, tc := range []struct {
		protected, trusted bool
		flags              uint8
		mask               uint32
		ok                 bool
	}{
		{true, false, 0, 0x120089, true}, {true, false, 0, 2, false}, {true, true, 0, 0x1f01ff, true},
		{true, false, 0, 0x40000, false}, {true, false, 0, 0x10000, false}, {true, false, 0, 0x40, false},
		{false, false, 0, 6, true}, {false, false, 0, 0x40, false}, {true, false, 8, 0x1f01ff, true},
	} {
		if policyGrantOK(tc.protected, tc.trusted, tc.flags, tc.mask) != tc.ok {
			t.Errorf("ACL decision for %+v", tc)
		}
	}
}
