// SPDX-License-Identifier: Apache-2.0

// Package txn is the agent's transaction engine. Every generation it applies
// runs the same sequence: snapshot the table groups it touches, journal the
// intent (fsynced), arm the watchdog, apply, verify, confirm, persist and
// report. A generation that is not confirmed before its deadline on the
// boot-relative clock is restored from its snapshot. An entry that never
// reached persist is rolled back when the agent starts, and a generation that
// was rolled back, or that the agent crashed on twice, is latched as failed
// and not attempted again until the generation changes.
//
// Restore is per table group (Group). CONFIG_DB is not transactional, so the
// engine only owns the sequence; each group owns how its state is captured
// and put back.
package txn

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var (
	// ErrBusy means a different generation is in flight and has not reached
	// its deadline.
	ErrBusy = errors.New("another generation is in flight")
	// ErrPending is returned by Guard while a transaction is in flight.
	// Writes outside the transaction are frozen until it is confirmed or
	// rolled back, so a rollback cannot undo them or be undone by them.
	ErrPending = errors.New("a SwitchConfig transaction is in flight; other writes wait until it is confirmed or rolled back")
	// ErrNotRecovered means Recover has not completed since Open.
	ErrNotRecovered = errors.New("transaction journal not recovered yet")
	// ErrNotInFlight is returned by Confirm when the generation is not the
	// one in flight.
	ErrNotInFlight = errors.New("generation is not in flight")
	// ErrNotReady marks an apply failure that is not a property of the
	// generation: the switch was not ready for an entry yet (a lock held by
	// another writer past the apply time, an artifact operation that
	// started meanwhile, a data-plane route that is down), and nothing of
	// that entry was written. The generation is rolled back as after any
	// failed apply, but latched only once this has happened MaxNotReady
	// times, so that the next delivery applies it again.
	ErrNotReady = errors.New("the switch is not ready for the generation yet")
)

// DefaultDeadline is the commit-confirm deadline of a generation whose table
// groups declare no longer one.
const DefaultDeadline = 60 * time.Second

// DefaultMaxCrashes is how many agent restarts, or interrupted requests,
// hit one generation before it is latched as failed.
const DefaultMaxCrashes = 2

// DefaultMaxNotReady is how many applies of one generation may fail with
// ErrNotReady before it is latched as failed. Restarts and interrupted
// requests of the same generation count towards it too.
const DefaultMaxNotReady = 5

// DefaultConfirmSettle is how long after verification a confirmation is
// refused as too early, so that a change whose effect on the management path
// shows a little later is not confirmed before the effect.
const DefaultConfirmSettle = 5 * time.Second

// reasonDeadline is the rollback reason of a generation that was not
// confirmed in time.
const reasonDeadline = "deadline expired before confirmation"

// rollbackTimeout bounds a rollback that runs after the caller's request
// was cancelled.
const rollbackTimeout = 2 * time.Minute

var groupName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// Group is the driver of one table group.
type Group interface {
	// Name is the stable table group name recorded in the journal.
	Name() string
	// Deadline is the commit-confirm deadline this group needs. Zero means
	// DefaultDeadline. Only groups with a slow apply (breakout, config
	// reload) declare a longer one.
	Deadline() time.Duration
	// Snapshot captures the owned keys and the saved configuration, so that
	// Restore can put them back.
	Snapshot(ctx context.Context) ([]byte, error)
	// Persist makes the running configuration of this group the saved one.
	// The engine calls it only after confirmation; Apply must not persist.
	Persist(ctx context.Context) error
	// Restore puts the group back to the snapshot: the running state and
	// the saved configuration. The engine does not persist after it. It
	// must be idempotent: it is repeated until it succeeds, also after a
	// restart.
	Restore(ctx context.Context, snapshot []byte) error
}

// Watchdog is the independent rollback watchdog. The engine refuses to
// apply when it is not ready.
type Watchdog interface {
	Ready(ctx context.Context) error
	Arm(ctx context.Context, e Entry) error
	Disarm(ctx context.Context, id string) error
}

// Plan is one generation to apply.
type Plan struct {
	Generation Generation
	// Groups are the table groups the generation writes, in apply order.
	// They are restored in reverse order.
	Groups []string
	// Apply writes the generation. It runs with a context that IsWithin
	// reports as inside the transaction, so it passes Guard.
	Apply func(ctx context.Context) error
	// Verify checks that the runtime state reflects the generation. It
	// runs after Apply and again when a confirmation arrives.
	Verify func(ctx context.Context) error
}

