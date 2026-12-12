// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	switchUtil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
)

// enableSwitchletDelivery sets the manager flag --enable-switchlet-delivery
// for one test. Tests that call it must not run in parallel.
func enableSwitchletDelivery(t *testing.T, on bool) {
	t.Helper()
	before := switchUtil.SwitchletDeliveryEnabled()
	switchUtil.EnableSwitchletDelivery(on)
	t.Cleanup(func() { switchUtil.EnableSwitchletDelivery(before) })
}

// A switchlet switch is never dialed: its connectivity is its Lease.
func TestSwitchletSwitchIsNotDialed(t *testing.T) {
	enableSwitchletDelivery(t, true)
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf", UID: "switch-uid", Finalizers: []string{api.SwitchFinalizer}},
		Spec: api.SwitchSpec{ConfigDelivery: api.ConfigDeliverySwitchlet}, Status: api.SwitchStatus{State: api.SwitchStateReady}}
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf"},
		Spec: coordinationv1.LeaseSpec{RenewTime: ptr.To(metav1.NewMicroTime(now.Add(-10 * time.Second))), LeaseDurationSeconds: ptr.To(int32(40))}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(s).WithObjects(s, lease).Build()
	dialed := false
	r := SwitchReconciler{Client: c, Scheme: scheme, APIReader: c, Now: func() time.Time { return now },
		NewAgentClient: func(context.Context, *api.Switch) (agentclient.SwitchAgentClient, error) {
			dialed = true
			return nil, errors.New("must not dial")
		}}
	result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)})
	if err != nil || dialed || result.RequeueAfter != switchletHeartbeatCheck {
		t.Fatalf("result %+v err %v dialed %v", result, err, dialed)
	}
	got := &api.Switch{}
	_ = c.Get(t.Context(), client.ObjectKeyFromObject(s), got)
	cond := meta.FindStatusCondition(got.Status.Conditions, api.SwitchConditionSwitchletConnected)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != switchletReasonRenewing || got.Status.State != api.SwitchStateReady {
		t.Fatalf("status: %+v", got.Status)
	}

	// The shared dialer refuses a switchlet switch too.
	if _, err := switchUtil.SharedAgentClientForSwitch(t.Context(), s); !errors.Is(err, switchUtil.ErrSwitchlet) {
		t.Fatalf("shared client: %v", err)
	}
	if _, err := switchUtil.NewAgentClientForSwitch(t.Context(), s); !errors.Is(err, switchUtil.ErrSwitchlet) {
		t.Fatalf("new client: %v", err)
	}
}

// Without the manager flag --enable-switchlet-delivery the field alone
// changes nothing: the switch is dialed and delivered by push as before,
// and SwitchletConnected says that the field is ignored.
func TestSwitchletDeliveryNeedsTheManagerFlag(t *testing.T) {
	enableSwitchletDelivery(t, false)
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	s := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf", UID: "switch-uid", Finalizers: []string{api.SwitchFinalizer}},
		Spec: api.SwitchSpec{ConfigDelivery: api.ConfigDeliverySwitchlet}, Status: api.SwitchStatus{State: api.SwitchStateReady}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(s).WithObjects(s).Build()
	dialed := false
	r := SwitchReconciler{Client: c, Scheme: scheme, APIReader: c,
		NewAgentClient: func(context.Context, *api.Switch) (agentclient.SwitchAgentClient, error) {
			dialed = true
			return nil, errors.New("agent unreachable")
		}}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}); err != nil {
		t.Fatal(err)
	}
	if !dialed {
		t.Fatal("without --enable-switchlet-delivery the switch must be dialed as before")
	}
	got := &api.Switch{}
	_ = c.Get(t.Context(), client.ObjectKeyFromObject(s), got)
	cond := meta.FindStatusCondition(got.Status.Conditions, api.SwitchConditionSwitchletConnected)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != switchletReasonDeliveryDisabled {
		t.Fatalf("status: %+v", got.Status)
	}
	if switchUtil.DeliveredBySwitchlet(s) {
		t.Fatal("DeliveredBySwitchlet without the flag")
	}
	// The dialer does not refuse it either: the push path is unchanged.
	if _, err := switchUtil.NewAgentClientForSwitch(t.Context(), s); errors.Is(err, switchUtil.ErrSwitchlet) {
		t.Fatalf("new client refused a switch the manager delivers by push: %v", err)
	}
}

func TestSwitchletCondition(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	mk := func(renew *time.Time, notAfter string) *coordinationv1.Lease {
		l := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "leaf"}, Spec: coordinationv1.LeaseSpec{LeaseDurationSeconds: ptr.To(int32(40))}}
		if renew != nil {
			l.Spec.RenewTime = ptr.To(metav1.NewMicroTime(*renew))
		}
		if notAfter != "" {
			l.Annotations = map[string]string{api.LeaseAnnotationClientCertificateNotAfter: notAfter}
		}
		return l
	}
	fresh, stale := now.Add(-5*time.Second), now.Add(-5*time.Minute)
	for _, tc := range []struct {
		name   string
		lease  *coordinationv1.Lease
		status metav1.ConditionStatus
		reason string
	}{
		{"missing", nil, metav1.ConditionUnknown, switchletReasonNoLease},
		{"never renewed", mk(nil, ""), metav1.ConditionFalse, switchletReasonNeverRenewed},
		{"renewed", mk(&fresh, ""), metav1.ConditionTrue, switchletReasonRenewing},
		{"expired lease", mk(&stale, now.Add(time.Hour).Format(time.RFC3339)), metav1.ConditionFalse, switchletReasonLeaseExpired},
		{"expired certificate", mk(&stale, now.Add(-time.Minute).Format(time.RFC3339)), metav1.ConditionFalse, switchletReasonCertificateExpired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := fake.NewClientBuilder().WithScheme(scheme)
			if tc.lease != nil {
				b = b.WithObjects(tc.lease)
			}
			c := switchletCondition(t.Context(), b.Build(), "ns", "leaf", now)
			if c.Status != tc.status || c.Reason != tc.reason {
				t.Fatalf("%+v", c)
			}
		})
	}
}
