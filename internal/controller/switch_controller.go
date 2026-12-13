// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"

	"github.com/go-logr/logr"
	"github.com/ironcore-dev/controller-utils/clientutils"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"

	switchUtil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

var (
	agentRetryAfter = time.Minute
)

// SwitchReconciler reconciles a Switch object
type SwitchReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// NewAgentClient optionally overrides agent construction.
	NewAgentClient func(context.Context, *networkingv1alpha1.Switch) (agentclient.SwitchAgentClient, error)
	// APIReader reads the Leases of switchlets without caching them.
	APIReader client.Reader
	// SwitchNamespace holds the switchlets' Leases. Defaults to sonic-switches.
	SwitchNamespace string
	// Now overrides the clock in tests.
	Now func() time.Time

	// leases is what the manager saw of the switchlets' Leases.
	leases switchletLeases
}

// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches/finalizers,verbs=update
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=interfaces,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *SwitchReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	s := &networkingv1alpha1.Switch{}
	if err := r.Get(ctx, req.NamespacedName, s); err != nil {
		if apierrors.IsNotFound(err) {
			r.leases.forget(r.switchNamespace(), req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	return r.reconileExists(ctx, log, s)
}

func (r *SwitchReconciler) reconileExists(ctx context.Context, log logr.Logger, s *networkingv1alpha1.Switch) (ctrl.Result, error) {
	if !s.DeletionTimestamp.IsZero() {
		return r.delete(ctx, log, s)
	}
	return r.reconcile(ctx, log, s)
}

func (r *SwitchReconciler) delete(ctx context.Context, log logr.Logger, s *networkingv1alpha1.Switch) (ctrl.Result, error) {
	log.Info("Deleting Switch")

	switchUtil.ForgetSwitch(s.UID)
	r.leases.forget(r.switchNamespace(), s.Name)

	if _, err := clientutils.PatchEnsureNoFinalizer(ctx, r.Client, s, networkingv1alpha1.SwitchFinalizer); err != nil {
		return ctrl.Result{}, err
	}

	log.Info("Deleted Switch")
	return ctrl.Result{}, nil
}

func (r *SwitchReconciler) reconcile(ctx context.Context, log logr.Logger, s *networkingv1alpha1.Switch) (result ctrl.Result, retErr error) {
	log.Info("Reconciling Switch")

	if modified, err := clientutils.PatchEnsureFinalizer(ctx, r.Client, s, networkingv1alpha1.SwitchFinalizer); err != nil || modified {
		return ctrl.Result{}, err
	}

	original := s.DeepCopy()
	defer func() {
		if retErr != nil {
			s.Status.State = networkingv1alpha1.SwitchStateFailed
			s.Status.Ports = original.Status.Ports
		}
		if err := r.Status().Patch(ctx, s, client.MergeFrom(original)); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("update Switch status: %w", err))
		}
	}()

	if switchUtil.DeliveredBySwitchlet(s) {
		// The manager never dials a switchlet. Its heartbeat is its Lease,
		// and the state follows it, whatever the state was under push.
		switchUtil.ForgetSwitch(s.UID)
		c, requeue := r.setSwitchletConnected(ctx, s)
		s.Status.State = switchletState(c)
		return ctrl.Result{RequeueAfter: requeue}, nil
	}
	r.leases.forget(r.switchNamespace(), s.Name)

	// A Switch is declaratively ready as soon as it is accepted by the
	// controller. The SONiC agent enriches status when reachable, but agent
	// availability must not prevent ZTP/bootstrap workflows. Only a new Switch
	// takes this shortcut: a Failed Switch must pass a full agent reconciliation
	// to become Ready again, or a persistent error would flap Ready/Failed and
	// reset the error backoff on every pass.
	if s.Status.State == "" || s.Status.State == networkingv1alpha1.SwitchStatePending {
		s.Status.State = networkingv1alpha1.SwitchStateReady
		// Status patches are filtered from the watch, so requeue explicitly to
		// run the first agent pass.
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	switch {
	case s.UsesSwitchlet():
		// The field alone changes nothing: without the manager flag the
		// switch is delivered by push as before.
		meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
			Type: networkingv1alpha1.SwitchConditionSwitchletConnected, Status: metav1.ConditionFalse,
			Reason: switchletReasonDeliveryDisabled, ObservedGeneration: s.Generation,
			Message: "spec.configDelivery is Switchlet, but the manager runs without --enable-switchlet-delivery: it delivers this switch by push as before",
		})
	default:
		meta.RemoveStatusCondition(&s.Status.Conditions, networkingv1alpha1.SwitchConditionSwitchletConnected)
	}

	newAgentClient := r.NewAgentClient
	if newAgentClient == nil {
		newAgentClient = switchUtil.SharedAgentClientForSwitch
	}
	switchAgentClient, err := newAgentClient(ctx, s)
	if err != nil {
		log.Info("Switch agent is unavailable; keeping Switch ready", "err", err)
		return ctrl.Result{RequeueAfter: agentRetryAfter}, nil
	}
	if switchAgentClient == nil {
		return ctrl.Result{}, fmt.Errorf("agent client is nil")
	}
	defer func() { retErr = errors.Join(retErr, closeAgentClient(switchAgentClient)) }()

	switchDevice, err := switchAgentClient.GetDeviceInfo(ctx)
	if err != nil {
		log.Info("Switch agent is unavailable; keeping Switch ready", "err", err)
		return ctrl.Result{RequeueAfter: agentRetryAfter}, nil
	}
	if switchDevice == nil {
		return ctrl.Result{}, fmt.Errorf("agent returned nil device info")
	}
	if switchDevice.Status.Code != 0 {
		return ctrl.Result{}, fmt.Errorf("get device info: %s", switchDevice.Status.String())
	}

	s.Status.MACAddress = switchDevice.LocalMacAddress
	s.Status.FirmwareVersion = switchDevice.SonicOSVersion
	s.Status.SKU = switchDevice.Hwsku

	interfaceList, err := switchAgentClient.ListInterfaces(ctx)
	if err != nil {
		log.Info("Switch agent is unavailable; keeping Switch ready", "err", err)
		return ctrl.Result{RequeueAfter: agentRetryAfter}, nil
	}
	if interfaceList == nil {
		return ctrl.Result{}, fmt.Errorf("agent returned nil interface list")
	}
	if interfaceList.Status.Code != 0 {
		return ctrl.Result{}, fmt.Errorf("list interfaces: %s", interfaceList.Status.String())
	}

	for _, iface := range interfaceList.Items {
		if err := r.EnsureInterface(ctx, log, s, iface); err != nil {
			return ctrl.Result{}, err
		}
	}

	portList, err := switchAgentClient.ListPorts(ctx)
	if err != nil {
		log.Info("Switch agent is unavailable; keeping Switch ready", "err", err)
		return ctrl.Result{RequeueAfter: agentRetryAfter}, nil
	}
	if portList == nil {
		return ctrl.Result{}, fmt.Errorf("agent returned nil port list")
	}
	if portList.Status.Code != 0 {
		return ctrl.Result{}, fmt.Errorf("list ports: %s", portList.Status.String())
	}

	var ports []networkingv1alpha1.PortStatus
	for _, p := range portList.Items {
		if p.Status.Code != 0 {
			return ctrl.Result{}, fmt.Errorf("port %q: %s", p.Name, p.Status.String())
		}
		ports = append(ports, networkingv1alpha1.PortStatus{Name: p.Name})
	}
	s.Status.Ports = ports

	s.Status.State = networkingv1alpha1.SwitchStateReady

	log.Info("Reconciled Switch")
	return ctrl.Result{RequeueAfter: 60 * time.Second}, nil
}

