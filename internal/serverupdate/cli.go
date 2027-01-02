package serverupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/release"
	"github.com/agent-grid/agentsmith/internal/upgrade"
	"github.com/agent-grid/agentsmith/internal/version"
)

const usage = `usage: agentsmith server update run [--check | --repaired] [--updater-dir DIR] [--data-dir DIR] [--program FILE] [--json]
       agentsmith server update status [--updater-dir DIR] [--json]`

// notBuilt is what `run` says until the part that runs the service exists.
const notBuilt = "this build can't install updates yet: the part that stops and starts the server is missing. Nothing was changed. `agentsmith server update run --check` and `agentsmith server update status` work"

// Main handles `agentsmith server update ...`. dataDir is the server's data
// folder when --data-dir is not given.
func Main(args []string, stdout, stderr io.Writer, dataDir func(string) (string, error)) error {
	if len(args) == 1 && args[0] == childArg {
		return childMain(os.Stdin, stdout)
	}
	if len(args) == 0 || args[0] != "run" && args[0] != "status" {
		return cliutil.Usagef("%s", usage)
	}
	fs := flag.NewFlagSet("agentsmith server update "+args[0], flag.ContinueOnError)
	folder := fs.String("updater-dir", "", "the updater's own folder (default /var/lib/agentsmith-updater as root, else ~/.agentsmith/updater)")
	asJSON := fs.Bool("json", false, "print one JSON object")
	var data, program *string
	var check, repaired *bool
	if args[0] == "run" {
		data = fs.String("data-dir", "", "the server's data folder")
		program = fs.String("program", "", "the server's installed program (default: this one)")
		check = fs.Bool("check", false, "say what a round would do, and change nothing")
		repaired = fs.Bool("repaired", false, "end a round that needed a person, when the server is well")
	}
	if err := cliutil.Parse(fs, args[1:], stdout, stderr); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return cliutil.Usagef("unexpected argument; run `agentsmith server update %s -h`", args[0])
	}
	if *folder == "" {
		var err error
		if *folder, err = defaultFolder(); err != nil {
			return err
		}
	}
	if args[0] == "status" {
		s, err := ReadStatus(*folder)
		if err != nil {
			return err
		}
		if *asJSON {
			return cliutil.WriteJSON(stdout, s)
		}
		s.print(stdout)
		return nil
	}
	if *check && *repaired {
		return cliutil.Usagef("--check and --repaired don't go together")
	}
	if !*check {
		return errors.New(notBuilt)
	}
	dir, err := dataDir(*data)
	if err != nil {
		return err
	}
	if *program == "" {
		if *program, err = os.Executable(); err != nil {
			return err
		}
	}
	u := &Updater{Folder: *folder, Program: *program, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Source: GitHub(nil), Clock: SystemClock(),
		Disk: LocalDisk{}, Runner: SafeRunner(), Verify: release.Verify, PackageOwned: upgrade.PackageOwned}
	// The data folder is the server's account's. Root opens nothing there.
	if os.Geteuid() != 0 {
		u.Data = LocalData{Dir: dir}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	c := u.Check(ctx)
	if *asJSON {
		return cliutil.WriteJSON(stdout, c)
	}
	c.print(stdout)
	return nil
}

func defaultFolder() (string, error) {
	if h := os.Getenv("AGENTSMITH_HOME"); h != "" {
		return filepath.Abs(filepath.Join(h, "updater"))
	}
	if os.Geteuid() == 0 {
		return "/var/lib/agentsmith-updater", nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.New("cannot find the home directory; pass --updater-dir")
	}
	return filepath.Join(home, ".agentsmith", "updater"), nil
}

// Offer is a release as people read it.
type Offer struct {
	Version   string `json:"version"`
	Told      bool   `json:"told"`                 // somebody got the message
	WaitedS   int64  `json:"waited_s"`             // counted time
	FirstSeen string `json:"first_seen,omitempty"` // by the clock
	Problem   string `json:"problem,omitempty"`
}

