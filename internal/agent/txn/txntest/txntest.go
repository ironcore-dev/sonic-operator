// SPDX-License-Identifier: Apache-2.0

// Package txntest is the test suite every transaction table group driver
// (txn.Group) must pass. It runs the driver under the real engine and checks
// what a rollback depends on: the group is back exactly where it was after a
// crash at any point, also when the restore itself is interrupted, the saved
// configuration holds nothing unconfirmed, and state the group does not own
// is never touched.
//
// A crash is a panic out of the engine: the journal keeps the phase it had,
// and everything after it runs with a new engine and a new driver, as a
// restarted agent or the independent watchdog does.
package txntest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
)

// Switch is one disposable switch with state the group owns.
type Switch struct {
	// Open returns a new driver on this switch that shares no memory with
	// earlier ones.
	Open func(t *testing.T) txn.Group
	// Steps write the generation, in order, each through the same code a
	// SwitchConfig delivery uses. ctx is inside the transaction.
	Steps []func(ctx context.Context) error
	// Running and Saved return the running and the saved configuration
	// including the state of other writers.
	Running func(t *testing.T) string
	Saved   func(t *testing.T) string
	// Foreign changes running state the group does not own, as another
	// writer does while the transaction is in flight. It is called at most
	// once for a switch.
	Foreign func(t *testing.T)
	// Reboot makes the saved configuration the running one.
	Reboot func(t *testing.T)
	// FailAfter makes every backend operation after the next n fail, until
	// the returned function is called. It reports whether an operation
	// failed. The first operation that fails may take effect, as one whose
	// reply is lost does.
	FailAfter func(t *testing.T, n int) (stop func() (failed bool))
}

// limit stops the failure loops of a driver that never finishes.
const limit = 500

// clock is a boot clock the suite moves by hand.
type clock struct{ now txn.BootTime }

func (c *clock) Now() (txn.BootTime, error) { return c.now, nil }

// crash is the panic value of a simulated crash.
type crash struct{}

type run struct {
	sw    *Switch
	dir   string
	clock *clock
	group string
	// onPersist runs around the driver's Persist.
	beforePersist, afterPersist func()
}

// persistHook wraps a driver to crash around Persist.
type persistHook struct {
	txn.Group
	r *run
}

func (g persistHook) Persist(ctx context.Context) error {
	if g.r.beforePersist != nil {
		g.r.beforePersist()
	}
	err := g.Group.Persist(ctx)
	if g.r.afterPersist != nil {
		g.r.afterPersist()
	}
	return err
}

func newRun(t *testing.T, newSwitch func(t *testing.T) *Switch) *run {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return &run{sw: newSwitch(t), dir: dir, clock: &clock{now: txn.BootTime{ID: "boot-1", Seconds: 100}}}
}