func (r *SwitchReconciler) EnsureInterface(ctx context.Context, log logr.Logger, s *networkingv1alpha1.Switch, iface agent.Interface) error {
	log.Info("Ensuring Interface")

	if iface.Status.Code != 0 {
		return fmt.Errorf("discovered interface %q: %s", iface.Name, iface.Status.String())
	}
	if iface.Name == "" || iface.NativeName == "" || s.UID == "" {
		return fmt.Errorf("cannot adopt interface with incomplete identity or switch UID")
	}

	key := client.ObjectKey{Name: strings.ToLower(fmt.Sprintf("%s-%s", s.Name, iface.Name))}
	existing := &networkingv1alpha1.SwitchInterface{}
	err := r.Get(ctx, key, existing)
	if apierrors.IsNotFound(err) {
		// Seed desired state only at creation. Discovery must never overwrite user intent.
		adminState, _ := agent.AgentDeviceStatusToAPIAdminState(iface.AdminStatus)
		discovered := &networkingv1alpha1.SwitchInterface{
			ObjectMeta: metav1.ObjectMeta{
				Name:            key.Name,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(s, networkingv1alpha1.GroupVersion.WithKind("Switch"))},
			},
			Spec: networkingv1alpha1.SwitchInterfaceSpec{
				Handle:     iface.Name,
				NativeName: iface.NativeName,
				SwitchRef:  &corev1.LocalObjectReference{Name: s.Name},
				AdminState: adminState,
			},
		}
		if err := r.Create(ctx, discovered); !apierrors.IsAlreadyExists(err) {
			return err
		}
		// A concurrent creator wins; validate its object without applying over it.
		err = r.Get(ctx, key, existing)
	}
	if err != nil {
		return err
	}
	owner := metav1.GetControllerOf(existing)
	if owner == nil || owner.UID != s.UID || owner.Name != s.Name || owner.Kind != "Switch" || owner.APIVersion != networkingv1alpha1.GroupVersion.String() ||
		existing.Spec.SwitchRef == nil || existing.Spec.SwitchRef.Name != s.Name || existing.Spec.NativeName != iface.NativeName || existing.Spec.Handle != iface.Name || !existing.DeletionTimestamp.IsZero() {
		return fmt.Errorf("interface adoption conflict for %q: existing ownership or identity does not match switch %q and native interface %q", key.Name, s.Name, iface.NativeName)
	}

	log.Info("Ensured Interface")
	return nil
}

