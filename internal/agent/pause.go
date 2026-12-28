package agent

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/host"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/pause"
)

const (
	// pauseLimit is how long the command may take to answer. It is shorter
	// than the time between two heartbeats.
	pauseLimit = 5 * time.Second
	// pauseEvery is the time between two calls while no pause is open. With an
	// open one, or without a clear answer, every heartbeat asks.
	pauseEvery = time.Minute
	// pauseKeep is how old an answer may be and still be reported.
	pauseKeep = pauseEvery + 30*time.Second
	// pauseStatus is the only thing the agent ever asks. It needs no key.
	pauseStatus    = `{"v":1,"do":"status"}`
	maxPauseAnswer = 64 << 10
)

// pauseWatch asks the root command agentsmith-pause how things are (SPEC.md
// §3.10 "What the agent reports"). It asks beside the heartbeat, which never
// waits for it, and one call at a time.
type pauseWatch struct {
	path   string // of the command
	boot   string // the agent's own
	limit  time.Duration
	ask    func() (out []byte, exit int, err error) // returns when the call has ended
	uptime func() (uint64, error)

	mu     sync.Mutex
	since  time.Time // when the call that runs began; zero without one
	last   api.PauseLook
	lastAt time.Time // when that look began; zero before the first
}

func newPauseWatch(boot string) *pauseWatch {
	return &pauseWatch{path: pause.Path, boot: boot, limit: pauseLimit, ask: askPause, uptime: host.Uptime}
}

// askPause runs the command through the one sudo rule that the machine's owner
// made for it. The call is never killed: it is root's, so the agent can't, and
// ending sudo alone would leave the command running beside the next call.
func askPause() ([]byte, int, error) {
	var out capped
	cmd := pauseCommand(&out)
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		err = nil
	}
	if err != nil {
		return nil, 0, err
	}
	return out.data, cmd.ProcessState.ExitCode(), nil
}

func pauseCommand(out io.Writer) *exec.Cmd {
	cmd := exec.Command("/usr/bin/sudo", "-n", pause.Path)
	cmd.Env, cmd.Dir = []string{"LC_ALL=C"}, "/"
	cmd.Stdin, cmd.Stdout = strings.NewReader(pauseStatus), out // stderr goes nowhere
	return cmd
}

// capped keeps one byte more than an answer may have, and drops the rest, so
// that the command never waits for a reader.
type capped struct{ data []byte }

func (c *capped) Write(p []byte) (int, error) {
	c.data = append(c.data, p[:min(len(p), maxPauseAnswer+1-len(c.data))]...)
	return len(p), nil
}

// start begins a look, unless the last call still runs or its answer will do.
func (w *pauseWatch) start() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.since.IsZero() {
		return
	}
	began := time.Now()
	if _, err := os.Lstat(w.path); err != nil {
		look := api.PauseLook{State: api.PauseNoCommand}
		if !errors.Is(err, os.ErrNotExist) {
			look = pauseUnknown(api.PauseFailed)
		}
		w.keep(look, began, w.up())
		return
	}
	if w.last.State == api.PauseIdle && began.Sub(w.lastAt) < pauseEvery {
		return
	}
	w.since = began
	go func() {
		up := w.up()
		out, exit, err := w.ask()
		look := readPause(out, exit, err)
		w.mu.Lock()
		defer w.mu.Unlock()
		if time.Since(began) > w.limit {
			look = pauseUnknown(api.PauseTimeout) // it was reported as that already
		}
		w.keep(look, began, up)
		w.since = time.Time{}
	}()
}

func (w *pauseWatch) up() int64 {
	up, err := w.uptime()
	if err != nil {
		return 0
	}
	return int64(min(up, 1<<40))
}

// keep stores a look; the caller holds the lock. An answer from another boot
// than the agent's own is not one about this machine as it is.
func (w *pauseWatch) keep(look api.PauseLook, at time.Time, up int64) {
	if look.Boot != "" && look.Boot != w.boot {
		look = pauseUnknown(api.PauseBadAnswer)
	}
	if look.State == api.PauseUnknown && (w.last.State != look.State || w.last.Reason != look.Reason) {
		log.Printf("local pause: no status (%s)", look.Reason)
	}
	look.Boot, look.UptimeS = w.boot, up
	w.last, w.lastAt = look.Checked(), at
}

// report is what the heartbeat sent at now says: the last look, or why there
// is none. It never waits.
func (w *pauseWatch) report(now time.Time) *api.PauseLook {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	fresh := time.Now()
	look, at := w.last, w.lastAt
	switch {
	case !w.since.IsZero() && fresh.Sub(w.since) > w.limit:
		look, at = pauseUnknown(api.PauseTimeout), fresh
	case at.IsZero() || fresh.Sub(at) > pauseKeep:
		look, at = pauseUnknown(api.PausePending), fresh
	}
	if at == fresh {
		look.Boot, look.UptimeS = w.boot, w.up()
		look = look.Checked()
	}
	// By the clock that never jumps, so that at and sent_at fit together.
	look.At = now.Add(at.Sub(now)).UTC()
	return &look
}

func pauseUnknown(reason string) api.PauseLook {
	return api.PauseLook{State: api.PauseUnknown, Reason: reason}
}

// readPause reads the command's answer. Nothing but known values gets out of
// here, and whatever is in doubt is unknown.
func readPause(out []byte, exit int, err error) api.PauseLook {
	if err != nil || len(out) == 0 {
		return pauseUnknown(api.PauseFailed)
	}
	var a struct {
		V         int    `json:"v"`
		State     string `json:"state"`
		Code      string `json:"code"`
		ID        string `json:"id"`
		Boot      string `json:"boot"`
		FrozenFor int64  `json:"frozen_for"`
		// A command that is older than these leaves them out.
		UndoingFor         int64           `json:"undoing_for"`
		Killed             string          `json:"killed"`
		KilledAgo          int64           `json:"killed_ago"`
		KilledAtUnreliable time.Time       `json:"killed_at_unreliable"`
		Last               *api.PauseEnded `json:"last"`
	}
	// It exits 0 only without a code, and 1 with one.
	if len(out) > maxPauseAnswer || json.Unmarshal(out, &a) != nil || a.V != 1 ||
		exit != 0 && exit != 1 || (exit == 0) != (a.Code == "") {
		return pauseUnknown(api.PauseBadAnswer)
	}
	look := api.PauseLook{State: a.State, Code: a.Code, ID: a.ID, Boot: a.Boot, FrozenFor: a.FrozenFor, UndoingFor: a.UndoingFor,
		Killed: a.Killed, KilledAgo: a.KilledAgo, KilledAtUnreliable: a.KilledAtUnreliable, Last: a.Last}
	if a.State == "" && a.Code != "" {
		look.State, look.Reason = api.PauseUnknown, api.PauseNoState
		return look
	}
	switch a.State {
	case api.PauseIdle, api.PausePaused, api.PauseSealed, api.PauseUndoing:
	default: // also the states that only the agent gives
		return pauseUnknown(api.PauseBadAnswer)
	}
	if a.Boot == "" {
		return pauseUnknown(api.PauseBadAnswer)
	}
	return look
}
