package burst_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/burst"
	"github.com/agent-grid/agentsmith/internal/store"
)

// audit is every audit row as "actor action reason", with what belongs to a
// VM's name checked.
func (w *world) audit() (out []string) {
	w.t.Helper()
	rows, err := w.st.AuditLog(w.t.Context(), "")
	if err != nil {
		w.t.Fatal(err)
	}
	for _, r := range rows {
		var d struct {
			VM, Reason string
			NoVM       bool `json:"no_vm"`
		}
		if err := json.Unmarshal([]byte(r.Detail), &d); err != nil {
			w.t.Fatal(err)
		}
		if named := strings.Contains(r.Action, "vm") || r.Action == store.AuditBurstReap; named != strings.HasPrefix(d.VM, "asb-0123456789-") {
			w.t.Errorf("%s names the VM %q", r.Action, d.VM)
		}
		s := strings.TrimSpace(r.Actor + " " + r.Action + " " + d.Reason)
		if d.NoVM {
			s += " (no VM)"
		}
		out = append(out, s)
	}
	return out
}

const started = "server burst_vm_start overdue_job"

// breakAudit makes every write of an audit row fail, until fix.
func (w *world) breakAudit() (fix func()) {
	w.t.Helper()
	rename := func(from, to string) {
		if _, err := w.st.DB.Exec(`ALTER TABLE ` + from + ` RENAME TO ` + to); err != nil {
			w.t.Fatal(err)
		}
	}
	rename("audit_log", "broken")
	return func() { rename("broken", "audit_log") }
}

// Every event has one row, however many passes follow, and none repeats what
// the cloud or GitHub answered.
func TestAuditRows(t *testing.T) {
	const raw = "raw text of an answer"
	refusal := func(code string) error {
		return fmt.Errorf("%s: %w", raw, &burst.CloudError{Code: code, Definite: true})
	}
	down := fmt.Errorf("%s: %w", raw, &burst.CloudError{Code: burst.CloudUnavailable})
	for _, tc := range []struct {
		name string
		do   func(w *world)
		want []string
	}{
		{"one job", func(w *world) {
			w.mustStart()
			w.runner(true, true)
			w.mustPass(minute)
			w.jobDone()
		}, []string{started, "server burst_vm_deleted done"}},
		{"GitHub refuses", func(w *world) { w.registerErr = errors.Join(errors.New(raw), burst.ErrRunnerRefused); _, _ = w.start() },
			[]string{started, "server burst_vm_start_failed register_refused", "server burst_vm_deleted register_refused (no VM)"}},
		{"GitHub does not answer", func(w *world) { w.registerErr = errors.New(raw); _, _ = w.start() },
			[]string{started, "server burst_vm_start_failed register_failed", "server burst_vm_deleted register_failed (no VM)"}},
		{"GitHub takes too long", func(w *world) {
			w.onRegister = func() { w.mustPass(10 * minute) }
			_, _ = w.start()
		}, []string{started, "server burst_vm_start_failed register_timeout", "server burst_vm_deleted register_timeout (no VM)"}},
		{"the cloud refuses", func(w *world) { w.createErr = refusal(burst.CloudRefused); _, _ = w.start() },
			[]string{started, "server burst_vm_start_failed cloud_refused", "server burst_vm_deleted cloud_refused"}},
		{"the cloud does not answer", func(w *world) { w.createErr = down; _, _ = w.start(); w.mustPass(10 * minute) },
			[]string{started, "server burst_vm_start_failed create_timeout", "server burst_vm_deleted create_timeout"}},
		{"the VM fails", func(w *world) { w.mustStart(); w.failVMs() },
			[]string{started, "server burst_vm_start_failed provision_failed", "server burst_vm_deleted provision_failed"}},
		{"the runner never comes", func(w *world) { w.mustStart(); w.mustPass(10 * minute) },
			[]string{started, "server burst_vm_deleted boot_timeout"}},
		{"stopped before the create", func(w *world) {
			w.onRegister = func() { w.ctl.On = false }
			_, _ = w.start()
		}, []string{started, "server burst_vm_deleted cancelled (no VM)"}},
		{"quota", func(w *world) { w.createErr = refusal(burst.CloudQuota); _, _ = w.start() },
			[]string{started, "server burst_pause quota", "server burst_vm_start_failed cloud_quota", "server burst_vm_deleted cloud_quota"}},
		{"Delete all, twice, and Resume, twice", func(w *world) {
			w.mustStart()
			for range 2 {
				if err := w.e.DeleteAll(w.t.Context(), "dashboard"); err != nil {
					w.t.Fatal(err)
				}
			}
			w.mustPass(minute)
			w.resume()
			w.resume()
		}, []string{started, "dashboard burst_pause delete_all", "server burst_vm_deleted delete_all", "dashboard burst_resume"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			tc.do(w)
			for range 4 {
				w.mustPass(minute)
			}
			equal(t, "audit rows", w.audit(), tc.want...)
			rows, _ := w.st.AuditLog(t.Context(), "")
			if all := fmt.Sprint(rows); strings.Contains(all, raw) || strings.Contains(all, jitSecret) {
				t.Errorf("an answer or the config in %s", all)
			}
		})
	}
}

