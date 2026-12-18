// SPDX-License-Identifier: Apache-2.0

package txn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

// The independent rollback watchdog is a separate binary and systemd unit
// (cmd/host-recovery). It opens the same journal with the same table group
// drivers and runs Watch on every activation. It does not depend on the
// agent process: a crashed, hung or half-upgraded agent cannot stop a
// rollback once the deadline has passed and the journal lock is free.
//
// After every successful pass the watchdog writes a heartbeat into the
// journal directory. The agent's HeartbeatWatchdog reads it and refuses to
// apply unless it is recent, on this boot, and covers every table group the
// agent writes: an inactive watchdog unit stops refreshing it.

const (
	heartbeatFile    = "watchdog.json"
	heartbeatVersion = 1
	maxHeartbeatSize = 64 << 10
)

// DefaultWatchdogMaxAge is how old the watchdog heartbeat may be before the
// engine refuses to apply. The watchdog timer runs every 5 seconds.
const DefaultWatchdogMaxAge = 20 * time.Second

// WatchdogGrace is how long after the deadline the watchdog leaves a
// generation to the agent's own deadline timer. The watchdog is the
// backstop: with a running agent the agent rolls back first.
const WatchdogGrace = 3 * time.Second

// DefaultWatchdogLockWait bounds how long one watchdog pass waits for the
// journal lock. The agent holds it while it applies and verifies (bounded by
// the deadline minus the confirm window), not while a generation waits for
// confirmation.
const DefaultWatchdogLockWait = 20 * time.Second

// Heartbeat is written by the watchdog after every successful pass.
type Heartbeat struct {
	Version int `json:"version"`
	// BootID and Uptime are the boot-relative time of the pass.
	BootID string  `json:"bootID"`
	Uptime float64 `json:"uptime"`
	// Groups are the table groups the watchdog can restore.
	Groups []string `json:"groups"`
}

// Watch is one pass of the independent rollback watchdog. It does not need
// Recover and never treats a running agent as crashed:
//
//   - an entry whose rollback is incomplete is restored again;
//   - an entry whose deadline passed on this boot (plus WatchdogGrace) is
//     restored and its generation latched as failed, the same as the
//     agent's own deadline timer does;
//   - an entry from an earlier boot is restored and the reboot is counted
//     as a crash, the same as Recover does;
//   - an entry still inside its deadline on this boot is left alone.
//
// After a successful pass it writes the heartbeat. It reports whether a
// rollback completed.
func (e *Engine) Watch(ctx context.Context) (bool, error) {
	now, err := e.opts.Clock.Now()
	if err != nil {
		return false, fmt.Errorf("boot clock: %w", err)
	}
	lockCtx, cancel := context.WithTimeout(ctx, DefaultWatchdogLockWait)
	unlock, err := e.lock(lockCtx)
	cancel()
	if err != nil {
		return false, fmt.Errorf("transaction journal lock: %w", err)
	}
	defer unlock()
	st, err := e.store.load()
	if err != nil {
		return false, err
	}
	done := false
	if ent := st.Entry; ent != nil {
		act := true
		switch {
		case ent.Phase == PhaseRollingBack:
		case ent.BootID != now.ID:
			e.countCrash(st, ent, "switch rebooted")
		case now.Seconds < ent.DeadlineUptime+WatchdogGrace.Seconds():
			act = false
		default:
			ent.Reason, ent.Latch = reasonDeadline+" (rollback watchdog)", true
		}
		if act {
			if ent.Phase != PhaseRollingBack {
				ent.Phase = PhaseRollingBack
				if err := e.save(st); err != nil {
					return false, err
				}
				e.opts.Logf("transaction %s for generation %s: rolling back: %s", ent.ID, ent.Generation, ent.Reason)
			}
			if err := e.rollback(Within(ctx), st, "", false); err != nil {
				return false, err
			}
			done = true
		}
	}
	if st.Entry == nil {
		if err := e.store.removeSnapshots(nil); err != nil {
			return done, err
		}
	}
	groups := make([]string, 0, len(e.groups))
	for name := range e.groups {
		groups = append(groups, name)
	}
	slices.Sort(groups)
	data, err := json.Marshal(Heartbeat{Version: heartbeatVersion, BootID: now.ID, Uptime: now.Seconds, Groups: groups})
	if err != nil {
		return done, err
	}
	if err := e.store.writeFile(heartbeatFile, data); err != nil {
		return done, fmt.Errorf("watchdog heartbeat: %w", err)
	}
	return done, nil
}

