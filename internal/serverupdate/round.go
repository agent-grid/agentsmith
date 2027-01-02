package serverupdate

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/release"
	"github.com/agent-grid/agentsmith/internal/upgrade"
	"github.com/agent-grid/agentsmith/internal/version"
)

const (
	maxChecksums = 1 << 20
	maxSignature = 4 << 10
	maxProgram   = 256 << 20
	maxInstaller = 4 << 20
)

// round is one run with both folders locked.
type round struct {
	*Updater
	ctx    context.Context
	dir    *upgrade.Folder // the updater's own
	prog   *upgrade.Folder // the program's
	live   string          // the program's name there
	set    Settings
	setErr error // settings.json can't be used; an open round does not need it
	st     state
	j      *journal
	boot   string
	up     time.Duration
	notes  []string
	until  time.Duration // when going back stops to repeat a failed step; 0: nothing failed yet
	// signatures that were not good in this round, or could not be read
	problems []problem
}

type problem struct {
	version string
	err     error
}

func (u *Updater) hook(step string) {
	if u.Hook != nil {
		u.Hook(step)
	}
}

// step does one thing that a test can kill before and after.
func (u *Updater) step(name string, do func() error) error {
	u.hook(name + ": before")
	err := do()
	u.hook(name + ": after")
	return err
}

// Run does one round. With repaired it only ends a round that needs a person,
// when the server is well as it is.
func (u *Updater) Run(ctx context.Context, repaired bool) Result {
	r := &round{Updater: u, ctx: ctx}
	if err := r.open(); errors.Is(err, errBusy) {
		return Result{Outcome: Nothing, Reason: err.Error()}
	} else if err != nil {
		return Result{Outcome: Failed, Reason: err.Error()}
	}
	defer r.close()
	var res Result
	switch {
	case repaired:
		res = r.repaired()
	case r.j != nil:
		res = r.goOn()
	default:
		res = r.look()
	}
	// Last, since a child of the older copy may have worked until now, and the
	// two must be of one build.
	if r.j == nil {
		if err := r.renewOwn(); err != nil {
			r.note("the updater's own copy could not be renewed: %v", err)
		}
	}
	res.Notes = append(res.Notes, r.notes...)
	return r.record(res)
}

func (r *round) open() (err error) {
	defer func() {
		if err != nil {
			r.close()
		}
		if errors.Is(err, upgrade.ErrBusy) {
			err = errBusy
		}
	}()
	if r.dir, err = upgrade.OpenFolder(r.Folder, r.Trust); err != nil {
		return err
	}
	path, err := filepath.EvalSymlinks(r.Program)
	if err != nil {
		return errors.New("the installed program can't be found")
	}
	r.live = filepath.Base(path)
	if r.prog, err = upgrade.OpenFolder(filepath.Dir(path), r.Trust); err != nil {
		return err
	}
	if r.sync != nil {
		r.dir.Sync, r.prog.Sync = r.sync, r.sync
	}
	r.dir.RemoveUnfinished()
	r.set, r.setErr = readSettings(r.dir.Open)
	if err := readJSON(r.dir.Open, stateFile, &r.st); err != nil {
		return err
	}
	if r.j, err = readJournal(r.dir); err != nil {
		return err
	}
	if r.boot, r.up, err = r.Clock.Boot(); err != nil {
		r.boot, r.up = "", 0
		r.note("the time since the start of this computer can't be read, so no waiting time is counted")
	}
	r.noticeClock()
	return r.prog.FinishInterrupted(r.live)
}

func (r *round) close() {
	if r.prog != nil {
		r.prog.Close()
	}
	if r.dir != nil {
		r.dir.Close()
	}
}

func (r *round) note(format string, a ...any) { r.notes = append(r.notes, fmt.Sprintf(format, a...)) }

func (r *round) say(format string, a ...any) {
	if r.Say != nil {
		r.Say(format, a...)
	}
}