// failVMs: the cloud could not start them.
func (w *world) failVMs() {
	for name, vm := range w.vms {
		vm.State = burst.VMFailed
		w.vms[name] = vm
	}
}

// The reaper's row comes once for each VM and runner, not for each try, and
// only for a delete that is sent.
func TestAuditOfTheReaper(t *testing.T) {
	name := burst.VMName("0123456789", "0123456789ab")
	vmRow, runnerRow := "server burst_reaper_delete no_row", "server burst_reaper_delete no_row"
	for _, tc := range []struct {
		name  string
		setup func(*world)
		want  []string
	}{
		{"a VM and its runner", func(w *world) { w.addVM(name, w.clock); w.addRunner("acme", name, false) }, []string{vmRow, runnerRow}},
		{"a delete that is refused", func(w *world) { w.addVM(name, w.clock); w.deleteErr = errDown }, []string{vmRow}},
		{"a delete that does nothing", func(w *world) { w.addVM(name, w.clock); w.stuck = true }, []string{vmRow}},
		{"a busy runner", func(w *world) { w.addRunner("acme", name, true) }, nil},
		{"a runner that is gone at the read", func(w *world) {
			id := w.addRunner("acme", name, false)
			w.onGet = func(int64) { delete(w.runners, id) }
		}, nil},
		{"past its tag, with a live row", func(w *world) { w.insert(name, "acme", burst.Busy); w.addVM(name, w.clock) }, []string{"server burst_reaper_delete expired"}},
		{"a runner whose row is deleting", func(w *world) { w.insert(name, "acme", burst.Deleting); w.addRunner("acme", name, false) }, []string{"server burst_reaper_delete row_ended"}},
		{"a deleting row's own delete", func(w *world) { w.insert(name, "acme", burst.Deleting); w.addVM(name, w.clock); w.stuck = true }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			tc.setup(w)
			rows := func() (out []string) {
				for _, s := range w.audit() {
					if s != started { // of insert
						out = append(out, s)
					}
				}
				return out
			}
			for range 3 {
				_, _ = w.reap(minute)
				w.restart() // each run is a new process: the row is remembered
			}
			equal(t, "audit rows", rows(), tc.want...)
		})
	}
}

// Each VM and each runner has its own row, and it is there before the delete is
// sent: written afterwards, it is lost when the server stops in between.
func TestReaperWritesTheRowFirst(t *testing.T) {
	w := newWorld(t)
	for _, id := range []string{"0123456789ab", "0123456789cd"} {
		name := burst.VMName("0123456789", id)
		w.addVM(name, w.clock)
		w.addRunner("acme", name, false)
	}
	var rows []string
	w.onDelete = func() { rows = append(rows, fmt.Sprint(len(w.audit()))) }
	w.mustReap(minute)
	w.clean()
	equal(t, "rows at each delete", rows, "1", "2", "3", "4")
}

