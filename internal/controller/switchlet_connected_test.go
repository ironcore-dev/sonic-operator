// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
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

// failingReader fails a read of the Lease while fail says so, as a
// transient error (timeout) or an RBAC denial would.
type failingReader struct {
	client.Reader
	err  error
	fail func() bool
}

func (f *failingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if f.fail() {
		return f.err
	}
	return f.Reader.Get(ctx, key, obj, opts...)
}

// One failed read of the Lease of a switchlet that renews every 10 seconds
// is no evidence that the switch is gone: the switch stays connected and is
// never reported Pending ("not enrolled yet"), and the read is retried soon.
func TestSwitchletLeaseReadErrorKeepsRecord(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	f := newLeaseFixture(t, ptr.To(now), "")
	failNext := false
	r := &failingReader{Reader: f.c, err: errors.New("context deadline exceeded"), fail: func() bool {
		defer func() { failNext = false }()
		return failNext
	}}
	var states []string
	at := now
	for i := range 8 {
		failNext = i == 3
		c, requeue := f.leases.condition(t.Context(), r, "ns", "leaf", at)
		states = append(states, string(switchletState(c))+"/"+c.Reason+"@"+at.Sub(now).String())
		if i == 3 {
			if requeue > 2*time.Second {
				t.Fatalf("a failed read is retried after %s, want soon", requeue)
			}
			if !strings.Contains(c.Message, "context deadline exceeded") {
				t.Fatalf("the failed read is not reported: %+v", c)
			}
		}
		// The switchlet renews every 10s regardless.
		next := at.Add(requeue)
		for rt := at.Add(10 * time.Second); !rt.After(next); rt = rt.Add(10 * time.Second) {
			f.renew(rt)
		}
		at = next
	}
	for _, s := range states[2:] {
		if !strings.HasPrefix(s, string(api.SwitchStateReady)+"/") {
			t.Fatalf("a renewing switch was not reported Ready throughout one failed read: %v", states)
		}
	}
}

// A dead switch still lapses on the manager's clock while reads of its Lease
// fail intermittently, and a lapsed switch is not reported Pending again by
// a failed read.
func TestSwitchletLeaseDeadSwitchLapsesWhileReadsFail(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	f := newLeaseFixture(t, ptr.To(now), "")
	reads := 0
	r := &failingReader{Reader: f.c, err: errors.New("etcdserver: request timed out"), fail: func() bool {
		reads++
		// Every second read after the renewal fails.
		return reads > 2 && reads%2 == 1
	}}
	f.leases.condition(t.Context(), r, "ns", "leaf", now)
	lastRenewal := now.Add(10 * time.Second)
	f.renew(lastRenewal)
	c, requeue := f.leases.condition(t.Context(), r, "ns", "leaf", lastRenewal)
	if c.Reason != switchletReasonRenewing {
		t.Fatalf("%+v", c)
	}
	// The switchlet stops renewing.
	at := lastRenewal
	lapsed := time.Time{}
	for at.Before(lastRenewal.Add(5 * time.Minute)) {
		at = at.Add(requeue)
		c, requeue = f.leases.condition(t.Context(), r, "ns", "leaf", at)
		state := switchletState(c)
		if !lapsed.IsZero() && (state != api.SwitchStateFailed || c.Reason != switchletReasonLeaseExpired) {
			t.Fatalf("a lapsed switch was reported %s/%s at %s: %s", state, c.Reason, at.Sub(lastRenewal), c.Message)
		}
		if lapsed.IsZero() && c.Reason == switchletReasonLeaseExpired {
			lapsed = at
		}
		if lapsed.IsZero() && state != api.SwitchStateReady {
			t.Fatalf("reported %s/%s at %s before the lease duration passed", state, c.Reason, at.Sub(lastRenewal))
		}
	}
	if lapsed.IsZero() || lapsed.Sub(lastRenewal) > 40*time.Second+switchletHeartbeatCheck {
		t.Fatalf("lapse reported at %s after the last renewal, want within a lease duration plus a read interval (reads %d)", lapsed.Sub(lastRenewal), reads)
	}
	if reads < 6 {
		t.Fatalf("only %d reads; the test did not exercise failing reads", reads)
	}
}

// A Lease the manager has never read and cannot read is reported as
// unreadable, not as missing, retried with backoff, and a Lease that does
// not exist drops the record.
func TestSwitchletLeaseUnreadable(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	f := newLeaseFixture(t, ptr.To(now), "")
	denied := apierrors.NewForbidden(schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"}, "leaf", errors.New("RBAC: access denied"))
	failing := true
	r := &failingReader{Reader: f.c, err: denied, fail: func() bool { return failing }}
	var waits []time.Duration
	for i := range 3 {
		c, requeue := f.leases.condition(t.Context(), r, "ns", "leaf", now.Add(time.Duration(i)*time.Second))
		if c.Status != metav1.ConditionUnknown || c.Reason != switchletReasonUnreadable || switchletState(c) != api.SwitchStatePending || !strings.Contains(c.Message, "forbidden") {
			t.Fatalf("%+v", c)
		}
		waits = append(waits, requeue)
	}
	if waits[0] != time.Second || waits[1] != 2*time.Second || waits[2] != 4*time.Second {
		t.Fatalf("backoff %v", waits)
	}
	failing = false
	if c, requeue := f.leases.condition(t.Context(), r, "ns", "leaf", now.Add(10*time.Second)); c.Reason != switchletReasonObserving || requeue > switchletHeartbeatCheck {
		t.Fatalf("after a successful read: %+v", c)
	}
	f.renew(now.Add(20 * time.Second))
	if c, _ := f.leases.condition(t.Context(), r, "ns", "leaf", now.Add(20*time.Second)); c.Reason != switchletReasonRenewing {
		t.Fatalf("%+v", c)
	}
	l := &coordinationv1.Lease{}
	_ = f.c.Get(t.Context(), client.ObjectKey{Namespace: "ns", Name: "leaf"}, l)
	_ = f.c.Delete(t.Context(), l)
	if c, _ := f.leases.condition(t.Context(), r, "ns", "leaf", now.Add(25*time.Second)); c.Reason != switchletReasonNoLease || switchletState(c) != api.SwitchStatePending {
		t.Fatalf("deleted Lease: %+v", c)
	}
	f.leases.mu.Lock()
	_, kept := f.leases.seen[leaseKey("ns", "leaf")]
	f.leases.mu.Unlock()
	if kept {
		t.Fatal("the record of a Lease that does not exist is kept")
	}
}
