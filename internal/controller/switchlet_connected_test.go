// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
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
	// The first read is no evidence; the second, after a renewal, is.
	for range 2 {
		result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)})
		if err != nil || dialed || result.RequeueAfter <= 0 || result.RequeueAfter > switchletHeartbeatCheck {
			t.Fatalf("result %+v err %v dialed %v", result, err, dialed)
		}
		now = now.Add(10 * time.Second)
		_ = c.Get(t.Context(), client.ObjectKeyFromObject(lease), lease)
		lease.Spec.RenewTime = ptr.To(metav1.NewMicroTime(now))
		_ = c.Update(t.Context(), lease)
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

// leaseFixture is a switch's Lease in a fake API and the manager's view of
// it. Times are the manager's clock unless named otherwise.
type leaseFixture struct {
	t      *testing.T
	c      client.Client
	leases switchletLeases
}

func newLeaseFixture(t *testing.T, renew *time.Time, notAfter string) *leaseFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	b := fake.NewClientBuilder().WithScheme(scheme)
	if renew != nil || notAfter != "" {
		l := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "leaf", UID: "lease-uid"}, Spec: coordinationv1.LeaseSpec{LeaseDurationSeconds: ptr.To(int32(40))}}
		if renew != nil {
			l.Spec.RenewTime = ptr.To(metav1.NewMicroTime(*renew))
		}
		if notAfter != "" {
			l.Annotations = map[string]string{api.LeaseAnnotationClientCertificateNotAfter: notAfter}
		}
		b = b.WithObjects(l)
	}
	return &leaseFixture{t: t, c: b.Build()}
}

// renew is a renewal by the switchlet, which writes renewTime from the
// switch's clock.
func (f *leaseFixture) renew(switchClock time.Time) {
	f.t.Helper()
	l := &coordinationv1.Lease{}
	if err := f.c.Get(f.t.Context(), client.ObjectKey{Namespace: "ns", Name: "leaf"}, l); err != nil {
		f.t.Fatal(err)
	}
	l.Spec.RenewTime = ptr.To(metav1.NewMicroTime(switchClock))
	if err := f.c.Update(f.t.Context(), l); err != nil {
		f.t.Fatal(err)
	}
}

func (f *leaseFixture) at(now time.Time) (metav1.Condition, time.Duration) {
	return f.leases.condition(f.t.Context(), f.c, "ns", "leaf", now)
}

func TestSwitchletCondition(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	fresh, stale := now.Add(-5*time.Second), now.Add(-5*time.Minute)
	type read struct {
		after   time.Duration
		renewed bool
	}
	for _, tc := range []struct {
		name     string
		renew    *time.Time
		notAfter string
		// reads after the first read at now; the last one is checked.
		reads  []read
		status metav1.ConditionStatus
		reason string
	}{
		{name: "missing", status: metav1.ConditionUnknown, reason: switchletReasonNoLease},
		{name: "never renewed", notAfter: now.Add(time.Hour).Format(time.RFC3339), status: metav1.ConditionFalse, reason: switchletReasonNeverRenewed},
		// The first read is no evidence either way, however recent or
		// old the renewTime by the switch's clock.
		{name: "first read of a fresh Lease", renew: &fresh, status: metav1.ConditionUnknown, reason: switchletReasonObserving},
		{name: "first read of a stale Lease", renew: &stale, status: metav1.ConditionUnknown, reason: switchletReasonObserving},
		{name: "renewed", renew: &fresh, reads: []read{{10 * time.Second, true}}, status: metav1.ConditionTrue, reason: switchletReasonRenewing},
		{name: "renewed, read again within the lease", renew: &fresh, reads: []read{{10 * time.Second, true}, {39 * time.Second, false}}, status: metav1.ConditionTrue, reason: switchletReasonRenewing},
		{name: "renewal stopped", renew: &fresh, reads: []read{{10 * time.Second, true}, {50 * time.Second, false}}, status: metav1.ConditionFalse, reason: switchletReasonLeaseExpired},
		{name: "never seen renewed for a lease duration", renew: &stale, notAfter: now.Add(time.Hour).Format(time.RFC3339), reads: []read{{40 * time.Second, false}}, status: metav1.ConditionFalse, reason: switchletReasonLeaseExpired},
		{name: "expired certificate", renew: &stale, notAfter: now.Add(-time.Minute).Format(time.RFC3339), reads: []read{{40 * time.Second, false}}, status: metav1.ConditionFalse, reason: switchletReasonCertificateExpired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLeaseFixture(t, tc.renew, tc.notAfter)
			c, _ := f.at(now)
			for _, r := range tc.reads {
				if r.renewed {
					f.renew(now.Add(r.after))
				}
				c, _ = f.at(now.Add(r.after))
			}
			if c.Status != tc.status || c.Reason != tc.reason {
				t.Fatalf("%+v", c)
			}
		})
	}
}

