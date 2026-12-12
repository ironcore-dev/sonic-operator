// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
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
		s.Status.State = switchletState(r.setSwitchletConnected(ctx, s))
		return ctrl.Result{RequeueAfter: switchletHeartbeatCheck}, nil
	}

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

// switchletHeartbeatCheck is how often the Lease of a switchlet is checked.
const switchletHeartbeatCheck = 30 * time.Second

// Reasons of the SwitchletConnected condition.
const (
	switchletReasonRenewing           = "LeaseRenewed"
	switchletReasonNoLease            = "LeaseMissing"
	switchletReasonNeverRenewed       = "LeaseNeverRenewed"
	switchletReasonLeaseExpired       = "LeaseExpired"
	switchletReasonCertificateExpired = "CertificateExpired"
	switchletReasonDeliveryDisabled   = "SwitchletDeliveryDisabled"
)

// switchletState is the state of a switch delivered by its switchlet, from
// its SwitchletConnected condition: Ready while the switchlet renews its
// Lease, Pending until it renewed it for the first time (the switch has not
// enrolled yet), and Failed once the Lease lapsed or the client certificate
// expired. Whether a SwitchConfig generation was applied is reported by the
// SwitchConfig and the Switch's appliedSwitchConfigGeneration, as under push.
func switchletState(c metav1.Condition) networkingv1alpha1.SwitchState {
	switch {
	case c.Status == metav1.ConditionTrue:
		return networkingv1alpha1.SwitchStateReady
	case c.Reason == switchletReasonNoLease || c.Reason == switchletReasonNeverRenewed:
		return networkingv1alpha1.SwitchStatePending
	default:
		return networkingv1alpha1.SwitchStateFailed
	}
}

// setSwitchletConnected sets SwitchletConnected from the switch's Lease and
// returns it. The switchlet renews the Lease as its heartbeat; the approver
// creates it.
func (r *SwitchReconciler) setSwitchletConnected(ctx context.Context, s *networkingv1alpha1.Switch) metav1.Condition {
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	ns := r.SwitchNamespace
	if ns == "" {
		ns = networkingv1alpha1.SwitchConfigNamespace
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	c := switchletCondition(ctx, reader, ns, s.Name, now)
	c.ObservedGeneration = s.Generation
	meta.SetStatusCondition(&s.Status.Conditions, c)
	return c
}

func switchletCondition(ctx context.Context, reader client.Reader, namespace, name string, now time.Time) metav1.Condition {
	c := metav1.Condition{Type: networkingv1alpha1.SwitchConditionSwitchletConnected, Status: metav1.ConditionFalse}
	lease := &coordinationv1.Lease{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, lease); err != nil {
		c.Status, c.Reason = metav1.ConditionUnknown, switchletReasonNoLease
		c.Message = fmt.Sprintf("Lease %s/%s cannot be read: %v; the switch is not enrolled yet, or the approver has not created its Lease", namespace, name, err)
		if apierrors.IsNotFound(err) {
			c.Message = fmt.Sprintf("Lease %s/%s does not exist; the switch is not enrolled yet", namespace, name)
		}
		return c
	}
	if lease.Spec.RenewTime == nil || lease.Spec.LeaseDurationSeconds == nil {
		c.Reason, c.Message = switchletReasonNeverRenewed, "The switchlet has not renewed its Lease yet"
		return c
	}
	expires := lease.Spec.RenewTime.Add(time.Duration(*lease.Spec.LeaseDurationSeconds) * time.Second)
	if now.Before(expires) {
		c.Status, c.Reason = metav1.ConditionTrue, switchletReasonRenewing
		c.Message = fmt.Sprintf("The switchlet renewed its Lease at %s", lease.Spec.RenewTime.UTC().Format(time.RFC3339))
		return c
	}
	if notAfter, err := time.Parse(time.RFC3339, lease.Annotations[networkingv1alpha1.LeaseAnnotationClientCertificateNotAfter]); err == nil && !now.Before(notAfter) {
		c.Reason = switchletReasonCertificateExpired
		c.Message = fmt.Sprintf("The switch's client certificate expired at %s and the switchlet can no longer reach kube-apiserver. To re-enroll it with its existing key, set spec.enrollment.reopenWindow to a new value and run ZTP on the switch again while the window is open: the switchlet enrolls with the join token that ZTP writes to its bootstrap; it does not fetch one itself", notAfter.UTC().Format(time.RFC3339))
		return c
	}
	c.Reason = switchletReasonLeaseExpired
	c.Message = fmt.Sprintf("The switchlet last renewed its Lease at %s; it is down or cannot reach kube-apiserver. It keeps its last applied configuration meanwhile", lease.Spec.RenewTime.UTC().Format(time.RFC3339))
	return c
}