// Outcome is what a call did with a generation.
type Outcome string

const (
	// OutcomeApplied: confirmed and persisted.
	OutcomeApplied Outcome = "Applied"
	// OutcomeAwaitingConfirmation: applied and verified; it is rolled back
	// unless confirmed over a different connection before the deadline.
	OutcomeAwaitingConfirmation Outcome = "AwaitingConfirmation"
	// OutcomeRolledBack: the generation was rolled back, now or earlier,
	// and is latched as failed.
	OutcomeRolledBack Outcome = "RolledBack"
)

// Report is the result of Apply.
type Report struct {
	Outcome     Outcome
	Generation  Generation
	Transaction string
	Reason      string
	// Remaining is the time left until the deadline when awaiting
	// confirmation.
	Remaining time.Duration
}

// Options configure an Engine.
type Options struct {
	// Deadline overrides DefaultDeadline for groups that declare none.
	Deadline time.Duration
	// ConfirmWindow is the part of the deadline reserved for confirmation:
	// apply and verify must finish before deadline-ConfirmWindow.
	// Default: a quarter of the deadline.
	ConfirmWindow time.Duration
	// ConfirmSettle is how long after verification a confirmation is
	// refused as too early. Default DefaultConfirmSettle; it is capped at
	// half the confirm window, so that confirmation stays possible.
	ConfirmSettle time.Duration
	// MaxCrashes overrides DefaultMaxCrashes.
	MaxCrashes int
	// MaxNotReady overrides DefaultMaxNotReady.
	MaxNotReady int
	Clock       Clock
	Watchdog    Watchdog
	// Confirm, if set, confirms synchronously after verify (for example by
	// writing status over a fresh API connection). It is retried until the
	// deadline. Without it, a confirmation is a repeated Apply of the same
	// generation over a different connection.
	Confirm func(ctx context.Context, g Generation) error
	Logf    func(format string, args ...any)
}

// Status is the journaled state, for reporting.
type Status struct {
	Applied *Generation
	Failed  *Failure
	Entry   *Entry
}

// Engine runs transactions against one journal directory.
type Engine struct {
	store  store
	groups map[string]Group
	opts   Options

	mu        sync.Mutex
	recovered atomic.Bool
	pending   atomic.Bool

	curMu sync.Mutex
	cur   *Entry
	wake  chan struct{}
}

// Open validates the journal directory and the journal. It does not recover;
// call Recover before serving writes.
func Open(dir string, groups []Group, opts Options) (*Engine, error) {
	if err := secureDir(dir); err != nil {
		return nil, err
	}
	e := &Engine{store: store{dir: filepath.Clean(dir)}, groups: map[string]Group{}, opts: opts, wake: make(chan struct{}, 1)}
	for _, g := range groups {
		if g == nil || !groupName.MatchString(g.Name()) || e.groups[g.Name()] != nil {
			return nil, fmt.Errorf("invalid or duplicate table group")
		}
		e.groups[g.Name()] = g
	}
	if e.opts.Deadline <= 0 {
		e.opts.Deadline = DefaultDeadline
	}
	if e.opts.MaxCrashes <= 0 {
		e.opts.MaxCrashes = DefaultMaxCrashes
	}
	if e.opts.MaxNotReady <= 0 {
		e.opts.MaxNotReady = DefaultMaxNotReady
	}
	if e.opts.ConfirmSettle == 0 {
		e.opts.ConfirmSettle = DefaultConfirmSettle
	}
	if e.opts.Clock == nil {
		e.opts.Clock = SystemClock{}
	}
	if e.opts.Logf == nil {
		e.opts.Logf = log.Printf
	}
	st, err := e.store.load()
	if err != nil {
		return nil, err
	}
	if st.Entry != nil {
		for _, g := range st.Entry.Groups {
			if e.groups[g] == nil {
				return nil, fmt.Errorf("journaled transaction uses unknown table group %q; restore refused", g)
			}
		}
	}
	e.setCurrent(st.Entry)
	return e, nil
}

type withinKey struct{}