// engine opens the journal with a new driver, without recovering it.
func (r *run) engine(t *testing.T) *txn.Engine {
	t.Helper()
	g := r.sw.Open(t)
	r.group = g.Name()
	// A negative settle time: the clock does not move by itself.
	e, err := txn.Open(r.dir, []txn.Group{persistHook{g, r}}, txn.Options{Clock: r.clock, ConfirmSettle: -1, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func (r *run) agent(t *testing.T) *txn.Engine {
	t.Helper()
	e := r.engine(t)
	if err := e.Recover(t.Context()); err != nil {
		t.Fatalf("recover: %v", err)
	}
	return e
}

// plan is generation n of the switch's steps. between runs before step i and,
// with i == len(Steps), after the last one.
func (r *run) plan(n int64, between func(i int)) txn.Plan {
	sum := sha256.Sum256([]byte("generation"))
	return txn.Plan{
		Generation: txn.Generation{UID: "switchconfig", Number: n, Digest: hex.EncodeToString(sum[:])},
		Groups:     []string{r.group},
		Apply: func(ctx context.Context) error {
			for i, step := range r.sw.Steps {
				between(i)
				if err := step(ctx); err != nil {
					return fmt.Errorf("step %d: %w", i, err)
				}
			}
			between(len(r.sw.Steps))
			return nil
		},
		Verify: func(context.Context) error { return nil },
	}
}

func nothing(int) {}

// crashes runs fn and reports whether it crashed.
func crashes(fn func()) (crashed bool) {
	defer func() {
		if v := recover(); v != nil {
			if _, ok := v.(crash); !ok {
				panic(v)
			}
			crashed = true
		}
	}()
	fn()
	return false
}

func (r *run) apply(t *testing.T, e *txn.Engine, n int64, conn string, want txn.Outcome) {
	t.Helper()
	report, err := e.Apply(t.Context(), r.plan(n, nothing), conn)
	if err != nil || report.Outcome != want {
		t.Fatalf("apply generation %d: %+v, %v; want %s", n, report, err, want)
	}
}

// state is the switch before the transaction.
type state struct{ running, saved string }

func (r *run) state(t *testing.T) state {
	t.Helper()
	return state{r.sw.Running(t), r.sw.Saved(t)}
}

func (r *run) check(t *testing.T, want state) {
	t.Helper()
	if got := r.sw.Running(t); got != want.running {
		t.Fatalf("running configuration not restored:\n got %s\nwant %s", got, want.running)
	}
	if got := r.sw.Saved(t); got != want.saved {
		t.Fatalf("saved configuration not restored:\n got %s\nwant %s", got, want.saved)
	}
}

// applies checks that the switch still accepts the generation after a
// rollback, so nothing is left behind that blocks the group.
func (r *run) applies(t *testing.T, e *txn.Engine) {
	t.Helper()
	r.apply(t, e, 2, "a", txn.OutcomeAwaitingConfirmation)
	r.apply(t, e, 2, "b", txn.OutcomeApplied)
}

// TestGroup runs the suite. newSwitch returns a fresh switch in the same
// state on every call.
func TestGroup(t *testing.T, newSwitch func(t *testing.T) *Switch) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, newSwitch func(t *testing.T) *Switch)
	}{
		{"persists only after confirmation", persistsOnlyAfterConfirmation},
		{"unconfirmed generation", unconfirmedGeneration},
		{"crash during apply", crashDuringApply},
		{"backend failure during apply", backendFailureDuringApply},
		{"crash during persist", crashDuringPersist},
		{"backend failure during persist", backendFailureDuringPersist},
		{"keeps what it does not own", keepsForeignState},
		{"restore is repeated until it succeeds", interruptedRestore},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, newSwitch) })
	}
}

func persistsOnlyAfterConfirmation(t *testing.T, newSwitch func(t *testing.T) *Switch) {
	r := newRun(t, newSwitch)
	e := r.agent(t)
	before := r.state(t)
	r.apply(t, e, 1, "a", txn.OutcomeAwaitingConfirmation)
	if r.sw.Running(t) == before.running {
		t.Fatal("the steps change nothing; the suite proves nothing")
	}
	if r.sw.Saved(t) != before.saved {
		t.Fatal("an unconfirmed generation reached the saved configuration")
	}
	running := r.sw.Running(t)
	r.apply(t, e, 1, "b", txn.OutcomeApplied)
	if r.sw.Running(t) != running {
		t.Fatal("persist changed the running configuration")
	}
	if r.sw.Saved(t) == before.saved {
		t.Fatal("a confirmed generation was not saved")
	}
	// Saved means it survives a reboot.
	r.sw.Reboot(t)
	if got := r.sw.Running(t); got != running {
		t.Fatalf("confirmed generation lost by a reboot:\n got %s\nwant %s", got, running)
	}
}

