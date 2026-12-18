// SPDX-License-Identifier: Apache-2.0

package txn

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// openWatchdog opens the journal as the independent watchdog process does:
// its own engine and group drivers on the same directory, without Recover
// and without the agent.
func (f *fixture) openWatchdog(t *testing.T) *Engine {
	t.Helper()
	group := &memGroup{name: "network", dev: f.dev}
	e, err := Open(f.dir, []Group{group}, Options{Clock: f.clock, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestWatchdogRestoresExpiredGenerationWithoutTheAgent(t *testing.T) {
	f := newFixture(t)
	p := f.plan(1, "a")
	if r, err := f.e.Apply(t.Context(), p, "c1"); err != nil || r.Outcome != OutcomeAwaitingConfirmation {
		t.Fatal(r, err)
	}
	// The agent is gone from here on: no Run, no Expire, no Recover.
	f.e = nil
	wd := f.openWatchdog(t)
	if done, err := wd.Watch(t.Context()); done || err != nil {
		t.Fatalf("rolled back before the deadline: %v %v", done, err)
	}
	if v, _ := f.dev.get("VRF"); v != "a" {
		t.Fatal("a generation inside its deadline must be left alone")
	}
	// At the deadline the agent's own timer has the first go.
	f.clock.advance(DefaultDeadline)
	if done, err := wd.Watch(t.Context()); done || err != nil {
		t.Fatalf("rolled back inside the grace: %v %v", done, err)
	}
	f.clock.advance(WatchdogGrace)
	if done, err := wd.Watch(t.Context()); !done || err != nil {
		t.Fatalf("watch: %v %v", done, err)
	}
	if _, ok := f.dev.get("VRF"); ok {
		t.Fatal("snapshot not restored")
	}
	if v := f.dev.savedValue("KEEP"); v != "1" {
		t.Fatal("saved configuration changed")
	}
	st, err := wd.store.load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Entry != nil || st.Failed == nil || !st.Failed.Generation.Same(p.Generation) || !strings.Contains(st.Failed.Reason, "deadline") {
		t.Fatalf("not latched: %+v", st)
	}
	if files := snapshotFiles(t, f.dir); len(files) != 0 {
		t.Fatalf("snapshots left: %v", files)
	}
	// A second pass has nothing to do.
	if done, err := wd.Watch(t.Context()); done || err != nil {
		t.Fatalf("second pass: %v %v", done, err)
	}
	// The agent comes back: the latch holds and writes are not frozen.
	f.e = f.open(t, Options{})
	if err := f.e.Guard(t.Context()); err != nil {
		t.Fatal(err)
	}
	applied := false
	p.Apply = func(context.Context) error { applied = true; return nil }
	if r, err := f.e.Apply(t.Context(), p, "c2"); err != nil || r.Outcome != OutcomeRolledBack || applied {
		t.Fatalf("latched generation retried: %+v %v %v", r, err, applied)
	}
}

func TestAgentNoticesWatchdogRollback(t *testing.T) {
	f := newFixture(t)
	if _, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c1"); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(DefaultDeadline + WatchdogGrace)
	if done, err := f.openWatchdog(t).Watch(t.Context()); !done || err != nil {
		t.Fatalf("watch: %v %v", done, err)
	}
	// The agent's own timer finds nothing to do and unfreezes writes.
	if !errors.Is(f.e.Guard(t.Context()), ErrPending) {
		t.Fatal("expected the stale in-memory entry before Expire")
	}
	if done, err := f.e.Expire(t.Context()); done || err != nil {
		t.Fatalf("expire: %v %v", done, err)
	}
	if err := f.e.Guard(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.group.restores != 0 {
		t.Fatal("the agent must not restore again")
	}
}

func TestWatchdogResumesIncompleteRollback(t *testing.T) {
	f := newFixture(t)
	if _, err := f.e.Apply(t.Context(), f.plan(1, "a"), "c1"); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(DefaultDeadline)
	f.group.restoreErr = errors.New("redis down")
	if _, err := f.e.Expire(t.Context()); err == nil {
		t.Fatal("expected restore failure")
	}
	f.e = nil
	wd := f.openWatchdog(t)
	if done, err := wd.Watch(t.Context()); !done || err != nil {
		t.Fatalf("watch: %v %v", done, err)
	}
	if _, ok := f.dev.get("VRF"); ok {
		t.Fatal("not restored")
	}
}

func TestWatchdogCountsRebootAsCrash(t *testing.T) {
	f := newFixture(t)
	p := f.plan(1, "a")
	if _, err := f.e.Apply(t.Context(), p, "c1"); err != nil {
		t.Fatal(err)
	}
	f.clock.reboot()
	wd := f.openWatchdog(t)
	if done, err := wd.Watch(t.Context()); !done || err != nil {
		t.Fatalf("watch: %v %v", done, err)
	}
	st, err := wd.store.load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Entry != nil || st.Failed != nil || st.Crashes == nil || st.Crashes.Count != 1 {
		t.Fatalf("a single reboot counts as one crash, not a latch: %+v", st)
	}
}

func TestWatchdogWaitsForTheJournalLock(t *testing.T) {
	f := newFixture(t)
	unlock, err := f.e.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := f.openWatchdog(t).Watch(ctx); err == nil {
		t.Fatal("the watchdog must not act while the agent holds the journal lock")
	}
	if _, err := ReadHeartbeat(f.dir); err == nil {
		t.Fatal("no heartbeat without a completed pass")
	}
}

func TestApplyRefusedWhenWatchdogNotReady(t *testing.T) {
	f := newFixture(t)
	hb := &HeartbeatWatchdog{Dir: f.dir, Groups: []string{"network"}, Clock: f.clock}
	f.e = f.open(t, Options{})
	f.e.opts.Watchdog = hb
	applied := false
	p := f.plan(1, "a")
	apply := p.Apply
	p.Apply = func(ctx context.Context) error { applied = true; return apply(ctx) }

	// The watchdog never ran: its unit is not active.
	if _, err := f.e.Apply(t.Context(), p, "c1"); err == nil || applied || !strings.Contains(err.Error(), "watchdog") {
		t.Fatalf("apply without a watchdog: %v %v", err, applied)
	}
	// It ran on an earlier boot only.
	if _, err := f.openWatchdog(t).Watch(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.clock.reboot()
	if _, err := f.e.Apply(t.Context(), p, "c1"); err == nil || applied {
		t.Fatalf("apply with a heartbeat from an earlier boot: %v %v", err, applied)
	}
	// It runs.
	if _, err := f.openWatchdog(t).Watch(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := hb.Ready(t.Context()); err != nil {
		t.Fatal(err)
	}
	// It stopped: the heartbeat goes stale.
	f.clock.advance(DefaultWatchdogMaxAge + time.Second)
	if _, err := f.e.Apply(t.Context(), p, "c1"); err == nil || applied {
		t.Fatalf("apply with a stale heartbeat: %v %v", err, applied)
	}
	if s := f.status(t); s.Entry != nil || s.Failed != nil {
		t.Fatalf("%+v", s)
	}
	// It runs again.
	if _, err := f.openWatchdog(t).Watch(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r, err := f.e.Apply(t.Context(), p, "c1"); err != nil || r.Outcome != OutcomeAwaitingConfirmation || !applied {
		t.Fatalf("apply with a running watchdog: %+v %v", r, err)
	}
}

func TestHeartbeatMustCoverEveryGroup(t *testing.T) {
	f := newFixture(t)
	if _, err := f.openWatchdog(t).Watch(t.Context()); err != nil {
		t.Fatal(err)
	}
	hb := &HeartbeatWatchdog{Dir: f.dir, Groups: []string{"network", "breakout"}, Clock: f.clock}
	if err := hb.Ready(t.Context()); err == nil || !strings.Contains(err.Error(), "breakout") {
		t.Fatalf("a watchdog without the breakout group must not be ready: %v", err)
	}
}

func TestHeartbeatIntegrity(t *testing.T) {
	f := newFixture(t)
	hb := &HeartbeatWatchdog{Dir: f.dir, Groups: []string{"network"}, Clock: f.clock}
	path := filepath.Join(f.dir, heartbeatFile)
	for name, write := range map[string]func() error{
		"unknown field": func() error {
			return os.WriteFile(path, []byte(`{"version":1,"bootID":"boot-1","uptime":1000,"groups":["network"],"x":1}`), 0o600)
		},
		"version": func() error {
			return os.WriteFile(path, []byte(`{"version":2,"bootID":"boot-1","uptime":1000,"groups":["network"]}`), 0o600)
		},
		"permissions": func() error {
			if err := os.WriteFile(path, []byte(`{"version":1,"bootID":"boot-1","uptime":1000,"groups":["network"]}`), 0o600); err != nil {
				return err
			}
			return os.Chmod(path, 0o644)
		},
		"symlink": func() error {
			target := filepath.Join(t.TempDir(), "hb")
			if err := os.WriteFile(target, []byte(`{"version":1,"bootID":"boot-1","uptime":1000,"groups":["network"]}`), 0o600); err != nil {
				return err
			}
			return os.Symlink(target, path)
		},
	} {
		_ = os.Remove(path)
		if err := write(); err != nil {
			t.Fatal(err)
		}
		if err := hb.Ready(t.Context()); err == nil {
			t.Errorf("%s: heartbeat accepted", name)
		}
	}
	_ = os.Remove(path)
	if err := os.WriteFile(path, []byte(`{"version":1,"bootID":"boot-1","uptime":1000,"groups":["network"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := hb.Ready(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Arming checks that the watchdog restores every group of the entry, also
// one that only some generations write.
func TestArmRequiresTheEntryGroups(t *testing.T) {
	f := newFixture(t)
	if _, err := f.openWatchdog(t).Watch(t.Context()); err != nil {
		t.Fatal(err)
	}
	hb := &HeartbeatWatchdog{Dir: f.dir, Groups: []string{"network"}, Clock: f.clock}
	if err := hb.Arm(t.Context(), Entry{Groups: []string{"network"}}); err != nil {
		t.Fatal(err)
	}
	if err := hb.Arm(t.Context(), Entry{Groups: []string{"network", "management"}}); err == nil || !strings.Contains(err.Error(), "management") {
		t.Fatalf("armed for a group the watchdog does not restore: %v", err)
	}
}