func closeAgentClient(agentClient agentclient.SwitchAgentClient) error {
	if closer, ok := agentClient.(interface{ Close() error }); ok {
		if err := closer.Close(); err != nil {
			return fmt.Errorf("close agent client: %w", err)
		}
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *SwitchReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	return ctrl.NewControllerManagedBy(mgr).
		// Own status patches must not re-trigger reconciliation; the periodic
		// requeue and error backoff drive agent polling.
		For(&networkingv1alpha1.Switch{}, builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}, predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				return !e.ObjectOld.GetDeletionTimestamp().Equal(e.ObjectNew.GetDeletionTimestamp()) || !slices.Equal(e.ObjectOld.GetFinalizers(), e.ObjectNew.GetFinalizers())
			},
		}))).
		// Interface status updates do not change the Switch; only adoption-relevant
		// create, delete and spec changes re-trigger it.
		Owns(&networkingv1alpha1.SwitchInterface{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named("switch").
		Complete(r)
}

// switchletHeartbeatCheck is the longest wait between two reads of a
// switchlet's Lease.
const switchletHeartbeatCheck = 30 * time.Second

// switchletSkewTolerance is how far a renewTime may lie outside the window in
// which the manager saw it change before it reports the switch's clock as
// skewed: request latency and the switchlet's request timeout.
const switchletSkewTolerance = 10 * time.Second

// Reasons of the SwitchletConnected condition.
const (
	switchletReasonRenewing           = "LeaseRenewed"
	switchletReasonObserving          = "LeaseObserving"
	switchletReasonNoLease            = "LeaseMissing"
	switchletReasonUnreadable         = "LeaseUnreadable"
	switchletReasonNeverRenewed       = "LeaseNeverRenewed"
	switchletReasonLeaseExpired       = "LeaseExpired"
	switchletReasonCertificateExpired = "CertificateExpired"
	switchletReasonDeliveryDisabled   = "SwitchletDeliveryDisabled"
)

// switchletState is the state of a switch delivered by its switchlet, from
// its SwitchletConnected condition: Ready while the switchlet renews its
// Lease, Pending until it renewed it for the first time (the switch has not
// enrolled yet) and while the manager has not watched the Lease long enough
// to tell (after a manager restart or leader change), and Failed once the
// Lease lapsed or the client certificate expired. Whether a SwitchConfig
// generation was applied is reported by the SwitchConfig and the Switch's
// appliedSwitchConfigGeneration, as under push.
func switchletState(c metav1.Condition) networkingv1alpha1.SwitchState {
	switch {
	case c.Status == metav1.ConditionTrue:
		return networkingv1alpha1.SwitchStateReady
	case c.Reason == switchletReasonNoLease || c.Reason == switchletReasonNeverRenewed || c.Reason == switchletReasonObserving || c.Reason == switchletReasonUnreadable:
		return networkingv1alpha1.SwitchStatePending
	default:
		return networkingv1alpha1.SwitchStateFailed
	}
}

// setSwitchletConnected sets SwitchletConnected from the switch's Lease and
// returns it with the wait until the Lease should be read again. The
// switchlet renews the Lease as its heartbeat; the approver creates it.
func (r *SwitchReconciler) setSwitchletConnected(ctx context.Context, s *networkingv1alpha1.Switch) (metav1.Condition, time.Duration) {
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	c, requeue := r.leases.condition(ctx, reader, r.switchNamespace(), s.Name, now)
	c.ObservedGeneration = s.Generation
	meta.SetStatusCondition(&s.Status.Conditions, c)
	return c, requeue
}

func (r *SwitchReconciler) switchNamespace() string {
	if r.SwitchNamespace != "" {
		return r.SwitchNamespace
	}
	return networkingv1alpha1.SwitchConfigNamespace
}

// switchletLeases judges switchlets' Leases the way client-go leader election
// judges a Lease held by another process: by whether the Lease record
// changed, timed by the manager's own clock. The renewTime a switchlet
// writes is read from the switch's clock, which may be skewed against the
// manager's; it is compared only with the renewTime read before, never
// with the manager's clock. A switch whose clock is behind is therefore not
// reported lapsed while it renews, and one whose clock is ahead is not
// reported connected after it stopped renewing.
//
// The record lives in the manager's memory. After a manager restart or a
// leader change the new leader has seen no renewal yet: it reports
// LeaseObserving (state Pending) until it sees the Lease renewed, which
// takes one renew interval, and LeaseExpired once a whole lease duration
// passed on its clock without a renewal. It never reports a switch
// connected or lapsed without that evidence. Only the leader runs the
// reconciler, so replicas do not need to share the record.
//
// A failed read is not evidence either way. Only a Lease that does not
// exist drops the record; any other read error keeps it, and the condition
// is judged from what the manager saw before, on its own clock: a switch
// that renewed stays connected until a whole lease duration passed since the
// last renewal the manager saw, and a dead one still lapses then, however
// often reads fail in between. The failed read is retried with backoff.
type switchletLeases struct {
	mu   sync.Mutex
	seen map[string]switchletLeaseRecord
	// failures counts consecutive failed reads per Lease, for the backoff.
	failures map[string]int
}

// switchletLeaseRecord is what the manager saw of one Lease.
type switchletLeaseRecord struct {
	uid types.UID
	// renewTime and holder are the Lease's as last read, compared only with
	// the next read.
	renewTime metav1.MicroTime
	holder    string
	// changed is when, by the manager's clock, the manager first read the
	// current renewTime and holder.
	changed time.Time
	// renewed is set once the manager saw the Lease change.
	renewed bool
	// read is when, by the manager's clock, the manager last read the Lease.
	read time.Time
	// skew is the least offset of the switch's clock against the manager's
	// (positive: ahead) that explains the last renewTime, or 0 when it lies
	// within switchletSkewTolerance of the window in which it changed.
	skew time.Duration
	// duration and notAfter are the lease duration and the certificate
	// annotation as last read.
	duration time.Duration
	notAfter string
}

func leaseKey(namespace, name string) string { return namespace + "/" + name }

// forget drops the record of a Lease, for a deleted Switch or one no longer
// delivered by its switchlet.
func (l *switchletLeases) forget(namespace, name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.seen, leaseKey(namespace, name))
	delete(l.failures, leaseKey(namespace, name))
}