func unconfirmedGeneration(t *testing.T, newSwitch func(t *testing.T) *Switch) {
	for _, by := range []string{"agent", "watchdog", "restarted agent", "reboot"} {
		t.Run(by, func(t *testing.T) {
			r := newRun(t, newSwitch)
			e := r.agent(t)
			before := r.state(t)
			r.apply(t, e, 1, "a", txn.OutcomeAwaitingConfirmation)
			r.clock.now.Seconds += (txn.DefaultDeadline + txn.WatchdogGrace).Seconds()
			switch by {
			case "agent":
				if done, err := e.Expire(t.Context()); !done || err != nil {
					t.Fatal(done, err)
				}
			case "watchdog":
				if done, err := r.engine(t).Watch(t.Context()); !done || err != nil {
					t.Fatal(done, err)
				}
			case "reboot":
				r.sw.Reboot(t)
				r.clock.now = txn.BootTime{ID: "boot-2", Seconds: 10}
			}
			e = r.agent(t)
			r.check(t, before)
			r.applies(t, e)
		})
	}
}

func crashDuringApply(t *testing.T, newSwitch func(t *testing.T) *Switch) {
	for at := 0; ; at++ {
		r := newRun(t, newSwitch)
		if at > len(r.sw.Steps) {
			break
		}
		for _, by := range []string{"restarted agent", "watchdog"} {
			t.Run(fmt.Sprintf("before step %d/%s", at, by), func(t *testing.T) {
				r := newRun(t, newSwitch)
				e := r.agent(t)
				before := r.state(t)
				if !crashes(func() {
					_, _ = e.Apply(t.Context(), r.plan(1, func(i int) {
						if i == at {
							panic(crash{})
						}
					}), "a")
				}) {
					t.Fatal("did not crash")
				}
				if by == "watchdog" {
					r.clock.now.Seconds += (txn.DefaultDeadline + txn.WatchdogGrace).Seconds()
					if done, err := r.engine(t).Watch(t.Context()); !done || err != nil {
						t.Fatal(done, err)
					}
				}
				e = r.agent(t)
				r.check(t, before)
				r.applies(t, e)
			})
		}
	}
}

func backendFailureDuringApply(t *testing.T, newSwitch func(t *testing.T) *Switch) {
	// The backend fails after n operations, for every n until the whole
	// generation is applied, and the rollback the agent then tries fails
	// too. So every state a single step can leave behind is restored.
	for n := 0; ; n++ {
		if n == limit {
			t.Fatalf("the generation still fails after %d operations", limit)
		}
		r := newRun(t, newSwitch)
		e := r.agent(t)
		before := r.state(t)
		stop := r.sw.FailAfter(t, n)
		report, err := e.Apply(t.Context(), r.plan(1, nothing), "a")
		if !stop() {
			if err != nil || report.Outcome != txn.OutcomeAwaitingConfirmation {
				t.Fatalf("apply: %+v, %v", report, err)
			}
			return
		}
		if err == nil && report.Outcome != txn.OutcomeRolledBack {
			t.Fatalf("operation %d failed, but the generation was reported %s", n+1, report.Outcome)
		}
		e = r.agent(t)
		r.check(t, before)
		r.applies(t, e)
	}
}

func crashDuringPersist(t *testing.T, newSwitch func(t *testing.T) *Switch) {
	for _, point := range []string{"before", "after"} {
		t.Run(point, func(t *testing.T) {
			r := newRun(t, newSwitch)
			e := r.agent(t)
			before := r.state(t)
			r.apply(t, e, 1, "a", txn.OutcomeAwaitingConfirmation)
			hook := func() { panic(crash{}) }
			if point == "before" {
				r.beforePersist = hook
			} else {
				r.afterPersist = hook
			}
			if !crashes(func() { _, _ = e.Apply(t.Context(), r.plan(1, nothing), "b") }) {
				t.Fatal("did not crash")
			}
			r.beforePersist, r.afterPersist = nil, nil
			e = r.agent(t)
			r.check(t, before)
			r.applies(t, e)
		})
	}
}