func (r *round) noticeClock() {
	now := r.Clock.Now()
	c := &r.st.Clock
	if c.Boot != "" && c.Boot == r.boot {
		jump := now.Sub(time.Unix(c.Wall, 0)) - (r.up - c.Up)
		if jump.Abs() > clockJump {
			r.note("the clock was set by %s; the waiting time does not depend on it", jump.Round(time.Minute))
		}
	}
	c.Wall, c.Boot, c.Up = now.Unix(), r.boot, r.up
}

func (r *round) saveState() error { return writeJSON(r.dir, stateFile, 0600, r.st) }

// record writes the result for people and for the server.
func (r *round) record(res Result) Result {
	res.At = r.Clock.Now().UTC().Format(time.RFC3339)
	var before Result
	if err := readJSON(r.dir.Open, resultFile, &before); err == nil {
		res.Last = before.Last
	}
	if slices.Contains([]string{Updated, WentBack, NeedsPerson}, res.Outcome) || res.Outcome == Failed && res.To != "" {
		last := res
		last.Last = nil
		res.Last = &last
	}
	if err := writeJSON(r.dir, resultFile, 0644, res); err != nil {
		r.say("the result could not be written: %v", err)
	}
	return res
}

func (r *round) fail(err error) Result { return Result{Outcome: Failed, Reason: err.Error()} }

// wait notes that a ready release can't go in now.
func (r *round) wait(to, reason string) Result {
	if r.st.Blocked == nil {
		r.st.Blocked = &counted{}
	}
	r.st.Blocked.add(r.boot, r.up)
	reason += r.badNewer(to)
	if err := r.saveState(); err != nil {
		return r.fail(err)
	}
	return Result{Outcome: Waiting, To: to, Reason: reason, WaitingLong: r.st.Blocked.Sum > longWait}
}

// notNow is a fault before the server was stopped, for a release whose time is
// over. It waits like one that is held back: it must not fail unnoticed for ever.
func (r *round) notNow(version, installed string, err error) Result {
	res := r.wait(version, version+": "+err.Error())
	res.Outcome, res.From, res.To = Failed, installed, ""
	return res
}

// programVersion runs the installed program.
func (r *round) programVersion() (string, error) {
	out, err := r.Runner.Run(r.ctx, filepath.Join(r.prog.Path(), r.live), "version")
	if err != nil {
		return "", errors.New("the installed program does not say its version")
	}
	v, ok := upgrade.ProgramVersion(out)
	if !ok {
		return "", errors.New("the installed program does not say its version")
	}
	return v, nil
}

// renewOwn makes the updater's own copy the program that was accepted last.
func (r *round) renewOwn() error {
	if r.st.Own == "" {
		return nil
	}
	if sum, err := r.dir.Hash(ownProgram); err == nil && sum == r.st.Own {
		return nil
	}
	if sum, err := r.prog.Hash(r.live); err != nil || sum != r.st.Own {
		return err // another program was installed by hand; the older copy stays
	}
	return r.step("renew own copy", func() error { return r.save(r.prog, r.live, ownProgram, 0755, r.st.Own) })
}

// save copies a file into the updater's folder and checks it on the way.
func (r *round) save(from *upgrade.Folder, name, to string, mode fs.FileMode, digest string) error {
	src, err := from.Open(name)
	if err != nil {
		return err
	}
	defer src.Close()
	return r.dir.WriteFile(to, mode, func(w io.Writer) error { return copyHashed(w, src, maxProgram, digest) })
}

func copyHashed(w io.Writer, src io.Reader, limit int64, digest string) error {
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(src, limit+1))
	switch {
	case err != nil:
		return fmt.Errorf("could not be copied whole: %w", err)
	case n > limit:
		return fmt.Errorf("is larger than %d bytes", limit)
	case hex.EncodeToString(h.Sum(nil)) != digest:
		return errors.New("does not have the expected SHA-256")
	}
	return nil
}

