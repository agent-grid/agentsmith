//go:build !windows

package server

import (
	"net/http"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestDistRefusesSpecialFilesWithoutBlocking(t *testing.T) {
	e := newTestEnv(t)
	writeDist(t, e.srv.Cfg.DataDir, map[string]string{"checksums.txt": "sums\n"})
	dist := filepath.Join(e.srv.Cfg.DataDir, "dist")
	for _, name := range []string{"agentsmith-linux-amd64", "install.sh"} {
		if err := syscall.Mkfifo(filepath.Join(dist, name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	client := &http.Client{Timeout: 3 * time.Second} // a blocking open would time out
	for _, p := range []string{"/dl/agentsmith-linux-amd64", "/dl/install.sh", "/install.sh"} {
		resp, err := client.Get(e.ts.URL + p)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", p, resp.StatusCode)
		}
	}
	e.mustStatus(http.StatusOK, "GET", "/dl/checksums.txt", nil)
}
