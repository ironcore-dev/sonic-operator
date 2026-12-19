// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// deviceInfoAgent answers only GetDeviceInfo.
type deviceInfoAgent struct {
	agentclient.SwitchAgentClient
	push  bool
	calls int
}

func (a *deviceInfoAgent) GetDeviceInfo(context.Context) (*agent.SwitchDevice, error) {
	a.calls++
	return &agent.SwitchDevice{LocalMacAddress: "aa:bb:cc:dd:ee:ff", PushDelivery: a.push}, nil
}

// A refusal as switchlet that a delivery round recorded is replaced once
// the switch's agent answers the read-only GetDeviceInfo as a push agent
// (#120). An agent that runs as switchlet, or predates the field, leaves
// it in place.
func TestSwitchConfigDeliveryClearsAStaleSwitchletRefusal(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("s", nil)
	f.refused("s")
	sc := f.in.configs["s"].DeepCopy()
	sc.Namespace = api.SwitchConfigNamespace
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "s", UID: "switch-uid"}, Spec: api.SwitchSpec{Management: api.Management{Host: "203.0.113.41", Port: "50051"}}}
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sc, sw).WithStatusSubresource(sc).Build()
	a := &deviceInfoAgent{}
	d := &SwitchConfigDelivery{Network: NetworkReconciler{Client: c, APIReader: c, NewAgentClient: func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
		return a, nil
	}}}
	current := func() *api.SwitchConfig {
		got := &api.SwitchConfig{}
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(sc), got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	// Still a switchlet (or an agent without the field): kept.
	if err := d.clearStaleRefusal(t.Context(), sw, current()); err != nil {
		t.Fatal(err)
	}
	if got := current(); !refusesPush(got) || acceptsPush(got) || a.calls != 1 {
		t.Fatalf("a refusal was cleared without evidence of a push agent: calls %d %+v", a.calls, got.Status.Conditions)
	}
	// Asked at most every switchConfigDeliveryRetry.
	a.push = true
	if err := d.clearStaleRefusal(t.Context(), sw, current()); err != nil || a.calls != 1 {
		t.Fatalf("asked again at once: calls %d %v", a.calls, err)
	}
	d.refusalProbed = nil
	if err := d.clearStaleRefusal(t.Context(), sw, current()); err != nil {
		t.Fatal(err)
	}
	got := current()
	if refusesPush(got) || !acceptsPush(got) {
		t.Fatalf("a stale refusal was not cleared: %+v", got.Status.Conditions)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, api.SwitchConfigConditionConfigured); c.Status != metav1.ConditionFalse {
		t.Fatalf("the cleared generation is reported configured: %+v", c)
	}
}

// All switches healthy; s's agent refused a push as switchlet earlier and
// runs as push agent since, and s joined the batch with its written, never
// sent R1 while R2 is held. Once the manager found the agent answering as a
// push agent, the delivery pushes R1 again; the release stays possibly
// applied, and once the switch applied R1 the rollout releases R2 without
// waiting for the progress deadline and a resume (#120).
func TestRolloutStaleRefusalClearedCompletesWithoutAResume(t *testing.T) {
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
	if !inBatch(st, "s") || !st.Batch[0].Joined {
		t.Fatalf("setup: want s joined: %s/%s batch %v", st.Phase, st.Reason, st.Batch)
	}
	// What clearStaleRefusal writes.
	sc := f.in.configs["s"]
	for _, c := range []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
		meta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{Type: c, Status: metav1.ConditionFalse, Reason: switchConfigReasonAgentAcceptsPush, Message: "stale", ObservedGeneration: sc.Generation})
	}
	// The agent's current mode does not prove that its switchlet never
	// applied R1: the release stays possibly applied and is not superseded.
	st = f.step(st)
	if containsRelease(st.Batch, "s", unitRevision("R2")) || st.Phase == api.FabricRolloutPaused {
		t.Fatalf("want s's release of R1 kept: %s/%s batch %v: %s", st.Phase, st.Reason, st.Batch, st.Message)
	}
	// The delivery pushes R1 again and the switch applies it.
	f.applied("s")
	st = f.step(st)
	if !containsRelease(st.Batch, "s", unitRevision("R2")) || st.Phase == api.FabricRolloutPaused {
		t.Fatalf("want s's newest revision released without a pause: %s/%s batch %v: %s", st.Phase, st.Reason, st.Batch, st.Message)
	}
	f.written("s", "R2", true)
	f.applied("s")
	if st = f.step(st); st.Phase != api.FabricRolloutComplete {
		t.Fatalf("want the rollout complete: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
}

// acceptsPush reports whether clearStaleRefusal recorded the agent
// answering as a push agent (reason AgentAcceptsPush).
func acceptsPush(sc *api.SwitchConfig) bool {
	c := meta.FindStatusCondition(sc.Status.Conditions, api.SwitchConfigConditionConfigured)
	return c != nil && c.Reason == switchConfigReasonAgentAcceptsPush
}
