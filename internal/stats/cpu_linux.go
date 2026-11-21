package stats

import (
	"context"
	"errors"
)

func fallbackCPU(context.Context) (float64, error) {
	return 0, errors.New("CPU counters are unavailable or have not advanced")
}