// Within marks ctx as running inside the engine's own transaction.
func Within(ctx context.Context) context.Context { return context.WithValue(ctx, withinKey{}, true) }

// IsWithin reports whether ctx runs inside the engine's own transaction.
func IsWithin(ctx context.Context) bool { v, _ := ctx.Value(withinKey{}).(bool); return v }

// Guard returns ErrPending while a transaction is in flight, unless ctx runs
// inside it. Writers outside the engine call it before writing.
func (e *Engine) Guard(ctx context.Context) error {
	if e == nil || IsWithin(ctx) {
		return nil
	}
	if !e.recovered.Load() {
		return ErrNotRecovered
	}
	if e.pending.Load() {
		return ErrPending
	}
	return nil
}

func (e *Engine) setCurrent(ent *Entry) {
	e.curMu.Lock()
	if ent != nil {
		c := *ent
		e.cur = &c
	} else {
		e.cur = nil
	}
	e.curMu.Unlock()
	e.pending.Store(ent != nil)
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func (e *Engine) current() *Entry {
	e.curMu.Lock()
	defer e.curMu.Unlock()
	if e.cur == nil {
		return nil
	}
	c := *e.cur
	return &c
}

// lock takes the in-process mutex and the journal directory flock, so that
// an independent watchdog process using the same journal is excluded too.
func (e *Engine) lock(ctx context.Context) (func(), error) {
	for !e.mu.TryLock() {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
	f, err := os.OpenFile(filepath.Join(e.store.dir, lockFile), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		e.mu.Unlock()
		return nil, fmt.Errorf("transaction journal lock: %w", err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			e.mu.Unlock()
			return nil, fmt.Errorf("transaction journal lock: %w", err)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			e.mu.Unlock()
			return nil, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		e.mu.Unlock()
	}, nil
}

func (e *Engine) save(st *state) error {
	if err := e.store.save(st); err != nil {
		return err
	}
	e.setCurrent(st.Entry)
	return nil
}

func newID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand unavailable")
	}
	return hex.EncodeToString(b)
}

// deadline returns the commit-confirm deadline of a set of groups.
func (e *Engine) deadline(groups []string) time.Duration {
	d := e.opts.Deadline
	for _, name := range groups {
		if gd := e.groups[name].Deadline(); gd > d {
			d = gd
		}
	}
	return d
}

func (e *Engine) confirmWindow(deadline time.Duration) time.Duration {
	w := e.opts.ConfirmWindow
	if w <= 0 || w >= deadline {
		w = deadline / 4
	}
	return w
}

// settle returns how long after verification a confirmation of ent is
// refused.
func (e *Engine) settle(ent *Entry) time.Duration {
	s := max(e.opts.ConfirmSettle, 0)
	return min(s, e.confirmWindow(e.deadline(ent.Groups))/2)
}

// tooEarly returns how long until a confirmation of ent is accepted, or 0.
func (e *Engine) tooEarly(ent *Entry) time.Duration {
	if ent.VerifiedUptime == 0 {
		return 0
	}
	now, err := e.opts.Clock.Now()
	if err != nil || now.ID != ent.BootID {
		return 0
	}
	wait := ent.VerifiedUptime + e.settle(ent).Seconds() - now.Seconds
	if wait <= 0 {
		return 0
	}
	return time.Duration(wait * float64(time.Second))
}

// interrupted records that the caller's request ended while the generation
// was applied, the same way Recover records a crash: the generation is
// latched only once this has happened MaxCrashes times. A cancelled
// request is not a property of the generation, but a generation that
// keeps being interrupted must not flap.
func (e *Engine) interrupted(st *state, ent *Entry, cause error) (string, bool) {
	n := e.retried(st, ent)
	return fmt.Sprintf("request ended during apply (%v; attempt %d of %d)", cause, n, e.opts.MaxCrashes), n >= e.opts.MaxCrashes
}

// notReady records that an apply failed with ErrNotReady, on the same
// counter as crashes: the generation is latched once the counter reaches
// MaxNotReady. It is a bound, so that a switch that never becomes ready
// does not roll the same generation back forever.
func (e *Engine) notReady(st *state, ent *Entry) (string, bool) {
	n := e.retried(st, ent)
	return fmt.Sprintf("switch not ready (attempt %d of %d)", n, e.opts.MaxNotReady), n >= e.opts.MaxNotReady
}

// retried counts one more attempt of ent's generation that ended without a
// verdict on the generation, and returns the count. The count is kept per
// generation number, whatever the entry set (#180): the manager sends a
// different set of the same generation when an object becomes stageable or
// not (an EVPN underlay that flaps) or its limit per transaction cuts the set
// differently, and the bound must hold across those sets, as the latch does.
func (e *Engine) retried(st *state, ent *Entry) int {
	if st.Crashes == nil || !st.Crashes.Generation.SameNumber(ent.Generation) {
		st.Crashes = &Crashes{Generation: ent.Generation}
	}
	st.Crashes.Count++
	return st.Crashes.Count
}

// detached returns a context for a rollback that must run although the
// caller's request was cancelled.
func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(Within(context.WithoutCancel(ctx)), rollbackTimeout)
}