func backendFailureDuringPersist(t *testing.T, newSwitch func(t *testing.T) *Switch) {
	// A save that failed must not be reported as applied: the generation
	// would be lost by the next reboot.
	for n := 0; ; n++ {
		if n == limit {
			t.Fatalf("the confirmation still fails after %d operations", limit)
		}
		r := newRun(t, newSwitch)
		e := r.agent(t)
		before := r.state(t)
		r.apply(t, e, 1, "a", txn.OutcomeAwaitingConfirmation)
		stop := r.sw.FailAfter(t, n)
		report, err := e.Apply(t.Context(), r.plan(1, nothing), "b")
		if !stop() {
			if err != nil || report.Outcome != txn.OutcomeApplied {
				t.Fatalf("confirm: %+v, %v", report, err)
			}
			if n == 0 {
				t.Fatal("no operation of persist was made to fail")
			}
			return
		}
		if report.Outcome == txn.OutcomeApplied {
			t.Fatalf("operation %d of persist failed, but the generation was reported applied", n+1)
		}
		e = r.agent(t)
		r.check(t, before)
		r.applies(t, e)
	}
}

func keepsForeignState(t *testing.T, newSwitch func(t *testing.T) *Switch) {
	for _, persisted := range []bool{false, true} {
		t.Run(fmt.Sprintf("persisted=%v", persisted), func(t *testing.T) { keepsForeign(t, newSwitch, persisted) })
	}
}

func keepsForeign(t *testing.T, newSwitch func(t *testing.T) *Switch, persisted bool) {
	// The state another writer alone produces.
	r := newRun(t, newSwitch)
	r.sw.Foreign(t)
	want := r.sw.Running(t)

	r = newRun(t, newSwitch)
	e := r.agent(t)
	saved := r.sw.Saved(t)
	r.apply(t, e, 1, "a", txn.OutcomeAwaitingConfirmation)
	r.sw.Foreign(t)
	if persisted {
		r.afterPersist = func() { panic(crash{}) }
		if !crashes(func() { _, _ = e.Apply(t.Context(), r.plan(1, nothing), "b") }) {
			t.Fatal("did not crash")
		}
		r.afterPersist = nil
		r.agent(t)
	} else {
		r.clock.now.Seconds += txn.DefaultDeadline.Seconds()
		if done, err := e.Expire(t.Context()); !done || err != nil {
			t.Fatal(done, err)
		}
	}
	if got := r.sw.Running(t); got != want {
		t.Fatalf("rollback changed state of another writer:\n got %s\nwant %s", got, want)
	}
	// Once the generation was saved, undoing that may save the running
	// configuration with it.
	if !persisted && r.sw.Saved(t) != saved {
		t.Fatal("rollback saved a running change of another writer that nobody saved")
	}
}

func interruptedRestore(t *testing.T, newSwitch func(t *testing.T) *Switch) {
	// The restore fails after n operations, for every n until it has
	// enough to finish. Each failure is followed by a new driver.
	for _, persisted := range []bool{false, true} {
		t.Run(fmt.Sprintf("persisted=%v", persisted), func(t *testing.T) {
			for n := 0; ; n++ {
				if n == limit {
					t.Fatalf("the restore still fails after %d operations", limit)
				}
				r := newRun(t, newSwitch)
				e := r.agent(t)
				before := r.state(t)
				r.apply(t, e, 1, "a", txn.OutcomeAwaitingConfirmation)
				if persisted {
					r.afterPersist = func() { panic(crash{}) }
					if !crashes(func() { _, _ = e.Apply(t.Context(), r.plan(1, nothing), "b") }) {
						t.Fatal("did not crash")
					}
					r.afterPersist = nil
				}
				e = r.engine(t)
				stop := r.sw.FailAfter(t, n)
				err := e.Recover(t.Context())
				failed := stop()
				if failed && err == nil {
					t.Fatalf("operation %d failed, but the restore reported success", n+1)
				}
				if !failed && err != nil {
					t.Fatalf("restore: %v", err)
				}
				if err != nil && !errors.Is(e.Guard(t.Context()), txn.ErrNotRecovered) {
					t.Fatal("writes are not frozen although the restore is incomplete")
				}
				e = r.agent(t)
				r.check(t, before)
				if !failed {
					r.applies(t, e)
					if n == 0 {
						t.Fatal("no operation of the restore was made to fail")
					}
					return
				}
			}
		})
	}
}
