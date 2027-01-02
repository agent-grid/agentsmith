package serverupdate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/platform"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/upgrade"
)

// The states of a round. Each is written before what it names is done.
const (
	stStopping  = "stopping"   // stop the server, copy the database, check the copy
	stCopied    = "copied"     // the copy is good; the last look at the hold
	stSwapping  = "swapping"   // program, then dist/
	stWatching  = "watching"   // start the new one and check it
	stAccepted  = "accepted"   // it stays; tidy up
	stGoingBack = "going-back" // copy ready; stop; the newer database aside; program, dist/ and database back
	stOldPlaced = "old-placed" // everything old is in place; start it and check it
	stStuck     = "stuck"      // neither comes up, or somebody changed the program
)

const journalFormat = 1

// journal is the open round. The next version of this program may have to
// finish it, so a change of its meaning needs a new format.
type journal struct {
	Format   int              `json:"format"`
	Round    string           `json:"round"`
	State    string           `json:"state"`
	StuckIn  string           `json:"stuck_in,omitempty"` // the state before "stuck"
	From     string           `json:"from"`
	To       string           `json:"to"`
	Old      string           `json:"old_sha256"`
	New      string           `json:"new_sha256"`
	HadDist  bool             `json:"had_dist"`
	Schema   int              `json:"schema"`
	Machines int64            `json:"machines"`
	Jobs     int64            `json:"jobs"`
	Online   map[string]int64 `json:"online"` // agents before the stop, and when each was heard from last in the copy
	Own      string           `json:"own_machine,omitempty"`
	File     FileID           `json:"file"` // the restored database
	Tries    int              `json:"tries"`
	// Copied counts the time since the copy was made, and CopiedAt is when, by
	// the clock, for people. Gap: the computer started again in between, so some
	// time before that is not counted.
	Copied   counted `json:"copied"`
	CopiedAt string  `json:"copied_at,omitempty"`
	Gap      bool    `json:"gap,omitempty"`
	// Moved says which writes are only in aside/, when something was saved there.
	Moved  string   `json:"moved,omitempty"`
	Reason string   `json:"reason,omitempty"`
	Notes  []string `json:"notes,omitempty"`
}

func readJournal(dir *upgrade.Folder) (*journal, error) {
	var j journal
	if err := readJSON(dir.Open, journalFile, &j); err != nil {
		return nil, err
	}
	if j.Format == 0 && j.Round == "" {
		return nil, nil
	}
	if j.Format != journalFormat || !roundText.MatchString(j.Round) {
		return nil, errors.New("the open round is of another version of the updater")
	}
	return &j, nil
}

func (r *round) enter(state string) error {
	r.j.State = state
	return r.step("journal "+state, func() error { return writeJSON(r.dir, journalFile, 0600, r.j) })
}

// must is a context that a polite stop does not end: between stop and start
// the steps are finished first.
func (r *round) must(d time.Duration) (context.Context, context.CancelFunc) {
	return r.Clock.WithTimeout(context.WithoutCancel(r.ctx), d)
}

func (r *round) do(q Request) (Reply, error) {
	ctx, cancel := r.must(firstGood)
	defer cancel()
	q.Round = r.j.Round
	return r.Data.Do(ctx, q)
}

func (r *round) start() error {
	return r.step("start", func() error {
		ctx, cancel := r.must(2 * time.Minute)
		defer cancel()
		return r.Service.Start(ctx)
	})
}