// remaining returns the time left until the entry's deadline. A clock that
// cannot be read, or a different boot, counts as expired.
func (e *Engine) remaining(ent *Entry) (time.Duration, bool) {
	now, err := e.opts.Clock.Now()
	if err != nil {
		return 0, false
	}
	if now.ID != ent.BootID {
		return 0, false
	}
	left := ent.DeadlineUptime - now.Seconds
	if left <= 0 {
		return 0, true
	}
	return time.Duration(left * float64(time.Second)), true
}

func (e *Engine) validatePlan(p *Plan) error {
	if err := p.Generation.validate(); err != nil {
		return err
	}
	if len(p.Groups) == 0 || p.Apply == nil || p.Verify == nil {
		return fmt.Errorf("plan requires table groups, apply and verify")
	}
	seen := map[string]bool{}
	for _, g := range p.Groups {
		if e.groups[g] == nil || seen[g] {
			return fmt.Errorf("unknown or duplicate table group %q", g)
		}
		seen[g] = true
	}
	return nil
}

// Recover handles the journal on start. An entry that never reached persist
// is rolled back to its snapshot. If its deadline passed on this boot the
// generation is latched; otherwise the restart is counted as a crash and
// the generation is latched once it reaches MaxCrashes.
func (e *Engine) Recover(ctx context.Context) error {
	unlock, err := e.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := e.store.load()
	if err != nil {
		return err
	}
	if ent := st.Entry; ent != nil && ent.Phase != PhaseRollingBack {
		left, sameBoot := e.remaining(ent)
		if sameBoot && left == 0 {
			ent.Reason, ent.Latch = reasonDeadline, true
		} else {
			cause := "agent restarted"
			if !sameBoot {
				cause = "switch rebooted"
			}
			e.countCrash(st, ent, cause)
		}
		ent.Phase = PhaseRollingBack
		if err := e.save(st); err != nil {
			return err
		}
		e.opts.Logf("transaction %s for generation %s: rolling back: %s", ent.ID, ent.Generation, ent.Reason)
	}
	if st.Entry != nil {
		if err := e.rollback(Within(ctx), st, "", false); err != nil {
			return err
		}
	}
	if err := e.store.removeSnapshots(st.Entry); err != nil {
		return err
	}
	e.setCurrent(st.Entry)
	e.recovered.Store(true)
	return nil
}

// rollback restores every group of the in-flight entry, newest first. Each
// group's Restore puts back its running state and its saved configuration;
// the engine does not save the running configuration afterwards, because
// that would also persist changes nobody saved. The decision is journaled
// before the first restore, so a restart resumes it. On success the entry is
// removed and, if it latches, the generation is recorded as failed.
func (e *Engine) rollback(ctx context.Context, st *state, reason string, latch bool) error {
	ent := st.Entry
	if ent.Phase != PhaseRollingBack {
		ent.Phase, ent.Reason, ent.Latch = PhaseRollingBack, reason, latch
		if err := e.save(st); err != nil {
			return err
		}
		e.opts.Logf("transaction %s for generation %s: rolling back: %s", ent.ID, ent.Generation, ent.Reason)
	}
	for i := len(ent.Snapshots) - 1; i >= 0; i-- {
		ref := ent.Snapshots[i]
		data, err := e.store.readSnapshot(ref)
		if err != nil {
			return err
		}
		if err := e.groups[ref.Group].Restore(ctx, data); err != nil {
			return fmt.Errorf("restore table group %s: %w", ref.Group, err)
		}
	}
	if ent.Latch {
		st.Failed = &Failure{Generation: ent.Generation, Reason: ent.Reason}
		st.Crashes = nil
	}
	st.Entry = nil
	if err := e.save(st); err != nil {
		return err
	}
	e.opts.Logf("transaction %s for generation %s: rolled back", ent.ID, ent.Generation)
	if err := e.store.removeSnapshots(nil); err != nil {
		e.opts.Logf("transaction %s: removing snapshots: %v", ent.ID, err)
	}
	if e.opts.Watchdog != nil {
		if err := e.opts.Watchdog.Disarm(ctx, ent.ID); err != nil {
			e.opts.Logf("transaction %s: disarming watchdog: %v", ent.ID, err)
		}
	}
	return nil
}