func TestAuditOfAStartHasTheSize(t *testing.T) {
	w := newWorld(t)
	w.mustStart()
	rows, err := w.st.AuditLog(t.Context(), "")
	if err != nil || len(rows) != 1 || !strings.Contains(rows[0].Detail, `"size":"size-1"`) {
		t.Errorf("%+v, %v", rows, err)
	}
}

// dying is a ledger whose process ends after n more writes of a VM.
type dying struct {
	*store.Store
	n *int
}

func (l dying) UpdateBurstVM(ctx context.Context, r burst.Row) (bool, error) {
	if *l.n == 0 {
		return false, errDown
	}
	*l.n--
	return l.Store.UpdateBurstVM(ctx, r)
}

// The server stops between an outside call and its row: the next process
// writes the row, once.
func TestAuditAfterAStop(t *testing.T) {
	t.Run("after the registration was refused", func(t *testing.T) {
		w := newWorld(t)
		w.registerErr = burst.ErrRunnerRefused
		w.e.Ledger = dying{w.st, new(int)}
		_, _ = w.start()
		w.restart()
		w.mustPass(minute)
		w.mustPass(minute)
		equal(t, "audit rows", w.audit(), started, "server burst_vm_deleted restart (no VM)")
	})
	t.Run("before the create was sent", func(t *testing.T) {
		w := newWorld(t)
		n := 1 // creating
		w.e.Ledger = dying{w.st, &n}
		_, _ = w.start()
		w.want(burst.Creating, "")
		w.restart()
		w.mustPass(minute)
		w.mustPass(minute)
		w.clean()
		equal(t, "audit rows", w.audit(), started, "server burst_vm_deleted restart (no VM)")
	})
	t.Run("after the cloud refused", func(t *testing.T) {
		w := newWorld(t)
		w.createErr = refusedVM
		n := 2 // creating, sent
		w.e.Ledger = dying{w.st, &n}
		_, _ = w.start()
		w.restart()
		for range 3 {
			w.mustPass(10 * minute)
		}
		equal(t, "audit rows", w.audit(), started, "server burst_vm_start_failed create_timeout", "server burst_vm_deleted create_timeout")
	})
	t.Run("after the VM was found gone", func(t *testing.T) {
		w := newWorld(t)
		w.mustStart()
		if err := w.e.DeleteAll(t.Context(), "cli"); err != nil {
			t.Fatal(err)
		}
		w.e.Ledger = dying{w.st, new(int)}
		if err := w.pass(minute); !errors.Is(err, errDown) {
			t.Fatal(err)
		}
		w.restart()
		w.mustPass(minute)
		equal(t, "audit rows", w.audit(), started, "cli burst_pause delete_all", "server burst_vm_deleted delete_all")
	})
	t.Run("after the reaper's delete", func(t *testing.T) {
		w := newWorld(t)
		w.addVM(burst.VMName("0123456789", "0123456789ab"), w.clock)
		w.deleteLost = true
		_, _ = w.reap(minute)
		w.restart()
		w.mustReap(minute)
		equal(t, "audit rows", w.audit(), "server burst_reaper_delete no_row")
	})
}

