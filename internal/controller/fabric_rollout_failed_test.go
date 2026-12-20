// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"strings"
	"testing"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// The tests in this file cover status.rollout.failed beyond its 500
// entries: the failures that do not fit are counted, and identified by a
// digest, so that a failure already reported never pauses the rollout again
// merely because it moved from the count into the list, and a new one
// always does.

// failedFabric returns a fixture with n members that rolled back R1, named
// leaf-0000 and so on.
func failedFabric(t *testing.T, n int) *stepFixture {
	f := newStepFixture(t, api.FabricRollout{})
	for i := range n {
		name := fmt.Sprintf("leaf-%04d", i)
		f.converged(name, nil)
		f.written(name, "R1", true)
		f.failed(name)
	}
	return f
}

// After an upgrade, a stored status with more failures than MaxItems is cut
// down. The failures cut were reported: they are counted, and do not pause
// the rollout.
func TestRolloutCutDownOfTheFailedListDoesNotPause(t *testing.T) {
	f := failedFabric(t, maxFailedListed+10)
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutDegraded, Reason: api.FabricRolloutReasonUnconverged}
	for i := range maxFailedListed + 10 {
		prev.Failed = append(prev.Failed, api.FabricRolloutRelease{Switch: fmt.Sprintf("leaf-%04d", i), Revision: unitRevision("R1")})
	}
	st := f.step(prev)
	if len(st.Failed) != maxFailedListed || st.FailedNotListed != 10 {
		t.Fatalf("want %d listed and 10 counted, got %d and %d", maxFailedListed, len(st.Failed), st.FailedNotListed)
	}
	if st.Phase == api.FabricRolloutPaused {
		t.Fatalf("the cut-down paused the rollout for failures already reported: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	if st = f.step(st); st.Phase == api.FabricRolloutPaused {
		t.Fatalf("the counted failures paused the rollout in the next step: %s", st.Message)
	}
}

// With more failures than the list holds, resumed past, repairing listed
// failures in waves moves counted failures into the list without pausing
// again; a new failure still pauses, also while the list is full.
func TestRolloutMovesCountedFailuresIntoTheListWithoutPausing(t *testing.T) {
	for _, tc := range []struct{ failures, wave int }{{maxFailedListed + 1, 1}, {2000, 100}} {
		t.Run(fmt.Sprint(tc.failures), func(t *testing.T) {
			f := failedFabric(t, tc.failures)
			st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing})
			counted := int32(tc.failures - maxFailedListed)
			if st.Reason != api.FabricRolloutReasonFailed || st.FailedNotListed != counted {
				t.Fatalf("want Paused/Failed with %d counted, got %s/%s (%d): %s", counted, st.Phase, st.Reason, st.FailedNotListed, st.Message)
			}
			if !strings.Contains(st.Message, fmt.Sprintf("and %d more not listed", counted)) {
				t.Fatalf("the message counts the failures not listed: %s", st.Message)
			}
			f.in.spec.Resume = "1"
			if st = f.step(st); st.Phase == api.FabricRolloutPaused {
				t.Fatalf("still paused after the resume: %s", st.Message)
			}

			// Repair the listed failures in waves until every failure has
			// been listed once.
			repaired := 0
			for wave := 0; ; wave++ {
				last := st.FailedNotListed == 0
				for _, r := range st.Failed[:tc.wave] {
					f.written(r.Switch, "Fix", true)
					f.applied(r.Switch)
					repaired++
				}
				st = f.step(st)
				if st.Phase == api.FabricRolloutPaused {
					t.Fatalf("wave %d: paused for failures already reported after %d listed ones were repaired: %s", wave, repaired, st.Message)
				}
				left := tc.failures - repaired
				if len(st.Failed) != min(left, maxFailedListed) || int(st.FailedNotListed) != max(left-maxFailedListed, 0) {
					t.Fatalf("wave %d: want %d listed and %d counted, got %d and %d", wave, min(left, maxFailedListed), max(left-maxFailedListed, 0), len(st.Failed), st.FailedNotListed)
				}
				if last {
					break
				}
			}

			// A new failure pauses.
			f.converged("new", nil)
			f.written("new", "R1", true)
			f.failed("new")
			if st = f.step(st); st.Phase != api.FabricRolloutPaused || st.Reason != api.FabricRolloutReasonFailed || !strings.Contains(st.Message, "new") {
				t.Fatalf("want Paused/Failed naming the new failure, got %s/%s: %s", st.Phase, st.Reason, st.Message)
			}
		})
	}
}

