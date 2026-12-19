// SPDX-License-Identifier: Apache-2.0

package txn

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// device is an in-memory switch: running and saved configuration.
type device struct {
	mu      sync.Mutex
	running map[string]string
	saved   map[string]string
}

func newDevice() *device {
	return &device{running: map[string]string{"KEEP": "1"}, saved: map[string]string{"KEEP": "1"}}
}

func (d *device) set(k, v string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.running[k] = v
}

func (d *device) get(k string) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	v, ok := d.running[k]
	return v, ok
}

func (d *device) savedValue(k string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.saved[k]
}

// memGroup is an in-memory table group driver.
type memGroup struct {
	name       string
	dev        *device
	deadline   time.Duration
	restoreErr error
	restores   int
	persists   int
	// persistHook runs before Persist, to capture a crash state.
	persistHook func()
	// snapshotHook runs before Snapshot and can fail it.
	snapshotHook func() error
}

func (g *memGroup) Name() string            { return g.name }
func (g *memGroup) Deadline() time.Duration { return g.deadline }
func (g *memGroup) Snapshot(context.Context) ([]byte, error) {
	if g.snapshotHook != nil {
		if err := g.snapshotHook(); err != nil {
			return nil, err
		}
	}
	g.dev.mu.Lock()
	defer g.dev.mu.Unlock()
	return json.Marshal(struct{ Running, Saved map[string]string }{g.dev.running, g.dev.saved})
}
func (g *memGroup) Persist(ctx context.Context) error {
	if g.persistHook != nil {
		g.persistHook()
	}
	if err := ctx.Err(); err != nil {
		// Like the real config save.
		return err
	}
	g.dev.mu.Lock()
	defer g.dev.mu.Unlock()
	g.persists++
	g.dev.saved = maps.Clone(g.dev.running)
	return nil
}
func (g *memGroup) Restore(_ context.Context, data []byte) error {
	if g.restoreErr != nil {
		return g.restoreErr
	}
	var s struct{ Running, Saved map[string]string }
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	g.dev.mu.Lock()
	defer g.dev.mu.Unlock()
	g.restores++
	g.dev.running, g.dev.saved = s.Running, s.Saved
	return nil
}

type fakeClock struct {
	mu  sync.Mutex
	id  string
	sec float64
	err error
}

func newClock() *fakeClock { return &fakeClock{id: "boot-1", sec: 1000} }
func (c *fakeClock) Now() (BootTime, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return BootTime{ID: c.id, Seconds: c.sec}, c.err
}
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sec += d.Seconds()
}
func (c *fakeClock) reboot() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.id, c.sec = "boot-2", 30
}

type fakeWatchdog struct {
	notReady error
	armErr   error
	armed    []Entry
	disarmed []string
}

func (w *fakeWatchdog) Ready(context.Context) error { return w.notReady }
func (w *fakeWatchdog) Arm(_ context.Context, e Entry) error {
	if w.armErr != nil {
		return w.armErr
	}
	w.armed = append(w.armed, e)
	return nil
}
func (w *fakeWatchdog) Disarm(_ context.Context, id string) error {
	w.disarmed = append(w.disarmed, id)
	return nil
}

func privateDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

type fixture struct {
	dir   string
	dev   *device
	group *memGroup
	clock *fakeClock
	wd    *fakeWatchdog
	e     *Engine
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{dir: privateDir(t), dev: newDevice(), clock: newClock(), wd: &fakeWatchdog{}}
	f.group = &memGroup{name: "network", dev: f.dev}
	f.e = f.open(t, Options{})
	return f
}

