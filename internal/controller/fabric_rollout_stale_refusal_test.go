// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// s's agent refused generation 3 as switchlet and was restarted as a push
// agent (stale refusal). s carries generation 4 (R1),
// written and never sent; the compiler holds it like a change (pending R1,
// the written revision itself). Its MLAG peer p was sent R1 and is in
// flight. joinOutOfOrderApplies puts s into the batch with revision R1
// because of the stale refusal; the batch entry (s, R1) is exactly what
// rolloutDecision accepts as a release, and the sticky OutOfOrderApply
// pause does not stop the compiler. The joined entry is marked as joined,
// so the compiler holds R1 while p is changing.
func TestRolloutStaleRefusalJoinIsNotSentNextToAnInFlightPeer(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("s", nil)
	f.mlag("p", "s")
	f.written("s", "R0", false)
	f.refused("s") // generation 3 refused; the agent is a push agent since
	f.written("s", "R1", false)
	f.in.configs["s"].Status.AttemptedGeneration = 3
	f.written("p", "R1", true) // p sent R1, in flight
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 2, BatchStartedAt: &metav1.Time{Time: f.in.now},
		Batch: []api.FabricRolloutRelease{{Switch: "p", Revision: unitRevision("R1")}}}
	st := f.step(prev)
	if !heldByCompiler(t, f, "s", st) {
		t.Fatalf("setup: compiler should hold s at first")
	}
	// The compiler held s's unsent generation: pending revision == written revision.
	f.in.members["s"].Status.PendingSwitchConfig = &api.PendingSwitchConfig{Revision: unitRevision("R1"), Fabric: stepFabric, Since: metav1.Time{Time: f.in.now}}
	st = f.step(st)
	t.Logf("after join: phase %s/%s batch %v stalled %v", st.Phase, st.Reason, releaseNames(st.Batch), st.Stalled)
	pInFlight := inBatch(st, "p") && f.in.mayBeApplying("p")
	if pInFlight && !heldByCompiler(t, f, "s", st) {
		t.Fatalf("the compiler sends s's never-sent generation R1 (batch %v, reason %s) while its MLAG peer p is in flight; "+
			"s's push agent applies it, so both members of the pair change at once", releaseNames(st.Batch), st.Reason)
	}
}

// The same state, after a deadline and a resume: s stays listed as stalled
// (the stale refusal makes mayBeApplying true). The compiler does not send a
// stalled switch's never-sent generation while its agent's refusal is
// recorded, so it is not pushed while p, silent and possibly applying R1, is
// still unconverged.
func TestRolloutStaleRefusalStalledIsNotSentNextToAnUnconvergedPeer(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("s", nil)
	f.mlag("p", "s")
	f.written("s", "R0", false)
	f.refused("s")
	f.written("s", "R1", false)
	f.in.configs["s"].Status.AttemptedGeneration = 3
	f.in.members["s"].Status.PendingSwitchConfig = &api.PendingSwitchConfig{Revision: unitRevision("R1"), Fabric: stepFabric, Since: metav1.Time{Time: f.in.now}}
	f.written("p", "R1", true)
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 2, BatchStartedAt: &metav1.Time{Time: f.in.now},
		Batch: []api.FabricRolloutRelease{{Switch: "p", Revision: unitRevision("R1")}}}
	st := f.step(prev)
	f.in.spec.Resume = "r1" // operator acknowledges the OutOfOrderApply report
	st = f.step(st)
	// p went silent: the deadline fires, both are listed as stalled.
	f.in.now = f.in.now.Add(f.in.deadline() + 2*time.Second)
	st = f.step(st)
	t.Logf("after deadline: phase %s/%s batch %v stalled %v", st.Phase, st.Reason, releaseNames(st.Batch), st.Stalled)
	f.in.spec.Resume = "r2"
	st = f.step(st)
	t.Logf("after resume: phase %s/%s batch %v stalled %v", st.Phase, st.Reason, releaseNames(st.Batch), st.Stalled)
	if f.in.mayBeApplying("p") && slices.Contains(st.Stalled, "s") && !heldByCompiler(t, f, "s", st) {
		t.Fatalf("s (stale refusal, never-sent R1) is stalled %v and the compiler sends it while p may be applying R1 (batch %v stalled %v)",
			st.Stalled, releaseNames(st.Batch), st.Stalled)
	}
}

