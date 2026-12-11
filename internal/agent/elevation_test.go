package agent

import (
	"errors"
	"strings"
	"testing"
)

func TestJoinElevationRefusesBeforeFindingHome(t *testing.T) {
	previous := FindHome
	FindHome = func() (string, error) {
		t.Fatal("join tried to locate the agent home")
		return "", nil
	}
	t.Cleanup(func() { FindHome = previous })

	err := joinMain([]string{"https://example.com", "-"}, func() (bool, error) { return true, nil })
	if err == nil || !strings.Contains(err.Error(), "not elevated") {
		t.Fatalf("elevated join returned %v", err)
	}
	tokenErr := errors.New("token query failed")
	err = joinMain([]string{"https://example.com", "-"}, func() (bool, error) { return false, tokenErr })
	if !errors.Is(err, tokenErr) {
		t.Fatalf("join returned %v after a token query failure", err)
	}
}