// observe records the Lease as read at now and returns the record.
func (l *switchletLeases) observe(lease *coordinationv1.Lease, now time.Time) switchletLeaseRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = map[string]switchletLeaseRecord{}
	}
	key := leaseKey(lease.Namespace, lease.Name)
	holder := ptr.Deref(lease.Spec.HolderIdentity, "")
	rec, ok := l.seen[key]
	switch {
	case !ok || rec.uid != lease.UID:
		rec = switchletLeaseRecord{uid: lease.UID, renewTime: *lease.Spec.RenewTime, holder: holder, changed: now}
	case !rec.renewTime.Equal(lease.Spec.RenewTime) || rec.holder != holder:
		// The switchlet renewed the Lease after the last read and before
		// this one: its renewTime, by the switch's clock, lies in that
		// window by the manager's clock unless the clocks differ.
		rec.skew = 0
		switch renewed := lease.Spec.RenewTime.Time; {
		case renewed.After(now.Add(switchletSkewTolerance)):
			rec.skew = renewed.Sub(now)
		case renewed.Before(rec.read.Add(-switchletSkewTolerance)):
			rec.skew = renewed.Sub(rec.read)
		}
		rec.renewTime, rec.holder, rec.changed, rec.renewed = *lease.Spec.RenewTime, holder, now, true
	}
	rec.read = now
	rec.duration = time.Duration(*lease.Spec.LeaseDurationSeconds) * time.Second
	rec.notAfter = lease.Annotations[networkingv1alpha1.LeaseAnnotationClientCertificateNotAfter]
	l.seen[key] = rec
	delete(l.failures, key)
	return rec
}