// open opens a new engine on the fixture's directory, as a restarted agent.
func (f *fixture) open(t *testing.T, opts Options) *Engine {
	t.Helper()
	opts.Clock, opts.Watchdog = f.clock, f.wd
	opts.Logf = t.Logf
	if opts.ConfirmSettle == 0 {
		// The fake clock does not move by itself; TestConfirmSettle covers
		// the settle time.
		opts.ConfirmSettle = -1
	}
	e, err := Open(f.dir, []Group{f.group}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	return e
}

func gen(n int64, content string) Generation {
	sum := sha256.Sum256([]byte(content))
	return Generation{UID: "sc-uid", Number: n, Digest: hex.EncodeToString(sum[:])}
}

// plan writes VRF=value and verifies it.
func (f *fixture) plan(n int64, value string) Plan {
	const key = "VRF"
	return Plan{
		Generation: gen(n, key+"="+value),
		Groups:     []string{"network"},
		Apply:      func(context.Context) error { f.dev.set(key, value); return nil },
		Verify: func(context.Context) error {
			if v, _ := f.dev.get(key); v != value {
				return errors.New("not applied")
			}
			return nil
		},
	}
}

func (f *fixture) status(t *testing.T) Status {
	t.Helper()
	s, err := f.e.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func snapshotFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "snapshot-") {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestApplyConfirmPersist(t *testing.T) {
	f := newFixture(t)
	p := f.plan(1, "a")
	var journaled *Entry
	apply := p.Apply
	p.Apply = func(ctx context.Context) error {
		// The intent and the snapshot are on disk before the first write.
		st, err := f.e.store.load()
		if err != nil || st.Entry == nil || st.Entry.Phase != PhaseApplying {
			t.Fatalf("entry not journaled before apply: %+v %v", st, err)
		}
		if len(f.wd.armed) != 1 || f.wd.armed[0].ID != st.Entry.ID {
			t.Fatalf("watchdog not armed before apply: %+v", f.wd.armed)
		}
		if _, err := f.e.store.readSnapshot(st.Entry.Snapshots[0]); err != nil {
			t.Fatal(err)
		}
		if !IsWithin(ctx) || f.e.Guard(ctx) != nil {
			t.Fatal("apply must pass the guard")
		}
		journaled = st.Entry
		return apply(ctx)
	}
	r, err := f.e.Apply(t.Context(), p, "conn-1")
	if err != nil || r.Outcome != OutcomeAwaitingConfirmation || r.Remaining <= 0 {
		t.Fatalf("apply: %+v %v", r, err)
	}
	if journaled == nil || journaled.DeadlineUptime != 1000+DefaultDeadline.Seconds() || journaled.BootID != "boot-1" {
		t.Fatalf("deadline not on the boot clock: %+v", journaled)
	}
	if !errors.Is(f.e.Guard(t.Context()), ErrPending) {
		t.Fatal("writes outside the transaction must be frozen while it is in flight")
	}
	if v := f.dev.savedValue("VRF"); v != "" {
		t.Fatal("persisted before confirmation")
	}
	// The same connection cannot confirm.
	r, err = f.e.Apply(t.Context(), p, "conn-1")
	if err != nil || r.Outcome != OutcomeAwaitingConfirmation {
		t.Fatalf("same connection: %+v %v", r, err)
	}
	r, err = f.e.Apply(t.Context(), p, "conn-2")
	if err != nil || r.Outcome != OutcomeApplied {
		t.Fatalf("confirm: %+v %v", r, err)
	}
	if v := f.dev.savedValue("VRF"); v != "a" {
		t.Fatal("not persisted after confirmation")
	}
	if err := f.e.Guard(t.Context()); err != nil {
		t.Fatal(err)
	}
	s := f.status(t)
	if s.Entry != nil || s.Applied == nil || *s.Applied != p.Generation || s.Failed != nil {
		t.Fatalf("status: %+v", s)
	}
	if files := snapshotFiles(t, f.dir); len(files) != 0 {
		t.Fatalf("snapshots left: %v", files)
	}
	if len(f.wd.disarmed) != 1 {
		t.Fatal("watchdog not disarmed")
	}
}

func TestDeadlineRollsBackAndLatches(t *testing.T) {
	f := newFixture(t)
	p := f.plan(2, "a")
	if r, err := f.e.Apply(t.Context(), p, "c1"); err != nil || r.Outcome != OutcomeAwaitingConfirmation {
		t.Fatal(r, err)
	}
	if done, err := f.e.Expire(t.Context()); done || err != nil {
		t.Fatalf("expired early: %v %v", done, err)
	}
	f.clock.advance(DefaultDeadline)
	if done, err := f.e.Expire(t.Context()); !done || err != nil {
		t.Fatalf("expire: %v %v", done, err)
	}
	if _, ok := f.dev.get("VRF"); ok {
		t.Fatal("not restored")
	}
	s := f.status(t)
	if s.Failed == nil || !s.Failed.Generation.Same(p.Generation) || !strings.Contains(s.Failed.Reason, "deadline") {
		t.Fatalf("not latched: %+v", s)
	}
	// The latched generation is not attempted again, also not to confirm.
	applied := false
	p.Apply = func(context.Context) error { applied = true; return nil }
	r, err := f.e.Apply(t.Context(), p, "c2")
	if err != nil || r.Outcome != OutcomeRolledBack || applied || !strings.Contains(r.Reason, "deadline") {
		t.Fatalf("latched generation retried: %+v %v %v", r, err, applied)
	}
	// A new generation is.
	r, err = f.e.Apply(t.Context(), f.plan(3, "b"), "c1")
	if err != nil || r.Outcome != OutcomeAwaitingConfirmation {
		t.Fatalf("next generation: %+v %v", r, err)
	}
}

func TestConfirmAfterDeadlineRollsBack(t *testing.T) {
	f := newFixture(t)
	p := f.plan(1, "a")
	if _, err := f.e.Apply(t.Context(), p, "c1"); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(DefaultDeadline + time.Second)
	r, err := f.e.Apply(t.Context(), p, "c2")
	if err != nil || r.Outcome != OutcomeRolledBack {
		t.Fatalf("late confirm: %+v %v", r, err)
	}
	if _, ok := f.dev.get("VRF"); ok {
		t.Fatal("not restored")
	}
}

func TestApplyFailureRollsBackPartialWrites(t *testing.T) {
	f := newFixture(t)
	p := f.plan(1, "a")
	p.Apply = func(context.Context) error {
		f.dev.set("VRF", "a")
		f.dev.set("KEEP", "changed")
		return errors.New("second entry failed")
	}
	r, err := f.e.Apply(t.Context(), p, "c1")
	if err != nil || r.Outcome != OutcomeRolledBack || !strings.Contains(r.Reason, "second entry failed") {
		t.Fatalf("%+v %v", r, err)
	}
	if _, ok := f.dev.get("VRF"); ok {
		t.Fatal("partial write kept")
	}
	if v, _ := f.dev.get("KEEP"); v != "1" {
		t.Fatal("overwritten key not restored")
	}
	if f.group.persists != 0 {
		t.Fatal("a rollback must not save the running configuration")
	}
	if v := f.dev.savedValue("KEEP"); v != "1" {
		t.Fatal("saved configuration not restored")
	}
	if s := f.status(t); s.Failed == nil || s.Entry != nil {
		t.Fatalf("%+v", s)
	}
	if f.e.Guard(t.Context()) != nil {
		t.Fatal("guard must release after rollback")
	}
}

func TestVerifyFailureRollsBack(t *testing.T) {
	f := newFixture(t)
	p := f.plan(1, "a")
	p.Verify = func(context.Context) error { return errors.New("STATE_DB does not show the VRF") }
	r, err := f.e.Apply(t.Context(), p, "c1")
	if err != nil || r.Outcome != OutcomeRolledBack || !strings.Contains(r.Reason, "verification failed") {
		t.Fatalf("%+v %v", r, err)
	}
	if _, ok := f.dev.get("VRF"); ok {
		t.Fatal("not restored")
	}
}

func TestVerifyFailureAtConfirmationRollsBack(t *testing.T) {
	f := newFixture(t)
	p := f.plan(1, "a")
	if _, err := f.e.Apply(t.Context(), p, "c1"); err != nil {
		t.Fatal(err)
	}
	f.dev.set("VRF", "drifted")
	r, err := f.e.Apply(t.Context(), p, "c2")
	if err != nil || r.Outcome != OutcomeRolledBack {
		t.Fatalf("%+v %v", r, err)
	}
	if _, ok := f.dev.get("VRF"); ok {
		t.Fatal("not restored")
	}
}

func TestOtherGenerationIsBusyUntilDeadline(t *testing.T) {
	f := newFixture(t)
	p := f.plan(1, "a")
	if _, err := f.e.Apply(t.Context(), p, "c1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.Apply(t.Context(), f.plan(2, "b"), "c2"); !errors.Is(err, ErrBusy) {
		t.Fatalf("other generation: %v", err)
	}
	// Same number, different content: cannot confirm what was not applied.
	other := f.plan(1, "b")
	if _, err := f.e.Apply(t.Context(), other, "c2"); !errors.Is(err, ErrBusy) {
		t.Fatalf("different digest: %v", err)
	}
	f.clock.advance(DefaultDeadline)
	r, err := f.e.Apply(t.Context(), f.plan(2, "b"), "c2")
	if err != nil || r.Outcome != OutcomeAwaitingConfirmation {
		t.Fatalf("after deadline: %+v %v", r, err)
	}
	if s := f.status(t); s.Failed == nil || s.Failed.Generation.Number != 1 {
		t.Fatalf("expired generation not latched: %+v", s)
	}
}

// copyDir captures the journal directory as a crash would leave it.
func copyDir(t *testing.T, from string) string {
	t.Helper()
	to := privateDir(t)
	entries, err := os.ReadDir(from)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(from, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(to, e.Name()), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return to
}

// A crash between apply and persist is rolled back on restart and counted;
// the second crash on the same generation latches it.
func TestCrashBetweenApplyAndPersistIsRolledBackAndLatchedOnSecond(t *testing.T) {
	f := newFixture(t)
	p := f.plan(1, "a")
	for attempt := 1; attempt <= 2; attempt++ {
		var crashed string
		apply := p.Apply
		p.Apply = func(ctx context.Context) error {
			err := apply(ctx)
			crashed = copyDir(t, f.dir)
			return err
		}
		if _, err := f.e.Apply(t.Context(), p, "c1"); err != nil {
			t.Fatal(err)
		}
		p.Apply = apply
		// Restart on the disk state at the crash.
		f.dir = crashed
		f.e = f.open(t, Options{})
		if _, ok := f.dev.get("VRF"); ok {
			t.Fatalf("attempt %d: crash not rolled back", attempt)
		}
		if v := f.dev.savedValue("KEEP"); v != "1" {
			t.Fatal("saved configuration not restored")
		}
		s := f.status(t)
		if s.Entry != nil {
			t.Fatalf("entry left: %+v", s.Entry)
		}
		if files := snapshotFiles(t, f.dir); len(files) != 0 {
			t.Fatalf("snapshots left: %v", files)
		}
		if attempt == 1 {
			if s.Failed != nil {
				t.Fatalf("first crash must allow one more attempt: %+v", s)
			}
			continue
		}
		if s.Failed == nil || !strings.Contains(s.Failed.Reason, "attempt 2 of 2") {
			t.Fatalf("second crash not latched: %+v", s)
		}
		r, err := f.e.Apply(t.Context(), p, "c1")
		if err != nil || r.Outcome != OutcomeRolledBack {
			t.Fatalf("latched generation retried: %+v %v", r, err)
		}
	}
}

func TestCrashAfterConfirmBeforePersistIsRolledBack(t *testing.T) {
	f := newFixture(t)
	p := f.plan(1, "a")
	if _, err := f.e.Apply(t.Context(), p, "c1"); err != nil {
		t.Fatal(err)
	}
	var crashed string
	f.group.persistHook = func() { crashed = copyDir(t, f.dir) }
	if r, err := f.e.Apply(t.Context(), p, "c2"); err != nil || r.Outcome != OutcomeApplied {
		t.Fatal(r, err)
	}
	f.group.persistHook = nil
	st, err := (&store{dir: crashed}).load()
	if err != nil || st.Entry == nil || st.Entry.Phase != PhaseConfirmed {
		t.Fatalf("crash state: %+v %v", st, err)
	}
	f.dir = crashed
	f.e = f.open(t, Options{})
	if _, ok := f.dev.get("VRF"); ok {
		t.Fatal("entry that never reached persist must be rolled back")
	}
}

func TestRebootRollsBack(t *testing.T) {
	f := newFixture(t)
	if _, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c1"); err != nil {
		t.Fatal(err)
	}
	f.clock.reboot()
	f.e = f.open(t, Options{})
	if _, ok := f.dev.get("VRF"); ok {
		t.Fatal("not rolled back after reboot")
	}
	s := f.status(t)
	if s.Failed != nil {
		t.Fatal("a single reboot counts as one crash, not a latch")
	}
}

func TestExpiredAtStartIsLatched(t *testing.T) {
	f := newFixture(t)
	if _, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c1"); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(2 * DefaultDeadline)
	f.e = f.open(t, Options{})
	if s := f.status(t); s.Failed == nil || !strings.Contains(s.Failed.Reason, "deadline") {
		t.Fatalf("%+v", s)
	}
}

func TestRestoreFailureKeepsWritesFrozenAndRetries(t *testing.T) {
	f := newFixture(t)
	if _, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c1"); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(DefaultDeadline)
	f.group.restoreErr = errors.New("redis down")
	if _, err := f.e.Expire(t.Context()); err == nil {
		t.Fatal("restore failure must be reported")
	}
	if !errors.Is(f.e.Guard(t.Context()), ErrPending) {
		t.Fatal("writes must stay frozen until restore succeeds")
	}
	if s := f.status(t); s.Entry == nil || s.Entry.Phase != PhaseRollingBack {
		t.Fatalf("%+v", s)
	}
	// A new generation first completes the rollback.
	if _, err := f.e.Apply(t.Context(), f.plan(2, "b"), "c1"); err == nil {
		t.Fatal("apply must not start while a rollback is incomplete")
	}
	// A restart resumes the rollback.
	f.group.restoreErr = nil
	f.e = f.open(t, Options{})
	if _, ok := f.dev.get("VRF"); ok {
		t.Fatal("not restored")
	}
	if s := f.status(t); s.Failed == nil || s.Entry != nil {
		t.Fatalf("%+v", s)
	}
}

func TestWatchdogNotReadyRefusesApply(t *testing.T) {
	f := newFixture(t)
	f.wd.notReady = errors.New("unit inactive")
	applied := false
	p := f.plan(1, "a")
	p.Apply = func(context.Context) error { applied = true; return nil }
	if _, err := f.e.Apply(t.Context(), p, "c1"); err == nil || applied {
		t.Fatalf("apply without a ready watchdog: %v %v", err, applied)
	}
	if s := f.status(t); s.Entry != nil || s.Failed != nil {
		t.Fatalf("%+v", s)
	}
	f.wd.notReady = nil
	f.wd.armErr = errors.New("cannot arm")
	if _, err := f.e.Apply(t.Context(), p, "c1"); err == nil || applied {
		t.Fatalf("apply with a failed arm: %v %v", err, applied)
	}
	if s := f.status(t); s.Entry != nil || s.Failed != nil {
		t.Fatalf("an unarmed generation must not be latched: %+v", s)
	}
}

func TestSynchronousConfirm(t *testing.T) {
	f := newFixture(t)
	f.e = f.open(t, Options{Confirm: func(context.Context, Generation) error { return nil }})
	r, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c1")
	if err != nil || r.Outcome != OutcomeApplied {
		t.Fatalf("%+v %v", r, err)
	}
	if v := f.dev.savedValue("VRF"); v != "a" {
		t.Fatal("not persisted")
	}

	calls := 0
	f.e = f.open(t, Options{Confirm: func(context.Context, Generation) error {
		calls++
		f.clock.advance(DefaultDeadline / 2)
		return errors.New("API unreachable")
	}})
	r, err = f.e.Apply(t.Context(), f.plan(2, "b"), "c1")
	if err != nil || r.Outcome != OutcomeRolledBack || calls < 2 {
		t.Fatalf("%+v %v calls=%d", r, err, calls)
	}
	if v, _ := f.dev.get("VRF"); v != "a" {
		t.Fatal("not restored to the previous generation")
	}
}

func TestSlowGroupExtendsDeadline(t *testing.T) {
	f := newFixture(t)
	f.group.deadline = 5 * time.Minute
	f.e = f.open(t, Options{})
	r, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c1")
	if err != nil || r.Remaining != 5*time.Minute {
		t.Fatalf("%+v %v", r, err)
	}
	f.clock.advance(2 * DefaultDeadline)
	if done, _ := f.e.Expire(t.Context()); done {
		t.Fatal("slow group rolled back at the default deadline")
	}
}

func TestRunRollsBackAtDeadline(t *testing.T) {
	f := newFixture(t)
	if _, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c1"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { f.e.Run(ctx); close(done) }()
	f.clock.advance(DefaultDeadline)
	f.e.setCurrent(f.e.current()) // wake the timer after moving the fake clock
	deadline := time.Now().Add(5 * time.Second)
	for f.e.Guard(t.Context()) != nil {
		if time.Now().After(deadline) {
			t.Fatal("Run did not roll back")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, ok := f.dev.get("VRF"); ok {
		t.Fatal("not restored")
	}
	cancel()
	<-done
}

func TestJournalIntegrity(t *testing.T) {
	f := newFixture(t)
	if _, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c1"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.dir, journalFile)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(data), `"number":1`, `"number":7`, 1)
	if err := os.WriteFile(path, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(f.dir, []Group{f.group}, Options{Clock: f.clock}); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("tampered journal accepted: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	// A tampered snapshot is not restored.
	st, err := f.e.store.load()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, st.Entry.Snapshots[0].File), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(DefaultDeadline)
	if _, err := f.e.Expire(t.Context()); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("tampered snapshot restored: %v", err)
	}
	if f.group.restores != 0 {
		t.Fatal("restore ran on a tampered snapshot")
	}
}

func TestOpenRejectsUnsafeDirectoryAndUnknownGroups(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "open")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	g := &memGroup{name: "network", dev: newDevice()}
	if _, err := Open(dir, []Group{g}, Options{}); err == nil {
		t.Fatal("world-readable journal directory accepted")
	}
	if _, err := Open("relative", []Group{g}, Options{}); err == nil {
		t.Fatal("relative directory accepted")
	}
	f := newFixture(t)
	if _, err := Open(f.dir, []Group{g, g}, Options{}); err == nil {
		t.Fatal("duplicate group accepted")
	}
	if _, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c1"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(f.dir, []Group{&memGroup{name: "breakout", dev: f.dev}}, Options{Clock: f.clock}); err == nil {
		t.Fatal("journal with an unknown group must not open")
	}
	p := f.plan(2, "a")
	p.Groups = []string{"breakout"}
	if _, err := f.e.Apply(t.Context(), p, "c1"); err == nil {
		t.Fatal("plan with an unknown group accepted")
	}
}

func TestNotRecoveredRefusesWrites(t *testing.T) {
	f := newFixture(t)
	e, err := Open(f.dir, []Group{f.group}, Options{Clock: f.clock})
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(e.Guard(t.Context()), ErrNotRecovered) {
		t.Fatal("guard must refuse before recovery")
	}
	if _, err := e.Apply(t.Context(), f.plan(1, "a"), "c1"); !errors.Is(err, ErrNotRecovered) {
		t.Fatal(err)
	}
}

func TestJournalWritesAreSynced(t *testing.T) {
	f := newFixture(t)
	syncs := 0
	f.e.store.syncDir = func(d *os.File) error { syncs++; return d.Sync() }
	if _, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c1"); err != nil {
		t.Fatal(err)
	}
	// Snapshot file, Applying entry, Verified entry.
	if syncs < 3 {
		t.Fatalf("directory synced %d times", syncs)
	}
	f.e.store.syncDir = func(*os.File) error { return errors.New("disk gone") }
	if _, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c2"); err == nil {
		t.Fatal("confirmation must fail when the journal cannot be synced")
	}
}

