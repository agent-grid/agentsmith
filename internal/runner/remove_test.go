package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/agent/config"
)

func TestRemoveOrderingAndRetry(t *testing.T) {
	home, root := keeperFixture(t)
	name := filepath.Base(root)
	var order []string
	failed := errors.New("fixture unregister failure")
	unregisterErr := failed
	r := removal{
		list: func(context.Context) ([]Process, error) {
			order = append(order, "list")
			cfg, err := config.Load(home)
			if err != nil || len(cfg.Managed) != 1 || cfg.Managed[0].State != config.Removing {
				t.Fatal("runner was not marked removing before checking activity")
			}
			return nil, nil
		},
		stop: func(_ context.Context, path string) error {
			order = append(order, "stop")
			if path != root {
				t.Fatal("wrong root passed to stop")
			}
			return nil
		},
		unregister: func(_ context.Context, path, token string, _ io.Writer) error {
			order = append(order, "unregister")
			if path != root || token != "TEST_REMOVAL_TOKEN" {
				t.Fatal("incorrect unregister request")
			}
			if _, err := os.Stat(root); err != nil {
				t.Fatal("runner directory was removed before unregister")
			}
			return unregisterErr
		},
	}
	if err := r.run(t.Context(), home, name, "TEST_REMOVAL_TOKEN", false, io.Discard); !errors.Is(err, failed) {
		t.Fatalf("unregister error was not retained: %v", err)
	}
	cfg, err := config.Load(home)
	if err != nil || len(cfg.Managed) != 1 || cfg.Managed[0].State != config.Removing {
		t.Fatal("unregister failure cleared removing state")
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatal("unregister failure removed the runner directory")
	}

	unregisterErr = nil
	if err := r.run(t.Context(), home, name, "TEST_REMOVAL_TOKEN", false, io.Discard); err != nil {
		t.Fatal(err)
	}
	if want := []string{"list", "stop", "list", "unregister", "list", "stop", "list", "unregister"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	cfg, err = config.Load(home)
	if err != nil || len(cfg.Managed) != 0 {
		t.Fatal("successful retry did not remove config entry")
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("successful retry did not remove the runner directory")
	}
}

func TestRemoveBusyAndObservedRunner(t *testing.T) {
	home, root := keeperFixture(t)
	name := filepath.Base(root)
	r := removal{
		list: func(context.Context) ([]Process, error) {
			return []Process{{PID: 10, Root: root}, {PID: 11, PPID: 10, Root: root, Worker: true}}, nil
		},
		stop: func(context.Context, string) error {
			t.Fatal("attempted to stop a busy or observed runner")
			return nil
		},
	}
	if err := r.run(t.Context(), home, name, "", false, io.Discard); err == nil {
		t.Fatal("removed a busy runner without --force")
	}
	cfg, err := config.Load(home)
	if err != nil || cfg.Managed[0].State != "" {
		t.Fatal("refused removal did not restore supervision")
	}
	if err := r.run(t.Context(), home, "build-2-abcd", "", true, io.Discard); err == nil {
		t.Fatal("removed an unmanaged runner")
	}
}

func TestRemoveRefusesBusyPhysicalRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Unix runner accepts an aliased home while Windows trust rejects reparse points")
	}
	home, root := keeperFixture(t)
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(filepath.Dir(home), link); err != nil {
		t.Fatal(err)
	}
	r := removal{
		list: func(context.Context) ([]Process, error) {
			return []Process{{PID: 11, Root: root}, {PID: 12, PPID: 11, Root: root, Worker: true}}, nil
		},
		stop: func(context.Context, string) error {
			t.Fatal("removal tried to signal a busy runner reached through an alias")
			return nil
		},
	}
	if err := r.run(t.Context(), filepath.Join(link, filepath.Base(home)), filepath.Base(root), "", false, io.Discard); err == nil || !strings.Contains(err.Error(), "runner is busy") {
		t.Fatalf("expected a refusal for a busy physical root, got %v", err)
	}
}