// rolledBack is the report of a rollback that just ran or is latched.
func rolledBack(g Generation, id, reason string, err error) (Report, error) {
	return Report{Outcome: OutcomeRolledBack, Generation: g, Transaction: id, Reason: reason}, err
}

// Apply runs plan. If the same generation is already applied and verified
// and conn differs from the connection that applied it, this call is the
// confirmation: it verifies again, persists and reports Applied.
//
//nolint:gocyclo // The transaction sequence is kept in one place on purpose.
func (e *Engine) Apply(ctx context.Context, plan Plan, conn string) (Report, error) {
	if err := e.validatePlan(&plan); err != nil {
		return Report{}, err
	}
	if !e.recovered.Load() {
		return Report{}, ErrNotRecovered
	}
	unlock, err := e.lock(ctx)
	if err != nil {
		return Report{}, err
	}
	defer unlock()
	st, err := e.store.load()
	if err != nil {
		return Report{}, err
	}
	inner := Within(ctx)
	if ent := st.Entry; ent != nil {
		if ent.Phase == PhaseRollingBack {
			if err := e.rollback(inner, st, "", false); err != nil {
				return Report{}, fmt.Errorf("previous rollback still incomplete: %w", err)
			}
		} else if left, sameBoot := e.remaining(ent); !sameBoot || left == 0 {
			if err := e.rollback(inner, st, reasonDeadline, true); err != nil {
				return Report{}, err
			}
		} else if !ent.Generation.Same(plan.Generation) {
			return Report{}, fmt.Errorf("%w: generation %s until %s", ErrBusy, ent.Generation, left.Round(time.Second))
		} else {
			return e.confirmInFlight(inner, st, plan, conn, left)
		}
	}
	if f := st.Failed; f != nil && f.Generation.SameNumber(plan.Generation) {
		// The latch holds for every new transaction of the generation number,
		// whatever its entry set: one number names one desired configuration,
		// and the entry set differs only by what the caller found in sync and
		// by who owns an entry. A transaction already in flight is handled
		// above and still confirms.
		reason := f.Reason
		if !f.Generation.Same(plan.Generation) {
			reason = "an earlier transaction of this generation was rolled back: " + reason
		}
		return rolledBack(plan.Generation, "", reason, nil)
	}
	if e.opts.Watchdog != nil {
		if err := e.opts.Watchdog.Ready(ctx); err != nil {
			return Report{}, fmt.Errorf("rollback watchdog not ready; apply refused: %w", err)
		}
	}

	// 1. Snapshot. Writers are frozen first: every writer checks the guard
	// under the locks Snapshot takes, so a write either finished before the
	// snapshot or is refused. A write between the snapshot and the journal
	// entry would be undone by a rollback.
	e.pending.Store(true)
	abandon := func() {
		_ = e.store.removeSnapshots(nil)
		e.setCurrent(nil)
	}
	id := newID()
	refs := make([]SnapshotRef, 0, len(plan.Groups))
	for _, name := range plan.Groups {
		data, err := e.groups[name].Snapshot(inner)
		if err != nil {
			abandon()
			return Report{}, fmt.Errorf("snapshot table group %s: %w", name, err)
		}
		ref, err := e.store.writeSnapshot(id, name, data)
		if err != nil {
			abandon()
			return Report{}, err
		}
		refs = append(refs, ref)
	}
	// 2. Journal.
	now, err := e.opts.Clock.Now()
	if err != nil {
		abandon()
		return Report{}, fmt.Errorf("boot clock: %w", err)
	}
	deadline := e.deadline(plan.Groups)
	ent := &Entry{ID: id, Generation: plan.Generation, Groups: slices.Clone(plan.Groups), Snapshots: refs, Phase: PhaseApplying, Connection: conn, Created: time.Now().UTC(), BootID: now.ID, DeadlineUptime: now.Seconds + deadline.Seconds()}
	st.Entry = ent
	if err := e.save(st); err != nil {
		err = fmt.Errorf("journal transaction: %w", err)
		if cur, lerr := e.store.load(); lerr == nil && (cur.Entry == nil || cur.Entry.ID != id) {
			abandon()
			return Report{}, err
		}
		// The entry may be in the journal although its write reported an
		// error, for example from the directory sync. Its snapshots are
		// needed until it is removed. Nothing was applied, so the rollback
		// only removes it; if that fails, Run repeats it.
		if rerr := e.rollback(inner, st, "transaction could not be journaled", false); rerr != nil {
			e.setCurrent(ent)
			return Report{}, errors.Join(err, rerr)
		}
		return Report{}, err
	}
	// 3. Arm.
	if e.opts.Watchdog != nil {
		if err := e.opts.Watchdog.Arm(ctx, *ent); err != nil {
			// Nothing was applied; the rollback only removes the entry.
			if rerr := e.rollback(inner, st, "watchdog could not be armed: "+err.Error(), false); rerr != nil {
				return Report{}, errors.Join(err, rerr)
			}
			return Report{}, fmt.Errorf("arm rollback watchdog: %w", err)
		}
	}
	// 4. Apply and 5. verify, both before deadline-ConfirmWindow.
	applyCtx, cancel := context.WithTimeout(inner, deadline-e.confirmWindow(deadline))
	defer cancel()
	// failed rolls the entry back after a failed apply or verify. If the
	// caller's request ended, the failure is not the generation's: it is
	// counted like a crash and the rollback runs detached from the request.
	// An apply that failed with ErrNotReady is counted the same way. The
	// rollback is the same in every case; only the latch differs.
	failed := func(reason string, cause error) (Report, error) {
		why, latch := "", true
		rctx := inner
		if ended := ctx.Err(); ended != nil {
			why, latch = e.interrupted(st, ent, ended)
			c, cancel := detached(inner)
			defer cancel()
			rctx = c
		} else if errors.Is(cause, ErrNotReady) {
			why, latch = e.notReady(st, ent)
		}
		if why != "" {
			reason = why + ": " + reason
		}
		rerr := e.rollback(rctx, st, reason, latch)
		if latch {
			return rolledBack(plan.Generation, id, reason, rerr)
		}
		// Not latched: the next delivery applies it again.
		return Report{}, errors.Join(fmt.Errorf("generation %s rolled back: %s", plan.Generation, reason), rerr)
	}
	if err := plan.Apply(applyCtx); err != nil {
		return failed("apply failed: "+err.Error(), err)
	}
	if err := plan.Verify(applyCtx); err != nil {
		// A verification failure is a verdict on the generation.
		return failed("verification failed: "+err.Error(), nil)
	}
	left, sameBoot := e.remaining(ent)
	if !sameBoot || left == 0 {
		return rolledBack(plan.Generation, id, reasonDeadline, e.rollback(inner, st, reasonDeadline, true))
	}
	if now, err := e.opts.Clock.Now(); err == nil && now.ID == ent.BootID {
		ent.VerifiedUptime = now.Seconds
	}
	ent.Phase = PhaseVerified
	if err := e.save(st); err != nil {
		reason := "journal write failed after verification: " + err.Error()
		return rolledBack(plan.Generation, id, reason, e.rollback(inner, st, reason, true))
	}
	// 6. Confirm.
	if e.opts.Confirm == nil {
		return Report{Outcome: OutcomeAwaitingConfirmation, Generation: plan.Generation, Transaction: id, Remaining: left}, nil
	}
	for {
		if wait := e.tooEarly(ent); wait > 0 {
			select {
			case <-ctx.Done():
				return Report{Outcome: OutcomeAwaitingConfirmation, Generation: plan.Generation, Transaction: id, Remaining: left}, ctx.Err()
			case <-time.After(wait):
			}
			continue
		}
		err := e.opts.Confirm(inner, plan.Generation)
		if err == nil {
			break
		}
		left, sameBoot = e.remaining(ent)
		if !sameBoot || left == 0 {
			reason := "not confirmed before the deadline: " + err.Error()
			return rolledBack(plan.Generation, id, reason, e.rollback(inner, st, reason, true))
		}
		select {
		case <-ctx.Done():
			// The deadline still applies; Run rolls the entry back.
			return Report{Outcome: OutcomeAwaitingConfirmation, Generation: plan.Generation, Transaction: id, Remaining: left}, ctx.Err()
		case <-time.After(min(left, time.Second)):
		}
	}
	return e.persist(inner, st)
}