// A confirmation that arrives before the settle time is refused without a
// state change, so a change whose effect on the management path shows a
// little later is not confirmed before it shows.
func TestConfirmSettle(t *testing.T) {
	f := newFixture(t)
	f.e = f.open(t, Options{ConfirmSettle: 5 * time.Second})
	p := f.plan(1, "a")
	if r, err := f.e.Apply(t.Context(), p, "c1"); err != nil || r.Outcome != OutcomeAwaitingConfirmation {
		t.Fatal(r, err)
	}
	f.clock.advance(4 * time.Second)
	r, err := f.e.Apply(t.Context(), p, "c2")
	if err != nil || r.Outcome != OutcomeAwaitingConfirmation || !strings.Contains(r.Reason, "too early") {
		t.Fatalf("early confirmation accepted: %+v %v", r, err)
	}
	if v := f.dev.savedValue("VRF"); v != "" {
		t.Fatal("persisted on an early confirmation")
	}
	f.clock.advance(time.Second)
	if r, err := f.e.Apply(t.Context(), p, "c3"); err != nil || r.Outcome != OutcomeApplied {
		t.Fatalf("confirmation after the settle time: %+v %v", r, err)
	}
}

// The settle time is capped at half the confirm window, so a confirmation
// stays possible before the deadline.
func TestConfirmSettleIsCapped(t *testing.T) {
	f := newFixture(t)
	f.e = f.open(t, Options{ConfirmSettle: time.Hour})
	p := f.plan(1, "a")
	if _, err := f.e.Apply(t.Context(), p, "c1"); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(DefaultDeadline / 8)
	if r, err := f.e.Apply(t.Context(), p, "c2"); err != nil || r.Outcome != OutcomeApplied {
		t.Fatalf("%+v %v", r, err)
	}
}