// look is a round without an open one before it.
func (r *round) look() Result {
	if r.setErr != nil {
		return r.fail(r.setErr)
	}
	oldSum, _, err := r.prog.Trusted(r.live, r.Owner)
	if err != nil {
		return r.fail(err)
	}
	if r.PackageOwned(filepath.Join(r.prog.Path(), r.live)) {
		return Result{Outcome: Nothing, Reason: "the program belongs to a package manager"}
	}
	installed, err := r.programVersion()
	if err != nil {
		return r.fail(err)
	}
	if !version.Release(installed) {
		return Result{Outcome: Nothing, From: installed, Reason: "the installed program is not a release, and is never replaced"}
	}
	sums, err := r.see(installed)
	if err != nil {
		_ = r.saveState()
		return r.fail(err)
	}
	if err := r.saveState(); err != nil {
		return r.fail(err)
	}
	next := r.ready(sums)
	if next == nil {
		return r.notYet(installed)
	}
	if b := r.st.BackOff; b != nil {
		if b.add(r.boot, r.up); b.Sum < backOff {
			return r.wait(next.Version, "the last try stopped the server and installed nothing; the next one is 24 hours after it")
		}
		r.st.BackOff = nil
	}
	if why, err := r.blocked(); err != nil {
		return r.wait(next.Version, err.Error())
	} else if why != "" {
		return r.wait(next.Version, why)
	}
	files, err := r.fetch(next.Version, sums[next.Version])
	if err != nil {
		return r.notNow(next.Version, installed, err)
	}
	if why := r.agentsLeftOut(next.Version); why != "" {
		return r.wait(next.Version, why)
	}
	return r.install(*next, installed, oldSum, files)
}

// newest are the releases that could go in, the newest first, at most ten.
func newest(list []string, installed string, bad map[string]string) []string {
	var out []string
	for _, v := range list {
		if version.Release(v) && newer(v, installed) && bad[v] == "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	slices.SortFunc(out, func(a, b string) int {
		if newer(a, b) {
			return -1
		}
		return 1
	})
	return out[:min(len(out), maxSeen)]
}

// see reads the list of releases, and counts the time of each new one.
func (r *round) see(installed string) (map[string][]byte, error) {
	list, err := r.Source.List(r.ctx)
	if err != nil {
		return nil, err
	}
	newer := newest(list, installed, r.st.Bad)
	// What is no longer public is forgotten, with the time it has waited.
	r.st.Seen = slices.DeleteFunc(r.st.Seen, func(s seen) bool { return !slices.Contains(newer, s.Version) })
	sums := map[string][]byte{}
	for _, v := range newer {
		checksums, commit, err := r.signed(v)
		if err != nil {
			r.note("%s: %v", v, err)
			r.problems = append(r.problems, problem{v, err})
			if errors.Is(err, errNotRead) {
				continue // perhaps only the network: its time is not lost
			}
			r.st.Seen = slices.DeleteFunc(r.st.Seen, func(s seen) bool { return s.Version == v })
			continue
		}
		digest := sha256.Sum256(checksums)
		if err := r.count(v, hex.EncodeToString(digest[:]), commit); err != nil {
			return nil, err
		}
		sums[v] = checksums
	}
	return sums, nil
}

var errNotRead = errors.New("the signature could not be read")

// signed reads checksums.txt and its signature, and checks them.
func (r *round) signed(v string) (checksums []byte, commit string, err error) {
	read := func(name string, limit int64) ([]byte, error) {
		body, err := r.Source.Open(r.ctx, v, name)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %v", errNotRead, name, err)
		}
		defer body.Close()
		data, err := readLimited(body, limit)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %v", errNotRead, name, err)
		}
		return data, nil
	}
	if checksums, err = read("checksums.txt", maxChecksums); err != nil {
		return nil, "", err
	}
	signature, err := read(release.SignatureFile, maxSignature)
	if err != nil {
		return nil, "", err
	}
	if commit, err = r.Verify(signature, checksums, v); err != nil {
		return nil, "", err
	}
	return checksums, commit, nil
}