// A new failure while the list is full pauses although no failure was
// repaired, and also when a counted failure was repaired by a release in
// the same step: the set of counted failures changed even though its size
// did not.
func TestRolloutPausesForANewFailureThatDoesNotFit(t *testing.T) {
	f := failedFabric(t, maxFailedListed+3)
	st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing})
	f.in.spec.Resume = "1"
	if st = f.step(st); st.Phase == api.FabricRolloutPaused {
		t.Fatalf("still paused after the resume: %s", st.Message)
	}

	// The last counted failure is repaired, outside the rollout's view
	// (its revision changes), and another switch rolls back in the same
	// step: the count stays at 3.
	f.written(fmt.Sprintf("leaf-%04d", maxFailedListed+2), "Fix", true)
	f.applied(fmt.Sprintf("leaf-%04d", maxFailedListed+2))
	f.converged("new", nil)
	f.written("new", "R1", true)
	f.failed("new")
	st = f.step(st)
	if st.FailedNotListed != 3 {
		t.Fatalf("setup: want 3 counted, got %d", st.FailedNotListed)
	}
	if st.Phase != api.FabricRolloutPaused || st.Reason != api.FabricRolloutReasonFailed {
		t.Fatalf("want Paused/Failed: a new failure took the place of a repaired counted one, got %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
}

// A counted failure whose newer revision is released through the rollout
// is listed with its batch, so its repair does not change the counted set
// and does not pause the rollout again.
func TestRolloutRepairOfACountedFailureDoesNotPause(t *testing.T) {
	f := failedFabric(t, maxFailedListed+2)
	st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing})
	f.in.spec.Resume = "1"
	if st = f.step(st); st.Phase == api.FabricRolloutPaused {
		t.Fatalf("still paused after the resume: %s", st.Message)
	}
	counted := fmt.Sprintf("leaf-%04d", maxFailedListed+1)
	f.pending(counted, "Fix")
	st = f.step(st)
	if len(st.Batch) != 1 || !containsRelease(st.Batch, counted, unitRevision("Fix")) {
		t.Fatalf("want batch [%s], got %v (%s/%s: %s)", counted, releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
	if !containsRelease(st.Failed, counted, unitRevision("R1")) || st.FailedNotListed != 2 {
		t.Fatalf("want the released counted failure listed and another counted in its place, got listed=%t counted=%d", containsRelease(st.Failed, counted, unitRevision("R1")), st.FailedNotListed)
	}
	for range 2 {
		if st = f.step(st); st.Phase == api.FabricRolloutPaused {
			t.Fatalf("paused while a counted failure is repaired: %s", st.Message)
		}
	}
	f.written(counted, "Fix", true)
	f.applied(counted)
	if st = f.step(st); st.Phase == api.FabricRolloutPaused {
		t.Fatalf("paused once a counted failure was repaired: %s", st.Message)
	}
	if containsRelease(st.Failed, counted, unitRevision("R1")) {
		t.Fatalf("the repaired failure is still listed")
	}
}

// A counted failure that ends other than by a release (its switch leaves
// the fabric) changes the counted set in a way the rollout cannot tell from
// a new failure: while other failures are counted it pauses once more, and
// says why. A failure that leaves and rejoins is a new failure.
func TestRolloutPausesWhenACountedFailureLeavesTheFabric(t *testing.T) {
	f := failedFabric(t, maxFailedListed+3)
	st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing})
	f.in.spec.Resume = "1"
	if st = f.step(st); st.Phase == api.FabricRolloutPaused {
		t.Fatalf("still paused after the resume: %s", st.Message)
	}
	leaving := fmt.Sprintf("leaf-%04d", maxFailedListed+2)
	sw, sc := f.in.members[leaving], f.in.configs[leaving]
	delete(f.in.members, leaving)
	delete(f.in.configs, leaving)
	st = f.step(st)
	if st.Phase != api.FabricRolloutPaused || st.Reason != api.FabricRolloutReasonFailed || !strings.Contains(st.Message, "cannot tell the new ones") {
		t.Fatalf("want Paused/Failed explaining why, got %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	f.in.spec.Resume = "2"
	if st = f.step(st); st.Phase == api.FabricRolloutPaused {
		t.Fatalf("still paused after the resume: %s", st.Message)
	}
	f.in.members[leaving], f.in.configs[leaving] = sw, sc
	if st = f.step(st); st.Phase != api.FabricRolloutPaused || st.Reason != api.FabricRolloutReasonFailed {
		t.Fatalf("want Paused/Failed when a switch rejoins with a rolled-back revision, got %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
}

// A failure that happens while the rollout is paused because a batch passed
// its progress deadline, or because a sent revision was superseded, is
// named in that pause's message before the resume acknowledges it.
func TestRolloutReportsAFailureDuringAStickyPause(t *testing.T) {
	for _, reason := range []string{api.FabricRolloutReasonDeadlineExceeded, api.FabricRolloutReasonSuperseded} {
		t.Run(reason, func(t *testing.T) {
			f := newStepFixture(t, api.FabricRollout{})
			f.converged("a", nil)
			f.converged("z", nil)
			f.pending("a", "R1")
			st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing})
			f.written("a", "R1", true)
			if reason == api.FabricRolloutReasonSuperseded {
				f.pending("a", "R2")
			} else {
				f.in.now = f.in.now.Add(f.in.deadline() + time.Second)
			}
			if st = f.step(st); st.Reason != reason {
				t.Fatalf("setup: want Paused/%s, got %s/%s: %s", reason, st.Phase, st.Reason, st.Message)
			}
			f.written("z", "R9", true)
			f.failed("z")
			st = f.step(st)
			if st.Reason != reason || !strings.Contains(st.Message, "While paused, z rolled back") {
				t.Fatalf("want the %s pause to name z's failure, got %s/%s: %s", reason, st.Phase, st.Reason, st.Message)
			}
			f.in.spec.Resume = "1"
			if st = f.step(st); st.Phase == api.FabricRolloutPaused && st.Reason == api.FabricRolloutReasonFailed {
				t.Fatalf("the resume acknowledges the failure it reported, got %s/%s: %s", st.Phase, st.Reason, st.Message)
			}
		})
	}
}

// A status written before failedNotListedDigest existed counts the failures
// not listed only by number. When a counted failure leaves the fabric and a
// new one appears in the same step, the number stays the same; the new
// failure must still pause the rollout. Without the digest the rollout
// cannot tell, so it reports every failure not listed once, and writes the
// digest with that step.
func TestRolloutReportsFailuresCountedWithoutADigestOnce(t *testing.T) {
	f := failedFabric(t, maxFailedListed+1)
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutDegraded, Reason: api.FabricRolloutReasonUnconverged, FailedNotListed: 1}
	for i := range maxFailedListed {
		prev.Failed = append(prev.Failed, api.FabricRolloutRelease{Switch: fmt.Sprintf("leaf-%04d", i), Revision: unitRevision("R1")})
	}
	counted := fmt.Sprintf("leaf-%04d", maxFailedListed)
	delete(f.in.members, counted)
	delete(f.in.configs, counted)
	f.converged("new", nil)
	f.written("new", "R1", true)
	f.failed("new")
	st := f.step(prev)
	if st.Phase != api.FabricRolloutPaused {
		t.Fatalf("a new failure (switch new) did not pause the rollout: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	if st.FailedNotListedDigest == "" || !strings.Contains(st.Message, "without failedNotListedDigest") {
		t.Fatalf("want the digest written and the message to say why every failure is reported, got digest %q: %s", st.FailedNotListedDigest, st.Message)
	}
	// Once resumed, the digest knows the counted failures: no second pause.
	f.in.spec.Resume = "1"
	if st = f.step(st); st.Phase == api.FabricRolloutPaused {
		t.Fatalf("want no pause after the resume, got %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	if st = f.step(st); st.Phase == api.FabricRolloutPaused {
		t.Fatalf("want no pause in the next step, got %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
}

// A status written before failedNotListedDigest existed, with failures
// counted and nothing new: the rollout cannot tell that the counted failure
// is the one reported before (a counted failure that ended and a new one in
// the same step keep the number unchanged, see above), so the first step
// pauses once, naming it and saying why, as the docs (Upgrading) state; after
// the resume the digest knows it.
func TestRolloutUpgradeWithCountedFailuresPausesOnceWithoutANewFailure(t *testing.T) {
	f := failedFabric(t, maxFailedListed+1)
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutDegraded, Reason: api.FabricRolloutReasonUnconverged, FailedNotListed: 1}
	for i := range maxFailedListed {
		prev.Failed = append(prev.Failed, api.FabricRolloutRelease{Switch: fmt.Sprintf("leaf-%04d", i), Revision: unitRevision("R1")})
	}
	counted := fmt.Sprintf("leaf-%04d", maxFailedListed)
	st := f.step(prev)
	if st.Phase != api.FabricRolloutPaused || !strings.Contains(st.Message, "1 switches not listed") || !strings.Contains(st.Message, "without failedNotListedDigest") {
		t.Fatalf("want one pause counting the failure not listed (%s) and saying why: %s/%s: %s", counted, st.Phase, st.Reason, st.Message)
	}
	f.in.spec.Resume = "1"
	for range 2 {
		if st = f.step(st); st.Phase == api.FabricRolloutPaused {
			t.Fatalf("want no pause after the resume, got %s/%s: %s", st.Phase, st.Reason, st.Message)
		}
	}
}

// A resume acknowledges only failures a message named, or counted as not
// listed in status.rollout.failed: a pause for more than five failures in
// one step names each of them, and so does a sticky pause whose message
// has grown past its bound.
func TestRolloutNamesEveryFailureAResumeAcknowledges(t *testing.T) {
	t.Run("more than five in one step", func(t *testing.T) {
		f := newStepFixture(t, api.FabricRollout{})
		for i := range 7 {
			n := fmt.Sprintf("leaf-%d", i)
			f.converged(n, nil)
			f.written(n, "R1", true)
			f.failed(n)
		}
		st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing})
		for i := range 7 {
			if n := fmt.Sprintf("leaf-%d", i); !strings.Contains(st.Message, n) {
				t.Errorf("the pause does not name %s, and the resume acknowledges it: %s", n, st.Message)
			}
		}
	})
	t.Run("more than the list holds", func(t *testing.T) {
		f := failedFabric(t, maxFailedListed+7)
		st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing})
		for i := range maxFailedListed {
			if n := fmt.Sprintf("leaf-%04d", i); !strings.Contains(st.Message, n) {
				t.Fatalf("the pause does not name %s: %s", n, st.Message)
			}
		}
		if !strings.Contains(st.Message, "and 7 more not listed") {
			t.Fatalf("the pause counts the failures that do not fit into the list: %s", st.Message)
		}
	})
	t.Run("past the bound of a sticky pause's message", func(t *testing.T) {
		f := newStepFixture(t, api.FabricRollout{})
		f.converged("a", nil)
		f.pending("a", "R1")
		st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing})
		f.written("a", "R1", true)
		f.in.now = f.in.now.Add(f.in.deadline() + 1)
		if st = f.step(st); st.Reason != api.FabricRolloutReasonDeadlineExceeded {
			t.Fatalf("setup: %s/%s", st.Phase, st.Reason)
		}
		for i := 0; len(st.Message) <= maxStickyMessage; i++ {
			n := fmt.Sprintf("late-%03d", i)
			f.converged(n, nil)
			f.written(n, "R1", true)
			f.failed(n)
			if st = f.step(st); !strings.Contains(st.Message, n) {
				t.Fatalf("%s is not named: %s", n, st.Message)
			}
		}
		if !strings.Contains(st.Message, stickyMessageFull) {
			t.Fatalf("a message past its bound says so: %s", st.Message)
		}
		f.converged("late-999", nil)
		f.written("late-999", "R1", true)
		f.failed("late-999")
		if st = f.step(st); !strings.Contains(st.Message, "late-999") || st.Reason != api.FabricRolloutReasonDeadlineExceeded {
			t.Fatalf("late-999 rolled back after the message reached %d bytes; it is not named and the resume would acknowledge it: %s/%s", len(st.Message), st.Phase, st.Reason)
		}
	})
}