// The switchlet writes renewTime from the switch's clock; the manager must
// not compare it with its own. A switch whose clock is 2 minutes behind and
// renews every 10 seconds is connected, and the skew is reported.
func TestSwitchletLeaseSkewSwitchClockBehind(t *testing.T) {
	t.Parallel()
	managerNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	skew := -2 * time.Minute
	switchNow := managerNow.Add(skew)
	f := newLeaseFixture(t, ptr.To(switchNow.Add(-time.Second)), "")
	f.at(managerNow)
	for i := 1; i <= 6; i++ {
		after := time.Duration(i) * 10 * time.Second
		f.renew(switchNow.Add(after))
		cond, requeue := f.at(managerNow.Add(after))
		if got := switchletState(cond); got != api.SwitchStateReady {
			t.Fatalf("switchlet renewed just now with a clock 2m behind: state %q reason %s", got, cond.Reason)
		}
		if requeue <= 0 || requeue > switchletHeartbeatCheck {
			t.Fatalf("requeue %s", requeue)
		}
		if !strings.Contains(cond.Message, "behind the manager's") {
			t.Fatalf("the skew is not reported: %s", cond.Message)
		}
	}
}

// A switch whose clock is 1 hour ahead and that died 5 minutes ago is not
// connected: not on the first read, and lapsed after a lease duration.
func TestSwitchletLeaseSkewSwitchClockAheadDead(t *testing.T) {
	t.Parallel()
	managerNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	lastRenewSwitchClock := managerNow.Add(-5 * time.Minute).Add(time.Hour)
	f := newLeaseFixture(t, &lastRenewSwitchClock, "")
	cond, _ := f.at(managerNow)
	if got := switchletState(cond); got == api.SwitchStateReady {
		t.Fatalf("switchlet silent for 5m (clock 1h ahead): state %q reason %s", got, cond.Reason)
	}
	cond, _ = f.at(managerNow.Add(41 * time.Second))
	if got := switchletState(cond); got != api.SwitchStateFailed || cond.Reason != switchletReasonLeaseExpired {
		t.Fatalf("switchlet silent for 5m (clock 1h ahead), watched for a lease duration: state %q reason %s", got, cond.Reason)
	}

	// The same switch while it renews: connected, and the skew is
	// reported; once it stops, it lapses after one lease duration by the
	// manager's clock although its renewTime lies an hour ahead.
	f = newLeaseFixture(t, &lastRenewSwitchClock, "")
	f.at(managerNow)
	f.renew(managerNow.Add(time.Hour + 10*time.Second))
	cond, _ = f.at(managerNow.Add(10 * time.Second))
	if switchletState(cond) != api.SwitchStateReady || !strings.Contains(cond.Message, "ahead of the manager's") {
		t.Fatalf("renewing switch with a clock 1h ahead: %+v", cond)
	}
	cond, _ = f.at(managerNow.Add(51 * time.Second))
	if switchletState(cond) != api.SwitchStateFailed {
		t.Fatalf("switch silent for 41s with a clock 1h ahead: %+v", cond)
	}
}

// The wait until the next read lets the manager notice a lapse without an
// event: never longer than the time until the Lease would lapse, and short
// while it waits for its first evidence.
func TestSwitchletLeaseRequeue(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	f := newLeaseFixture(t, ptr.To(now), "")
	_, requeue := f.at(now)
	if requeue > 10*time.Second {
		t.Fatalf("observing: requeue %s, want at most a quarter of the lease duration", requeue)
	}
	f.renew(now.Add(10 * time.Second))
	_, requeue = f.at(now.Add(10 * time.Second))
	if requeue > switchletHeartbeatCheck {
		t.Fatalf("renewed: requeue %s", requeue)
	}
	// 35s after the renewal was seen: read again right after it would lapse.
	cond, requeue := f.at(now.Add(45 * time.Second))
	if cond.Reason != switchletReasonRenewing || requeue > 6*time.Second {
		t.Fatalf("near the lapse: %s, requeue %s", cond.Reason, requeue)
	}
	if cond, _ = f.at(now.Add(45*time.Second + requeue)); cond.Reason != switchletReasonLeaseExpired {
		t.Fatalf("at the requeue after the lapse: %+v", cond)
	}
}

// A Lease that is deleted and created again, for a Switch recreated under
// the same name, starts a new record.
func TestSwitchletLeaseRecreated(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	f := newLeaseFixture(t, ptr.To(now), "")
	f.at(now)
	f.renew(now.Add(10 * time.Second))
	if cond, _ := f.at(now.Add(10 * time.Second)); cond.Reason != switchletReasonRenewing {
		t.Fatalf("%+v", cond)
	}
	l := &coordinationv1.Lease{}
	_ = f.c.Get(t.Context(), client.ObjectKey{Namespace: "ns", Name: "leaf"}, l)
	_ = f.c.Delete(t.Context(), l)
	l = &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "leaf", UID: "new-uid"},
		Spec: coordinationv1.LeaseSpec{LeaseDurationSeconds: ptr.To(int32(40)), RenewTime: ptr.To(metav1.NewMicroTime(now.Add(20 * time.Second)))}}
	if err := f.c.Create(t.Context(), l); err != nil {
		t.Fatal(err)
	}
	if cond, _ := f.at(now.Add(20 * time.Second)); cond.Reason != switchletReasonObserving {
		t.Fatalf("recreated Lease: %+v", cond)
	}
}