// While audit rows can't be written nothing starts, and everything that
// deletes goes on. The missing rows come later or their reason does.
func TestAuditThatCannotBeWritten(t *testing.T) {
	t.Run("no start", func(t *testing.T) {
		w := newWorld(t)
		defer w.breakAudit()()
		if _, err := w.start(); err == nil || len(w.calls) != 0 {
			t.Fatalf("%v, calls %v", err, w.calls)
		}
		if rows, err := w.st.LiveBurstVMs(t.Context()); err != nil || len(rows) != 0 {
			t.Fatalf("rows %v, %v", rows, err)
		}
	})
	for _, tc := range []struct {
		name string
		end  func(*world) error
		want []string
	}{
		{"a VM that failed", func(w *world) error { w.failVMs(); return w.pass(minute) }, []string{"server burst_vm_deleted provision_failed"}},
		{"end time", func(w *world) error { _ = w.pass(3 * 60 * minute); return errDown }, []string{"server burst_vm_deleted expired"}},
		{"Delete all", func(w *world) error { return w.e.DeleteAll(w.t.Context(), "dashboard") },
			[]string{"dashboard burst_pause delete_all", "server burst_vm_deleted delete_all"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.mustStart()
			fix := w.breakAudit()
			if err := tc.end(w); err == nil {
				t.Error("the missing row was not reported")
			}
			if len(w.vms) != 0 {
				t.Fatalf("the VM was kept; calls %v", w.calls)
			}
			// Without its row the VM is not deleted, so it still counts.
			if err := w.pass(minute); err == nil || w.row().State != burst.Deleting {
				t.Errorf("%v, row %+v", err, w.row())
			}
			fix()
			w.mustPass(minute)
			equal(t, "audit rows", w.audit(), append([]string{started}, tc.want...)...)
		})
	}
	t.Run("a registration that failed", func(t *testing.T) {
		w := newWorld(t)
		var fix func()
		w.registerErr, w.registered = errDown, true
		w.onRegister = func() { fix = w.breakAudit() }
		if _, err := w.start(); err == nil {
			t.Error("the missing row was not reported")
		}
		w.want(burst.Planned, burst.EndRegisterFailed) // it still counts for its pool
		_ = w.pass(minute)
		w.clean() // the runner goes all the same
		fix()
		w.mustPass(minute)
		equal(t, "audit rows", w.audit(), started, "server burst_vm_deleted register_failed (no VM)")
	})
	t.Run("the reaper", func(t *testing.T) {
		w := newWorld(t)
		name := burst.VMName("0123456789", "0123456789ab")
		w.addVM(name, w.clock)
		w.addRunner("acme", name, false)
		fix := w.breakAudit()
		if _, err := w.reap(minute); err == nil {
			t.Error("the missing rows were not reported")
		}
		w.clean()
		at := w.clock
		if _, err := w.reap(minute); err == nil {
			t.Error("still missing, and not reported")
		}
		fix()
		late, stop := context.WithCancel(t.Context())
		stop()
		_, _ = w.e.Reap(late, nil) // also by a run whose time is up
		equal(t, "audit rows", w.audit(), "server burst_reaper_delete no_row", "server burst_reaper_delete no_row")
		w.mustReap(minute)
		w.mustReap(minute)
		equal(t, "audit rows", w.audit(), "server burst_reaper_delete no_row", "server burst_reaper_delete no_row")
		if rows, _ := w.st.AuditLog(t.Context(), ""); !rows[0].At.Equal(at) {
			t.Errorf("dated %v, deleted at %v", rows[0].At, at)
		}
	})
	t.Run("the reaper deletes first", func(t *testing.T) {
		w := newWorld(t)
		first, second := burst.VMName("0123456789", "0123456789ab"), burst.VMName("0123456789", "0123456789cd")
		w.addVM(first, w.clock)
		fix := w.breakAudit()
		_, _ = w.reap(minute)
		fix()
		w.addVM(second, w.clock)
		w.e.Ledger = reapLedger{w.st, func(r burst.Removed) error {
			if _, left := w.vms[second]; left && r.Name == first {
				t.Error("a missing row was written before the deletes")
			}
			return nil
		}}
		w.mustReap(minute)
		equal(t, "audit rows", w.audit(), "server burst_reaper_delete no_row", "server burst_reaper_delete no_row")
	})
	for _, kind := range []string{burst.KindVM, burst.KindRunner} {
		t.Run("the reaper runs out of time: "+kind, func(t *testing.T) {
			w := newWorld(t)
			name := burst.VMName("0123456789", "0123456789ab")
			if kind == burst.KindVM {
				w.addVM(name, w.clock)
			} else {
				w.addRunner("acme", name, false)
			}
			ctx, cancel := context.WithCancel(t.Context())
			w.e.Ledger = reapLedger{w.st, func(burst.Removed) error { cancel(); return ctx.Err() }}
			if _, err := w.e.Reap(ctx, []string{"acme"}); err == nil || len(w.vms)+len(w.runners) != 1 {
				t.Fatalf("%v, calls %v", err, w.calls)
			}
			w.e.Ledger = w.st
			clear(w.vms) // someone else removes it
			clear(w.runners)
			if out := w.mustReap(minute); len(out.Deleted) != 0 {
				t.Errorf("reported as deleted by us: %v", out.Deleted)
			}
			equal(t, "audit rows", w.audit())
		})
	}
	t.Run("pause and Resume", func(t *testing.T) {
		w := newWorld(t)
		fix := w.breakAudit()
		_ = w.e.DeleteAll(t.Context(), "dashboard")
		if p, err := w.e.PauseState(t.Context()); err == nil || !p.Paused() {
			t.Fatalf("%+v, %v", p, err)
		}
		fix()
		w.mustPass(minute)
		w.wantPaused(burst.PauseDeleteAll)
		fix = w.breakAudit()
		if err := w.e.Resume(t.Context(), "dashboard", ""); err == nil {
			t.Error("Resume without its row")
		}
		w.wantPaused(burst.PauseDeleteAll)
		fix()
		w.resume()
		equal(t, "audit rows", w.audit(), "dashboard burst_pause delete_all", "dashboard burst_resume")
	})
}

