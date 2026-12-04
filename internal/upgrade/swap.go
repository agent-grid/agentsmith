package upgrade

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"syscall"

	"github.com/agent-grid/agentsmith/internal/platform"
)

// Swap operations (design review F4).
const (
	opReplace  = "replace"  // live A → staged N; .prev becomes A
	opRollback = "rollback" // live A ⇄ .prev B
	opRestore  = "restore"  // live N → .prev A; .prev is consumed
)

// journal records one swap durably before its first link or rename. Recovery
// never trusts Phase: it hashes what is on disk and moves each entry towards
// the target layout (live = Target, .prev = WantPrev), so the only copy of a
// binary is never removed.
type journal struct {
	Op       string   `json:"op"`
	Phase    string   `json:"phase"`
	Live     string   `json:"live_sha256"`                // live binary before
	Prev     string   `json:"prev_sha256,omitempty"`      // .prev before
	Target   string   `json:"target_sha256"`              // live binary after
	WantPrev string   `json:"want_prev_sha256,omitempty"` // .prev after; empty: none
	Temps    []string `json:"temps"`                      // staged file and swap links, in this directory
}

func (d *protectedDir) readJournal() (*journal, error) {
	f, err := platform.RootOpenNoFollow(d.root, journalName, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("upgrade journal is not a regular file")
	}
	var j journal
	if err := json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&j); err != nil {
		return nil, errors.New("upgrade journal is unreadable")
	}
	for _, t := range j.Temps {
		if len(t) <= len(tempPrefix) || t[:len(tempPrefix)] != tempPrefix || containsSlash(t) {
			return nil, errors.New("upgrade journal names a file outside its own temp entries")
		}
	}
	return &j, nil
}

func containsSlash(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			return true
		}
	}
	return false
}

// writeJournal publishes the journal by temp file, fsync and rename, then
// fsyncs the directory.
func (d *protectedDir) writeJournal(j *journal) error {
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	name := randomName(journalTemp)
	f, err := platform.RootOpenNoFollow(d.root, name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		d.root.Remove(name)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		d.root.Remove(name)
		return err
	}
	f.Close()
	if err := d.rename(name, journalName); err != nil {
		d.root.Remove(name)
		return err
	}
	return d.syncDir()
}

func (d *protectedDir) removeJournal() error {
	if err := d.root.Remove(journalName); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return d.syncDir()
}

// settle moves the directory to the journal's target layout. It is the normal
// path of every swap and also the recovery after a crash at any step: the
// same function runs, starting from whatever the disk holds.
//
//   - live must end as Target; .prev as WantPrev (or absent when empty).
//   - Before live is overwritten while it holds the only copy of WantPrev, it
//     is first linked under a new temp name recorded in the journal.
//   - .prev is filled before live when .prev's own bytes are not needed.
//   - A temp entry is removed only when its digest is also at live or .prev.
func (d *protectedDir) settle(j *journal, live string) error {
	prev := live + ".prev"
	for range 12 {
		state := map[string]*entry{}
		for _, name := range append([]string{live, prev}, j.Temps...) {
			e, err := d.hashEntry(name)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			state[name] = e
		}
		has := func(name, sum string) bool { e := state[name]; return e != nil && sum != "" && e.sha256 == sum }
		tempWith := func(sum string) string {
			for _, t := range j.Temps {
				if has(t, sum) {
					return t
				}
			}
			return ""
		}
		liveOK := has(live, j.Target)
		prevOK := (j.WantPrev == "" && state[prev] == nil) || has(prev, j.WantPrev)
		switch {
		case liveOK && prevOK:
			// Clean up: a temp entry goes only when its bytes are kept elsewhere.
			for _, t := range j.Temps {
				e := state[t]
				if e == nil {
					continue
				}
				if !has(live, e.sha256) && !has(prev, e.sha256) {
					return fmt.Errorf("%s holds the only copy of a binary (sha256 %s); kept for the operator", t, e.sha256)
				}
				if err := d.root.Remove(t); err != nil {
					return err
				}
			}
			if err := d.syncDir(); err != nil {
				return err
			}
			return nil
		case !liveOK:
			src := tempWith(j.Target)
			if src == "" && has(prev, j.Target) {
				src = prev
			}
			if src == "" {
				return fmt.Errorf("no copy of the target binary (sha256 %s) is left in %s", j.Target, d.path)
			}
			// live holds the only copy of what .prev must become: keep a link.
			if j.WantPrev != "" && has(live, j.WantPrev) && !has(prev, j.WantPrev) && tempWith(j.WantPrev) == "" {
				tmp := randomName(tempPrefix)
				j.Temps, j.Phase = append(j.Temps, tmp), "linked"
				if err := d.writeJournal(j); err != nil {
					return err
				}
				if err := d.link(live, tmp); err != nil {
					return err
				}
				if err := d.step("linked"); err != nil {
					return err
				}
				continue
			}
			// .prev first, when its current bytes are not the source.
			if t := tempWith(j.WantPrev); j.WantPrev != "" && t != "" && !has(prev, j.WantPrev) && src != prev {
				if err := d.rename(t, prev); err != nil {
					return err
				}
				if err := d.step("prev-published"); err != nil {
					return err
				}
				continue
			}
			if err := d.rename(src, live); err != nil {
				return err
			}
			if err := d.step("live-published"); err != nil {
				return err
			}
		default:
			t := tempWith(j.WantPrev)
			if t == "" {
				return fmt.Errorf("no copy of the previous binary (sha256 %s) is left in %s", j.WantPrev, d.path)
			}
			if err := d.rename(t, prev); err != nil {
				return err
			}
			if err := d.step("prev-published"); err != nil {
				return err
			}
		}
	}
	return errors.New("swap did not settle")
}

// recoverSwap runs first under the directory lock. An interrupted swap is
// finished; without a journal, staged leftovers of a crashed run are removed
// (they never hold the only copy of anything: a journal exists before the
// first link or rename).
func (d *protectedDir) recoverSwap(live string) (string, error) {
	j, err := d.readJournal()
	if err != nil {
		return "", err
	}
	if j == nil {
		names, err := d.leftovers(tempPrefix)
		if err != nil {
			return "", err
		}
		js, _ := d.leftovers(journalTemp)
		for _, n := range append(names, js...) {
			if err := d.root.Remove(n); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return "", err
			}
		}
		return "", nil
	}
	if err := d.settle(j, live); err != nil {
		return "", fmt.Errorf("an interrupted %s could not be finished: %w", j.Op, err)
	}
	if err := d.removeJournal(); err != nil {
		return "", err
	}
	others, _ := d.leftovers(tempPrefix)
	others = slices.DeleteFunc(others, func(n string) bool { return slices.Contains(j.Temps, n) })
	for _, n := range others {
		// Not named by the journal: written before the journal (staging).
		_ = d.root.Remove(n)
	}
	return j.Op, nil
}

// swap journals and performs one operation, then removes the journal.
func (d *protectedDir) swap(j *journal, live string) error {
	j.Phase = "begin"
	if err := d.writeJournal(j); err != nil {
		return err
	}
	if err := d.step("journaled"); err != nil {
		return err
	}
	if err := d.settle(j, live); err != nil {
		return err
	}
	return d.removeJournal()
}