// A request that ends while the generation is applied rolls it back without
// latching it the first time; the generation is latched only when it is
// interrupted MaxCrashes times.
func TestInterruptedApplyIsNotLatchedAtOnce(t *testing.T) {
	f := newFixture(t)
	p := f.plan(1, "a")
	apply := p.Apply
	for attempt := 1; attempt <= 2; attempt++ {
		ctx, cancel := context.WithCancel(t.Context())
		p.Apply = func(c context.Context) error {
			_ = apply(c)
			cancel()
			return c.Err()
		}
		r, err := f.e.Apply(ctx, p, "c1")
		if _, ok := f.dev.get("VRF"); ok {
			t.Fatalf("attempt %d: not rolled back", attempt)
		}
		s := f.status(t)
		if s.Entry != nil {
			t.Fatalf("attempt %d: entry left: %+v", attempt, s.Entry)
		}
		if attempt == 1 {
			if err == nil || r.Outcome != "" || s.Failed != nil {
				t.Fatalf("first interruption latched: %+v %v %+v", r, err, s)
			}
			continue
		}
		if r.Outcome != OutcomeRolledBack || s.Failed == nil || !strings.Contains(s.Failed.Reason, "attempt 2 of 2") {
			t.Fatalf("second interruption not latched: %+v %v %+v", r, err, s)
		}
	}
}