// confirmInFlight handles plan's generation arriving again while its entry is
// in flight and before its deadline: over a different connection after the
// settle time it is the confirmation; otherwise the entry keeps waiting.
func (e *Engine) confirmInFlight(ctx context.Context, st *state, plan Plan, conn string, left time.Duration) (Report, error) {
	ent := st.Entry
	if ent.Phase != PhaseVerified || conn == "" || conn == ent.Connection {
		return Report{Outcome: OutcomeAwaitingConfirmation, Generation: ent.Generation, Transaction: ent.ID, Remaining: left}, nil
	}
	if wait := e.tooEarly(ent); wait > 0 {
		return Report{Outcome: OutcomeAwaitingConfirmation, Generation: ent.Generation, Transaction: ent.ID, Remaining: left, Reason: fmt.Sprintf("confirmation too early; send it again over a new connection in %s", wait.Round(time.Second))}, nil
	}
	return e.confirm(ctx, st, plan)
}

// Confirm confirms the in-flight entry of plan's generation (same UID,
// number and digest) like a repeated Apply over conn, but never starts a
// transaction: it returns ErrNotInFlight when that generation is not in
// flight. A caller uses it to confirm a transaction whose generation it
// recognises in a different request.
func (e *Engine) Confirm(ctx context.Context, plan Plan, conn string) (Report, error) {
	if err := e.validatePlan(&plan); err != nil {
		return Report{}, err
	}
	if !e.recovered.Load() {
		return Report{}, ErrNotRecovered
	}
	unlock, err := e.lock(ctx)
	if err != nil {
		return Report{}, err
	}
	defer unlock()
	st, err := e.store.load()
	if err != nil {
		return Report{}, err
	}
	ent := st.Entry
	if ent == nil || ent.Phase == PhaseRollingBack || !ent.Generation.Same(plan.Generation) {
		return Report{}, ErrNotInFlight
	}
	inner := Within(ctx)
	left, sameBoot := e.remaining(ent)
	if !sameBoot || left == 0 {
		return rolledBack(ent.Generation, ent.ID, reasonDeadline, e.rollback(inner, st, reasonDeadline, true))
	}
	return e.confirmInFlight(inner, st, plan, conn, left)
}