// count adds the time a release has waited. It begins when somebody was told.
func (r *round) count(v, sum, commit string) error {
	s := r.st.find(v)
	changed := s != nil && s.Sum != sum
	if changed {
		r.note("%s has other files than before; its waiting time begins again", v)
	}
	if s == nil || changed {
		r.st.Seen = slices.DeleteFunc(r.st.Seen, func(s seen) bool { return s.Version == v })
		r.st.Seen = append(r.st.Seen, seen{Version: v, Sum: sum, Commit: commit, Changed: changed, FirstSeen: r.Clock.Now().UTC().Format(time.RFC3339)})
		s = r.st.find(v)
	}
	if s.Delivered || r.set.NoMessageNeeded {
		s.Waited.add(r.boot, r.up)
		return nil
	}
	when := "within the next hours"
	if d := r.set.delay(); d >= time.Hour {
		when = fmt.Sprintf("in about %d hours", int(d.Round(time.Hour).Hours()))
	}
	text := fmt.Sprintf("AgentSmith %s is out (commit %.12s). This server installs it %s, unless %s is in its data folder.", v, commit, when, HoldFile)
	if s.Changed {
		text = fmt.Sprintf("AgentSmith %s now has OTHER FILES than before (commit %.12s). If you don't know why, hold it back with %s in the server's data folder. Otherwise this server installs it %s.", v, commit, HoldFile, when)
	}
	if err := r.step("send message", func() error { return r.Sender.Send(r.ctx, text) }); err != nil {
		r.note("%s: the message was not delivered, so its waiting time has not begun", v)
		return nil
	}
	s.Delivered, s.Waited = true, counted{}
	s.Waited.add(r.boot, r.up)
	return r.saveState()
}

func (r *round) over(s *seen) bool {
	return (s.Delivered || r.set.NoMessageNeeded) && s.Waited.Sum >= r.set.delay()
}

// ready is the newest release whose own time is over, of those whose signature
// was read and found good in this round.
func (r *round) ready(sums map[string][]byte) *seen {
	var best *seen
	for i := range r.st.Seen {
		s := &r.st.Seen[i]
		if r.over(s) && sums[s.Version] != nil && (best == nil || newer(s.Version, best.Version)) {
			best = s
		}
	}
	return best
}

// notYet says why none goes in.
func (r *round) notYet(installed string) Result {
	var first *seen
	for i := range r.st.Seen {
		s := &r.st.Seen[i]
		now := *s // one that was not read now was not counted either
		now.Waited.add(r.boot, r.up)
		if r.over(&now) {
			return r.wait(s.Version, s.Version+": "+r.problem(s.Version))
		}
		if (s.Delivered || r.set.NoMessageNeeded) && (first == nil || s.Waited.Sum > first.Waited.Sum) {
			first = s
		}
	}
	// A release that is out and not good is no "nothing new": somebody must
	// look at it, or this build has no key.
	if len(r.st.Seen) == 0 && len(r.problems) > 0 {
		v := r.problems[0].version
		res := r.wait(v, v+" is out, but it can't go in: "+r.problem(v))
		res.From = installed
		return res
	}
	r.st.Blocked = nil
	if err := r.saveState(); err != nil {
		return r.fail(err)
	}
	if first != nil {
		return Result{Outcome: Waiting, From: installed, Reason: fmt.Sprintf("%s goes in after %s more", first.Version, (r.set.delay()-first.Waited.Sum).Round(time.Minute)) + r.badNewer(first.Version)}
	}
	if len(r.st.Seen) > 0 {
		return Result{Outcome: Waiting, From: installed, Reason: "nobody could be told about the new release yet"}
	}
	return Result{Outcome: Nothing, From: installed, Reason: "there is no newer release"}
}

// badNewer names a release that is newer than the one that waits and can't go
// in, or "".
func (r *round) badNewer(than string) string {
	if len(r.problems) == 0 || !newer(r.problems[0].version, than) { // the newest comes first
		return ""
	}
	p := r.problems[0]
	return fmt.Sprintf("; %s is out, but it can't go in: %v", p.version, p.err)
}

