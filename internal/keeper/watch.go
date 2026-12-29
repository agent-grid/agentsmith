package keeper

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/redact"
)

// `agentsmith keeper watch` only looks: is every listed VM on, and is its daily
// shutdown neither too near nor just past? For VMs whose shutdown somebody else
// moves on. It has a list, a sign-in and an outside alarm of its own, and nothing
// of the keeper's: no dashboard, no GitHub, no vault (SPEC.md §3.12).

const (
	watchEvery = 2 * time.Minute
	lookTime   = 45 * time.Second // for all VMs together
	// maxStarting: a VM that is starting for longer is not on.
	maxStarting = 10 * time.Minute
	minLeftS    = 10 * 60
	// maxLeftS: a time that just passed is nearly 24 hours away again. This leaves
	// half an hour to see that.
	maxLeftS = 23*3600 + 30*60
)

// watchPath is the watch's list. Like path, no flag moves it.
var watchPath = filepath.Join(filepath.Dir(DefaultPath()), "watch.json")

// WatchFile is the list of the watch.
type WatchFile struct {
	MinLeftS  int           `json:"min_left_s"` // alarm when the shutdown is nearer
	MaxLeftS  int           `json:"max_left_s"` // and when it is further away: then it just passed
	AlarmFile string        `json:"alarm_url_file"`
	Azure     AzureIdentity `json:"azure"`
	Machines  []WatchedVM   `json:"machines"`
}

type WatchedVM struct {
	AzureID string `json:"azure_id"`
	// ShouldRun has no default. A VM that should be off is not looked at.
	ShouldRun *bool `json:"should_run"`
}

func (m WatchedVM) name() string { return m.AzureID[strings.LastIndex(m.AzureID, "/")+1:] }

func loadWatch(path string) (WatchFile, error) {
	var f WatchFile
	raw, err := readList(path)
	if err != nil {
		return WatchFile{}, err
	}
	if err = strict(raw, &f); err == nil {
		err = f.validate()
	}
	if err != nil {
		return WatchFile{}, fmt.Errorf("the list is not valid: %w", err)
	}
	return f, nil
}

func (f WatchFile) validate() error {
	switch {
	case f.MinLeftS < minLeftS || f.MaxLeftS > maxLeftS || f.MinLeftS >= f.MaxLeftS:
		return fmt.Errorf("min_left_s and max_left_s are not between %d and %d, the first one smaller", minLeftS, maxLeftS)
	case !fullPath(f.AlarmFile):
		return errors.New("alarm_url_file is not a full path")
	case len(f.Machines) == 0 || len(f.Machines) > maxMachines:
		return fmt.Errorf("it needs 1 to %d machines", maxMachines)
	}
	seen := map[string]bool{}
	for i, m := range f.Machines {
		id := strings.ToLower(m.AzureID)
		switch {
		case !validVMID(m.AzureID):
			return fmt.Errorf("machine %d: azure_id is not the id of one VM", i+1)
		case seen[id]:
			return fmt.Errorf("machine %d is there twice", i+1)
		case m.ShouldRun == nil:
			return fmt.Errorf("machine %d has no should_run", i+1)
		}
		seen[id] = true
	}
	return f.Azure.validate()
}

// Codes of the watch, besides ListRefused, RestartNeeded, AlarmFailed and
// ShutdownUnfit.
const (
	notRunning = "not_running"
	notSeen    = "azure_not_read"
	tooShort   = "time_too_short"
	tooLong    = "time_too_long"
)

// sight is one VM in one look. code is "" when it is well.
type sight struct {
	vm, code, power string
	left            time.Duration // until Azure turns it off
	err             error
}

func (s sight) String() string {
	if s.err != nil {
		return fmt.Sprintf("%s: %s (%v)", s.vm, s.code, s.err)
	}
	out := fmt.Sprintf("%s: %s, %s left", s.vm, s.power, s.left.Round(time.Minute))
	if s.left == 0 {
		out = fmt.Sprintf("%s: %s, no fitting daily shutdown", s.vm, s.power)
	}
	if s.code != "" {
		out += " (" + s.code + ")"
	}
	return out
}

type watcher struct {
	load  func() (WatchFile, error)
	first WatchFile // as it was at the start
	// see is the power state of a VM and its daily shutdown, "" when none fits.
	see   func(ctx context.Context, vmID string) (power, clock string, err error)
	alarm *alarm
	now   func() time.Time
	log   *slog.Logger

	starting map[string]time.Time // by cloud id: since when, until it runs
	said     map[string]bool      // nil before the first look
}

func newWatcher(f WatchFile, log *slog.Logger) (*watcher, error) {
	azure, err := newOnlooker(f.Azure)
	if err != nil {
		return nil, err
	}
	return &watcher{load: func() (WatchFile, error) { return loadWatch(watchPath) }, first: f, see: azure.see,
		alarm: &alarm{file: f.AlarmFile, http: newHTTP(requestTimeout)}, now: time.Now, log: log}, nil
}

