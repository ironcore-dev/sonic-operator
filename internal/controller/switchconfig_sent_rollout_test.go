// SPDX-License-Identifier: Apache-2.0

package controller

// How the staged rollout reads what the push delivery records of a send:
// the manager never lowers attemptedGeneration, so a send that may have
// reached the switch is never read as "never sent" later.

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// deliverySwitchletRefusedRound plays what the delivery leaves on the
// SwitchConfig of a push switch whose agent runs --switchlet: the write
// before the send records attemptedGeneration, the switchlet refuses the
// send, and the final write reports SwitchletRefusesPush on the conditions.
// attemptedGeneration is not lowered.
func deliverySwitchletRefusedRound(t *testing.T, sc *api.SwitchConfig) {
	t.Helper()
	recordSend(&sc.Status, sc.Generation)
	for _, c := range []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
		meta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{Type: c, Status: metav1.ConditionFalse, Reason: networkReasonSwitchletRefusesPush,
			Message: "the agent runs as switchlet", ObservedGeneration: sc.Generation})
	}
}

func releasedIn(st *api.FabricRolloutStatus, sw string) bool {
	return slices.ContainsFunc(st.Batch, func(r api.FabricRolloutRelease) bool { return r.Switch == sw })
}

// A push switch whose agent runs --switchlet (the manager reports
// SwitchletRefusesPush) is released R1. The compiler writes generation N,
// the push is refused, and the switchlet applies N regardless (it watches
// its SwitchConfig). A newer revision R2 is held. The refused send counts
// as sent, so the switch is tracked (in its batch, or stalled after the
// Superseded pause) while it applies N, and is not left untracked next to
// the next batch.
func TestSwitchConfigRefusedPushStaysTrackedWhileTheSwitchletApplies(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{Stages: []api.FabricRolloutStage{canaryStage}})
	f.converged("c", map[string]string{"canary": "true"})
	f.converged("x", nil) // spec.configDelivery Push (default)
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 2, BatchStartedAt: &metav1.Time{Time: f.in.now},
		Batch: []api.FabricRolloutRelease{{Switch: "x", Revision: unitRevision("R1")}}}
	sc := f.in.configs["x"]
	f.written("x", "R1", false)
	sc.Status.AttemptedGeneration = 2 // what x had before (applied 2)
	deliverySwitchletRefusedRound(t, sc)
	if !switchConfigSent(sc) {
		t.Fatalf("the refused send is not counted as sent: attemptedGeneration %d", sc.Status.AttemptedGeneration)
	}
	f.pending("c", "R2")
	f.pending("x", "R2")
	st := f.step(prev)
	tracked := releasedIn(st, "x") || slices.Contains(st.Stalled, "x")
	if !tracked && len(st.Batch) >= f.in.batchSize() && !strings.Contains(st.Message, "x") {
		t.Fatalf("x's switchlet is applying generation %d, but x is tracked nowhere; batch %v: %s/%s: %s",
			sc.Generation, releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
}

// Round 1 sends generation N to a push agent and the manager stops (or the
// final status write fails) before the outcome is recorded. Round 2 of the
// same generation reaches no handler. Round 1's send stays counted, and the
// switch stays in its batch once a newer revision is held.
func TestSwitchConfigUnknownSendOutcomeIsNotTakenBackByALaterRound(t *testing.T) {
	st := api.SwitchConfigStatus{AttemptedGeneration: 2, AppliedGeneration: 2}
	recordSend(&st, 3) // round 1, before the send; no final write
	recordSend(&st, 3) // round 2, same generation; nothing reached a handler
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Generation: 3}, Status: st}

	f := newStepFixture(t, api.FabricRollout{Stages: []api.FabricRolloutStage{canaryStage}})
	f.converged("x", nil)
	f.converged("c", map[string]string{"canary": "true"})
	f.written("x", "R1", false)
	f.in.configs["x"].Status = st
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1, BatchStartedAt: &metav1.Time{Time: f.in.now},
		Batch: []api.FabricRolloutRelease{{Switch: "x", Revision: unitRevision("R1")}}}
	f.pending("x", "R2")
	f.pending("c", "R2")
	next := f.step(prev)
	if !switchConfigSent(sc) || !containsRelease(next.Batch, "x", unitRevision("R1")) {
		t.Fatalf("generation 3 was sent in round 1 (outcome never recorded): switchConfigSent=%t, batch %v: %s/%s: %s",
			switchConfigSent(sc), releaseNames(next.Batch), next.Phase, next.Reason, next.Message)
	}
}