// The list is stored before the first delete, one that failed is not, and one
// that can't be stored holds no delete back.
func TestReaperStoresTheList(t *testing.T) {
	w := newWorld(t)
	w.addVM(burst.VMName("0123456789", "0123456789ab"), w.clock)
	w.addVM("someone-elses", w.clock)
	var stored []int
	w.e.Ledger = listLedger{w.st, func(ctx context.Context, n int) error {
		if stored = append(stored, n); slices.Contains(w.calls, "delete vm") && len(stored) == 1 || ctx.Err() != nil {
			t.Error("stored after the delete, or not when the server stops")
		}
		return errDown
	}}
	if _, err := w.reap(minute); !errors.Is(err, errDown) || len(w.vms) != 1 {
		t.Errorf("%v, %d VMs left", err, len(w.vms))
	}
	w.cloudDown = true
	_, _ = w.reap(minute)
	w.cloudDown = false
	ctx, cancel := context.WithCancel(t.Context())
	w.onListVMs = cancel
	_, _ = w.e.Reap(ctx, nil)
	if !slices.Equal(stored, []int{1, 0}) {
		t.Errorf("stored %v", stored)
	}
}

type listLedger struct {
	*store.Store
	listed func(context.Context, int) error
}

func (l listLedger) BurstVMsListed(ctx context.Context, n int, _ time.Time) error {
	return l.listed(ctx, n)
}

// The clients change in the middle of a run or a start: the cloud's stays, and
// its credential, which is not in use any more, pauses nothing.
func TestClientsReplacedMeanwhile(t *testing.T) {
	refused := &burst.CloudError{Code: burst.CloudCredential, Definite: true}
	w, other := newWorld(t), newWorld(t)
	w.addVM(burst.VMName("0123456789", "0123456789ab"), w.clock)
	w.deleteErr = refused
	w.onListVMs = func() { w.e.UseClients(cloud{other}, github{w}, burst.Changed{Account: true}) }
	if _, err := w.reap(minute); err == nil || !slices.Contains(w.calls, "delete vm") || len(other.calls) != 0 {
		t.Errorf("%v, calls %v, in the new account %v", err, w.calls, other.calls)
	}
	if p, err := w.e.PauseState(t.Context()); err != nil || p.Paused() {
		t.Errorf("paused by the old credential: %+v %v", p, err)
	}

	// The row was deleted while the VM was being created, so nothing held the
	// account any more.
	w, other = newWorld(t), newWorld(t)
	w.onCreate = func() {
		if err := w.e.DeleteAll(t.Context(), "dashboard"); err != nil {
			t.Error(err)
		}
		r := w.row()
		r.State, r.StateAt, r.DeletedAt = burst.Deleted, w.clock, w.clock
		if ok, err := w.st.UpdateBurstVM(t.Context(), r); !ok || err != nil {
			t.Error(ok, err)
		}
		w.e.UseClients(cloud{other}, github{w}, burst.Changed{Account: true})
	}
	if _, err := w.start(); !errors.Is(err, burst.ErrNotStarted) || len(w.vms) != 0 || len(other.calls) != 0 {
		t.Errorf("%v, %d VMs left, in the new account %v", err, len(w.vms), other.calls)
	}
}

