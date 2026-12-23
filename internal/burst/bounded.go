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
// deadline.
type boundedCloud struct{ c Cloud }

func (b boundedCloud) Create(ctx context.Context, vm VMSpec) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return b.c.Create(ctx, vm)
}

func (b boundedCloud) Get(ctx context.Context, name string) (VM, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return b.c.Get(ctx, name)
}

func (b boundedCloud) Delete(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return b.c.Delete(ctx, name)
}

func (b boundedCloud) List(ctx context.Context) ([]VM, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return b.c.List(ctx)
}

func (b boundedCloud) Sweep(ctx context.Context, live func(context.Context) (map[string]bool, error)) ([]string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, sweepTimeout)
	defer cancel()
	return b.c.Sweep(ctx, live)
}

type boundedRunners struct{ r Runners }

func (b boundedRunners) MayStart(ctx context.Context, org string) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return b.r.MayStart(ctx, org)
}

func (b boundedRunners) Register(ctx context.Context, spec RunnerSpec) (int64, string, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return b.r.Register(ctx, spec)
}

func (b boundedRunners) List(ctx context.Context, org string) ([]Runner, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return b.r.List(ctx, org)
}

func (b boundedRunners) Get(ctx context.Context, org string, id int64) (Runner, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return b.r.Get(ctx, org, id)
}

func (b boundedRunners) Delete(ctx context.Context, org string, id int64) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return b.r.Delete(ctx, org, id)
}