// readFailed counts a failed read of a Lease and returns the record seen
// before, if any, and the wait until the next read: 1 second, doubling per
// consecutive failure, at most switchletHeartbeatCheck.
func (l *switchletLeases) readFailed(namespace, name string) (switchletLeaseRecord, bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failures == nil {
		l.failures = map[string]int{}
	}
	key := leaseKey(namespace, name)
	l.failures[key]++
	backoff := time.Second
	for i := 1; i < l.failures[key] && backoff < switchletHeartbeatCheck; i++ {
		backoff *= 2
	}
	rec, ok := l.seen[key]
	return rec, ok, min(backoff, switchletHeartbeatCheck)
}

// condition returns the SwitchletConnected condition from the switch's Lease
// read at now, by the manager's clock, and the wait until the Lease should be
// read again so that a lapse is noticed within a lease duration and a read
// without any event.
func (l *switchletLeases) condition(ctx context.Context, reader client.Reader, namespace, name string, now time.Time) (metav1.Condition, time.Duration) {
	c := metav1.Condition{Type: networkingv1alpha1.SwitchConditionSwitchletConnected, Status: metav1.ConditionFalse}
	lease := &coordinationv1.Lease{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, lease); err != nil {
		if apierrors.IsNotFound(err) {
			l.forget(namespace, name)
			c.Status, c.Reason = metav1.ConditionUnknown, switchletReasonNoLease
			c.Message = fmt.Sprintf("Lease %s/%s does not exist; the switch is not enrolled yet", namespace, name)
			return c, switchletHeartbeatCheck
		}
		// Not evidence either way: keep what was seen of the Lease.
		rec, ok, backoff := l.readFailed(namespace, name)
		if !ok {
			c.Status, c.Reason = metav1.ConditionUnknown, switchletReasonUnreadable
			c.Message = truncateMessage(fmt.Sprintf("Lease %s/%s cannot be read at %s by the manager's clock: %v; the manager has not seen this Lease before and retries the read", namespace, name, now.UTC().Format(time.RFC3339), err))
			return c, backoff
		}
		c, requeue := judgeSwitchletLease(namespace, name, rec, now)
		c.Message = truncateMessage(fmt.Sprintf("%s. The last read of the Lease, at %s by the manager's clock, failed: %v; the manager judges the Lease by its last successful read and retries", c.Message, now.UTC().Format(time.RFC3339), err))
		return c, min(requeue, backoff)
	}
	if lease.Spec.RenewTime == nil || lease.Spec.LeaseDurationSeconds == nil || *lease.Spec.LeaseDurationSeconds <= 0 {
		l.forget(namespace, name)
		c.Reason, c.Message = switchletReasonNeverRenewed, "The switchlet has not renewed its Lease yet"
		return c, switchletHeartbeatCheck
	}
	lease.Namespace, lease.Name = namespace, name
	return judgeSwitchletLease(namespace, name, l.observe(lease, now), now)
}

