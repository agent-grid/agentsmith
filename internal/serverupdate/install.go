package serverupdate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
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
	stGoingBack = "going-back" // stop; program, dist/ and database back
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
	Reason   string           `json:"reason,omitempty"`
	Notes    []string         `json:"notes,omitempty"`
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
		return Result{Outcome: Failed, From: installed, Reason: s.Version + ": " + err.Error()}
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
	// The last look, after the downloads.
	if why, err := r.blocked(); err != nil {
		return r.wait(s.Version, err.Error())
	} else if why != "" {
		return r.wait(s.Version, why)
	}
	before, err := r.Data.Do(r.ctx, Request{Op: OpInspect, Now: r.Clock.Now().Unix()})
	if err != nil {
		return nothing(fmt.Errorf("the database can't be read: %w", err))
	}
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
	if err := r.enter(stWatching); err != nil {
		// Without the note the next round comes here again. The server must
		// not stay down until then.
		_ = r.start()
		return r.fail(err)
	}
	return r.watchNew()
}

func (r *round) watchNew() Result {
	if err := r.start(); err != nil {
		return r.goBack("the new version could not be started: " + err.Error())
	}
	err := r.watch(want{program: r.j.New, version: r.j.To, schema: r.j.Schema, machines: r.j.Machines, jobs: r.j.Jobs,
		sound: true, online: r.j.Online, own: r.j.Own})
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
	if err := r.finish(); err != nil {
		return r.fail(err)
	}
	if err := r.renewOwn(); err != nil {
		r.note("the updater's own copy could not be renewed yet: %v", err)
	}
	return res
}

// finish tidies up and removes the journal, which ends the round.
func (r *round) finish() error {
	if err := r.step("tidy data folder", func() error { _, err := r.do(Request{Op: OpTidy}); return err }); err != nil {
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
	err := r.watch(want{program: j.Old, version: j.From, schema: j.Schema, sameSchema: true, machines: j.Machines, jobs: j.Jobs})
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
	if err := r.finish(); err != nil {
		return r.fail(err)
	}
	return res
}

// goBack puts program, dist/ and database back. Every step looks first whether
// it was done already.
func (r *round) goBack(reason string) Result {
	j := r.j
	if j.State != stGoingBack {
		j.Reason, j.Tries = reason, 0
		if err := r.enter(stGoingBack); err != nil {
			return r.fail(err)
		}
	}
	if r.st.Bad == nil {
		r.st.Bad = map[string]string{}
	}
	if r.st.Bad[j.To] == "" {
		r.st.Bad[j.To] = j.Reason
		if err := r.step("save state", r.saveState); err != nil {
			return r.again(err)
		}
	}
	if err := r.step("stop", func() error {
		ctx, cancel := r.must(2 * time.Minute)
		defer cancel()
		return r.Service.Stop(ctx)
	}); err != nil {
		return r.again(fmt.Errorf("the new server could not be stopped: %w", err))
	}
	// The program first: an old program refuses a database that is newer, but
	// a new one would change the one that is put back.
	if sum, err := r.prog.Hash(r.live); err != nil {
		return r.again(err)
	} else if sum != j.Old {
		staged, err := r.stage(oldProgram, j.Old)
		if err != nil {
			return r.again(err)
		}
		if err := r.step("program back", func() error { return r.prog.Replace(staged, r.live) }); err != nil {
			return r.again(err)
		}
	}
	if err := r.step("dist back", func() error { _, err := r.do(Request{Op: OpDistBack, HadDist: j.HadDist}); return err }); err != nil {
		return r.again(err)
	}
	if j.File == (FileID{}) {
		if out, err := r.do(Request{Op: OpInspect, Power: true}); err == nil && out.Facts.Power != "" {
			j.Notes = append(j.Notes, "since the update "+out.Facts.Power+": what it did in that time is not in the database that was put back")
		}
		out, err := r.do(Request{Op: OpReady})
		if err != nil {
			return r.again(err)
		}
		j.File = out.File
		if err := r.enter(stGoingBack); err != nil {
			return r.again(err)
		}
	}
	if err := r.step("database back", func() error { _, err := r.do(Request{Op: OpBack, File: j.File}); return err }); err != nil {
		return r.again(err)
	}
	if out, err := r.do(Request{Op: OpInspect, Power: true}); err == nil && out.Facts.Power != "" {
		j.Notes = append(j.Notes, "after going back "+out.Facts.Power)
	}
	if err := r.enter(stOldPlaced); err != nil {
		return r.again(err)
	}
	return r.watchOld()
}

// watchOld starts the old version. The agents don't count: a fault of the
// network would otherwise need a person.
func (r *round) watchOld() Result {
	j := r.j
	if err := r.start(); err != nil {
		r.note("the start of the server: %v", err)
	}
	err := r.watch(want{program: j.Old, version: j.From, schema: j.Schema, sameSchema: true, machines: j.Machines, jobs: j.Jobs, sound: true})
	if errors.Is(err, errStopped) {
		return Result{Outcome: WentBack, From: j.From, To: j.To, Reason: j.Reason + "; " + err.Error()}
	}
	if err != nil {
		return r.stuck(fmt.Sprintf("%s was taken back (%s), but the old version does not come up either: %v", j.To, j.Reason, err))
	}
	res := Result{Outcome: WentBack, From: j.From, To: j.To, Reason: j.Reason, Notes: j.Notes}
	if err := r.finish(); err != nil {
		return r.fail(err)
	}
	return res
}

// again leaves a way back for the next round, but not for ever.
func (r *round) again(err error) Result {
	r.j.Tries++
	if r.j.Tries >= maxTries {
		return r.stuck(fmt.Sprintf("%s could not be taken back (%s): %v", r.j.To, r.j.Reason, err))
	}
	if err := r.enter(stGoingBack); err != nil {
		r.note("%v", err)
	}
	return Result{Outcome: Failed, From: r.j.From, To: r.j.To, Reason: "going back is not finished; the next round goes on: " + err.Error()}
}

// stuck leaves everything as it is.
func (r *round) stuck(reason string) Result {
	r.j.Reason = reason
	if err := r.enter(stStuck); err != nil {
		r.note("%v", err)
	}
	return Result{Outcome: NeedsPerson, From: r.j.From, To: r.j.To, Reason: reason, Notes: r.j.Notes}
}

// goOn finishes or undoes a round that was cut off. Since then the service
// manager may have started whatever was in place.
func (r *round) goOn() Result {
	j := r.j
	if j.State == stStuck {
		return Result{Outcome: NeedsPerson, From: j.From, To: j.To, Reason: j.Reason, Notes: j.Notes}
	}
	sum, err := r.prog.Hash(r.live)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return r.fail(err)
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
			return r.goBack("somebody put the old program back")
		}
		if j.Tries++; j.Tries >= maxTries {
			return r.goBack("the check of the new version was cut off three times")
		}
		if err := r.enter(stWatching); err != nil {
			return r.fail(err)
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
	if err := r.finish(); err != nil {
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
