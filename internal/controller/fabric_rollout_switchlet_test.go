// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// A switchlet watches its SwitchConfig: writing it is the delivery, and the
// switchlet reports attemptedGeneration only when it confirms or reports a
// result. On a manager that also delivers by push (--deliver-switchconfig),
// a switchlet switch whose released revision is superseded mid-apply still
// applies it: it stays in its batch, and the rollout neither lets it leave
// (that would release more switches than batchSize at once) nor pauses as
// Superseded (it converges by itself).
func TestRolloutWaitsForASwitchletSwitchWhoseRevisionIsSuperseded(t *testing.T) {
	for _, sent := range []bool{false, true} {
		name := "not reported yet"
		if sent {
			name = "confirmed, not applied"
		}
		t.Run(name, func(t *testing.T) {
			enableSwitchletDelivery(t, true)
			f := newStepFixture(t, api.FabricRollout{})
			f.converged("s", nil)
			f.converged("t", nil)
			f.in.members["s"].Spec.ConfigDelivery = api.ConfigDeliverySwitchlet
			f.written("s", "R1", sent)
			f.pending("s", "R2")
			f.pending("t", "R2")
			prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1,
				Batch: []api.FabricRolloutRelease{{Switch: "s", Revision: unitRevision("R1")}}, BatchStartedAt: &metav1.Time{Time: f.in.now}}
			st := f.step(prev)
			if !slices.Equal(st.Batch, prev.Batch) {
				t.Fatalf("want the switchlet switch s to stay the only release until it converges, got %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
			}
			if st.Phase != api.FabricRolloutProgressing {
				t.Fatalf("want Progressing while the switchlet applies its revision, got %s/%s: %s", st.Phase, st.Reason, st.Message)
			}
		})
	}

	// The same switch delivered by push leaves its batch or pauses, as before.
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("s", nil)
	f.written("s", "R1", true)
	f.pending("s", "R2")
	st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1,
		Batch: []api.FabricRolloutRelease{{Switch: "s", Revision: unitRevision("R1")}}, BatchStartedAt: &metav1.Time{Time: f.in.now}})
	if st.Reason != api.FabricRolloutReasonSuperseded {
		t.Fatalf("a push switch sent a superseded revision pauses as Superseded, got %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
}

// For a switchlet switch the compiler does not treat a written generation as
// unsent: writing it delivered it, so holding it back after an abort would
// report a held revision the switch applies anyway. A push switch's unsent
// generation is still held.
func TestRolloutDecisionTreatsAWrittenSwitchletConfigAsDelivered(t *testing.T) {
	enableSwitchletDelivery(t, true)
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	for _, tc := range []struct {
		delivery api.ConfigDelivery
		held     bool
	}{
		{api.ConfigDeliverySwitchlet, false},
		{api.ConfigDeliveryPush, true},
	} {
		t.Run(string(tc.delivery), func(t *testing.T) {
			fabric := &api.Fabric{ObjectMeta: metav1.ObjectMeta{Name: "dc1"}, Spec: api.FabricSpec{Rollout: &api.FabricRollout{}},
				Status: api.FabricStatus{Rollout: &api.FabricRolloutStatus{Aborted: true, Phase: api.FabricRolloutAborted}}}
			sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "s", Labels: map[string]string{api.FabricLabel: "dc1"}}}
			sw.Spec.ConfigDelivery = tc.delivery
			// A change, written, not yet reported by the switch.
			current := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "s", Generation: 2}, Spec: unitSpec("R1")}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(fabric, sw, current).Build()
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(current), current); err != nil {
				t.Fatal(err)
			}
			if current.Generation != 2 {
				t.Fatalf("the fake client changed the generation to %d", current.Generation)
			}
			r := &SwitchConfigReconciler{Client: c, APIReader: c, StagedRollout: true, Delivery: &SwitchConfigDelivery{}}
			desired := current.DeepCopy()
			_, held, err := r.rolloutDecision(context.Background(), sw, current, true, desired)
			if err != nil {
				t.Fatal(err)
			}
			if (held != "") != tc.held {
				t.Fatalf("want held=%t for a %s switch, got revision %q", tc.held, tc.delivery, held)
			}
		})
	}
}

// countingReader counts the Gets that reach it.
type countingReader struct {
	client.Reader
	gets int
}

func (c *countingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.gets++
	return c.Reader.Get(ctx, key, obj, opts...)
}

// One rollout step reads an object that the inputs of many switches refer
// to without the cache only once, and hands each caller its own copy.
func TestRolloutStepReaderReadsAnObjectOnce(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	subnet := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "blue"}}
	counter := &countingReader{Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(subnet).Build()}
	r := newStepReader(counter)
	for range 3 {
		got := &api.Subnet{}
		if err := r.Get(context.Background(), client.ObjectKey{Name: "blue"}, got); err != nil || got.Name != "blue" {
			t.Fatalf("got %q, %v", got.Name, err)
		}
		got.Name = "changed by the caller"
	}
	for range 2 {
		if err := r.Get(context.Background(), client.ObjectKey{Name: "missing"}, &api.Subnet{}); err == nil {
			t.Fatal("want NotFound for a missing Subnet")
		}
	}
	if counter.gets != 2 {
		t.Fatalf("want 2 reads, one per object, got %d", counter.gets)
	}
}