// kubermatic-labs/sonic-operator#122 (seeds 26701 and 27383 of
// TestRolloutRandomSteps): a switch rolls back while the rollout is aborted
// and, at the same time, paused until a resume for another reason (here an
// out-of-order apply; the pause replaces the phase Aborted). The resume ends
// both and acknowledges the failure, so the pause's message names it.
//
// Before, an aborted rollout added no failure to the message of a sticky
// pause, and only the phase Aborted listed failures: the resume acknowledged
// a failure no message named.
func TestRolloutFailureWhileAbortedAndPausedIsNamed(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("a", nil)
	f.written("a", "R1", true)
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutPaused, Reason: api.FabricRolloutReasonOutOfOrderApply, Aborted: true,
		BatchNumber: 2, Stalled: []string{"a"}, Message: "Batch 2: an out-of-order apply"}
	f.failed("a")
	st := f.step(prev)
	if st.Reason != api.FabricRolloutReasonOutOfOrderApply || len(st.Failed) != 1 {
		t.Fatalf("setup: want the sticky pause kept and the failure listed: %s/%s failed %v", st.Phase, st.Reason, st.Failed)
	}
	if !strings.Contains(st.Message, "a rolled back") {
		t.Fatalf("the failure that the resume acknowledges is not named: %s", st.Message)
	}
}
