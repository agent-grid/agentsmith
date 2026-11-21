package stats

import (
	"context"
	"crypto/sha256"
	"sync"
	"testing"
	"time"
)

func TestSampler(t *testing.T) {
	ctx := t.Context()
	sampler := New(ctx, t.TempDir())
	stop := make(chan struct{})
	var work sync.WaitGroup
	work.Go(func() {
		var data [32]byte
		for {
			select {
			case <-stop:
				return
			default:
				data = sha256.Sum256(data[:])
			}
		}
	})
	time.Sleep(350 * time.Millisecond)
	close(stop)
	work.Wait()

	now := time.Now()
	got, facts, err := sampler.Sample(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if !got.T.Equal(now) || got.CPUPct <= 0 || got.CPUPct > 100 || facts.Cores <= 0 ||
		facts.MemTotal == 0 || got.MemUsed == 0 || got.DiskTotal == 0 {
		t.Fatal("sampler returned incomplete or invalid machine stats")
	}
	t.Logf("sampled aggregate CPU at %.2f%%", got.CPUPct)
}