// install stops the server and puts the new version in. Everything that can be
// done while the old one runs is done first.
func (r *round) install(s seen, installed, oldSum string, files map[string]string) Result {
	r.j = &journal{Format: journalFormat, Round: newRound(), From: installed, To: s.Version, Old: oldSum,
		New: files[upgrade.ReleaseFile(r.GOOS, r.GOARCH)], Online: map[string]int64{}}
	nothing := func(err error) Result {
		return r.notNow(s.Version, installed, err)
	}
	if r.j.New == r.j.Old {
		return nothing(errors.New("it is the installed program under another version"))
	}
	if err := r.step("save old program", func() error { return r.save(r.prog, r.live, oldProgram, 0755, oldSum) }); err != nil {
		return nothing(fmt.Errorf("the old program could not be saved: %w", err))
	}
	staged, err := r.stage(r.newProgram(), r.j.New)
	if err != nil {
		return nothing(err)
	}
	gone := false // the server was stopped, so somebody else cleans up
	defer func() {
		if !gone {
			_ = r.prog.Remove(staged)
		}
	}()
	dist, err := r.stageDist(files)
	if err != nil {
		return nothing(fmt.Errorf("dist could not be prepared: %w", err))
	}
	r.j.HadDist = dist.HadDist
	// The last looks, after the downloads.
	if err := r.well(oldSum, installed); errors.Is(err, errStopped) {
		return nothing(err)
	} else if err != nil {
		return r.wait(s.Version, "the server is not well as it is, so it is not stopped: "+err.Error())
	}
	if why, err := r.blocked(); err != nil {
		return r.wait(s.Version, err.Error())
	} else if why != "" {
		return r.wait(s.Version, why)
	}
	before, err := r.Data.Do(r.ctx, Request{Op: OpInspect, Now: r.Clock.Now().Unix()})
	if err != nil {
		return nothing(fmt.Errorf("the database can't be read: %w", err))
	}
	r.j.Schema = before.Facts.Schema
	if r.j.Own, err = r.OwnMachine(r.ctx); err != nil {
		return nothing(fmt.Errorf("this computer's own agent is not known: %w", err))
	}
	if r.ctx.Err() != nil {
		return nothing(errStopped)
	}
	r.st.Blocked = nil
	if err := r.saveState(); err != nil {
		return nothing(err)
	}
	if err := r.enter(stStopping); err != nil {
		return nothing(err)
	}
	gone = true
	if err := r.stopAndCopy(before.Facts); err != nil {
		return r.giveUp(err.Error())
	}
	if err := r.enter(stSwapping); err != nil {
		return r.giveUp(err.Error())
	}
	if err := r.step("program in", func() error { return r.prog.Replace(staged, r.live) }); err != nil {
		if sum, _ := r.prog.Hash(r.live); sum == r.j.Old {
			return r.giveUp("the program could not be replaced: " + err.Error())
		}
		return r.goBack("the program could not be replaced: " + err.Error())
	}
	return r.finishSwap()
}

func (r *round) newProgram() string {
	return filepath.Join(releaseFolder(r.j.To), upgrade.ReleaseFile(r.GOOS, r.GOARCH))
}

// stage puts a program from the updater's folder beside the installed one.
func (r *round) stage(name, digest string) (staged string, err error) {
	like, err := r.prog.Open(r.live)
	if err != nil {
		return "", err
	}
	defer like.Close()
	info, err := like.Stat()
	if err != nil {
		return "", err
	}
	src, err := r.dir.Open(name)
	if err != nil {
		return "", err
	}
	defer src.Close()
	err = r.step("stage program", func() error {
		staged, err = r.prog.Stage(src, digest, info)
		return err
	})
	return staged, err
}

func (r *round) stageDist(files map[string]string) (out Reply, err error) {
	err = r.step("stage dist", func() error {
		out, err = r.Data.Do(r.ctx, Request{Op: OpStageDist, Round: r.j.Round, From: filepath.Join(r.dir.Path(), releaseFolder(r.j.To)), Files: files})
		return err
	})
	return out, err
}