// confirm completes a verified entry: verify again, then persist.
func (e *Engine) confirm(ctx context.Context, st *state, plan Plan) (Report, error) {
	ent := st.Entry
	left, sameBoot := e.remaining(ent)
	if sameBoot && left > 0 {
		vctx, cancel := context.WithTimeout(ctx, left)
		err := plan.Verify(vctx)
		cancel()
		if err != nil && ctx.Err() != nil {
			// The confirming request ended; the deadline still applies.
			return Report{Outcome: OutcomeAwaitingConfirmation, Generation: ent.Generation, Transaction: ent.ID, Remaining: left}, ctx.Err()
		}
		if err != nil {
			reason := "verification failed at confirmation: " + err.Error()
			return rolledBack(ent.Generation, ent.ID, reason, e.rollback(ctx, st, reason, true))
		}
		left, sameBoot = e.remaining(ent)
	}
	if !sameBoot || left == 0 {
		return rolledBack(ent.Generation, ent.ID, reasonDeadline, e.rollback(ctx, st, reasonDeadline, true))
	}
	return e.persist(ctx, st)
}

// persist journals the confirmation, persists every group and completes the
// entry. It runs detached from the caller's request: once confirmed, a
// cancelled request must not fail the persist and latch the generation.
func (e *Engine) persist(ctx context.Context, st *state) (Report, error) {
	ctx, cancel := detached(ctx)
	defer cancel()
	ent := st.Entry
	ent.Phase = PhaseConfirmed
	if err := e.save(st); err != nil {
		reason := "journal write failed after confirmation: " + err.Error()
		return rolledBack(ent.Generation, ent.ID, reason, e.rollback(ctx, st, reason, true))
	}
	// 7. Persist.
	for _, name := range ent.Groups {
		if err := e.groups[name].Persist(ctx); err != nil {
			reason := fmt.Sprintf("persist table group %s failed: %v", name, err)
			return rolledBack(ent.Generation, ent.ID, reason, e.rollback(ctx, st, reason, true))
		}
	}
	g := ent.Generation
	st.Applied = &g
	if st.Crashes != nil && st.Crashes.Generation.SameNumber(g) {
		st.Crashes = nil
	}
	st.Entry = nil
	if err := e.save(st); err != nil {
		// Persisted but not marked done: a restart rolls it back, which is
		// the safe side.
		return Report{}, fmt.Errorf("completing transaction %s: %w", ent.ID, err)
	}
	if err := e.store.removeSnapshots(nil); err != nil {
		e.opts.Logf("transaction %s: removing snapshots: %v", ent.ID, err)
	}
	if e.opts.Watchdog != nil {
		if err := e.opts.Watchdog.Disarm(ctx, ent.ID); err != nil {
			e.opts.Logf("transaction %s: disarming watchdog: %v", ent.ID, err)
		}
	}
	// 8. Report.
	return Report{Outcome: OutcomeApplied, Generation: g, Transaction: ent.ID}, nil
}

