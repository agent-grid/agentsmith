package upgrade

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
)

// The swap on Windows (SPEC.md §9.1 step 7, §3.6 "The swap"). It keeps the
// journal of the other platforms (same file, same fields) and the same rule:
// recovery never trusts the phase, it hashes what is on disk and moves each
// entry towards the target layout (live = Target, prev = WantPrev), and the
// only copy of a binary is never removed.
//
// Windows lets a running image be renamed but not replaced or deleted, and
// has no link-then-rename that keeps the live name filled. So every step is
// a rename onto a free name:
//
//   - replace:  live A → prev, then staged N → live. An old prev B is first
//     renamed to a held temp name and removed at the end (left for the next
//     run when a process still runs it).
//   - rollback and restore: prev → held, live → prev, held → live.
//
// Between the two renames the live name is briefly empty; a crash there is
// what the journal is for. The next run, from agentsmith.prev.exe if need be,
// finishes the swap before anything else.

// winJournalTemps checks that the journal names only its own temp entries.
func winJournalTemps(j *journal) error {
	for _, t := range j.Temps {
		if len(t) <= len(tempPrefix) || !strings.HasPrefix(t, tempPrefix) || strings.ContainsAny(t, `/\:`) {
			return errors.New("upgrade journal names a file outside its own temp entries")
		}
	}
	return nil
}

func winReadJournal(d winDir) (*journal, error) {
	data, err := d.Read(journalName, 64<<10)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("upgrade journal is unreadable")
	}
	var j journal
	if err := json.Unmarshal(data, &j); err != nil {
		return nil, errors.New("upgrade journal is unreadable")
	}
	if err := winJournalTemps(&j); err != nil {
		return nil, err
	}
	return &j, nil
}

// winWriteJournal publishes the journal by a new file (flushed on close) and
// a rename over the old journal.
func winWriteJournal(d winDir, j *journal) error {
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	name := randomName(journalTemp)
	f, err := d.Create(name)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		d.Remove(name)
		return err
	}
	if err := f.Close(); err != nil {
		d.Remove(name)
		return err
	}
	if err := d.Publish(name, journalName); err != nil {
		d.Remove(name)
		return err
	}
	return nil
}

// winSettle moves the directory to the journal's target layout. It is the
// normal path of every swap and the recovery after a crash at any step.
func winSettle(d winDir, j *journal, hook func(string) error) error {
	step := func(name string) error {
		if hook != nil {
			return hook(name)
		}
		return nil
	}
	for range 16 {
		state := map[string]string{}
		for _, name := range append([]string{winLive, winPrev}, j.Temps...) {
			sum, err := d.Hash(name)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			state[name] = sum
		}
		_, liveThere := state[winLive]
		_, prevThere := state[winPrev]
		has := func(name, sum string) bool { s, ok := state[name]; return ok && sum != "" && s == sum }
		tempWith := func(sum string) string {
			for _, t := range j.Temps {
				if has(t, sum) {
					return t
				}
			}
			return ""
		}
		// hold renames name to a new temp entry, recorded in the journal
		// first, so it is never lost and never replaced.
		hold := func(name string) error {
			tmp := randomName(tempPrefix) + winExeExt
			j.Temps, j.Phase = append(j.Temps, tmp), "held"
			if err := winWriteJournal(d, j); err != nil {
				return err
			}
			if err := d.Rename(name, tmp); err != nil {
				return err
			}
			return step("held")
		}
		liveOK := has(winLive, j.Target)
		prevOK := (j.WantPrev == "" && !prevThere) || has(winPrev, j.WantPrev)
		switch {
		case liveOK && prevOK:
			return winCleanup(d, j, state)
		case !liveThere:
			src := tempWith(j.Target)
			if src == "" && has(winPrev, j.Target) {
				src = winPrev
			}
			if src == "" {
				return fmt.Errorf("no copy of the target binary (sha256 %s) is left in %s", j.Target, d.Path())
			}
			if err := d.Rename(src, winLive); err != nil {
				return err
			}
			if err := step("live-published"); err != nil {
				return err
			}
		case !liveOK:
			// live holds what prev must become (the old live, or the failed
			// build on a restore): it moves to prev, after prev is held.
			if j.WantPrev == "" || !has(winLive, j.WantPrev) {
				return fmt.Errorf("%s holds an unexpected binary (sha256 %s); left in place for the operator", winLive, state[winLive])
			}
			if prevThere {
				if err := hold(winPrev); err != nil {
					return err
				}
				continue
			}
			if err := d.Rename(winLive, winPrev); err != nil {
				return err
			}
			if err := step("prev-published"); err != nil {
				return err
			}
		default: // live is right, prev is not
			if prevThere {
				if err := hold(winPrev); err != nil {
					return err
				}
				continue
			}
			t := tempWith(j.WantPrev)
			if t == "" {
				return fmt.Errorf("no copy of the previous binary (sha256 %s) is left in %s", j.WantPrev, d.Path())
			}
			if err := d.Rename(t, winPrev); err != nil {
				return err
			}
			if err := step("prev-published"); err != nil {
				return err
			}
		}
	}
	return errors.New("swap did not settle")
}