// stopAndCopy has 8 minutes: the agents keep their samples for about 10.
func (r *round) stopAndCopy(before store.UpdateFacts) error {
	began := r.Clock.Elapsed()
	ctx, cancel := r.must(maxDown)
	defer cancel()
	inTime := func(err error) error {
		if r.Clock.Elapsed()-began > maxDown || ctx.Err() != nil {
			return errors.New("the server was down for 8 minutes, and its copy was not ready")
		}
		return err
	}
	if err := r.step("stop", func() error { return r.Service.Stop(ctx) }); inTime(err) != nil {
		return fmt.Errorf("the server could not be stopped: %w", inTime(err))
	}
	now := r.Clock.Now().Unix()
	live, err := r.Data.Do(ctx, Request{Op: OpInspect, Now: now})
	if inTime(err) != nil {
		return fmt.Errorf("the database can't be read: %w", inTime(err))
	}
	if boot, up, err := r.Clock.Boot(); err == nil {
		r.j.Copied.add(boot, up)
	}
	r.j.CopiedAt = r.Clock.Now().UTC().Format(time.RFC3339)
	err = r.step("copy", func() error {
		_, err := r.Data.Do(ctx, Request{Op: OpCopy, Round: r.j.Round})
		return err
	})
	if inTime(err) != nil {
		return fmt.Errorf("the database could not be copied: %w", inTime(err))
	}
	copied, err := r.Data.Do(ctx, Request{Op: OpInspect, Round: r.j.Round, Copy: true, Sound: true, Now: now})
	if inTime(err) != nil {
		return fmt.Errorf("the copy can't be read: %w", inTime(err))
	}
	c, l := copied.Facts, live.Facts
	if c.Sound != "ok" {
		return errors.New("the copy of the database is not sound")
	}
	if c.Schema != l.Schema || c.Schema != before.Schema || c.Machines != l.Machines || c.Jobs != l.Jobs {
		return errors.New("the copy of the database is not complete")
	}
	r.j.Schema, r.j.Machines, r.j.Jobs = c.Schema, c.Machines, c.Jobs
	for _, a := range before.Agents {
		if !a.Online || a.Refused {
			continue
		}
		for _, b := range c.Agents {
			if b.ID == a.ID {
				r.j.Online[a.ID] = b.SeenAt
			}
		}
	}
	if err := r.enter(stCopied); err != nil {
		return err
	}
	hold, err := r.Data.Do(ctx, Request{Op: OpHold})
	if inTime(err) != nil {
		return inTime(err)
	}
	if hold.Hold {
		return errors.New("the file " + HoldFile + " holds updates back")
	}
	return nil
}

// finishSwap goes on when the new program is in place.
func (r *round) finishSwap() Result {
	if err := r.step("dist in", func() error { _, err := r.do(Request{Op: OpDistIn}); return err }); err != nil {
		return r.goBack("dist could not be replaced: " + err.Error())
	}
	if err := r.persistIn(stWatching); err != nil { // the server is down
		// Without the note the next round comes here again. The server must
		// not stay down until then.
		return r.halt(err)
	}
	return r.watchNew()
}

func (r *round) watchNew() Result {
	if err := r.start(); err != nil { // the check tries again
		r.note("the start of the new version: %v", err)
	}
	err := r.watch(want{program: r.j.New, version: r.j.To, schema: r.j.Schema, machines: r.j.Machines, jobs: r.j.Jobs,
		sound: true, online: r.j.Online, own: r.j.Own, start: true})
	if errors.Is(err, errStopped) {
		return Result{Outcome: Waiting, From: r.j.From, To: r.j.To, Reason: err.Error()}
	}
	if err != nil {
		return r.goBack(err.Error())
	}
	if err := r.enter(stAccepted); err != nil {
		return r.fail(err)
	}
	return r.accept()
}

// accept can be repeated as a whole.
func (r *round) accept() Result {
	j := r.j
	r.st.Own = j.New
	r.st.Blocked, r.st.BackOff = nil, nil
	kept := r.st.Seen[:0]
	for _, s := range r.st.Seen {
		if newer(s.Version, j.To) {
			kept = append(kept, s)
		}
	}
	r.st.Seen = kept
	res := Result{Outcome: Updated, From: j.From, To: j.To, Notes: j.Notes}
	if err := r.step("save state", r.saveState); err != nil {
		return r.fail(err)
	}
	if err := r.finish(Request{Op: OpTidy}); err != nil {
		return r.fail(err)
	}
	if err := r.renewOwn(); err != nil {
		r.note("the updater's own copy could not be renewed yet: %v", err)
	}
	return res
}

// finish tidies up and removes the journal, which ends the round.
func (r *round) finish(tidy Request) error {
	if err := r.step("tidy data folder", func() error {
		out, err := r.do(tidy)
		if out.KeptDist {
			r.note("dist/ is not known to belong to the installed program, so the other one was kept in %s", workName)
		}
		return err
	}); err != nil {
		r.note("the data folder could not be tidied up: %v", err)
	}
	if err := r.step("tidy own folder", func() error {
		names, err := r.dir.List(releaseDir)
		for _, n := range append(names, oldProgram) {
			err = errors.Join(err, r.dir.Remove(n))
		}
		return err
	}); err != nil {
		r.note("the updater's folder could not be tidied up: %v", err)
	}
	if err := r.prog.FinishInterrupted(r.live); err != nil { // a staged program that was not used
		r.note("the program's folder could not be tidied up: %v", err)
	}
	if err := r.step("remove journal", func() error { return r.dir.Remove(journalFile) }); err != nil {
		return err
	}
	r.j = nil
	return nil
}

