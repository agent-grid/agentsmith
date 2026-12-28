//go:build unix

package pause

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// onFiles is the machine in memory with a state folder of real files.
type onFiles struct {
	*fake
	files store
}

func (o onFiles) Lock() (func(), error) {
	unlock, err := o.files.Lock()
	o.locked = err == nil
	return func() { o.locked = false; unlock() }, err
}

func (o onFiles) Load() ([]byte, error)   { return o.files.Load() }
func (o onFiles) Save(data []byte) error  { return o.files.Save(data) }
func (o onFiles) Held() (bool, error)     { return o.files.Held() }
func (o onFiles) Audit(line []byte) error { return o.files.Audit(line) }
func (o onFiles) Hold(id string) error    { return errors.Join(o.files.Hold(id), o.fake.Hold(id)) }
func (o onFiles) Unhold() error           { return errors.Join(o.files.Unhold(), o.fake.Unhold()) }

// The state folder is damaged in every way there is, with and without the hold
// of a seal, and the timer runs. For the seal that is as after a crash right
// after its hold was written: the timer is still on.
func TestDamageOnDisk(t *testing.T) {
	damage := map[string]func(t *testing.T, dir string) error{
		"none":         func(*testing.T, string) error { return nil },
		"empty":        func(_ *testing.T, dir string) error { return os.Truncate(filepath.Join(dir, "state.json"), 0) },
		"half written": func(_ *testing.T, dir string) error { return os.Truncate(filepath.Join(dir, "state.json"), 300) },
	}
	for name, do := range spoil {
		damage[name] = do
	}
	for name, do := range damage {
		for _, seal := range []bool{false, true} {
			f, s := newFake(t), testStore(t)
			f.want(f.ask(doPause), statePaused, "")
			files := map[string]string{"state.json": string(f.state)}
			if seal {
				left := f.timers[f.id]
				f.want(f.ask(doSeal), stateSealed, "")
				f.timers[f.id] = left
				files[holdName] = f.id
			}
			for file, text := range files {
				if err := os.WriteFile(filepath.Join(s.dir, file), []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			f.sys = onFiles{f, s}
			if err := do(t, s.dir); err != nil {
				t.Fatal(err)
			}
			// Behind a missing folder or a link, nothing says sealed any more.
			noFolder := name == "no folder" || name == "a folder behind a link"
			if strings.Contains(name, "folder") {
				f.folder = errors.New(name) // so that the timer may go on without the lock
			}
			f.pass(pauseFor + retryEvery) // two tries
			if seal && !noFolder {
				f.frozen(name)
			} else if len(f.ice) > 0 {
				t.Errorf("%s, sealed %v: still frozen: %v", name, seal, f.ice)
			}
			a := f.status()
			switch {
			case name == "none" && seal:
				f.want(a, stateSealed, "")
			case name == "none":
				f.want(a, stateIdle, "")
			case f.folder != nil || !seal:
				f.want(a, "", codeState)
			default:
				f.want(a, stateSealed, codeThaw)
			}
		}
	}
}
