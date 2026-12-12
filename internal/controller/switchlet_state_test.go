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
// under push: a switch that failed under push is Ready once its switchlet
// renews its Lease. The state is stable across passes.
func TestSwitchletSwitchState(t *testing.T) {
	enableSwitchletDelivery(t, true)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		before api.SwitchState
		lease  *coordinationv1.Lease
		want   api.SwitchState
	}{
		{name: "renewed after push failed", before: api.SwitchStateFailed, want: api.SwitchStateReady,
			lease: &coordinationv1.Lease{Spec: coordinationv1.LeaseSpec{RenewTime: ptr.To(metav1.NewMicroTime(now.Add(-10 * time.Second))), LeaseDurationSeconds: ptr.To(int32(40))}}},
		{name: "lapsed", before: api.SwitchStateReady, want: api.SwitchStateFailed,
			lease: &coordinationv1.Lease{Spec: coordinationv1.LeaseSpec{RenewTime: ptr.To(metav1.NewMicroTime(now.Add(-time.Hour))), LeaseDurationSeconds: ptr.To(int32(40))}}},
		{name: "not enrolled after push failed", before: api.SwitchStateFailed, want: api.SwitchStatePending},
		{name: "new switch not enrolled", before: "", want: api.SwitchStatePending},
		{name: "never renewed", before: api.SwitchStateReady, want: api.SwitchStatePending, lease: &coordinationv1.Lease{}},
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
			r := SwitchReconciler{Client: c, Scheme: scheme, APIReader: c, Now: func() time.Time { return now },
				NewAgentClient: func(context.Context, *api.Switch) (agentclient.SwitchAgentClient, error) {
					return nil, errors.New("must not dial")
				}}
			for pass := range 3 {
				result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)})
				if err != nil || result.RequeueAfter != switchletHeartbeatCheck {
					t.Fatalf("pass %d: result %+v err %v", pass, result, err)
				}
				got := &api.Switch{}
				_ = c.Get(t.Context(), client.ObjectKeyFromObject(s), got)
				if got.Status.State != tc.want {
					t.Fatalf("pass %d: state %q, want %q", pass, got.Status.State, tc.want)
				}
			}
		})
	}
}