// giveUp ends a round in which nothing was replaced. The database was not
// touched, and the old server may have written to it since: the copy is of no
// use any more.
func (r *round) giveUp(reason string) Result {
	j := r.j
	if j.Reason == "" {
		j.Reason = reason
	}
	// Before the start, so that a round that is killed from here on counts too.
	r.st.BackOff = &counted{}
	r.st.BackOff.add(r.boot, r.up)
	if err := r.step("save state", r.saveState); err != nil {
		r.note("%v", err)
	}
	if err := r.start(); err != nil {
		r.note("the start of the server: %v", err)
	}
	err := r.watch(want{program: j.Old, version: j.From, schema: j.Schema, sameSchema: true, machines: j.Machines, jobs: j.Jobs, start: true})
	if errors.Is(err, errStopped) {
		return Result{Outcome: Failed, From: j.From, To: j.To, Reason: err.Error()}
	}
	if err != nil {
		return r.stuck(fmt.Sprintf("nothing was installed (%s), but the old server does not come up: %v", j.Reason, err))
	}
	if err := r.step("drop copy", func() error { _, err := r.do(Request{Op: OpDropCopy}); return err }); err != nil {
		r.note("the copy could not be removed: %v", err)
	}
	res := Result{Outcome: Failed, From: j.From, To: j.To, Reason: j.Reason + "; nothing was installed", Notes: j.Notes}
	if err := r.finish(Request{Op: OpTidy}); err != nil {
		return r.fail(err)
	}
	return res
}

// persist repeats a step while the server may be down until it is done. All
// steps of going back together have a few minutes for that.
func (r *round) persist(do func() error) error {
	for {
		err := do()
		if err == nil {
			return nil
		}
		now := r.Clock.Elapsed()
		if r.until == 0 {
			r.until = now + tryFor
		}
		if now >= r.until {
			return err
		}
		_ = r.Clock.Sleep(context.WithoutCancel(r.ctx), tryAgain)
	}
}

func (r *round) persistIn(state string) error {
	return r.persist(func() error { return r.enter(state) })
}

// age is the counted time since the copy was made; ok is false when it can't be
// known.
func (r *round) age() (_ time.Duration, ok bool) {
	c := &r.j.Copied
	boot, up, err := r.Clock.Boot()
	if err != nil || boot == "" || c.Boot == "" {
		return 0, false
	}
	r.j.Gap = r.j.Gap || c.Boot != boot
	c.add(boot, up)
	return c.Sum, true
}

// late ends going back when it is too late for it: the copy is older than an
// hour, and a server may have worked with the newer database since. None could
// when the pair in place does not fit, and none does when it was started again
// and nothing stays running: then going back is right at any age.
func (r *round) late() (Result, bool) {
	age, ok := r.age()
	if ok && age <= backWithin {
		return Result{}, false
	}
	name, l := r.fits()
	switch {
	case l.unknown:
		return r.again(errors.New(l.says)), true
	case !l.fits || l.restored:
		return Result{}, false
	}
	if l = r.leaveAs(name, l, true); l.down {
		return Result{}, false
	}
	old := "more than an hour ago"
	if !ok {
		old = "and how long ago that is can't be counted"
	}
	return r.stay(fmt.Sprintf("%s is not good (%s), but the copy of the old database was made at %s, %s, and a server may have written since. So nothing was put back, and a person must choose between what is in place and that copy (%s)",
		r.j.To, r.j.Reason, r.j.CopiedAt, old, filepath.Join(workName, copyName(r.j.Round))), l), true
}