// A confirmation whose request is cancelled during persist still persists.
func TestPersistIsDetachedFromTheRequest(t *testing.T) {
	f := newFixture(t)
	p := f.plan(1, "a")
	if _, err := f.e.Apply(t.Context(), p, "c1"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	f.group.persistHook = cancel
	if r, err := f.e.Apply(ctx, p, "c2"); err != nil || r.Outcome != OutcomeApplied {
		t.Fatalf("%+v %v", r, err)
	}
}

// The latch holds for the generation number with any entry set: after a
// rollback, a request of the same generation with other entries (a
// replacement object with the same content and another owner, or a caller
// that never saw the rollback) applies nothing, also after a restart. The
// next generation is applied.
func TestLatchHoldsForEveryEntrySetOfTheGeneration(t *testing.T) {
	f := newFixture(t)
	p := f.plan(1, "a")
	if r, err := f.e.Apply(t.Context(), p, "c1"); err != nil || r.Outcome != OutcomeAwaitingConfirmation {
		t.Fatal(r, err)
	}
	f.clock.advance(DefaultDeadline)
	if done, err := f.e.Expire(t.Context()); !done || err != nil {
		t.Fatal(done, err)
	}
	if r, err := f.e.Apply(t.Context(), p, "c2"); err != nil || r.Outcome != OutcomeRolledBack {
		t.Fatalf("latched content retried: %+v %v", r, err)
	}
	applied := false
	other := f.plan(1, "b")
	other.Apply = func(context.Context) error { applied = true; return nil }
	r, err := f.e.Apply(t.Context(), other, "c2")
	if err != nil || r.Outcome != OutcomeRolledBack || applied || !strings.Contains(r.Reason, "earlier transaction of this generation") || !strings.Contains(r.Reason, "deadline") {
		t.Fatalf("other entry set of a rolled back generation: %+v %v applied=%v", r, err, applied)
	}
	if _, ok := f.dev.get("VRF"); ok || len(snapshotFiles(t, f.dir)) != 0 {
		t.Fatal("a refused transaction wrote or snapshotted")
	}

	// The latch is journaled: a restarted agent keeps it.
	f.e = f.open(t, Options{})
	if r, err := f.e.Apply(t.Context(), other, "c3"); err != nil || r.Outcome != OutcomeRolledBack || applied {
		t.Fatalf("after a restart: %+v %v applied=%v", r, err, applied)
	}
	// Another SwitchConfig object with the same number is not latched.
	foreign := f.plan(1, "c")
	foreign.Generation.UID = "other-uid"
	if r, err := f.e.Apply(t.Context(), foreign, "c3"); err != nil || r.Outcome != OutcomeAwaitingConfirmation {
		t.Fatalf("other SwitchConfig: %+v %v", r, err)
	}
	if r, err := f.e.Apply(t.Context(), foreign, "c4"); err != nil || r.Outcome != OutcomeApplied {
		t.Fatalf("confirm other SwitchConfig: %+v %v", r, err)
	}
	if r, err := f.e.Apply(t.Context(), f.plan(2, "b"), "c3"); err != nil || r.Outcome != OutcomeAwaitingConfirmation {
		t.Fatalf("next generation: %+v %v", r, err)
	}
}

// A transaction that is in flight when its generation number is latched (a
// journal written by an agent that latched by digest) still confirms: the
// latch only refuses new transactions.
func TestInFlightTransactionOfALatchedGenerationStillConfirms(t *testing.T) {
	f := newFixture(t)
	p := f.plan(1, "a")
	if r, err := f.e.Apply(t.Context(), p, "c1"); err != nil || r.Outcome != OutcomeAwaitingConfirmation {
		t.Fatal(r, err)
	}
	st, err := f.e.store.load()
	if err != nil {
		t.Fatal(err)
	}
	st.Failed = &Failure{Generation: gen(1, "VRF=b"), Reason: "deadline expired before confirmation"}
	if err := f.e.store.save(st); err != nil {
		t.Fatal(err)
	}
	if r, err := f.e.Apply(t.Context(), p, "c1"); err != nil || r.Outcome != OutcomeAwaitingConfirmation {
		t.Fatalf("same connection: %+v %v", r, err)
	}
	if r, err := f.e.Apply(t.Context(), p, "c2"); err != nil || r.Outcome != OutcomeApplied {
		t.Fatalf("confirmation of the in-flight transaction: %+v %v", r, err)
	}
	if v := f.dev.savedValue("VRF"); v != "a" {
		t.Fatal("not persisted")
	}
}

// The crash counter is kept per generation number, like the latch: an
// interruption of one entry set counts for another entry set of the same
// generation (#180), so that a generation whose entry set changes between
// attempts cannot be retried forever.
func TestCrashCountIsIdentifiedByGenerationNumber(t *testing.T) {
	f := newFixture(t)
	for i, value := range []string{"x", "y"} {
		ctx, cancel := context.WithCancel(t.Context())
		p := f.plan(2, value)
		apply := p.Apply
		p.Apply = func(c context.Context) error { _ = apply(c); cancel(); return c.Err() }
		r, err := f.e.Apply(ctx, p, "c1")
		cancel()
		if i == 0 && (err == nil || r.Outcome != "") {
			t.Fatalf("first interruption: %+v %v", r, err)
		}
	}
	if s := f.status(t); s.Failed == nil || s.Failed.Generation.Number != 2 {
		t.Fatalf("two interruptions of one generation number, with different contents, did not latch it: %+v", s)
	}
}

// Confirm confirms only the in-flight generation and never starts one.
func TestConfirmNeverStartsATransaction(t *testing.T) {
	f := newFixture(t)
	p := f.plan(1, "a")
	applied := false
	q := p
	q.Apply = func(context.Context) error { applied = true; return nil }
	if _, err := f.e.Confirm(t.Context(), q, "c2"); !errors.Is(err, ErrNotInFlight) || applied {
		t.Fatalf("nothing in flight: %v applied=%v", err, applied)
	}
	if r, err := f.e.Apply(t.Context(), p, "c1"); err != nil || r.Outcome != OutcomeAwaitingConfirmation {
		t.Fatal(r, err)
	}
	if _, err := f.e.Confirm(t.Context(), f.plan(1, "b"), "c2"); !errors.Is(err, ErrNotInFlight) {
		t.Fatalf("other content: %v", err)
	}
	if r, err := f.e.Confirm(t.Context(), q, "c1"); err != nil || r.Outcome != OutcomeAwaitingConfirmation {
		t.Fatalf("same connection: %+v %v", r, err)
	}
	if r, err := f.e.Confirm(t.Context(), q, "c2"); err != nil || r.Outcome != OutcomeApplied || applied {
		t.Fatalf("confirm: %+v %v applied=%v", r, err, applied)
	}
	if v := f.dev.savedValue("VRF"); v != "a" {
		t.Fatal("not persisted")
	}
	if _, err := f.e.Confirm(t.Context(), q, "c3"); !errors.Is(err, ErrNotInFlight) || applied {
		t.Fatalf("after confirmation: %v applied=%v", err, applied)
	}
}

// Latched reports the latch of a generation number for any digest, and
// nothing while a transaction is in flight or for another number.
func TestLatchedReportsTheGenerationNumber(t *testing.T) {
	f := newFixture(t)
	p := f.plan(1, "a")
	if r, err := f.e.Apply(t.Context(), p, "c1"); err != nil || r.Outcome != OutcomeAwaitingConfirmation {
		t.Fatal(r, err)
	}
	if l, err := f.e.Latched(t.Context(), p.Generation); l != nil || err != nil {
		t.Fatalf("in flight: %+v %v", l, err)
	}
	f.clock.advance(DefaultDeadline)
	if done, err := f.e.Expire(t.Context()); !done || err != nil {
		t.Fatal(done, err)
	}
	if l, err := f.e.Latched(t.Context(), Generation{UID: "sc-uid", Number: 1}); l == nil || err != nil || !l.Generation.Same(p.Generation) {
		t.Fatalf("latched number: %+v %v", l, err)
	}
	if l, err := f.e.Latched(t.Context(), Generation{UID: "sc-uid", Number: 2}); l != nil || err != nil {
		t.Fatalf("other number: %+v %v", l, err)
	}
}

// Writers are frozen before the snapshot is taken: a write that lands after
// the snapshot but before the journal entry would be undone by a rollback.
func TestWritesAreFrozenBeforeTheSnapshot(t *testing.T) {
	f := newFixture(t)
	var during error
	f.group.snapshotHook = func() error {
		during = f.e.Guard(t.Context())
		return nil
	}
	if _, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c1"); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(during, ErrPending) {
		t.Fatalf("guard while the snapshot is taken: %v", during)
	}
}