// All switches healthy. s's agent refused generation 3 as switchlet and runs
// as push agent since; s carries R1 (written, never sent) and a newer change
// R2 is held. s joins the batch with R1 because of the refusal; nothing
// applies R1, so the batch waits for the progress deadline, whose message
// says why (the documented pause). After the resume, s's newest revision is
// released and the rollout completes once it converged. This is the path
// for an agent that the manager could not ask whether it serves push
// delivery (it did not answer, or predates the field); see
// TestRolloutStaleRefusalClearedCompletesWithoutAResume for an agent that
// answered as a push agent (#120).
func TestRolloutStaleRefusalJoinWaitsForTheDeadlineThenReleasesTheNewestRevision(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("s", nil)
	f.mlag("p", "s")
	f.written("s", "R0", false)
	f.refused("s")
	f.written("s", "R1", false)
	f.in.configs["s"].Status.AttemptedGeneration = 3
	f.pending("s", "R2")
	st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutComplete, BatchNumber: 2})
	if !inBatch(st, "s") || !st.Batch[0].Joined || !heldByCompiler(t, f, "s", st) {
		t.Fatalf("setup: want s joined and held: %s/%s batch %v", st.Phase, st.Reason, st.Batch)
	}
	f.in.now = f.in.now.Add(f.in.deadline() + 2*time.Second)
	st = f.step(st)
	if st.Reason != api.FabricRolloutReasonDeadlineExceeded || !strings.Contains(st.Message, networkReasonSwitchletRefusesPush) {
		t.Fatalf("want the deadline pause that names the refusal: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	f.in.spec.Resume = "r1"
	st = f.step(st)
	if !containsRelease(st.Batch, "s", unitRevision("R2")) {
		t.Fatalf("after the resume s's newest revision is released: %s/%s batch %v stalled %v: %s", st.Phase, st.Reason, st.Batch, st.Stalled, st.Message)
	}
	f.written("s", "R2", true)
	f.applied("s")
	if st = f.step(st); st.Phase != api.FabricRolloutComplete {
		t.Fatalf("want the rollout complete: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
}

// MLAG pair a and b, both unsettled with a newer revision held: b was sent
// R1 and may be applying it; a's agent refused a push as switchlet in an
// earlier round and a's written R1 was never sent. a may be applying R1 only
// if its agent still runs as switchlet; releasing it makes the manager push
// to it. b goes first (see changeRank), whatever the names.
func TestRolloutReleasesASentPeerBeforeAStaleRefusal(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("a", nil)
	f.converged("b", nil)
	f.mlag("a", "b")
	f.written("a", "R0", false)
	f.refused("a")
	f.written("a", "R1", false)
	f.in.configs["a"].Status.AttemptedGeneration = 3
	f.in.members["a"].Status.PendingSwitchConfig = &api.PendingSwitchConfig{Revision: unitRevision("R1"), Fabric: stepFabric, Since: metav1.Time{Time: f.in.now.Add(-time.Hour)}}
	f.written("b", "R1", true)
	f.pending("b", "R2")
	st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutComplete, BatchNumber: 2, Stalled: []string{"a", "b"}})
	if inBatch(st, "a") || !containsRelease(st.Batch, "b", unitRevision("R2")) || !heldByCompiler(t, f, "a", st) {
		t.Fatalf("want b released first and a held: %s/%s batch %v stalled %v: %s", st.Phase, st.Reason, st.Batch, st.Stalled, st.Message)
	}
}

// s was released R1 while its MLAG peer p was outside the fabric; the
// compiler wrote R1 and the delivery has not sent it yet. p rejoins while it
// applies a generation the manager sent. The rollout reports both, and
// withdraws s's release: the compiler holds R1, and s is released after p.
func TestRolloutWithdrawsAnUnsentReleaseNextToARejoinedChangingPeer(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("s", nil)
	f.mlag("p", "s")
	f.written("s", "R1", false)
	f.written("p", "R1", true)
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 2, BatchStartedAt: &metav1.Time{Time: f.in.now},
		Batch: []api.FabricRolloutRelease{{Switch: "s", Revision: unitRevision("R1")}}}
	st := f.step(prev)
	if inBatch(st, "s") || !heldByCompiler(t, f, "s", st) || !strings.Contains(st.Message, "withdrawn") {
		t.Fatalf("want s's unsent release withdrawn and held next to p: %s/%s batch %v stalled %v: %s", st.Phase, st.Reason, st.Batch, st.Stalled, st.Message)
	}
	f.in.members["s"].Status.PendingSwitchConfig = &api.PendingSwitchConfig{Revision: unitRevision("R1"), Fabric: stepFabric, Since: metav1.Time{Time: f.in.now.Add(-time.Hour)}}
	f.applied("p")
	f.in.spec.Resume = "r1"
	st = f.step(st)
	if !containsRelease(st.Batch, "s", unitRevision("R1")) || heldByCompiler(t, f, "s", st) {
		t.Fatalf("once p converged, s's held R1 is released and sent: %s/%s batch %v stalled %v: %s", st.Phase, st.Reason, st.Batch, st.Stalled, st.Message)
	}
}

// kubermatic-labs/sonic-operator#121: after the deadline and a resume, s
// (stale refusal, written generation never sent) waits for its silent MLAG
// peer p, and the rollout reports Paused/Blocked with an empty batch. The
// message says that s's written generation was never sent and is held, and
// why: its agent's refusal as switchlet, and p.
//
// Before, it named s only as waiting for p, not that a push of s is pending.
func TestRolloutBlockedMessageNamesTheUnsentPush(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("s", nil)
	f.mlag("p", "s")
	f.written("s", "R0", false)
	f.refused("s")
	f.written("s", "R1", false)
	f.in.configs["s"].Status.AttemptedGeneration = 3
	f.in.members["s"].Status.PendingSwitchConfig = &api.PendingSwitchConfig{Revision: unitRevision("R1"), Fabric: stepFabric, Since: metav1.Time{Time: f.in.now}}
	f.written("p", "R1", true)
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 2, BatchStartedAt: &metav1.Time{Time: f.in.now},
		Batch: []api.FabricRolloutRelease{{Switch: "p", Revision: unitRevision("R1")}}}
	st := f.step(prev)
	f.in.spec.Resume = "r1"
	st = f.step(st)
	f.in.now = f.in.now.Add(f.in.deadline() + 2*time.Second)
	st = f.step(st)
	f.in.spec.Resume = "r2"
	st = f.step(st)
	if st.Reason != api.FabricRolloutReasonBlocked || len(st.Batch) != 0 {
		t.Fatalf("setup: want Blocked with an empty batch: %s/%s batch %v", st.Phase, st.Reason, st.Batch)
	}
	gen := f.in.configs["s"].Generation
	for _, want := range []string{fmt.Sprintf("s's written generation %d was never sent", gen), networkReasonSwitchletRefusesPush, "MLAG peer p"} {
		if !strings.Contains(st.Message, want) {
			t.Errorf("the message does not say %q: %s", want, st.Message)
		}
	}
}