// moved says how old the database is that was put back, and where the newer one
// is.
func (r *round) moved() string {
	age, ok := r.age()
	n := int((age + time.Minute - 1) / time.Minute)
	long := fmt.Sprintf("%d minutes", n)
	if n == 1 {
		long = "1 minute"
	}
	switch {
	case !ok:
		long = "a time that can't be counted"
	case r.j.Gap:
		long = "at least " + long
	}
	return fmt.Sprintf("the database that was put back is a copy made %s before; what a server wrote since is only in %s, in what begins with %s", long, filepath.Join(workName, "aside"), r.j.Round)
}

// goBack puts program, dist/ and database back. Every step looks first whether
// it was done already. What needs room comes before the step that it is for can
// leave a pair that does not fit: first, while the new server may still run, the
// copy that goes back and the old program; then the stop and the newer database
// aside. After that there are only renames.
func (r *round) goBack(reason string) Result {
	j := r.j
	r.until = 0 // the few minutes begin now
	r.age()     // noted with the next state
	if j.State != stGoingBack {
		j.Reason, j.Tries = reason, 0
		if err := r.persistIn(stGoingBack); err != nil {
			return r.halt(err)
		}
	}
	if r.st.Bad == nil {
		r.st.Bad = map[string]string{}
	}
	if r.st.Bad[j.To] == "" {
		r.st.Bad[j.To] = j.Reason
		if err := r.persist(func() error { return r.step("save state", r.saveState) }); err != nil {
			delete(r.st.Bad, j.To) // the next round notes it
			return r.again(err)
		}
	}
	if res, yes := r.late(); yes {
		return res
	}
	if why := r.roomBack(); why != "" {
		return r.again(errors.New(why))
	}
	isOld := func() (bool, error) { sum, err := r.prog.Hash(r.live); return sum == j.Old, err }
	var old bool
	if err := r.persist(func() (err error) { old, err = isOld(); return err }); err != nil {
		return r.again(err)
	}
	staged := ""
	if !old {
		if err := r.persist(func() (err error) { staged, err = r.stage(oldProgram, j.Old); return err }); err != nil {
			return r.again(err)
		}
		defer func() {
			if staged != "" {
				_ = r.prog.Remove(staged)
			}
		}()
	}
	if j.File == (FileID{}) {
		var out Reply
		if err := r.persist(func() (err error) { out, err = r.do(Request{Op: OpReady}); return err }); err != nil {
			return r.again(err)
		}
		j.File = out.File
		if err := r.persistIn(stGoingBack); err != nil {
			j.File = FileID{} // not noted, so the next round makes another
			return r.again(err)
		}
	}
	if res, yes := r.late(); yes { // the copies may have taken long
		return res
	}
	if err := r.persist(func() error {
		return r.step("stop", func() error {
			ctx, cancel := r.must(2 * time.Minute)
			defer cancel()
			return r.Service.Stop(ctx)
		})
	}); err != nil {
		return r.again(fmt.Errorf("the new server could not be stopped: %w", err))
	}
	if !old { // the database is still the new version's
		if out, err := r.do(Request{Op: OpInspect, Power: true}); err == nil && out.Facts.Power != "" {
			if note := "since the update " + out.Facts.Power + ": what it did in that time is not in the database that was put back"; !slices.Contains(j.Notes, note) {
				j.Notes = append(j.Notes, note)
				if err := r.persistIn(stGoingBack); err != nil {
					return r.again(err)
				}
			}
		}
	}
	if err := r.persist(func() error {
		return r.step("database aside", func() error {
			out, err := r.do(Request{Op: OpAside, File: j.File})
			if out.Saved {
				j.Moved = r.moved()
			}
			return err
		})
	}); err != nil {
		return r.again(err)
	}
	if err := r.persistIn(stGoingBack); err != nil { // with Moved
		return r.again(err)
	}
	// The program before the database: an old program refuses a database that
	// is newer, but a new one would change the one that is put back.
	if !old {
		if err := r.persist(func() error {
			if done, err := isOld(); err != nil || done {
				return err // an error after the rename
			}
			err := r.step("program back", func() error { return r.prog.Replace(staged, r.live) })
			return err
		}); err != nil {
			return r.again(err)
		}
		staged = ""
	}
	if err := r.persist(func() error {
		return r.step("dist back", func() error { _, err := r.do(Request{Op: OpDistBack, HadDist: j.HadDist}); return err })
	}); err != nil {
		return r.again(err)
	}
	if err := r.persist(func() error {
		return r.step("database back", func() error { _, err := r.do(Request{Op: OpBack, File: j.File}); return err })
	}); err != nil {
		return r.again(err)
	}
	if out, err := r.do(Request{Op: OpInspect, Power: true}); err == nil && out.Facts.Power != "" {
		j.Notes = append(j.Notes, "after going back "+out.Facts.Power)
	}
	if err := r.persistIn(stOldPlaced); err != nil {
		return r.again(err)
	}
	return r.watchOld()
}

