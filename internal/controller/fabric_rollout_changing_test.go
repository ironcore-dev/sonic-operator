// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// s's agent refused generation 3 as switchlet and was then restarted as a
// push agent; a newer revision is held for s, so nothing sends to s and the
// refusal stays recorded. s's canary peer p waits for s, which may be
// changing; s is released ahead of its stage as the repair (only s
// changes), and once it converged p goes. No operator action is needed.
func TestRolloutReleasesAPeerWithAStaleRefusalAheadAsTheRepair(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{Stages: []api.FabricRolloutStage{canaryStage}})
	f.converged("p", map[string]string{"canary": "true"})
	f.converged("s", nil)
	f.mlag("p", "s")
	f.written("s", "R0", false)
	f.refused("s")
	f.pending("s", "R2")
	f.pending("p", "R1")
	st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1, Stalled: []string{"s"}})
	if !slices.Equal(releaseNames(st.Batch), []string{"s"}) {
		t.Fatalf("want s released alone as the repair: batch %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
	// The compiler writes R2 and the push agent applies it.
	f.written("s", "R2", true)
	f.applied("s")
	if st = f.step(st); !slices.Equal(releaseNames(st.Batch), []string{"p"}) {
		t.Fatalf("want p released once s converged: batch %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
}

// a rolled back and its repair is pending; its MLAG peer b, a push switch,
// was sent R1 (it may be applying it) and is stalled with R2 held. a goes
// only after b: b's repair is released first.
func TestRolloutReleasesASentUnappliedPeerFirst(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("a", nil)
	f.converged("b", nil)
	f.mlag("a", "b")
	f.written("a", "R1", true)
	f.failed("a")
	f.pending("a", "R2")
	f.written("b", "R1", true)
	f.pending("b", "R2")
	st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 2, Stalled: []string{"b"},
		Failed: []api.FabricRolloutRelease{{Switch: "a", Revision: unitRevision("R1")}}})
	if !slices.Equal(releaseNames(st.Batch), []string{"b"}) {
		t.Fatalf("want b released alone first, as it may still be applying R1: batch %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}

	// b's agent is dead: the delivery cannot reach it, so R2 is written and
	// never sent. The rollout waits up to the deadline and says so; after
	// the resume a goes, as b is no longer changing.
	f.written("b", "R2", false)
	f.in.now = f.in.now.Add(f.in.deadline() + time.Second)
	st = f.step(st)
	if st.Reason != api.FabricRolloutReasonDeadlineExceeded || !strings.Contains(st.Message, "b") {
		t.Fatalf("want DeadlineExceeded naming b: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	f.in.spec.Resume = "r1"
	st = f.step(st)
	// b's never-sent generation is not listed next to a's (F8), and the
	// compiler holds it again.
	if slices.Contains(st.Stalled, "b") || !heldByCompiler(t, f, "b", st) {
		t.Fatalf("b's never-sent generation must be held while a is unsettled: stalled %v", st.Stalled)
	}
	f.pending("b", "R2")
	st = f.step(st)
	if !slices.Equal(releaseNames(st.Batch), []string{"a"}) {
		t.Fatalf("want a released once b is no longer changing: batch %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
}

// s's agent refused generation 3 as switchlet and was then restarted as a
// push agent. s was released R1 (generation 4, written, never sent) and
// left the fabric; p was released while s was gone. s rejoins: listed as
// stalled, its generation would be sent by the compiler next to p, so it is
// not listed, and the compiler holds it.
func TestRolloutDoesNotListANeverSentGenerationWithAStaleRefusalNextToThePeer(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("s", nil)
	f.mlag("p", "s")
	f.written("s", "R0", false)
	f.refused("s")
	f.written("s", "R1", false)
	f.in.configs["s"].Status.AttemptedGeneration = 3
	f.written("p", "R1", true)
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 2, BatchStartedAt: &metav1.Time{Time: f.in.now},
		Batch: []api.FabricRolloutRelease{{Switch: "p", Revision: unitRevision("R1")}}}
	st := f.step(prev)
	if slices.Contains(st.Stalled, "s") || !heldByCompiler(t, f, "s", st) {
		t.Fatalf("the compiler sends s's never-sent generation (stalled %v) while its MLAG peer p is in batch %v: %s/%s: %s",
			st.Stalled, releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
	// The compiler holds it. Should the agent still run as switchlet, it
	// applies it all the same: the rollout reports it.
	s := f.in.members["s"]
	s.Status.PendingSwitchConfig = &api.PendingSwitchConfig{Revision: unitRevision("R1"), Fabric: stepFabric, Since: metav1.Time{Time: f.in.now}}
	st = f.step(st)
	if st.Reason != api.FabricRolloutReasonOutOfOrderApply || !strings.Contains(st.Message, "MLAG peer p of s") {
		t.Fatalf("want the possible switchlet apply reported: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
}

// A switchlet switch rejoins with a written generation it has not applied
// and no newer revision held, while its MLAG peer is in the batch: its
// switchlet applies the generation, which cannot be prevented, so it is
// reported once.
func TestRolloutReportsASwitchletRejoinWithoutAHeldRevision(t *testing.T) {
	enableSwitchletDelivery(t, true)
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("s", nil)
	f.mlag("p", "s")
	f.in.members["s"].Spec.ConfigDelivery = api.ConfigDeliverySwitchlet
	f.written("s", "R1", false)
	f.written("p", "R1", true)
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 2, BatchStartedAt: &metav1.Time{Time: f.in.now},
		Batch: []api.FabricRolloutRelease{{Switch: "p", Revision: unitRevision("R1")}}}
	st := f.step(prev)
	if st.Reason != api.FabricRolloutReasonOutOfOrderApply || !strings.Contains(st.Message, "MLAG peer p of s") || !slices.Contains(st.Stalled, "s") {
		t.Fatalf("s's switchlet applies R1 while its MLAG peer p is in flight; want it listed and reported: batch %v stalled %v %s/%s: %s",
			releaseNames(st.Batch), st.Stalled, st.Phase, st.Reason, st.Message)
	}
	f.in.spec.Resume = "r1"
	if st = f.step(st); st.Phase == api.FabricRolloutPaused {
		t.Fatalf("reported once: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
}

// The same for a push switch that rejoins with a generation the manager may
// have sent (attemptedGeneration raised) and has not applied.
func TestRolloutReportsASentRejoinNextToAChangingPeer(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("s", nil)
	f.mlag("p", "s")
	f.written("s", "R1", true)
	f.written("p", "R1", true)
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 2, BatchStartedAt: &metav1.Time{Time: f.in.now},
		Batch: []api.FabricRolloutRelease{{Switch: "p", Revision: unitRevision("R1")}}}
	st := f.step(prev)
	if st.Reason != api.FabricRolloutReasonOutOfOrderApply || !strings.Contains(st.Message, "MLAG peer p of s") {
		t.Fatalf("want s reported: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
}

// Under the delivery's contract, attemptedGeneration is raised only once
// the agent was reached, just before the first mutating call. A switch the
// delivery could not reach was not sent its generation: with a newer
// revision held, its release leaves the batch as superseded, without a
// pause, and its newest revision is released next.
func TestRolloutLetsAnUnreachableReleaseGoWhenANewerRevisionIsHeld(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("x", nil)
	f.written("x", "R1", false) // the connection failed: attemptedGeneration not raised
	sc := f.in.configs["x"]
	for _, c := range []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
		meta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{Type: c, Status: metav1.ConditionFalse, Reason: appliedReasonFailed,
			Message: "connect: connection refused", ObservedGeneration: sc.Generation})
	}
	f.pending("x", "R2")
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1, BatchStartedAt: &metav1.Time{Time: f.in.now.Add(-time.Hour)},
		Batch: []api.FabricRolloutRelease{{Switch: "x", Revision: unitRevision("R1")}}}
	st := f.step(prev)
	if st.Phase == api.FabricRolloutPaused || slices.Contains(st.Stalled, "x") {
		t.Fatalf("an unreachable switch plus an ordinary edit needs no operator: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	if !containsRelease(st.Batch, "x", unitRevision("R2")) {
		t.Fatalf("want x's newest revision released: batch %v (%s/%s: %s)", st.Batch, st.Phase, st.Reason, st.Message)
	}
}

// The same release, but the delivery reached the agent and raised
// attemptedGeneration before its call failed: the generation may have been
// sent, and nothing sends it again while the newer revision is held. The
// rollout pauses with reason Superseded.
func TestRolloutPausesForAPossiblySentReleaseWhenANewerRevisionIsHeld(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("x", nil)
	f.written("x", "R1", true)
	f.pending("x", "R2")
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1, BatchStartedAt: &metav1.Time{Time: f.in.now},
		Batch: []api.FabricRolloutRelease{{Switch: "x", Revision: unitRevision("R1")}}}
	st := f.step(prev)
	if st.Reason != api.FabricRolloutReasonSuperseded || !stickyPause(st) {
		t.Fatalf("want a Superseded pause: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
}

// x's agent refused generation 3 as switchlet; x was released R1, written
// as generation 4 and never sent, and a newer revision is held. A switchlet
// may be applying generation 4, so the rollout waits; if the agent runs as
// push agent again, nothing does. The deadline pause says so, and after the
// resume x's newest revision is released.
func TestRolloutDeadlineNamesAStaleRefusalAndTheResumeReleasesTheNewestRevision(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("x", nil)
	f.written("x", "R0", false)
	f.refused("x")
	f.written("x", "R1", false)
	f.in.configs["x"].Status.AttemptedGeneration = 3
	f.pending("x", "R2")
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1, BatchStartedAt: &metav1.Time{Time: f.in.now},
		Batch: []api.FabricRolloutRelease{{Switch: "x", Revision: unitRevision("R1")}}}
	st := f.step(prev)
	if !inBatch(st, "x") {
		t.Fatalf("setup: x is waited for: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	f.in.now = f.in.now.Add(f.in.deadline() + time.Second)
	st = f.step(st)
	if st.Reason != api.FabricRolloutReasonDeadlineExceeded || !strings.Contains(st.Message, "refused a push as switchlet") {
		t.Fatalf("want a deadline pause naming the refusal: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	f.in.spec.Resume = "r1"
	st = f.step(st)
	if !containsRelease(st.Batch, "x", unitRevision("R2")) {
		t.Fatalf("want x's newest revision released after the resume: batch %v (%s/%s: %s)", st.Batch, st.Phase, st.Reason, st.Message)
	}
}

// The overflowed join is reported once and resumed past; once another
// switch of the full batch converges, x (whose peer in-000 is still in the
// batch) is not reported again.
func TestRolloutDoesNotReportAnOverflowedJoinAgainWhenTheBatchShrinks(t *testing.T) {
	enableSwitchletDelivery(t, true)
	f := newStepFixture(t, api.FabricRollout{BatchSize: maxBatchListed})
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1, BatchStartedAt: &metav1.Time{Time: f.in.now}}
	for i := range maxBatchListed {
		n := fmt.Sprintf("in-%03d", i)
		f.converged(n, nil)
		f.pending(n, "R1")
		prev.Batch = append(prev.Batch, api.FabricRolloutRelease{Switch: n, Revision: unitRevision("R1")})
	}
	f.converged("x", nil)
	f.mlag("x", "in-000")
	f.in.members["x"].Spec.ConfigDelivery = api.ConfigDeliverySwitchlet
	f.written("x", "R1", false)
	f.pending("x", "R2")
	st := f.step(prev)
	if st.Reason != api.FabricRolloutReasonOutOfOrderApply {
		t.Fatalf("setup: %s/%s", st.Phase, st.Reason)
	}
	f.in.spec.Resume = "r1"
	if st = f.step(st); st.Phase == api.FabricRolloutPaused {
		t.Fatalf("setup: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	f.written("in-499", "R1", true)
	f.applied("in-499")
	if st = f.step(st); st.Phase == api.FabricRolloutPaused {
		t.Fatalf("x's out-of-order apply was reported and resumed past; it is reported again once the batch has room: %s/%s: %.300s", st.Phase, st.Reason, st.Message)
	}
}

// When both the batch and the stalled list are full, a switch a switchlet
// applies out of order cannot be tracked, and the rollout cannot record
// that it reported it; every step's message names it instead.
func TestRolloutNamesAJoinThatFitsNeitherList(t *testing.T) {
	enableSwitchletDelivery(t, true)
	f := newStepFixture(t, api.FabricRollout{BatchSize: maxBatchListed})
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1, BatchStartedAt: &metav1.Time{Time: f.in.now}}
	for i := range maxBatchListed {
		n := fmt.Sprintf("in-%03d", i)
		f.converged(n, nil)
		f.pending(n, "R1")
		prev.Batch = append(prev.Batch, api.FabricRolloutRelease{Switch: n, Revision: unitRevision("R1")})
		m := fmt.Sprintf("st-%03d", i)
		f.converged(m, nil)
		f.written(m, "R1", true)
		prev.Stalled = append(prev.Stalled, m)
	}
	f.converged("x", nil)
	f.mlag("x", "in-000")
	// in-000 was sent its release already: a release not sent yet would be
	// withdrawn next to x (see withdrawUnsent), making room in the batch.
	f.written("in-000", "R1", true)
	f.in.members["x"].Spec.ConfigDelivery = api.ConfigDeliverySwitchlet
	f.written("x", "R1", false)
	f.pending("x", "R2")
	for i := 0; i < 2; i++ {
		st := f.step(prev)
		if !strings.Contains(st.Message, "x may be applying") || st.StalledNotListed != 1 {
			t.Fatalf("step %d: want x named and counted: stalledNotListed %d, %s/%s: %.400s", i, st.StalledNotListed, st.Phase, st.Reason, st.Message)
		}
		prev = st
	}
}

// While the rollout is aborted, a switch that rejoins with a generation the
// manager may have sent, next to a changing MLAG peer, is listed and
// reported all the same; the resume ends the pause and the abort.
func TestRolloutReportsASentRejoinWhileAborted(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("s", nil)
	f.mlag("p", "s")
	f.written("s", "R1", true)
	f.written("p", "R1", true)
	st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutAborted, Reason: api.FabricRolloutReasonAborted, Aborted: true, BatchNumber: 2, Stalled: []string{"p"}})
	if st.Reason != api.FabricRolloutReasonOutOfOrderApply || !strings.Contains(st.Message, "MLAG peer p of s") || !slices.Contains(st.Stalled, "s") {
		t.Fatalf("want s listed and reported while aborted: stalled %v %s/%s: %s", st.Stalled, st.Phase, st.Reason, st.Message)
	}
	f.in.spec.Resume = "r1"
	if st = f.step(st); st.Phase == api.FabricRolloutPaused || st.Aborted {
		t.Fatalf("the resume ends the pause and the abort: aborted %t %s/%s: %s", st.Aborted, st.Phase, st.Reason, st.Message)
	}
}