func (r *round) problem(version string) string {
	for _, p := range r.problems {
		if p.version == version {
			return p.err.Error()
		}
	}
	return "its signature was not read in this round"
}

// blocked says why nothing may be installed now.
func (r *round) blocked() (string, error) {
	hold, err := r.Data.Do(r.ctx, Request{Op: OpHold})
	if err != nil {
		return "", fmt.Errorf("the hold file can't be looked for: %w", err)
	}
	if hold.Hold {
		return "the file " + HoldFile + " holds updates back", nil
	}
	if why, err := r.room(); why != "" || err != nil {
		return why, err
	}
	live, err := r.Data.Do(r.ctx, Request{Op: OpInspect, Power: true, Now: r.Clock.Now().Unix()})
	if err != nil {
		return "", fmt.Errorf("the database can't be read: %w", err)
	}
	return live.Facts.Power, nil
}

// room adds up what each disk must have free.
func (r *round) room() (string, error) {
	f, err := r.prog.Open(r.live)
	if err != nil {
		return "", err
	}
	info, err := f.Stat()
	f.Close()
	if err != nil {
		return "", err
	}
	size := uint64(info.Size())
	size += size / 4 // the next one may be larger
	data, err := r.Data.Do(r.ctx, Request{Op: OpSpace})
	if err != nil {
		return "", fmt.Errorf("the free space can't be read: %w", err)
	}
	return r.lacking(data, map[string]uint64{
		"":            4*uint64(data.Size) + 7*size, // the copy, the one that goes back, the one aside and growth; dist/
		r.dir.Path():  10 * size,                    // the release, the old program and the own copy
		r.prog.Path(): 2 * size,
	})
}

// lacking compares what each folder needs with what its disk has; "" is the
// data folder. Folders on one disk share it.
func (r *round) lacking(data Reply, folders map[string]uint64) (string, error) {
	need, free := map[uint64]uint64{}, map[uint64]uint64{}
	for path, bytes := range folders {
		dev, have := data.Dev, data.Free
		if path != "" {
			var err error
			if dev, have, err = r.Disk.Free(path); err != nil {
				return "", fmt.Errorf("the free space can't be read: %w", err)
			}
		}
		if old, ok := free[dev]; ok {
			have = min(have, old)
		}
		need[dev] += bytes
		free[dev] = have
	}
	for dev, bytes := range need {
		if free[dev] < bytes {
			return fmt.Sprintf("a disk has %d MiB free, and %d MiB are needed", free[dev]>>20, bytes>>20+1), nil
		}
	}
	return "", nil
}

// distFiles are the files of dist/, without checksums.txt.
var distFiles = []string{
	"agentsmith-darwin-amd64", "agentsmith-darwin-arm64", "agentsmith-linux-amd64", "agentsmith-linux-arm64",
	"agentsmith-windows-amd64.exe", "agentsmith-windows-arm64.exe", "install.sh", "install.ps1",
}

// digests reads the lines of the files that go into dist/. Each must be there
// once.
func digests(checksums []byte) (map[string]string, error) {
	out := map[string]string{}
	for line := range strings.Lines(string(checksums)) {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		if !slices.Contains(distFiles, name) {
			continue
		}
		if out[name] != "" || !upgrade.IsDigest(fields[0]) {
			return nil, fmt.Errorf("checksums.txt names %s twice or wrongly", name)
		}
		out[name] = fields[0]
	}
	for _, name := range distFiles {
		if out[name] == "" {
			return nil, fmt.Errorf("checksums.txt does not name %s", name)
		}
	}
	return out, nil
}

