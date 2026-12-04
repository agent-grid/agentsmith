package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/store"
)

// Migrating a new database costs about 0.4 s under -race, and this package
// opens one for almost every test (#218). Instead, the first test that needs
// a store migrates one template database, and every test copies that file
// into its own directory and opens the copy with the real store.Open, which
// finds every migration applied. Each test still has a private, writable
// database; nothing is shared but the read-only template file.
//
// The migrate-from-empty path stays covered here: TestRunnerJoinPolicyUpgrade
// and TestDevEndpointsAbsentWithoutDev open a new store directly, as do the
// CLI tests that run `server` on an empty data dir, and the store package's
// own migration tests.
//
// The tests that read the seeded demo copy a second template the same way
// (demoTestServer).
//
// Templates live in the private HOME that TestMain removes at the end. Only
// the helpers below write them, once each; the files are then made read-only.
type storeTemplate struct {
	once sync.Once
	path string
	err  error
}

var migratedTemplate storeTemplate

// build runs fill on a database in a new template directory, then leaves a
// single, fully checkpointed, read-only file.
func (tpl *storeTemplate) build(name string, fill func(path string) (*store.Store, error)) (string, error) {
	tpl.once.Do(func() {
		dir, err := os.MkdirTemp(os.Getenv("HOME"), name+"-*")
		if err != nil {
			tpl.err = err
			return
		}
		path := filepath.Join(dir, "agentsmith.db")
		st, err := fill(path)
		if err != nil {
			tpl.err = err
			return
		}
		// Everything into the main file, so copying that file alone copies
		// the whole database.
		if _, err := st.DB.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			_ = st.Close()
			tpl.err = err
			return
		}
		if err := st.Close(); err != nil {
			tpl.err = err
			return
		}
		if fi, err := os.Stat(path + "-wal"); err == nil && fi.Size() > 0 {
			tpl.err = fmt.Errorf("template %s: %d bytes left in the WAL", name, fi.Size())
			return
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			tpl.err = err
			return
		}
		if err := os.Chmod(path, 0o400); err != nil {
			tpl.err = err
			return
		}
		tpl.path = path
	})
	return tpl.path, tpl.err
}

func migratedTemplatePath() (string, error) {
	return migratedTemplate.build("store-template", func(path string) (*store.Store, error) { return store.Open(path) })
}

var demoTemplate storeTemplate

// demoTemplatePath is the migrated template with the demo seeded, as
// jobTestServer(t, true) then seedDemo would leave it: the same Config and
// the same fixed clock (jobTestNow).
func demoTemplatePath() (string, error) {
	return demoTemplate.build("demo-template", func(path string) (*store.Store, error) {
		st, err := openMigratedStore(path)
		if err != nil {
			return nil, err
		}
		s, err := New(Config{Demo: true, Listen: "127.0.0.1:7878"}, st, nil)
		if err == nil {
			s.Now = func() time.Time { return jobTestNow }
			err = s.seedDemo(context.Background())
		}
		if err != nil {
			_ = st.Close()
			return nil, err
		}
		return st, nil
	})
}

var sparseDemoTemplate storeTemplate

// sparseDemoTestServer keeps the demo's entire job history and fleet state.
// Tests of totals, filtering and window bounds only need one sample per
// five-minute chart bucket and each machine's latest sample. Full demo
// smoke tests and density-sensitive benchmarks use the original data.
func sparseDemoTestServer(t *testing.T) *Server {
	t.Helper()
	return jobTestServerOn(t, true, func(path string) (*store.Store, error) {
		tpl, err := sparseDemoTemplate.build("sparse-demo-template", func(path string) (*store.Store, error) {
			full, err := demoTemplatePath()
			if err != nil {
				return nil, err
			}
			st, err := openTemplateStore(full, path)
			if err != nil {
				return nil, err
			}
			if err := thinDemoSamples(st); err != nil {
				_ = st.Close()
				return nil, err
			}
			return st, nil
		})
		if err != nil {
			return nil, err
		}
		return openTemplateStore(tpl, path)
	})
}

// demoTestServer gives the test a private copy of the full demo.
func demoTestServer(t *testing.T) *Server {
	t.Helper()
	return jobTestServerOn(t, true, func(path string) (*store.Store, error) {
		tpl, err := demoTemplatePath()
		if err != nil {
			return nil, err
		}
		return openTemplateStore(tpl, path)
	})
}

// thinDemoSamples keeps every five-minute bucket and the latest sample per
// machine. It leaves a demo outage empty and retains current runner counts.
func thinDemoSamples(st *store.Store) error {
	_, err := st.DB.Exec(`DELETE FROM samples WHERE t % 300 != 0
		AND t < (SELECT MAX(s2.t) FROM samples s2 WHERE s2.machine_id = samples.machine_id)`)
	return err
}

// openTemplateStore copies the template at tpl to path (which must not exist
// yet) as a private, writable 0600 file and opens it with store.Open.
func openTemplateStore(tpl, path string) (*store.Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	in, err := os.Open(tpl)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return nil, err
	}
	if err := out.Close(); err != nil {
		return nil, err
	}
	return store.Open(path)
}

// openMigratedStore is store.Open(path) on a new database, from the
// migrated template.
func openMigratedStore(path string) (*store.Store, error) {
	tpl, err := migratedTemplatePath()
	if err != nil {
		return nil, err
	}
	return openTemplateStore(tpl, path)
}

func TestStoreTemplateCopiesArePrivate(t *testing.T) {
	ctx := t.Context()
	a, err := openMigratedStore(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := openMigratedStore(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := a.PutState(ctx, "template-probe", "a"); err != nil {
		t.Fatal(err)
	}
	var v string
	if found, err := b.GetState(ctx, "template-probe", &v); err != nil || found {
		t.Fatalf("a write to one copy shows in another: %q, %v", v, err)
	}
	tpl, _ := migratedTemplatePath()
	if fi, err := os.Stat(tpl); err != nil || fi.Mode().Perm() != 0o400 {
		t.Fatalf("template %v, %v: want a read-only file", fi, err)
	}
}