// roomBack says what going back lacks room for, or "". What can't be read is
// not called a lack of room.
func (r *round) roomBack() string {
	data, err := r.do(Request{Op: OpSpace})
	if err != nil {
		return ""
	}
	need, aside := map[string]uint64{}, uint64(0)
	if r.j.File == (FileID{}) {
		need[""] += uint64(data.Copy)
	}
	if live, err := r.do(Request{Op: OpInspect}); err != nil || r.j.File == (FileID{}) || live.File != r.j.File {
		aside = uint64(data.Size)
		need[""] += aside + uint64(data.WAL) // the -wal goes into the database file, which may grow by it
	}
	if sum, err := r.prog.Hash(r.live); err == nil && sum != r.j.Old {
		if f, err := r.dir.Open(oldProgram); err == nil {
			if info, err := f.Stat(); err == nil {
				need[r.prog.Path()] = uint64(info.Size())
			}
			f.Close()
		}
	}
	why, err := r.lacking(data, need)
	if why != "" && aside > 0 {
		// A round that was cut off may have saved it. To see that, all of it is
		// read, so only now.
		if out, err := r.do(Request{Op: OpSaved}); err == nil && out.Saved {
			need[""] -= aside
			why, _ = r.lacking(data, need)
		}
	}
	if err != nil {
		return ""
	}
	return why
}

// watchOld starts the old version. The agents don't count: a fault of the
// network would otherwise need a person.
func (r *round) watchOld() Result {
	j := r.j
	if err := r.start(); err != nil {
		r.note("the start of the server: %v", err)
	}
	if j.Moved != "" {
		r.note("%s", j.Moved)
	}
	err := r.watch(want{program: j.Old, version: j.From, schema: j.Schema, sameSchema: true, machines: j.Machines, jobs: j.Jobs, sound: true, start: true})
	if errors.Is(err, errStopped) {
		return Result{Outcome: WentBack, From: j.From, To: j.To, Reason: j.Reason + "; " + err.Error()}
	}
	if err != nil {
		return r.stuck(fmt.Sprintf("%s was taken back (%s), but the old version does not come up either: %v", j.To, j.Reason, err))
	}
	res := Result{Outcome: WentBack, From: j.From, To: j.To, Reason: j.Reason, Notes: j.Notes}
	if err := r.finish(Request{Op: OpTidy}); err != nil {
		return r.fail(err)
	}
	return res
}

// left is what a round that can't go on leaves behind.
type left struct {
	fits bool // the program in place can run with the database in place
	runs bool // a server runs
	down bool // none does, for certain
	says string
	// place is the digest of the program in place.
	place string
	// mixed: the old version has the database of the new one, which it can read.
	mixed bool
	// restored: the old version has its own database back.
	restored bool
	unknown  bool // it can't be told whether the two fit
}

// fits says whether the program in place can run with the database in place,
// and how to call it.
func (r *round) fits() (name string, l left) {
	j := r.j
	sum, err := r.prog.Hash(r.live)
	defer func() { l.place = sum }()
	state := j.State
	if state == stStuck {
		state = j.StuckIn
	}
	switch {
	case err != nil:
		return "", left{says: "the program in place can't be read", unknown: true}
	case sum == j.New: // it reads every database that this round had
		return j.To, left{fits: true}
	case sum != j.Old:
		return "", left{says: "the program in place is not one of this round, so it is not known whether it fits the database"}
	case state == stStopping || state == stCopied || state == stSwapping || state == stOldPlaced:
		return j.From, left{fits: true} // the database was not touched, or is back
	}
	var out Reply
	for n := range maxTries {
		if n > 0 {
			_ = r.Clock.Sleep(context.WithoutCancel(r.ctx), tryAgain)
		}
		if out, err = r.do(Request{Op: OpInspect}); err == nil {
			break
		}
	}
	switch {
	case err != nil:
		return j.From, left{says: fmt.Sprintf("%s is in place, and whether the database fits it can't be read: %v", j.From, err), unknown: true}
	case j.File != (FileID{}) && out.File == j.File:
		return j.From, left{fits: true, restored: true}
	case out.Facts.Schema == j.Schema:
		return j.From, left{fits: true, mixed: true}
	}
	return j.From, left{says: fmt.Sprintf("%s is in place, and it can't read the database of %s", j.From, j.To)}
}