// countCrash records that a restart or reboot interrupted ent and sets its
// rollback reason. The generation is latched once MaxCrashes is reached.
func (e *Engine) countCrash(st *state, ent *Entry, cause string) {
	if st.Crashes == nil || !st.Crashes.Generation.Same(ent.Generation) {
		st.Crashes = &Crashes{Generation: ent.Generation}
	}
	st.Crashes.Count++
	ent.Latch = st.Crashes.Count >= e.opts.MaxCrashes
	ent.Reason = fmt.Sprintf("%s during phase %s (attempt %d of %d)", cause, ent.Phase, st.Crashes.Count, e.opts.MaxCrashes)
}

// HeartbeatWatchdog is the agent's view of the independent watchdog. It is
// ready when the watchdog's heartbeat in the journal directory is from this
// boot, at most MaxAge old, and covers every group in Groups.
type HeartbeatWatchdog struct {
	Dir    string
	Groups []string
	// MaxAge defaults to DefaultWatchdogMaxAge.
	MaxAge time.Duration
	// Clock defaults to SystemClock.
	Clock Clock
}

var errNoHeartbeat = errors.New("no heartbeat from the rollback watchdog; is its systemd timer active?")

// ReadHeartbeat reads the watchdog heartbeat in dir.
func ReadHeartbeat(dir string) (Heartbeat, error) {
	var hb Heartbeat
	f, err := os.OpenFile(filepath.Join(dir, heartbeatFile), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return hb, errNoHeartbeat
	}
	if err != nil {
		return hb, fmt.Errorf("watchdog heartbeat: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return hb, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return hb, fmt.Errorf("watchdog heartbeat must be a private regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxHeartbeatSize+1))
	if err != nil {
		return hb, err
	}
	if len(data) > maxHeartbeatSize {
		return hb, fmt.Errorf("watchdog heartbeat too large")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&hb); err != nil || d.More() || hb.Version != heartbeatVersion {
		return Heartbeat{}, fmt.Errorf("invalid watchdog heartbeat")
	}
	return hb, nil
}

// Ready implements Watchdog.
func (w *HeartbeatWatchdog) Ready(ctx context.Context) error {
	return w.covers(ctx, w.Groups)
}

// covers checks the heartbeat and that it covers groups.
func (w *HeartbeatWatchdog) covers(_ context.Context, groups []string) error {
	if err := secureDir(w.Dir); err != nil {
		return err
	}
	hb, err := ReadHeartbeat(w.Dir)
	if err != nil {
		return err
	}
	clock := w.Clock
	if clock == nil {
		clock = SystemClock{}
	}
	now, err := clock.Now()
	if err != nil {
		return fmt.Errorf("boot clock: %w", err)
	}
	maxAge := w.MaxAge
	if maxAge <= 0 {
		maxAge = DefaultWatchdogMaxAge
	}
	if hb.BootID != now.ID {
		return fmt.Errorf("the rollback watchdog has not run since boot; is its systemd timer active?")
	}
	age := time.Duration((now.Seconds - hb.Uptime) * float64(time.Second))
	if age > maxAge || age < -time.Second {
		return fmt.Errorf("the rollback watchdog last ran %s ago (limit %s); is its systemd timer active?", age.Round(time.Second), maxAge)
	}
	for _, g := range groups {
		if !slices.Contains(hb.Groups, g) {
			return fmt.Errorf("the rollback watchdog cannot restore table group %q; upgrade it", g)
		}
	}
	return nil
}

// Arm implements Watchdog. The journaled entry is what the watchdog reads;
// arming checks again that it runs and that it can restore every table group
// of the entry, also one outside Groups that only some generations write.
func (w *HeartbeatWatchdog) Arm(ctx context.Context, e Entry) error {
	return w.covers(ctx, append(slices.Clone(w.Groups), e.Groups...))
}

// Disarm implements Watchdog. The completed journal entry disarms it.
func (w *HeartbeatWatchdog) Disarm(context.Context, string) error { return nil }
