// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// kubermatic-labs/sonic-operator#128: a process that found a Reboot Running
// without an entry, and finds the entry of a Reboot started by another
// process when it records the id, does not claim that the Reboot never
// started.
//
// Before, recordNeverStarted took any entry of the id as its own, and the
// status said "this switch never started it" about a Reboot that ran.
func TestRecordNeverStartedDoesNotTakeAStartedEntryForItsOwn(t *testing.T) {
	dir := filepath.Join(privateTempDir(t), "commands")
	S := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	rec := newExecutedRecord(dir)
	if _, err := rec.Create(S.Add(-24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	x := rebootRequest(S)
	cmd := &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{UID: "uid"}, Spec: api.SwitchCommandSpec{Request: x}}
	// The other process records and starts the Reboot.
	if err := newExecutedRecord(dir).Add(entryFor(x, "uid", "boot-a", S), S); err != nil {
		t.Fatal(err)
	}
	s := &Switchlet{commands: &commandRunner{record: rec}}
	if err := s.recordNeverStarted(cmd, S); !errors.Is(err, errRecordedAsStarted) {
		t.Fatalf("recording a started Reboot as never started: %v", err)
	}
	// An entry recorded as never started, by this or another process, is
	// what was to be recorded.
	y := rebootRequest(S)
	y.ID = "boot-y"
	cmd.Spec.Request = y
	if err := newExecutedRecord(dir).Add(neverStartedEntry(y, "uid", S), S); err != nil {
		t.Fatal(err)
	}
	if err := s.recordNeverStarted(cmd, S); err != nil {
		t.Fatalf("an id already recorded as never started: %v", err)
	}
}

// kubermatic-labs/sonic-operator#128: a Reboot whose id another process
// records as never started, after this process admitted it and before it
// records it, is refused with that reason, not as a Reboot that already ran.
func TestRebootRecordedAsNeverStartedByAnotherProcessIsReportedSo(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		t.Fatal(err)
	}
	r := valid(api.SwitchCommandRequest{ID: "raced", Command: api.SwitchCommandReboot})
	fc := &raceCommander{fakeCommander: fakeCommander{boot: "boot-a"}, before: func() {
		// The other process found the request Running without an entry
		// and recorded it as never started.
		if err := newExecutedRecord(e.record).Add(neverStartedEntry(&r, "uid", time.Now()), time.Now()); err != nil {
			t.Error(err)
		}
	}}
	e.start(fc)
	if err := e.issue(r); err != nil {
		t.Fatal(err)
	}
	st := e.waitFor(r.ID)
	if len(fc.runs()) != 0 {
		t.Fatalf("the Reboot ran: %v", fc.runs())
	}
	if st.Reason != api.SwitchCommandReasonAlreadyRun || !strings.Contains(st.Message, "never started") || strings.Contains(st.Message, "already recorded as executed") {
		t.Fatalf("raced: %s %s: %s", st.Phase, st.Reason, st.Message)
	}
}

// kubermatic-labs/sonic-operator#128: a record lock that another process
// holds for longer than the lock wait delays a Reboot; it does not refuse
// it. Before, the Reboot was refused with RecordUnavailable.
func TestRebootWaitsForARecordLockHeldElsewhere(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		t.Fatal(err)
	}
	other := newExecutedRecord(e.record)
	d, err := other.openDir(false)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.lock(d); err != nil {
		t.Fatal(err)
	}
	fc := &fakeCommander{boot: "boot-a"}
	_, _ = e.startPrepared(fc, nopApplier{}, nil, func(s *Switchlet) { s.commands.record.lockWait = 20 * time.Millisecond })
	r := valid(api.SwitchCommandRequest{ID: "locked", Command: api.SwitchCommandReboot})
	if err := e.issue(r); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	if st := e.get().Status; st.RequestID == r.ID {
		t.Fatalf("the Reboot was reported while the lock was held elsewhere: %s %s: %s", st.Phase, st.Reason, st.Message)
	}
	_ = d.Close()
	if st := e.waitFor(r.ID); st.Phase != api.SwitchCommandSucceeded || len(fc.runs()) != 1 {
		t.Fatalf("after the lock was released: runs %v, %s %s: %s", fc.runs(), st.Phase, st.Reason, st.Message)
	}
}

// raceCommander calls before when the switchlet reads the boot ID, which it
// does after admitting a Reboot and before it records it.
type raceCommander struct {
	fakeCommander
	before func()
	done   bool
}