// winCleanup removes the journal's temp entries whose bytes are kept at live
// or prev, or that a replace drops (the old prev). Any other temp entry holds
// the only copy of a binary and is kept. A temp entry that cannot be removed
// because a process still runs it is left for the next run.
func winCleanup(d winDir, j *journal, state map[string]string) error {
	for _, t := range j.Temps {
		sum, ok := state[t]
		if !ok {
			continue
		}
		kept := sum == state[winLive] || sum == state[winPrev]
		dropped := j.Op == opReplace && sum == j.Prev
		if !kept && !dropped {
			return fmt.Errorf("%s holds the only copy of a binary (sha256 %s); kept for the operator", t, sum)
		}
		_ = d.Remove(t)
	}
	return nil
}

// winRecover runs first under the lock. An interrupted swap is finished;
// without a journal, leftovers of a crashed run are removed where they can be
// (they never hold the only copy of anything: the journal exists before the
// first rename).
func winRecover(d winDir, hook func(string) error) (*journal, error) {
	j, err := winReadJournal(d)
	if err != nil {
		return nil, err
	}
	if j == nil {
		names, err := d.List(tempPrefix)
		if err != nil {
			return nil, err
		}
		js, _ := d.List(journalTemp)
		for _, n := range append(names, js...) {
			_ = d.Remove(n)
		}
		return nil, nil
	}
	if err := winSettle(d, j, hook); err != nil {
		return nil, fmt.Errorf("an interrupted %s could not be finished: %w", j.Op, err)
	}
	// The journal stays until SCM confirms the agent (winDone): a run that
	// stops again before that must still see this operation.
	others, _ := d.List(tempPrefix)
	others = slices.DeleteFunc(others, func(n string) bool { return slices.Contains(j.Temps, n) })
	for _, n := range others {
		_ = d.Remove(n) // written before the journal (staging)
	}
	return j, nil
}

// winSwap journals and performs one operation. The journal is kept: the
// operation is finished only when SCM has confirmed the agent it leaves on
// disk (winDone). Until then a retry recovers it instead of deciding afresh,
// so an interrupted rollback or restore is never swapped back.
func winSwap(d winDir, j *journal, hook func(string) error) error {
	if err := winJournalTemps(j); err != nil {
		return err
	}
	j.Phase = "begin"
	if err := winWriteJournal(d, j); err != nil {
		return err
	}
	if hook != nil {
		if err := hook("journaled"); err != nil {
			return err
		}
	}
	if err := winSettle(d, j, hook); err != nil {
		return err
	}
	if hook != nil {
		return hook("swapped")
	}
	return nil
}

// winDone ends the recorded operation once the binary it left at live is
// confirmed (by SCM, or on disk when no service is installed).
func winDone(d winDir) error {
	if err := d.Remove(journalName); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
