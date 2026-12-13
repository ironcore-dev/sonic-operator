// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
)

// A switch delivered by its switchlet takes its state from what the
// manager knows about the switchlet, its Lease, not from the state it had
// under push: a switch that failed under push is Ready once the manager saw
// its switchlet renew its Lease. The state is stable across passes.
func TestSwitchletSwitchState(t *testing.T) {
	enableSwitchletDelivery(t, true)
	start := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		before api.SwitchState
		lease  *coordinationv1.Lease
		// renews: the switchlet renews before every pass.
		renews bool
		// first is the state after the first pass, want the state the
		// switch settles in.
		first, want api.SwitchState
	}{
		{name: "renewed after push failed", before: api.SwitchStateFailed, renews: true, first: api.SwitchStatePending, want: api.SwitchStateReady,
			lease: &coordinationv1.Lease{Spec: coordinationv1.LeaseSpec{RenewTime: ptr.To(metav1.NewMicroTime(start.Add(-10 * time.Second))), LeaseDurationSeconds: ptr.To(int32(40))}}},
		{name: "lapsed", before: api.SwitchStateReady, first: api.SwitchStatePending, want: api.SwitchStateFailed,
			lease: &coordinationv1.Lease{Spec: coordinationv1.LeaseSpec{RenewTime: ptr.To(metav1.NewMicroTime(start.Add(-time.Hour))), LeaseDurationSeconds: ptr.To(int32(40))}}},
		{name: "not enrolled after push failed", before: api.SwitchStateFailed, first: api.SwitchStatePending, want: api.SwitchStatePending},
		{name: "new switch not enrolled", before: "", first: api.SwitchStatePending, want: api.SwitchStatePending},
		{name: "never renewed", before: api.SwitchStateReady, first: api.SwitchStatePending, want: api.SwitchStatePending, lease: &coordinationv1.Lease{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			_ = clientgoscheme.AddToScheme(scheme)
			_ = api.AddToScheme(scheme)
			s := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf", UID: "switch-uid", Finalizers: []string{api.SwitchFinalizer}},
				Spec: api.SwitchSpec{ConfigDelivery: api.ConfigDeliverySwitchlet}, Status: api.SwitchStatus{State: tc.before}}
			objs := []client.Object{s}
			if tc.lease != nil {
				tc.lease.Namespace, tc.lease.Name = api.SwitchConfigNamespace, "leaf"
				objs = append(objs, tc.lease)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(s).WithObjects(objs...).Build()
			now := start
			r := SwitchReconciler{Client: c, Scheme: scheme, APIReader: c, Now: func() time.Time { return now },
				NewAgentClient: func(context.Context, *api.Switch) (agentclient.SwitchAgentClient, error) {
					return nil, errors.New("must not dial")
				}}
			// Each pass runs at the requeue of the one before, for two
			// minutes. The state goes from first to want and stays there.
			var got api.SwitchState
			for pass := 0; now.Before(start.Add(2 * time.Minute)); pass++ {
				result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)})
				if err != nil || result.RequeueAfter <= 0 || result.RequeueAfter > switchletHeartbeatCheck {
					t.Fatalf("pass %d: result %+v err %v", pass, result, err)
				}
				sw := &api.Switch{}
				_ = c.Get(t.Context(), client.ObjectKeyFromObject(s), sw)
				switch {
				case pass == 0 && sw.Status.State != tc.first:
					t.Fatalf("pass %d: state %q, want %q", pass, sw.Status.State, tc.first)
				case got == tc.want && sw.Status.State != tc.want, sw.Status.State != tc.first && sw.Status.State != tc.want:
					t.Fatalf("pass %d: state %q after %q, want %q then %q", pass, sw.Status.State, got, tc.first, tc.want)
				}
				got = sw.Status.State
				now = now.Add(result.RequeueAfter)
				if tc.renews {
					lease := &coordinationv1.Lease{}
					_ = c.Get(t.Context(), client.ObjectKeyFromObject(tc.lease), lease)
					lease.Spec.RenewTime = ptr.To(metav1.NewMicroTime(now))
					_ = c.Update(t.Context(), lease)
				}
			}
			if got != tc.want {
				t.Fatalf("state %q, want %q", got, tc.want)
			}
		})
	}
}

// The manager keeps a record per Switch; deleting the Switch drops it.
func TestSwitchletLeaseRecordIsDroppedWithTheSwitch(t *testing.T) {
	enableSwitchletDelivery(t, true)
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf", UID: "switch-uid", Finalizers: []string{api.SwitchFinalizer}},
		Spec: api.SwitchSpec{ConfigDelivery: api.ConfigDeliverySwitchlet}}
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf"},
		Spec: coordinationv1.LeaseSpec{RenewTime: ptr.To(metav1.NewMicroTime(now)), LeaseDurationSeconds: ptr.To(int32(40))}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(s).WithObjects(s, lease).Build()
	r := SwitchReconciler{Client: c, Scheme: scheme, APIReader: c, Now: func() time.Time { return now }}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	records := func() int {
		r.leases.mu.Lock()
		defer r.leases.mu.Unlock()
		return len(r.leases.seen)
	}
	if records() != 1 {
		t.Fatalf("%d records after the first pass", records())
	}
	if err := c.Delete(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if n := records(); n != 0 {
		t.Fatalf("%d records after the Switch was deleted", n)
	}
	// Also a Switch that is gone without passing the finalizer.
	r.leases.observe(&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, Spec: lease.Spec}, now)
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if n := records(); n != 0 {
		t.Fatalf("%d records after the Switch is gone", n)
	}
}