// A refused snapshot applies nothing, so it neither keeps writers frozen nor
// counts against the generation.
func TestFailedSnapshotUnfreezesAndDoesNotLatch(t *testing.T) {
	f := newFixture(t)
	f.group.snapshotHook = func() error { return errors.New("not now") }
	if r, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c1"); err == nil || r.Outcome != "" {
		t.Fatalf("%+v %v", r, err)
	}
	if err := f.e.Guard(t.Context()); err != nil {
		t.Fatalf("writers still frozen: %v", err)
	}
	f.group.snapshotHook = nil
	if r, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c1"); err != nil || r.Outcome != OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
}

// A journal write can report an error although the entry is in the journal.
// Its snapshots must stay until the entry is gone, or no rollback could ever
// finish and the engine would be blocked for good.
func TestJournalWriteErrorAfterRenameDoesNotBlock(t *testing.T) {
	for _, failures := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("%d failed syncs", failures), func(t *testing.T) {
			f := newFixture(t)
			syncs := 0
			f.e.store.syncDir = func(d *os.File) error {
				// The first sync is the snapshot's, the second the entry's.
				if syncs++; syncs > 1 && syncs <= 1+failures {
					return errors.New("sync failed")
				}
				return d.Sync()
			}
			if r, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c1"); err == nil || r.Outcome != "" {
				t.Fatalf("%+v %v", r, err)
			}
			if st, err := f.e.store.load(); err != nil {
				t.Fatal(err)
			} else if st.Entry != nil {
				if err := f.e.Guard(t.Context()); !errors.Is(err, ErrPending) {
					t.Fatalf("writers are not frozen beside a journaled entry: %v", err)
				}
			}
			// Run repeats a failed rollback.
			for range failures {
				if _, err := f.e.Expire(t.Context()); err == nil {
					break
				}
			}
			if err := f.e.Guard(t.Context()); err != nil {
				t.Fatalf("writers still frozen: %v", err)
			}
			if r, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c1"); err != nil || r.Outcome != OutcomeAwaitingConfirmation {
				t.Fatalf("the generation is not applied again: %+v %v", r, err)
			}
			if r, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c2"); err != nil || r.Outcome != OutcomeApplied {
				t.Fatalf("%+v %v", r, err)
			}
		})
	}
}