// look asks Azure about every VM that should be on, all at once.
func (w *watcher) look(ctx context.Context, f WatchFile) []sight {
	ctx, cancel := context.WithTimeout(ctx, lookTime)
	defer cancel()
	var on []WatchedVM
	for _, m := range f.Machines {
		if *m.ShouldRun {
			on = append(on, m)
		}
	}
	out := make([]sight, len(on))
	clocks := make([]string, len(on))
	var reads sync.WaitGroup
	for i, m := range on {
		reads.Go(func() {
			out[i].vm = m.name()
			out[i].power, clocks[i], out[i].err = w.see(ctx, m.AzureID)
		})
	}
	reads.Wait()
	now := w.now()
	since := map[string]time.Time{}
	for i, m := range on {
		s := &out[i]
		id := strings.ToLower(m.AzureID)
		// Only a VM that runs ends its start: one that falls back begins no new one.
		began, was := w.starting[id]
		if !was && s.err == nil && s.power == cloudStarting {
			began, was = now, true
		}
		if was && (s.err != nil || s.power != cloudRunning) {
			since[id] = began
		}
		if clocks[i] != "" {
			s.left = nextAt(clocks[i], now).Sub(now)
		}
		switch {
		case s.err != nil:
			s.code = notSeen
		case s.power != cloudRunning && (s.power != cloudStarting || elapsed(began, now) > maxStarting):
			s.code = notRunning
		case clocks[i] == "":
			s.code = ShutdownUnfit
		case s.left < time.Duration(f.MinLeftS)*time.Second:
			s.code = tooShort
		case s.left > time.Duration(f.MaxLeftS)*time.Second:
			s.code = tooLong
		}
	}
	w.starting = since
	return out
}

// round looks once. The watcher outside hears of it only when all is well.
func (w *watcher) round(ctx context.Context) {
	said := map[string]bool{}
	say := func(code, vm string, more ...any) {
		key := code + " " + vm
		said[key] = true
		if !w.said[key] {
			w.log.Warn("not in order", append([]any{"code", code, "vm", vm}, more...)...)
		}
	}
	f, err := w.load()
	switch {
	case err != nil:
		say(ListRefused, "", "error", err)
	case f.Azure != w.first.Azure || f.AlarmFile != w.first.AlarmFile:
		say(RestartNeeded, "")
	default:
		sights := w.look(ctx, f)
		if ctx.Err() != nil {
			return // told to stop: what was cut off is no news
		}
		for _, s := range sights {
			if s.code != "" {
				say(s.code, s.vm, "saw", s.String())
			}
		}
		if len(said) == 0 {
			if err := w.alarm.ping(ctx, w.now()); err != nil {
				say(AlarmFailed, "", "error", err)
			}
		}
	}
	if w.alarm.failed { // until a request is taken
		said[AlarmFailed+" "] = true
	}
	for key := range w.said {
		if !said[key] {
			w.log.Info("in order again", "what", strings.TrimSpace(key))
		}
	}
	if len(said) == 0 && (w.said == nil || len(w.said) > 0) {
		w.log.Info("all is well", "machines", len(f.Machines))
	}
	w.said = said
}

// watchMain is `agentsmith keeper watch`.
func watchMain(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("agentsmith keeper watch", flag.ContinueOnError)
	once := flags.Bool("once", false, "look once, print what is there, and send nothing to the outside alarm")
	if err := cliutil.Parse(flags, args, stdout, stderr); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return cliutil.Usagef("%s", usage)
	}
	if !*once && os.Geteuid() == 0 {
		return cliutil.Usagef("the watch does not run as root: it needs no more than its own files")
	}
	f, err := loadWatch(watchPath)
	if errors.Is(err, os.ErrNotExist) {
		return cliutil.Errorf(cliutil.NotConfigured, "there is no list of machines (%s): the watch is off", watchPath)
	}
	if err != nil {
		return cliutil.Errorf(cliutil.CheckFailed, "%w", err)
	}
	log := slog.New(redact.NewHandler(slog.NewTextHandler(stderr, nil)))
	w, err := newWatcher(f, log)
	if err != nil {
		return cliutil.Errorf(cliutil.NotConfigured, "%w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *once {
		return w.once(ctx, f, stdout)
	}
	log.Info("watch started", "machines", len(f.Machines))
	every(ctx, watchEvery, func() { w.round(ctx) })
	return nil
}

func (w *watcher) once(ctx context.Context, f WatchFile, stdout io.Writer) error {
	bad := 0
	sights := w.look(ctx, f)
	for _, s := range sights {
		if s.code != "" {
			bad++
		}
		if _, err := fmt.Fprintln(stdout, s); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(stdout, "%d machines looked at, %d should be off.\n", len(sights), len(f.Machines)-len(sights)); err != nil {
		return err
	}
	var problems []string
	if bad > 0 {
		problems = append(problems, fmt.Sprintf("%d machines are not in order", bad))
	}
	if _, err := w.alarm.address(); err != nil {
		problems = append(problems, err.Error())
	}
	if len(problems) > 0 {
		return cliutil.Errorf(cliutil.CheckFailed, "%s", strings.Join(problems, "; "))
	}
	return nil
}
