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

// watch returns nil when the server became right within 10 minutes and then
// stayed right for 5. errStopped: the round was told to stop.
func (r *round) watch(what want) error {
	r.hook("check: before")
	w := &watcher{round: r, want: what, heard: map[string]int64{}, recent: map[string]time.Duration{}}
	for id, at := range what.online {
		w.heard[id] = at
	}
	began := r.Clock.Elapsed()
	var since time.Duration
	right := false
	for {
		err := w.once(!right && what.sound)
		if r.ctx.Err() != nil {
			return errStopped
		}
		now := r.Clock.Elapsed()
		var over fatal
		switch {
		case errors.As(err, &over):
			return err
		case err != nil && now-began > firstGood:
			return err
		case err != nil:
			right = false
		case !right:
			right, since = true, now
			r.hook("check: right")
		case now-since >= stayGood:
			if what.sound {
				if err := w.once(true); err != nil {
					return err
				}
			}
			r.hook("check: after")
			return nil
		}
		if r.Clock.Sleep(r.ctx, lookEvery) != nil {
			return errStopped
		}
	}
}

// fatal is a fault that no later look can undo.
type fatal struct{ error }

func (w *watcher) once(sound bool) error {
	ctx, cancel := w.Clock.WithTimeout(w.ctx, maxDown)
	defer cancel()
	pid, program, err := w.Service.Running(ctx)
	switch {
	case err != nil:
		return fmt.Errorf("the service can't be asked: %w", err)
	case w.pid != 0 && pid != w.pid:
		return fatal{errors.New("the server stopped or started again by itself")}
	case pid == 0:
		return errors.New("the server does not run")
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
			return errors.New("the database is not sound")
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