// The write before a send is no longer a transient value that a refusal's
// final write takes back: the cache serving the write before the send and
// the API server serving the refusal's final write hold the same
// attemptedGeneration, and the rollout decides the same from either.
func TestSwitchConfigRolloutDecidesTheSameFromTheWriteBeforeTheSend(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	fabric := &api.Fabric{ObjectMeta: metav1.ObjectMeta{Name: "dc1"}, Spec: api.FabricSpec{Rollout: &api.FabricRollout{}},
		Status: api.FabricStatus{Rollout: &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1,
			BatchStartedAt: &metav1.Time{Time: now}, Batch: []api.FabricRolloutRelease{{Switch: "x", Revision: unitRevision("R1")}}}}}
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "x", Labels: map[string]string{api.FabricLabel: "dc1"}}}
	sw.Status.SwitchConfigRevision = unitRevision("R1")
	sw.Status.PendingSwitchConfig = &api.PendingSwitchConfig{Revision: unitRevision("R2"), Fabric: "dc1", Since: metav1.Time{Time: now.Add(-time.Hour)}}
	// The write before the send.
	cached := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "x", Generation: 3}, Spec: unitSpec("R1")}
	cached.Status.AppliedGeneration, cached.Status.AttemptedGeneration = 2, 2
	recordSend(&cached.Status, 3)
	// The refusal's final write.
	fresh := cached.DeepCopy()
	deliverySwitchletRefusedRound(t, fresh)
	if fresh.Status.AttemptedGeneration != cached.Status.AttemptedGeneration {
		t.Fatalf("the refusal changed attemptedGeneration: %d, before %d", fresh.Status.AttemptedGeneration, cached.Status.AttemptedGeneration)
	}
	build := func(sc *api.SwitchConfig) client.Client {
		return fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.Fabric{}, &api.Switch{}, &api.SwitchConfig{}).
			WithObjects(fabric.DeepCopy(), sw.DeepCopy(), sc.DeepCopy()).Build()
	}
	decide := func(cache, apiServer client.Client) *api.FabricRolloutStatus {
		t.Helper()
		r := &FabricRolloutReconciler{Client: cache, APIReader: apiServer, DeliversSwitchConfig: true, Now: func() time.Time { return now }}
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "dc1"}}); err != nil {
			t.Fatal(err)
		}
		got := &api.Fabric{}
		if err := cache.Get(context.Background(), client.ObjectKey{Name: "dc1"}, got); err != nil {
			t.Fatal(err)
		}
		return got.Status.Rollout
	}
	fromCache := decide(build(cached), build(fresh))
	freshClient := build(fresh)
	fromAPIServer := decide(freshClient, freshClient)
	if fromCache.Phase != fromAPIServer.Phase || fromCache.Reason != fromAPIServer.Reason || !slices.Equal(releaseNames(fromCache.Batch), releaseNames(fromAPIServer.Batch)) {
		t.Fatalf("the rollout decides differently from the write before the send (%s/%s, batch %v) than from the refusal's final write (%s/%s, batch %v)",
			fromCache.Phase, fromCache.Reason, releaseNames(fromCache.Batch), fromAPIServer.Phase, fromAPIServer.Reason, releaseNames(fromAPIServer.Batch))
	}
}