// lasting looks whether a process of the server lasts, and which program it is.
// One that is restarted again and again does not. known is false when the
// service can't be asked. With start it is started while nothing runs.
func (r *round) lasting(start bool) (program string, runs, known bool, err error) {
	ask := func() (int, string, error) {
		ctx, cancel := r.must(time.Minute)
		defer cancel()
		return r.Service.Running(ctx)
	}
	began := r.Clock.Elapsed()
	quiet, since, last := began, began, 0 // quiet: since then each question was answered
	var failed error
	for {
		pid, sum, askErr := ask()
		now := r.Clock.Elapsed()
		switch {
		case askErr != nil:
			quiet, last, failed = now, 0, askErr
		case pid == 0:
			if last = 0; start {
				err = r.start()
			}
		case pid != last:
			last, since = pid, now
		case now-since >= staysUp:
			return sum, true, true, nil
		}
		// One that began within the time may still show that it lasts.
		if askErr == nil && now-quiet >= lookDown && (last == 0 || since-quiet >= lookDown) {
			return "", false, true, err
		}
		if now-began >= askFor {
			return "", false, false, failed // only a question that failed leads here
		}
		_ = r.Clock.Sleep(context.WithoutCancel(r.ctx), tryAgain)
	}
}

// leave sees to it that a server runs, when program and database in place fit
// each other, and says what runs or why nothing can.
func (r *round) leave() left {
	name, l := r.fits()
	return r.leaveAs(name, l, true)
}

// leaveAs is leave for what fits has said. Without start it only looks.
func (r *round) leaveAs(name string, l left, start bool) left {
	sum, runs, known, err := r.lasting(start && l.fits)
	l.runs, l.down = runs, known && !runs
	who := map[string]string{r.j.Old: r.j.From, r.j.New: r.j.To}[sum]
	if who == "" {
		who = "another program"
	}
	switch {
	case !known:
		l.says = fmt.Sprintf("whether a server runs can't be asked: %v", err)
	case runs && sum != l.place:
		if name == "" {
			name = "a program that is not of this round"
		}
		l.says = fmt.Sprintf("%s runs, while %s is in place", who, name)
	case runs && l.fits:
		l.says = name + " runs"
	case runs:
		l.says = who + " runs, but " + l.says
	case !l.fits:
		l.says = "no server runs: " + l.says
	case err != nil:
		l.says = fmt.Sprintf("no server runs: %s is in place and could not be started: %v", name, err)
	case start:
		l.says = "no server runs: " + name + " is in place, was started again and did not stay up"
	default:
		l.says = "no server runs: " + name + " is in place"
	}
	if l.mixed && (!runs || sum == l.place) {
		l.says += ", with the database of " + r.j.To
	}
	return l
}

// halt ends a round that could not write its journal. The next one goes on from
// what was written last.
func (r *round) halt(err error) Result {
	l := r.leave()
	res := Result{Outcome: Failed, From: r.j.From, To: r.j.To, Reason: fmt.Sprintf("%v; %s; the next round goes on", err, l.says)}
	if !l.runs {
		res.Outcome = NeedsPerson
	}
	return res
}

