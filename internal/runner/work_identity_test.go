package runner

import (
	"strings"
	"testing"
)

func TestWorkDirectoryIdentity(t *testing.T) {
	for _, tt := range []struct {
		record string
		id     workRootID
		valid  bool
	}{
		{`{"Volume":7,"Index":9}`, workRootID{7, 9}, true},
		{`{"Volume":7,"Index":9}`, workRootID{7, 10}, false},
		{`{"Volume":7,"Index":9}`, workRootID{8, 9}, false},
		{`{}`, workRootID{}, false},
		{`{"Volume":7,"Index":9} {}`, workRootID{7, 9}, false},
		{strings.Repeat(" ", 257) + `{"Volume":7,"Index":9}`, workRootID{7, 9}, false},
	} {
		if got := checkWorkIdentity(strings.NewReader(tt.record), tt.id) == nil; got != tt.valid {
			t.Errorf("work identity %v: accepted=%t, want %t", tt.id, got, tt.valid)
		}
	}
}