// reapLedger runs before for each audit row of the reaper, and fails with it.
type reapLedger struct {
	*store.Store
	before func(burst.Removed) error
}

func (l reapLedger) AuditBurstReap(ctx context.Context, r burst.Removed, at time.Time) error {
	if err := l.before(r); err != nil {
		return err
	}
	return l.Store.AuditBurstReap(ctx, r, at)
}

// The group is checked right before the registration: a VM that can't start for
// another reason costs none of its requests, and one that is refused is held
// with every other of its pool, before anything exists.
func TestGroupCheckComesLast(t *testing.T) {
	free := big
	free.USDPerHour = 0
	for name, tc := range map[string]struct {
		setup func(*world)
		spec  burst.StartSpec
	}{
		"paused":      {(*world).pause, big},
		"off":         {func(w *world) { w.ctl.On = false }, big},
		"backoff":     {func(w *world) { w.fail(big) }, big},
		"full":        {func(w *world) { w.ctl.MaxVMs = 0 }, big},
		"the reserve": {func(w *world) { w.reserve = true }, big},
		"no price":    {func(*world) {}, free},
	} {
		w := newWorld(t)
		tc.setup(w)
		w.groupChecks = 0
		if out := w.evaluate(minute, tc.spec); w.groupChecks != 0 || len(out.Held) != 1 {
			t.Errorf("%s: %d checks, %+v", name, w.groupChecks, out)
		}
	}
	for reason, refusal := range map[string]error{
		burst.HeldGroupOpen: fmt.Errorf("%w: it allows public repositories", burst.ErrGroupOpen),
		burst.HeldUnknown:   errDown,
	} {
		w := newWorld(t)
		w.groupErr = refusal
		w.clock = w.clock.Add(minute)
		out, err := w.e.Evaluate(t.Context(), w.sample(big, big, small))
		if !errors.Is(err, refusal) {
			t.Errorf("%s: %v", reason, err)
		}
		w.wantHeld(out, 0, reason, reason, reason)
		if w.groupChecks != 2 || len(w.calls) != 0 || len(w.audit()) != 0 {
			t.Errorf("%s: %d checks for two pools, calls %v, audit %v", reason, w.groupChecks, w.calls, w.audit())
		}
		w.wantPaused("")
	}
}

// A run that can't read the rows has still seen which runners are busy.
func TestReapMarksBusyRunnersWithoutTheRows(t *testing.T) {
	w := newWorld(t)
	name := burst.VMName("0123456789", "0123456789ab")
	id := w.addRunner("acme", name, false)
	w.dropErr = errDown
	_, _ = w.reap(0)
	w.runners[id] = burst.Runner{ID: id, Name: name, Online: true, Busy: true}
	w.dropErr = nil
	w.e.Ledger = noRows{w.st}
	if _, err := w.reap(minute); !errors.Is(err, errDown) {
		t.Fatal(err)
	}
	w.e.Ledger = w.st
	w.jobDone()
	equal(t, "deleted", removed(w.mustReap(minute)))
}

type noRows struct{ *store.Store }

func (noRows) LiveBurstVMs(context.Context) ([]burst.Row, error) { return nil, errDown }