// again leaves a way back for the next round, but not for ever while a server
// runs. Too little room
// doesn't count: that is looked at before anything is stopped, so the next
// rounds can wait for it, and go on when there is room.
func (r *round) again(err error) Result {
	l, room := r.leave(), r.roomBack()
	reason := fmt.Sprintf("%s could not be taken back (%s): %v", r.j.To, r.j.Reason, err)
	// While nothing runs for certain, nobody writes, and the next rounds go on
	// for as long as it takes.
	if l.mixed && !l.down {
		// From now on the old server writes to this database. A later round
		// must not put an older one over it.
		return r.stay(reason, l)
	}
	if room == "" {
		if r.j.Tries++; r.j.Tries >= maxTries && !l.down {
			return r.stay(reason, l)
		}
	}
	if err := r.enter(stGoingBack); err != nil {
		r.note("%v", err)
	}
	res := Result{Outcome: Failed, From: r.j.From, To: r.j.To, Reason: "going back is not finished; the next round goes on: " + err.Error() + "; " + l.says, Notes: r.j.Notes}
	if !l.runs || room != "" {
		res.Outcome = NeedsPerson
	}
	return res
}

// stuck ends the tries: a person must look at it.
func (r *round) stuck(reason string) Result { return r.stay(reason, r.leave()) }

// stay notes only the cause. What runs is looked at again in each round.
func (r *round) stay(reason string, l left) Result {
	if r.j.State != stStuck {
		r.j.StuckIn = r.j.State
	}
	r.j.Reason = reason
	if err := r.persistIn(stStuck); err != nil {
		r.note("%v", err)
	}
	return Result{Outcome: NeedsPerson, From: r.j.From, To: r.j.To, Reason: reason + "; " + l.says, Notes: r.j.Notes}
}

// goOn finishes or undoes a round that was cut off. Since then the service
// manager may have started whatever was in place.
func (r *round) goOn() Result {
	j := r.j
	r.age() // noted with the next state
	if j.State == stStuck {
		name, l := r.fits()
		l = r.leaveAs(name, l, false) // somebody may have stopped it to repair it
		return Result{Outcome: NeedsPerson, From: j.From, To: j.To, Reason: j.Reason + "; " + l.says, Notes: j.Notes}
	}
	sum, err := r.prog.Hash(r.live)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return r.halt(err)
	}
	if sum != j.Old && sum != j.New {
		return r.stuck("somebody replaced the program while a round was open")
	}
	isNew := sum == j.New
	switch j.State {
	case stStopping, stCopied:
		if isNew {
			return r.stuck("somebody replaced the program while a round was open")
		}
		return r.giveUp("the round was cut off")
	case stSwapping:
		if !isNew {
			// Only the old server can have written since the copy.
			return r.giveUp("the round was cut off")
		}
		return r.finishSwap()
	case stWatching:
		if !isNew {
			// It may have run and written since: no older database goes over that.
			return r.stuck("somebody put the old program back while the new version was checked")
		}
		if j.Tries++; j.Tries >= maxTries {
			return r.goBack("the check of the new version was cut off three times")
		}
		if err := r.persistIn(stWatching); err != nil {
			return r.halt(err)
		}
		return r.watchNew()
	case stAccepted:
		return r.accept()
	case stGoingBack:
		return r.goBack(j.Reason)
	case stOldPlaced:
		if isNew {
			return r.stuck("somebody replaced the program while a round was open")
		}
		return r.watchOld()
	}
	return r.fail(errors.New("the open round is in a state that this updater does not know"))
}

// repaired ends a round that needed a person, when the server is well.
func (r *round) repaired() Result {
	if r.j == nil || r.j.State != stStuck {
		return Result{Outcome: Nothing, Reason: "no round needs a person"}
	}
	j := r.j
	sum, _, err := r.prog.Trusted(r.live, r.Owner)
	if err != nil {
		return r.fail(err)
	}
	v, err := r.programVersion()
	if err != nil {
		return r.fail(err)
	}
	if err := r.watch(want{program: sum, version: v, sound: true}); err != nil {
		return Result{Outcome: NeedsPerson, From: j.From, To: j.To, Reason: "the server is not well yet: " + err.Error()}
	}
	if err := r.finish(Request{Op: OpTidy, Program: upgrade.ReleaseFile(r.GOOS, r.GOARCH), Digest: sum}); err != nil {
		return r.fail(err)
	}
	return Result{Outcome: Nothing, From: v, Reason: "the server is well; updates go on"}
}

func device(info fs.FileInfo) (uint64, error) {
	dev, _, ok := platform.FileID(info)
	if !ok {
		return 0, errors.New("the disk is not known")
	}
	return dev, nil
}
