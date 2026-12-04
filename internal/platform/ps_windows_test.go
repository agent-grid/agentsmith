package platform

import (
	"errors"
	"testing"
)

func TestPSOutputUnsupportedOnWindows(t *testing.T) {
	out, err := PSOutput(t.Context(), "-A")
	if out != nil || !errors.Is(err, ErrNotOnWindows) {
		t.Fatal("PSOutput did not refuse Unix process listing")
	}
}