// fetch brings the files of a release into the updater's folder, this
// platform's program first, and checks each against the signed list. What is
// there already is checked again. It returns the digest of each, with
// checksums.txt.
func (r *round) fetch(v string, checksums []byte) (map[string]string, error) {
	files, err := digests(checksums)
	if err != nil {
		return nil, err
	}
	others, err := r.dir.List(releaseDir)
	if err != nil {
		return nil, err
	}
	for _, name := range others {
		if name != releaseFolder(v) {
			if err := r.dir.Remove(name); err != nil {
				return nil, err
			}
		}
	}
	if err := r.dir.Mkdir(releaseFolder(v)); err != nil {
		return nil, err
	}
	own := upgrade.ReleaseFile(r.GOOS, r.GOARCH)
	if files[own] == "" {
		return nil, fmt.Errorf("the release has no %s", own)
	}
	names := append([]string{own}, slices.DeleteFunc(slices.Clone(distFiles), func(n string) bool { return n == own })...)
	for i, name := range names {
		at, mode, limit := filepath.Join(releaseFolder(v), name), fs.FileMode(0644), int64(maxProgram)
		if strings.HasPrefix(name, "install.") {
			limit = maxInstaller
		}
		if name == own {
			mode = 0755
		}
		if sum, err := r.dir.Hash(at); err != nil || sum != files[name] {
			if err := r.step("download "+name, func() error { return r.download(v, name, at, mode, limit, files[name]) }); err != nil {
				return nil, fmt.Errorf("%s %w", name, err)
			}
		}
		if i == 0 {
			if err := r.namesItself(v, at); err != nil {
				return nil, err
			}
		}
	}
	if err := r.dir.WriteFile(filepath.Join(releaseFolder(v), "checksums.txt"), 0644, func(w io.Writer) error {
		_, err := w.Write(checksums)
		return err
	}); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(checksums)
	files["checksums.txt"] = hex.EncodeToString(sum[:])
	return files, nil
}

func (r *round) download(v, name, to string, mode fs.FileMode, limit int64, digest string) error {
	body, err := r.Source.Open(r.ctx, v, name)
	if err != nil {
		return fmt.Errorf("could not be downloaded: %w", err)
	}
	defer body.Close()
	return r.dir.WriteFile(to, mode, func(w io.Writer) error { return copyHashed(w, body, limit, digest) })
}

// namesItself runs the new program, whose sum is good, in the closed folder.
func (r *round) namesItself(v, at string) error {
	if err := r.dir.Recheck(); err != nil {
		return err
	}
	out, err := r.Runner.Run(r.ctx, filepath.Join(r.dir.Path(), at), "version")
	if err != nil {
		return errors.New("the new program does not run here")
	}
	if got, ok := upgrade.ProgramVersion(out); !ok || got != v {
		return errors.New("the new program names another version")
	}
	return nil
}

// agentsLeftOut asks the new program which agents it still understands.
func (r *round) agentsLeftOut(v string) string {
	out, err := r.Runner.Run(r.ctx, filepath.Join(r.dir.Path(), releaseFolder(v), upgrade.ReleaseFile(r.GOOS, r.GOARCH)), "version", "--protocol")
	oldest, newest, ok := version.ParseProtocol(out)
	if err != nil || !ok {
		return "the new program does not say which agents it understands"
	}
	live, err := r.Data.Do(r.ctx, Request{Op: OpInspect, Now: r.Clock.Now().Unix()})
	if err != nil {
		return "the database can't be read: " + err.Error()
	}
	n := 0
	for _, a := range live.Facts.Agents {
		if a.Online && !a.Refused && (a.Protocol < oldest || a.Protocol > newest) {
			n++
		}
	}
	if n > 0 {
		return fmt.Sprintf("%d agents that are online must be upgraded first: %s understands protocols %d to %d", n, v, oldest, newest)
	}
	return ""
}

func newRound() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// LocalDisk asks the system.
type LocalDisk struct{}

// Free is the disk of a folder and what may still be written there.
func (LocalDisk) Free(path string) (dev, free uint64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, 0, err
	}
	dev, err = device(info)
	if err != nil {
		return 0, 0, err
	}
	free, err = freeBytes(f)
	return dev, free, err
}