// An apply that fails because the switch is not ready yet (#135, #145) is
// rolled back like any failed apply, but the generation is not latched
// until it has failed that way MaxNotReady times. Nothing is persisted.
func TestNotReadyApplyIsRolledBackWithoutLatch(t *testing.T) {
	f := newFixture(t)
	f.e = f.open(t, Options{MaxNotReady: 3})
	p := f.plan(1, "a")
	apply := p.Apply
	p.Apply = func(c context.Context) error {
		_ = apply(c)
		return fmt.Errorf("entry refused: %w", ErrNotReady)
	}
	for attempt := 1; attempt <= 3; attempt++ {
		r, err := f.e.Apply(t.Context(), p, "c1")
		if _, ok := f.dev.get("VRF"); ok {
			t.Fatalf("attempt %d: not rolled back", attempt)
		}
		if f.group.persists != 0 || f.dev.savedValue("VRF") != "" {
			t.Fatalf("attempt %d: an unconfirmed change was persisted", attempt)
		}
		s := f.status(t)
		if s.Entry != nil {
			t.Fatalf("attempt %d: entry left: %+v", attempt, s.Entry)
		}
		if attempt < 3 {
			if err == nil || r.Outcome != "" || s.Failed != nil || !strings.Contains(err.Error(), fmt.Sprintf("attempt %d of 3", attempt)) {
				t.Fatalf("attempt %d latched or unreported: %+v %v %+v", attempt, r, err, s)
			}
			continue
		}
		if r.Outcome != OutcomeRolledBack || s.Failed == nil || !strings.Contains(s.Failed.Reason, "attempt 3 of 3") {
			t.Fatalf("not latched at the bound: %+v %v %+v", r, err, s)
		}
	}
	// Any other apply failure still latches at once.
	q := f.plan(2, "b")
	q.Apply = func(context.Context) error { return errors.New("invalid entry") }
	if r, _ := f.e.Apply(t.Context(), q, "c1"); r.Outcome != OutcomeRolledBack {
		t.Fatalf("a failed apply was not latched: %+v", r)
	}
}