func (c *raceCommander) BootID() (string, error) {
	if !c.done {
		c.done = true
		c.before()
	}
	return c.fakeCommander.BootID()
}

// kubermatic-labs/sonic-operator#128: the claim on the record is held by one
// process at a time and goes with the process (its file description).
func TestRecordClaimIsExclusive(t *testing.T) {
	dir := filepath.Join(privateTempDir(t), "commands")
	a, b := newExecutedRecord(dir), newExecutedRecord(dir)
	// No record directory yet: no claim to take, nothing refused.
	release, err := a.claim()
	if err != nil {
		t.Fatalf("claim without a record directory: %v", err)
	}
	release()
	if _, err := a.Create(time.Now()); err != nil {
		t.Fatal(err)
	}
	release, err = a.claim()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.claim(); !errors.Is(err, errClaimed) {
		t.Fatalf("a second process took the claim: %v", err)
	}
	release()
	release() // a second release does nothing
	release, err = b.claim()
	if err != nil {
		t.Fatalf("after the first process released it: %v", err)
	}
	release()
	var nilRecord *executedRecord
	if release, err := nilRecord.claim(); err != nil {
		t.Fatalf("no record configured: %v", err)
	} else {
		release()
	}
}

// kubermatic-labs/sonic-operator#128: a second switchlet process that shares
// the record leaves a Reboot alone while the first one handles it. A new
// request is not admitted, and a request status shows Running, without an
// entry yet (the first process wrote Running and has not recorded it), is
// neither recorded as never started nor reported as interrupted. Once the
// first process is gone (its claim released), the Running request is judged
// as one a switchlet left behind.
//
// Before, the second process recorded the first one's Reboot as never
// started and wrote Failed/Interrupted over its Running status, and the
// first one was refused with AlreadyRun when it came to record it.
func TestRebootClaimedByAnotherProcessIsLeftAlone(t *testing.T) {
	e := newCommandEnv(t)
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		t.Fatal(err)
	}
	other := newExecutedRecord(e.record)
	release, err := other.claim()
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	// A new Reboot waits.
	fc := &fakeCommander{boot: "boot-b"}
	stop := e.start(fc)
	r := valid(api.SwitchCommandRequest{ID: "new", Command: api.SwitchCommandReboot})
	if err := e.issue(r); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	if st := e.get().Status; st.RequestID == r.ID || len(fc.runs()) != 0 {
		t.Fatalf("a Reboot was handled while another process held the claim: runs %v, %+v", fc.runs(), st)
	}
	stop()
	if err := e.admin.Delete(t.Context(), e.get()); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.Create(t.Context(), &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", OwnerReferences: owner(switchUID)}}); err != nil {
		t.Fatal(err)
	}

	// The other process wrote Running for its Reboot and records it next.
	theirs := valid(api.SwitchCommandRequest{ID: "theirs", Command: api.SwitchCommandReboot})
	e.setRunning(theirs, time.Now(), "boot-b")
	stop = e.start(fc)
	time.Sleep(time.Second)
	if st := e.get().Status; st.Phase != api.SwitchCommandRunning || st.Reason != "" || st.Message != "" {
		t.Fatalf("the Running status of the other process's Reboot was changed: %+v", st)
	}
	if entry, err := other.Lookup(theirs.ID); err != nil || entry != nil {
		t.Fatalf("the other process's Reboot was recorded by this one: %+v, %v", entry, err)
	}
	// The other process records it and runs it; this one still waits.
	if err := other.Add(entryFor(&theirs, switchUID, "boot-b", time.Now()), time.Now()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if st := e.get().Status; st.Phase != api.SwitchCommandRunning || st.Reason != "" {
		t.Fatalf("the Running status of the other process's Reboot was changed: %+v", st)
	}
	stop()

	// The other process is gone before it wrote a result, in the same boot:
	// the Reboot is judged by its entry, as after a restart, and not run.
	release()
	e.start(fc)
	if st := e.waitFor(theirs.ID); st.Phase != api.SwitchCommandFailed || st.Reason != api.SwitchCommandReasonInterrupted {
		t.Fatalf("after the other process was gone: %s %s: %s", st.Phase, st.Reason, st.Message)
	}
	if len(fc.runs()) != 0 {
		t.Fatalf("ran: %v", fc.runs())
	}
}