// judgeSwitchletLease returns the SwitchletConnected condition from what the
// manager saw of the Lease, at now by its own clock, and the wait until the
// Lease should be read again.
func judgeSwitchletLease(namespace, name string, rec switchletLeaseRecord, now time.Time) (metav1.Condition, time.Duration) {
	c := metav1.Condition{Type: networkingv1alpha1.SwitchConditionSwitchletConnected, Status: metav1.ConditionFalse}
	duration := rec.duration
	renewTime := rec.renewTime.UTC().Format(time.RFC3339)
	if expires := rec.changed.Add(duration); now.Before(expires) {
		requeue := min(max(expires.Sub(now)+time.Second, time.Second), switchletHeartbeatCheck)
		if !rec.renewed {
			// No evidence yet either way: look again within a renew
			// interval to see a renewal.
			c.Status, c.Reason = metav1.ConditionUnknown, switchletReasonObserving
			c.Message = fmt.Sprintf("The manager started watching Lease %s/%s at %s by its own clock and has not seen it renewed yet; it reports the switchlet connected once it sees a renewal, and lapsed if it sees none for %s (renewTime by the switch's clock: %s)",
				namespace, name, rec.changed.UTC().Format(time.RFC3339), duration, renewTime)
			return c, min(requeue, max(duration/4, time.Second))
		}
		c.Status, c.Reason = metav1.ConditionTrue, switchletReasonRenewing
		c.Message = fmt.Sprintf("The manager saw the switchlet renew its Lease at %s by its own clock (renewTime by the switch's clock: %s)%s",
			rec.changed.UTC().Format(time.RFC3339), renewTime, skewNote(rec.skew))
		return c, requeue
	}
	// The certificate's notAfter is the signer's, so it is compared with the
	// manager's clock.
	if notAfter, err := time.Parse(time.RFC3339, rec.notAfter); err == nil && !now.Before(notAfter) {
		c.Reason = switchletReasonCertificateExpired
		c.Message = fmt.Sprintf("The switch's client certificate expired at %s and the switchlet can no longer reach kube-apiserver. To re-enroll it with its existing key, set spec.enrollment.reopenWindow to a new value and run ZTP on the switch again while the window is open: the switchlet enrolls with the join token that ZTP writes to its bootstrap; it does not fetch one itself", notAfter.UTC().Format(time.RFC3339))
		return c, switchletHeartbeatCheck
	}
	c.Reason = switchletReasonLeaseExpired
	c.Message = fmt.Sprintf("The manager has seen no renewal of the switchlet's Lease since %s by its own clock, longer than the lease duration %s (last renewTime by the switch's clock: %s); it is down or cannot reach kube-apiserver. It keeps its last applied configuration meanwhile%s",
		rec.changed.UTC().Format(time.RFC3339), duration, renewTime, skewNote(rec.skew))
	return c, switchletHeartbeatCheck
}

// skewNote reports a clock offset of the switch that its last renewal showed.
func skewNote(skew time.Duration) string {
	skew = skew.Round(time.Second)
	switch {
	case skew > 0:
		return fmt.Sprintf(". The switch's clock is at least %s ahead of the manager's; synchronize it (NTP)", skew)
	case skew < 0:
		return fmt.Sprintf(". The switch's clock is at least %s behind the manager's; synchronize it (NTP)", -skew)
	}
	return ""
}