// The not-ready bound counts every transaction of one generation number,
// whatever its entry set: the manager sends a different set of entries of
// the same generation when an EVPN underlay flaps or its EVPN limit cuts the
// set differently, and the counter must not start again each time (#180).
func TestNotReadyCountsTheGenerationNumberWhateverItsEntries(t *testing.T) {
	f := newFixture(t)
	f.e = f.open(t, Options{MaxNotReady: 3})
	notReady := func(p Plan) Plan {
		p.Apply = func(context.Context) error { return ErrNotReady }
		return p
	}
	for attempt, value := range []string{"a", "b", "a"} {
		r, err := f.e.Apply(t.Context(), notReady(f.plan(1, value)), "c1")
		s := f.status(t)
		if attempt < 2 {
			if s.Failed != nil || err == nil || !strings.Contains(err.Error(), fmt.Sprintf("attempt %d of 3", attempt+1)) {
				t.Fatalf("attempt %d: %+v %v %+v", attempt+1, r, err, s)
			}
			continue
		}
		if r.Outcome != OutcomeRolledBack || s.Failed == nil || s.Failed.Generation.Number != 1 {
			t.Fatalf("not latched at the bound across entry sets: %+v %v %+v", r, err, s)
		}
	}
	// Another generation number starts its own count.
	if _, err := f.e.Apply(t.Context(), notReady(f.plan(2, "a")), "c1"); err == nil || !strings.Contains(err.Error(), "attempt 1 of 3") {
		t.Fatalf("generation 2: %v", err)
	}
}

// A generation that the switch was not ready for applies once the switch
// is, and is confirmed as usual.
func TestNotReadyApplySucceedsLater(t *testing.T) {
	f := newFixture(t)
	p := f.plan(1, "a")
	apply := p.Apply
	ready := false
	p.Apply = func(c context.Context) error {
		if !ready {
			return ErrNotReady
		}
		return apply(c)
	}
	if _, err := f.e.Apply(t.Context(), p, "c1"); err == nil {
		t.Fatal("not-ready apply succeeded")
	}
	ready = true
	if r, err := f.e.Apply(t.Context(), p, "c1"); err != nil || r.Outcome != OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	if r, err := f.e.Apply(t.Context(), p, "c2"); err != nil || r.Outcome != OutcomeApplied {
		t.Fatalf("%+v %v", r, err)
	}
	if s := f.status(t); s.Applied == nil || s.Failed != nil {
		t.Fatalf("%+v", s)
	}
}

func TestInFlightReadsTheJournalWithoutItsLock(t *testing.T) {
	f := newFixture(t)
	if ent, err := InFlight(f.dir); err != nil || ent != nil {
		t.Fatalf("%+v %v", ent, err)
	}
	p := f.plan(1, "a")
	if _, err := f.e.Apply(t.Context(), p, "c1"); err != nil {
		t.Fatal(err)
	}
	ent, err := InFlight(f.dir)
	if err != nil || ent == nil || !ent.Generation.Same(p.Generation) {
		t.Fatalf("%+v %v", ent, err)
	}
	if _, err := InFlight(filepath.Join(f.dir, "missing")); err == nil {
		t.Fatal("a missing journal directory was accepted")
	}
}
