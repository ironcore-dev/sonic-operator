// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// heldByCompiler asks the compiler, given the rollout status st, whether it
// would hold the switch's written generation (true) or send it.
func heldByCompiler(t *testing.T, f *stepFixture, name string, st *api.FabricRolloutStatus) bool {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	fabric := &api.Fabric{ObjectMeta: metav1.ObjectMeta{Name: "dc1"}, Spec: api.FabricSpec{Rollout: &api.FabricRollout{}}, Status: api.FabricStatus{Rollout: st}}
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{api.FabricLabel: "dc1"}}}
	current := f.in.configs[name].DeepCopy()
	current.Namespace = api.SwitchConfigNamespace
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(fabric, sw, current).Build()
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(current), current); err != nil {
		t.Fatal(err)
	}
	r := &SwitchConfigReconciler{Client: c, APIReader: c, StagedRollout: true, Delivery: &SwitchConfigDelivery{}}
	_, held, err := r.rolloutDecision(context.Background(), sw, current, true, current.DeepCopy())
	if err != nil {
		t.Fatal(err)
	}
	return held != ""
}

// s was in its batch with R1 written but not yet sent, and left the fabric;
// its MLAG peer p was released while s was gone (peers outside the fabric
// are not checked). s rejoins before anything sent its generation. Listed
// as stalled, its never-sent generation would be sent by the compiler while
// p is in the batch: both members would change at once. The rollout does
// not list it; the compiler holds it, and it is released after p by the
// MLAG rule.
func TestRolloutDoesNotListANeverSentGenerationAsStalledWhileTheMLAGPeerIsInTheBatch(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("s", nil)
	f.mlag("p", "s")
	f.written("s", "R1", false) // released to s, written, never sent; s then left
	f.written("p", "R1", false) // released to p while s was gone; written, not yet sent
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 2, BatchStartedAt: &metav1.Time{Time: f.in.now},
		Batch: []api.FabricRolloutRelease{{Switch: "p", Revision: unitRevision("R1")}}}
	st := f.step(prev) // s rejoined
	if slices.Contains(st.Stalled, "s") {
		t.Fatalf("s's never-sent generation is listed as stalled while its MLAG peer p is in the batch: %v", st.Stalled)
	}
	if !heldByCompiler(t, f, "s", st) {
		t.Fatalf("the compiler sends s's never-sent generation while its MLAG peer p is in batch %v: %s/%s: %s", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}

	// The compiler holds it like a change; p converges; then s is released.
	s := f.in.members["s"]
	s.Status.PendingSwitchConfig = &api.PendingSwitchConfig{Revision: unitRevision("R1"), Fabric: stepFabric, Since: metav1.Time{Time: f.in.now.Add(-f.in.settle() - 1)}}
	f.written("p", "R1", true)
	st = f.step(st)
	if inBatch(st, "s") {
		t.Fatalf("s is released while p is in flight: batch %v", releaseNames(st.Batch))
	}
	f.applied("p")
	st = f.step(st)
	if !containsRelease(st.Batch, "s", unitRevision("R1")) {
		t.Fatalf("once p converged, s's held generation is released: batch %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
}

// A push switch s is listed as stalled with a written generation that was
// never sent, and a newer revision held, while its MLAG peer p is in the
// batch. s's spec.configDelivery changes to Switchlet: its switchlet
// applies the generation at once. The rollout reports that both members may
// change at the same time.
func TestRolloutReportsAStalledSwitchTurnedSwitchletWhileItsPeerIsInFlight(t *testing.T) {
	enableSwitchletDelivery(t, true)
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("s", nil)
	f.mlag("p", "s")
	f.written("s", "R0", false) // stalled, never sent
	f.pending("s", "R2")
	f.written("p", "R1", true) // p released as the repair, sent, applying
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 3, BatchStartedAt: &metav1.Time{Time: f.in.now},
		Batch: []api.FabricRolloutRelease{{Switch: "p", Revision: unitRevision("R1")}}, Stalled: []string{"s"}}
	st := f.step(prev)
	if st.Phase == api.FabricRolloutPaused {
		t.Fatalf("setup: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	f.flipDelivery("s", api.ConfigDeliverySwitchlet)
	st = f.step(st)
	if !strings.Contains(st.Message, "MLAG peer p of s") || st.Reason != api.FabricRolloutReasonOutOfOrderApply {
		t.Fatalf("s's switchlet now applies its never-sent generation while its MLAG peer p is in flight, and nothing reports it: batch %v stalled %v %s/%s: %s",
			releaseNames(st.Batch), st.Stalled, st.Phase, st.Reason, st.Message)
	}
}

// A switchlet switch that applies a generation out of order while the batch
// already lists maxBatchListed entries is listed as stalled, and reported:
// its MLAG peer in the batch and it change at once, and more switches than
// batchSize are in flight.
func TestRolloutReportsAJoinThatDoesNotFitTheBatch(t *testing.T) {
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
	f.written("x", "R1", false) // written before the rollout tracked it; the switchlet applies it
	f.pending("x", "R2")
	st := f.step(prev)
	if !slices.Contains(st.Stalled, "x") || inBatch(st, "x") {
		t.Fatalf("want x listed as stalled, not in the full batch: stalled %v", st.Stalled)
	}
	if st.Reason != api.FabricRolloutReasonOutOfOrderApply || !strings.Contains(st.Message, "MLAG peer in-000 of x") ||
		!strings.Contains(st.Message, fmt.Sprintf("%d switches in flight", maxBatchListed+1)) {
		t.Fatalf("x is not reported: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	// Reported once: after a resume the next step does not pause again.
	f.in.spec.Resume = "r1"
	st = f.step(st)
	if st.Phase == api.FabricRolloutPaused {
		t.Fatalf("x was reported; after the resume the rollout continues: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
}

// refused plays a delivery round of the current generation that the
// switch's agent refused because it runs as switchlet: the manager recorded
// the send (attemptedGeneration is never lowered) and reports
// SwitchletRefusesPush.
func (f *stepFixture) refused(name string) {
	sc := f.in.configs[name]
	sc.Status.AttemptedGeneration = max(sc.Status.AttemptedGeneration, sc.Generation)
	sc.Status.Conditions = nil
	for _, c := range []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
		meta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{Type: c, Status: metav1.ConditionFalse, Reason: networkReasonSwitchletRefusesPush,
			Message: "the agent runs as switchlet", ObservedGeneration: sc.Generation})
	}
}

// The agent of push switch x runs as switchlet: the manager's last round
// was refused (SwitchletRefusesPush). x is released R1, and the compiler
// writes it; before the delivery tries it, a newer revision is held. The
// switchlet applies the written generation whatever the spec says, so x is
// waited for in its batch, not let go as never sent.
func TestRolloutWaitsForAReleaseWhoseAgentRefusedAPushAsSwitchlet(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{Stages: []api.FabricRolloutStage{canaryStage}})
	f.converged("c", map[string]string{"canary": "true"})
	f.converged("x", nil) // spec.configDelivery Push (default)
	f.written("x", "R0", false)
	f.refused("x") // generation 3 refused; the switchlet applies it
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 2, BatchStartedAt: &metav1.Time{Time: f.in.now},
		Batch: []api.FabricRolloutRelease{{Switch: "x", Revision: unitRevision("R1")}}}
	f.written("x", "R1", false)
	f.in.configs["x"].Status.AttemptedGeneration = 3 // generation 4 not tried yet
	if switchConfigSent(f.in.configs["x"]) {
		t.Fatal("setup: generation 4 was not sent")
	}
	f.pending("c", "R2")
	f.pending("x", "R2")
	st := f.step(prev)
	if !containsRelease(st.Batch, "x", unitRevision("R1")) {
		t.Fatalf("x's agent runs as switchlet and applies generation 4, but x left its batch as never sent: batch %v stalled %v (%s/%s: %s)",
			releaseNames(st.Batch), st.Stalled, st.Phase, st.Reason, st.Message)
	}
	if r := st.Batch[slices.IndexFunc(st.Batch, func(r api.FabricRolloutRelease) bool { return r.Switch == "x" })]; !r.Switchlet {
		t.Fatalf("the release of x records switchlet: %+v", r)
	}
}

// The same switch, tracked nowhere (its generation was written before the
// rollout tracked it), is joined to the batch and reported while its MLAG
// peer is in flight.
func TestRolloutJoinsASwitchWhoseAgentRefusedAPushAsSwitchlet(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("x", nil)
	f.mlag("p", "x")
	f.written("x", "R0", false)
	f.refused("x")
	f.written("x", "R1", false)
	f.in.configs["x"].Status.AttemptedGeneration = 3
	f.pending("x", "R2")
	f.written("p", "R1", true)
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1, BatchStartedAt: &metav1.Time{Time: f.in.now},
		Batch: []api.FabricRolloutRelease{{Switch: "p", Revision: unitRevision("R1")}}}
	st := f.step(prev)
	if !inBatch(st, "x") || st.Reason != api.FabricRolloutReasonOutOfOrderApply || !strings.Contains(st.Message, "MLAG peer p of x") {
		t.Fatalf("x's agent applies its generation as switchlet while its MLAG peer p is in flight; want it joined and reported: batch %v stalled %v %s/%s: %s",
			releaseNames(st.Batch), st.Stalled, st.Phase, st.Reason, st.Message)
	}
}

// A stalled switchlet switch whose written generation has not converged is
// changing although a newer revision is held for it: its switchlet applies
// whatever the SwitchConfig carries. Its MLAG peer is not released as a
// repair next to it, whatever the name order.
func TestRolloutDoesNotReleaseThePeerOfAStalledSwitchletSwitch(t *testing.T) {
	enableSwitchletDelivery(t, true)
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("a", nil)
	f.converged("b", nil)
	f.mlag("a", "b")
	f.written("a", "R1", true)
	f.failed("a")
	f.pending("a", "R2") // a rolled back; its repair is pending
	f.in.members["b"].Spec.ConfigDelivery = api.ConfigDeliverySwitchlet
	f.written("b", "R1", false) // b's switchlet applies R1
	f.pending("b", "R2")
	st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, Stalled: []string{"b"}, Failed: []api.FabricRolloutRelease{{Switch: "a", Revision: unitRevision("R1")}}})
	if inBatch(st, "a") {
		t.Fatalf("a is released while its MLAG peer b's switchlet applies a generation: batch %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
}
