package reporter

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDeliveryRestart(t *testing.T) {
	for _, failure := range []string{"ambiguous", "accepted", "rejected"} {
		t.Run(failure, func(t *testing.T) {
			c, _ := mockCLI(t)
			s, err := openStore(c.dir, true)
			if err != nil || s.save(pairedConfig()) != nil {
				t.Fatal("fixture")
			}
			s.close()
			calls := 0
			c.wait = func(context.Context, time.Duration) error { return context.Canceled }
			c.client.Transport = reportTransport(func(*http.Request) (*http.Response, error) {
				calls++
				if failure == "ambiguous" {
					return nil, io.ErrUnexpectedEOF
				}
				if failure == "rejected" {
					return reportResponse(409, map[string]string{"error": "stale_report"})
				}
				return reportResponse(200, struct{}{})
			})
			for range 2 {
				if c.execute(t.Context(), []string{"run"}) != nil {
					t.Fatal("run")
				}
			}
			want := 1
			if failure == "rejected" {
				want = 2
			}
			if calls != want {
				t.Error("restart did not respect delivery certainty")
			}
			if c.execute(t.Context(), []string{"forget"}) != nil {
				t.Fatal("forget")
			}
			if _, err := os.Lstat(filepath.Join(c.dir, "delivery")); !os.IsNotExist(err) {
				t.Fatal("local watermark retained")
			}
		})
	}
}

func testDeliveryStore(t *testing.T, c *cli) *store {
	t.Helper()
	s, err := openStore(c.dir, true)
	if err != nil {
		t.Fatal("private store")
	}
	t.Cleanup(s.close)
	return s
}

func TestDeliveryInterruptedWrite(t *testing.T) {
	c, _ := mockCLI(t)
	s := testDeliveryStore(t, c)
	if s.saveBound(50) != nil {
		t.Fatal("save")
	}
	f, err := s.create(pendingFile)
	if err != nil {
		t.Fatal("stage")
	}
	if _, err = f.WriteString("6"); err != nil || f.Close() != nil {
		t.Fatal("stage write")
	}
	for range 2 {
		v, err := s.deliveryBound()
		if err != nil || v != 50 {
			t.Fatal("replaced a committed timestamp with a partial write")
		}
	}
	if s.unlinkBound(deliveryFile) != nil {
		t.Fatal("remove fixture")
	}
	bad, err := s.create(deliveryFile)
	if err != nil || bad.Close() != nil {
		t.Fatal("corrupt fixture")
	}
	if _, err := s.deliveryBound(); err != errInvalid {
		t.Fatal("empty timestamp silently accepted")
	}
}