// Status is what the updater has noted.
type Status struct {
	DelayS int64             `json:"delay_s"`
	Open   string            `json:"open,omitempty"` // the state of an open round
	Seen   []Offer           `json:"seen"`
	Bad    map[string]string `json:"bad,omitempty"`
	Result *Result           `json:"result,omitempty"`
}

// ReadStatus reads the notes, and changes nothing.
func ReadStatus(folder string) (out Status, err error) {
	s, set, j, res, err := readNotes(folder)
	if err != nil && (j == nil || !errors.Is(err, errSettings)) {
		return out, err
	}
	out = Status{DelayS: int64(set.delay() / time.Second), Seen: []Offer{}, Bad: s.Bad, Result: res}
	if j != nil {
		out.Open = j.State
	}
	for _, x := range s.Seen {
		out.Seen = append(out.Seen, Offer{Version: x.Version, Told: x.Delivered, WaitedS: int64(x.Waited.Sum / time.Second), FirstSeen: x.FirstSeen})
	}
	return out, nil
}

var errSettings = errors.New("the settings can't be used")

// readNotes returns errSettings when all but settings.json could be read.
func readNotes(folder string) (s state, set Settings, j *journal, res *Result, err error) {
	open := func(name string) (*os.File, error) { return os.Open(filepath.Join(folder, name)) }
	var round journal
	var last Result
	if err = errors.Join(readJSON(open, stateFile, &s), readJSON(open, journalFile, &round), readJSON(open, resultFile, &last)); err != nil {
		return s, set, nil, nil, err
	}
	if round.Round != "" {
		j = &round
	}
	if last.At != "" {
		res = &last
	}
	if set, err = readSettings(open); err != nil {
		return s, set, j, res, fmt.Errorf("%w: %w", errSettings, err)
	}
	return s, set, j, res, nil
}

func (s Status) print(w io.Writer) {
	fmt.Fprintf(w, "delay: %s\n", time.Duration(s.DelayS)*time.Second)
	if s.Open != "" {
		fmt.Fprintf(w, "open round: %s\n", s.Open)
	}
	for _, o := range s.Seen {
		fmt.Fprintf(w, "%s: first seen %s, waited %s, message delivered: %v\n", o.Version, o.FirstSeen, time.Duration(o.WaitedS)*time.Second, o.Told)
	}
	for _, v := range sortedKeys(s.Bad) {
		fmt.Fprintf(w, "%s: not tried again: %s\n", v, s.Bad[v])
	}
	if s.Result == nil {
		fmt.Fprintln(w, "last round: none yet")
		return
	}
	s.Result.print(w, "last round")
	if l := s.Result.Last; l != nil && (l.At != s.Result.At || l.Outcome != s.Result.Outcome) {
		l.print(w, "last update")
	}
}

func (r *Result) print(w io.Writer, name string) {
	fmt.Fprintf(w, "%s: %s %s", name, r.At, r.Outcome)
	if r.To != "" {
		fmt.Fprintf(w, " %s", r.To)
	}
	if r.Reason != "" {
		fmt.Fprintf(w, ": %s", r.Reason)
	}
	fmt.Fprintln(w)
	for _, n := range r.Notes {
		fmt.Fprintf(w, "  note: %s\n", n)
	}
}

func sortedKeys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Preview is what a round would do now.
type Preview struct {
	Installed string  `json:"installed,omitempty"`
	Releases  []Offer `json:"releases"`
	Would     string  `json:"would"`
}

func (p Preview) print(w io.Writer) {
	if p.Installed != "" {
		fmt.Fprintf(w, "installed: %s\n", p.Installed)
	}
	for _, o := range p.Releases {
		if o.Problem != "" {
			fmt.Fprintf(w, "%s: %s\n", o.Version, o.Problem)
		} else {
			fmt.Fprintf(w, "%s: good signature, waited %s\n", o.Version, time.Duration(o.WaitedS)*time.Second)
		}
	}
	fmt.Fprintf(w, "a round would: %s\n", p.Would)
}

