package burst

import (
	"context"
	"time"
)

// callTimeout bounds each outside call. A pass holds its lock while it calls,
// so one call that never ended would stop every end time. It is well under
// startTimeout, so an unanswered create is over before its row is settled.
const callTimeout = 2 * time.Minute

// sweepTimeout is for a whole sweep, which makes many calls. No row waits
// for it.
const sweepTimeout = 10 * time.Minute

// reapTimeout is for a whole run of the reaper: when the cloud hangs, its
// result, and so what needs attention, must not wait for every delete.
const reapTimeout = 15 * time.Minute

// boundedCloud and boundedRunners give every call the engine makes its own
// deadline, and show every error to saw, which pauses burst for some. start
// says that the call is part of a start, so it is about a pool of now.
type boundedCloud struct {
	c   Cloud
	saw sawFunc
}

type sawFunc func(ctx context.Context, err error, start bool)

func (b boundedCloud) Create(ctx context.Context, vm VMSpec) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	err := b.c.Create(ctx, vm)
	b.saw(ctx, err, true)
	return err
}

func (b boundedCloud) Get(ctx context.Context, name string) (VM, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out, err := b.c.Get(ctx, name)
	b.saw(ctx, err, false)
	return out, err
}

func (b boundedCloud) Delete(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	err := b.c.Delete(ctx, name)
	b.saw(ctx, err, false)
	return err
}

func (b boundedCloud) List(ctx context.Context) ([]VM, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out, err := b.c.List(ctx)
	b.saw(ctx, err, false)
	return out, err
}

func (b boundedCloud) Sweep(ctx context.Context, live func(context.Context) (map[string]bool, error)) ([]string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, sweepTimeout)
	defer cancel()
	left, complete, err := b.c.Sweep(ctx, live)
	b.saw(ctx, err, false)
	return left, complete, err
}

type boundedRunners struct {
	r   Runners
	saw sawFunc
}

func (e *Engine) checkGroup(ctx context.Context, spec StartSpec) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	e.mu.Lock()
	saw := e.sawNow()
	e.mu.Unlock()
	id, err := e.CheckGroup(ctx, spec)
	saw(ctx, err, true)
	return id, err
}

func (b boundedRunners) MayStart(ctx context.Context, org string) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	err := b.r.MayStart(ctx, org)
	b.saw(ctx, err, true)
	return err
}

func (b boundedRunners) Register(ctx context.Context, spec RunnerSpec) (int64, string, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	id, jit, err := b.r.Register(ctx, spec)
	b.saw(ctx, err, true)
	return id, jit, err
}

func (b boundedRunners) List(ctx context.Context, org string) ([]Runner, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out, err := b.r.List(ctx, org)
	b.saw(ctx, err, false)
	return out, err
}

func (b boundedRunners) Get(ctx context.Context, org string, id int64) (Runner, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out, err := b.r.Get(ctx, org, id)
	b.saw(ctx, err, false)
	return out, err
}

func (b boundedRunners) Delete(ctx context.Context, org string, id int64) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	err := b.r.Delete(ctx, org, id)
	b.saw(ctx, err, false)
	return err
}
