//go:build !windows

package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDevUIRefusesTraversal(t *testing.T) {
	dir := devCheckout(t)
	static := filepath.Join(dir, "web", "static")
	if err := os.Symlink(filepath.Join(dir, "secret.txt"), filepath.Join(static, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(static, "up")); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(static, "fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	e := newDevEnv(t, dir)
	for _, p := range []string{
		"/../secret.txt", "/../../secret.txt", "/%2e%2e/%2e%2e/secret.txt", "/..%2F..%2Fsecret.txt",
		"/link.txt", "/up/secret.txt", "/docs/diagrams/../../secret.txt", "/docs/diagrams/..%2F..%2Fsecret.txt",
		"/docs/how-it-works.md", "/docs/diagrams/../how-it-works.md", "/fifo", "/js", "/__dev/../secret.txt",
	} {
		type answer struct {
			status int
			out    string
			err    error
		}
		done := make(chan answer, 1) // checked here: only the test's own goroutine may use t
		go func() {
			resp, out, err := e.try("GET", p, nil)
			if err != nil {
				done <- answer{err: err}
				return
			}
			done <- answer{resp.StatusCode, string(out), nil}
		}()
		select {
		case got := <-done:
			if got.err != nil {
				t.Errorf("%s: %v", p, got.err)
			}
			if strings.Contains(got.out, "SECRET-OUTSIDE") || strings.Contains(got.out, "not served") {
				t.Errorf("%s leaked a file: %d %q", p, got.status, got.out)
			}
			if got.status == http.StatusOK && !strings.Contains(got.out, "FROM-DISK") {
				t.Errorf("%s: unexpected 200 %q", p, got.out)
			}
		case <-time.After(5 * time.Second):
			if p == "/fifo" {
				unblockFIFO(fifo, done)
			}
			t.Fatalf("%s blocked", p)
		}
	}
}