// Expire rolls back the in-flight entry if its deadline passed, and resumes
// an incomplete rollback. It reports whether a rollback completed.
func (e *Engine) Expire(ctx context.Context) (bool, error) {
	if !e.recovered.Load() {
		return false, ErrNotRecovered
	}
	unlock, err := e.lock(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	st, err := e.store.load()
	if err != nil {
		return false, err
	}
	ent := st.Entry
	if ent == nil {
		// The independent watchdog may have rolled it back.
		e.setCurrent(nil)
		return false, nil
	}
	if ent.Phase != PhaseRollingBack {
		if left, sameBoot := e.remaining(ent); sameBoot && left > 0 {
			e.setCurrent(ent)
			return false, nil
		}
	}
	if err := e.rollback(Within(ctx), st, reasonDeadline, true); err != nil {
		return false, err
	}
	return true, nil
}

// Run is the in-process deadline timer. It wakes at the deadline of the
// in-flight entry and rolls it back, retrying a failed restore. It returns
// when ctx is done.
func (e *Engine) Run(ctx context.Context) {
	const idle, retry = 30 * time.Second, 2 * time.Second
	for {
		wait := idle
		if ent := e.current(); ent != nil {
			wait = retry
			if ent.Phase != PhaseRollingBack {
				if left, sameBoot := e.remaining(ent); sameBoot && left > 0 {
					wait = left
				} else {
					wait = 0
				}
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-e.wake:
			timer.Stop()
			continue
		case <-timer.C:
		}
		if e.current() == nil || !e.recovered.Load() {
			continue
		}
		if _, err := e.Expire(ctx); err != nil && ctx.Err() == nil {
			e.opts.Logf("transaction rollback: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(retry):
			}
		}
	}
}

// Latched returns the failed-generation latch that refuses every new
// transaction of g's generation number (same UID and number, any digest), or
// nil. While any transaction is in flight it returns nil: Apply and Confirm
// decide then, and a transaction in flight still confirms. It writes
// nothing.
func (e *Engine) Latched(ctx context.Context, g Generation) (*Failure, error) {
	if !e.recovered.Load() {
		return nil, ErrNotRecovered
	}
	unlock, err := e.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := e.store.load()
	if err != nil {
		return nil, err
	}
	if st.Entry != nil || st.Failed == nil || !st.Failed.Generation.SameNumber(g) {
		return nil, nil
	}
	f := *st.Failed
	return &f, nil
}

// Status returns the journaled state.
func (e *Engine) Status(ctx context.Context) (Status, error) {
	unlock, err := e.lock(ctx)
	if err != nil {
		return Status{}, err
	}
	defer unlock()
	st, err := e.store.load()
	if err != nil {
		return Status{}, err
	}
	return Status{Applied: st.Applied, Failed: st.Failed, Entry: st.Entry}, nil
}