// Check says what a round would do. It writes nothing, sends no message and
// downloads no program.
func (u *Updater) Check(ctx context.Context) (p Preview) {
	p.Releases = []Offer{}
	st, set, j, _, err := readNotes(u.Folder)
	if err != nil && (j == nil || !errors.Is(err, errSettings)) {
		p.Would = "stop: " + err.Error()
		return p
	}
	if j != nil && j.State == stStuck {
		p.Would = "do nothing: the last round needs a person: " + j.Reason
		return p
	}
	if j != nil {
		p.Would = "finish or undo the open round of " + j.To + " (" + j.State + ")"
		return p
	}
	r := &round{Updater: u, ctx: ctx, st: st, set: set}
	if r.boot, r.up, err = u.Clock.Boot(); err != nil {
		r.boot, r.up = "", 0
	}
	out, err := u.Runner.Run(ctx, u.Program, "version")
	installed, ok := upgrade.ProgramVersion(out)
	if err != nil || !ok {
		p.Would = "stop: the installed program does not say its version"
		return p
	}
	p.Installed = installed
	if u.PackageOwned(u.Program) {
		p.Would = "do nothing: the program belongs to a package manager"
		return p
	}
	if !version.Release(installed) {
		p.Would = "do nothing: the installed program is not a release, and is never replaced"
		return p
	}
	list, err := u.Source.List(ctx)
	if err != nil {
		p.Would = "stop: " + err.Error()
		return p
	}
	kept, sums := []seen{}, map[string][]byte{}
	for _, v := range newest(list, installed, st.Bad) {
		checksums, _, err := r.signed(v)
		if err != nil {
			p.Releases = append(p.Releases, Offer{Version: v, Problem: err.Error()})
			r.problems = append(r.problems, problem{v, err})
			continue
		}
		sums[v] = checksums
		sum := sha256.Sum256(checksums)
		o := Offer{Version: v}
		if s := st.find(v); s != nil && s.Sum == hex.EncodeToString(sum[:]) {
			s.Waited.add(r.boot, r.up)
			o.Told, o.WaitedS, o.FirstSeen = s.Delivered, int64(s.Waited.Sum/time.Second), s.FirstSeen
			kept = append(kept, *s)
		}
		p.Releases = append(p.Releases, o)
	}
	r.st.Seen = kept
	next := r.ready(sums)
	switch {
	case len(p.Releases) == 0:
		p.Would = "do nothing: there is no newer release"
	case len(sums) == 0:
		p.Would = "wait: " + strings.TrimPrefix(r.badNewer(installed), "; ")
	case next == nil:
		p.Would = "wait: no newer release has waited long enough"
	case st.BackOff != nil && st.BackOff.Sum < backOff:
		p.Would = "wait with " + next.Version + ": the last try installed nothing"
	case u.Data == nil:
		p.Would = "install " + next.Version + ", unless something else holds it back; run this as the server's account to see that"
	default:
		p.Would = "install " + next.Version
		if why := r.previewBlocked(); why != "" {
			p.Would = "wait with " + next.Version + ": " + why
		}
	}
	if len(sums) > 0 {
		for _, o := range p.Releases { // the newest that is good
			if o.Problem == "" {
				p.Would += r.badNewer(o.Version)
				break
			}
		}
	}
	return p
}

func (r *round) previewBlocked() string {
	hold, err := r.Data.Do(r.ctx, Request{Op: OpHold})
	if err != nil {
		return err.Error()
	}
	if hold.Hold {
		return "the file " + HoldFile + " holds updates back"
	}
	live, err := r.Data.Do(r.ctx, Request{Op: OpInspect, Power: true, Untouched: true, Now: r.Clock.Now().Unix()})
	if err != nil {
		return err.Error()
	}
	return live.Facts.Power
}
