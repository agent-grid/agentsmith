package serverupdate

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/agent-grid/agentsmith/internal/version"
)

func newer(a, b string) bool { return version.Compare(a, b) == version.Newer }

// want is what the server must be.
type want struct {
	program        string // SHA-256 of the file that must run
	version        string
	schema         int // at least; exactly with sameSchema; 0: not known
	sameSchema     bool
	machines, jobs int64
	sound          bool             // read the whole database, at the first right look and at the last
	online         map[string]int64 // agents that were online, and when each was last heard from before
	own            string           // this computer's own agent
	start          bool             // start it again while nothing runs
}

// watcher is one check of a server that was started.
type watcher struct {
	*round
	want
	pid    int // of the first right look
	dbv    int // the schema then
	heard  map[string]int64
	recent map[string]time.Duration
}

func (r *round) watcher(what want) *watcher {
	w := &watcher{round: r, want: what, heard: map[string]int64{}, recent: map[string]time.Duration{}}
	for id, at := range what.online {
		w.heard[id] = at
	}
	return w
}

// watch returns nil when the server became right within 10 minutes and then
// stayed right for 5, all within 20. Once it was right, a failed look only
// begins the 5 minutes again, unless it is the third in a row after the first
// 10 minutes. errStopped: the round was told to stop.
func (r *round) watch(what want) error {
	r.hook("check: before")
	w := r.watcher(what)
	began := r.Clock.Elapsed()
	var since time.Duration
	started := began
	right, ever, wrong := false, false, 0
	for {
		left := lastLook - (r.Clock.Elapsed() - began)
		err := w.once(!ever && what.sound, left)
		if err == nil && right && what.sound && r.Clock.Elapsed()-since >= stayGood {
			err = w.once(true, left)
		}
		if r.ctx.Err() != nil {
			return errStopped
		}
		now := r.Clock.Elapsed()
		if errors.As(err, &fatal{}) {
			return err
		}
		if err != nil {
			right = false
			wrong++
			if now-began > firstGood && (!ever || wrong >= wrongInRow) {
				return err
			}
			if what.start && errors.Is(err, errDown) && now-started >= startEvery {
				started = now
				ctx, cancel := r.must(2 * time.Minute)
				if err := r.Service.Start(ctx); err != nil {
					r.say("the server could not be started again: %v", err)
				}
				cancel()
			}
		} else {
			wrong = 0
			if !right {
				right, since = true, now
				if !ever {
					r.hook("check: right")
				}
				ever = true
			} else if now-since >= stayGood {
				r.hook("check: after")
				return nil
			}
		}
		if now-began >= lastLook {
			if err == nil {
				return errors.New("the server was not right for 5 minutes at a stretch within 20 minutes")
			}
			return fmt.Errorf("the server was not right for 5 minutes at a stretch within 20 minutes; the last fault: %w", err)
		}
		if r.Clock.Sleep(r.ctx, lookEvery) != nil {
			return errStopped
		}
	}
}

// well looks at the server that runs now, before anything is stopped: a fault
// that was there before must not be blamed on the new version, and a server that
// somebody stopped stays stopped. One right look within a minute is enough. It
// uses the rules of the check. This computer's own agent is asked for after the
// update only when it is online now, and "online" means that it reported within
// the last 30 seconds: so there is nothing to ask about it here.
func (r *round) well(program, version string) error {
	w := r.watcher(want{program: program, version: version})
	began := r.Clock.Elapsed()
	for {
		err := w.once(false, lookBefore)
		if r.ctx.Err() != nil {
			return errStopped
		}
		if err == nil || r.Clock.Elapsed()-began >= lookBefore {
			return err
		}
		if r.Clock.Sleep(r.ctx, lookEvery) != nil {
			return errStopped
		}
	}
}

// fatal is a fault that no later look can undo.
type fatal struct{ error }

var errDown = errors.New("the server does not run")

// once is one look, of at most limit.
func (w *watcher) once(sound bool, limit time.Duration) error {
	ctx, cancel := w.Clock.WithTimeout(w.ctx, min(max(limit, lookEvery), maxDown))
	defer cancel()
	pid, program, err := w.Service.Running(ctx)
	switch {
	case err != nil:
		return fmt.Errorf("the service can't be asked: %w", err)
	case w.pid != 0 && pid != w.pid:
		return fatal{errors.New("the server stopped or started again by itself")}
	case pid == 0:
		return errDown
	case program != w.program:
		return errors.New("the server runs another program than the one that was put in")
	}
	address, err := w.Data.Do(ctx, Request{Op: OpAddress})
	if err != nil {
		return err
	}
	look, err := w.Server.Look(ctx, address.Address)
	switch {
	case err != nil:
		return fmt.Errorf("the server does not answer: %w", err)
	case !look.Healthy:
		return errors.New("the server does not say that it is healthy")
	case look.Version != w.version:
		return errors.New("the server names another version than " + w.version)
	case !look.Page:
		return errors.New("the dashboard does not load")
	}
	if err := w.database(ctx); err != nil {
		return err
	}
	if sound { // last, because it reads the whole file
		out, err := w.Data.Do(ctx, Request{Op: OpInspect, Sound: true})
		if err != nil {
			return fmt.Errorf("the database can't be read: %w", err)
		}
		if out.Facts.Sound != "ok" {
			return fatal{errors.New("the database is not sound")}
		}
	}
	w.pid = pid
	return nil
}

func (w *watcher) database(ctx context.Context) error {
	out, err := w.Data.Do(ctx, Request{Op: OpInspect, Now: w.Clock.Now().Unix()})
	f := out.Facts
	switch {
	case err != nil:
		return fmt.Errorf("the database can't be read: %w", err)
	case f.Schema < w.schema, w.sameSchema && w.schema != 0 && f.Schema != w.schema, w.dbv != 0 && f.Schema != w.dbv:
		return fmt.Errorf("the database has schema %d", f.Schema)
	case f.Machines < w.machines || f.Jobs < w.jobs:
		return errors.New("the database has fewer machines or jobs than before")
	}
	if len(w.online) > 0 {
		now, back := w.Clock.Elapsed(), 0
		for _, a := range f.Agents {
			was, asked := w.heard[a.ID]
			if !asked {
				continue
			}
			if a.SeenAt != was {
				w.heard[a.ID], w.recent[a.ID] = a.SeenAt, now
			}
			if at, ok := w.recent[a.ID]; ok && now-at <= agentFresh {
				back++
			} else if a.ID == w.own {
				return errors.New("this computer's own agent does not report")
			}
		}
		if 2*back < len(w.online) {
			return fmt.Errorf("only %d of %d agents report again", back, len(w.online))
		}
	}
	w.dbv = f.Schema
	return nil
}
