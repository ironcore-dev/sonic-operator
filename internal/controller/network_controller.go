// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	networkTargetAnnotation  = "sonic.k8c.io/network-target"
	networkRequestAnnotation = "sonic.k8c.io/network-request"
	networkRecoveryFinalizer = "sonic.k8c.io/network-recovery"
)

// NetworkReconciler shares safety checks but accepts only allowlisted kinds.
// Deletion is Orphan after the recovery finalizer confirms no unsaved operation.
type NetworkReconciler struct {
	client.Client
	APIReader          client.Reader
	Kind               string
	ObserveOnly        bool
	AllowNetworkConfig bool
	AllowFRRMigration  bool
	AllowTrafficPolicy bool
	AllowRedundancy    bool
	// DeliverThroughSwitchConfig hands the write of kinds that are delivered
	// through SwitchConfig to the SwitchConfig delivery. The reconciler still
	// runs recovery, every check and observation, and handles deletion, but
	// for those kinds it neither calls Ensure nor rebinds the recorded
	// request: only the delivery does, so the recorded request always matches
	// what was last sent. Other kinds are unaffected.
	DeliverThroughSwitchConfig bool
	// evpnSelection holds, for the SwitchEVPN or SwitchEVPNPeer that the
	// SwitchConfig delivery stages, the mappings its mappingSelector selected
	// into the generation (compileOutcome.Mappings); nil elsewhere.
	evpnSelection []selectedMapping
	// RecoveryOnSwitch leaves recovery of the kinds that SwitchConfig
	// delivers to the switch's transaction engine, which completes or rolls
	// back its own journal (--switchconfig-recovery-on-switch). For those
	// kinds, in a reconcile that does not write (the SwitchConfig stage),
	// the reconciler then persists only the target binding: no recorded
	// request and no recovery finalizer, and it calls no recovery RPC. An
	// object that still carries the recovery finalizer from the per-kind
	// path is drained once: its recorded operation is recovered, then the
	// finalizer and the recorded request are removed. The delivery requires
	// every generation to go through the switch's transaction engine. Every
	// other kind, and every reconcile that writes through Ensure, keeps the
	// controller-driven recovery.
	RecoveryOnSwitch bool
	NewAgentClient   func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error)
}

// networkStage replaces the Ensure call of one reconcile.
type networkStage struct {
	// bind allows the reconcile to persist the target binding, the request
	// annotation and the recovery finalizer before run.
	bind bool
	// run is called only after every pre-write check passed and the binding,
	// request annotation and recovery finalizer are persisted. It must not
	// write to the switch. It returns the reason and message reported on the
	// object. fresh repeats the checks of other objects that the request
	// depends on (the MLAG peer, the EVPN mappings, the shared BGP neighbor);
	// it must pass immediately before the request is sent.
	run func(obj client.Object, sw *api.Switch, target string, desired *agent.NetworkRequest, fresh func() error) (reason, message string)
}

// networkOutcome reports how one reconcile ended, for the SwitchConfig
// delivery. It is filled when the reconcile returns.
type networkOutcome struct {
	// InSync is set when the observed configuration and persistence already
	// match and no write was needed.
	InSync  bool
	Reason  string
	Message string
	Err     error
	Status  api.NetworkResourceStatus
}

const (
	networkReasonAwaitingSwitchConfig = "AwaitingSwitchConfig"
	// networkReasonNotInSwitchConfig means the compiler left the object out
	// of the switch's SwitchConfig, so nothing writes it.
	networkReasonNotInSwitchConfig = "NotInSwitchConfig"
	// networkReasonSwitchletRecoveryPending: the object carries the recovery
	// finalizer of an operation recorded by push, and its switch is now
	// delivered by its switchlet, which the manager never dials.
	networkReasonSwitchletRecoveryPending = "SwitchletRecoveryPending"
	// networkReasonSwitchletRefusesPush: the switch's agent runs as
	// switchlet and refused the write or recovery; nothing was written.
	networkReasonSwitchletRefusesPush = "SwitchletRefusesPush"
)

// switchletRefusalRetry is how often an object whose switch refused the
// write as switchlet is tried again. The refusal persists until the agent
// or the Switch is reconfigured, so it is retried slowly instead of with
// error backoff.
const switchletRefusalRetry = 5 * time.Minute

// switchletRefusalMessage explains a write or recovery that the switch's
// agent refused because it runs as switchlet.
func switchletRefusalMessage(sw string, err error) string {
	return fmt.Sprintf("The agent of Switch %s runs as switchlet (--switchlet) and refuses every write from the manager; nothing was written. "+
		"Deliver the switch through its switchlet (spec.configDelivery: Switchlet with the manager flag --enable-switchlet-delivery), or run the agent without --switchlet. Agent: %v", sw, err)
}

// switchletRefused reports whether err is the refusal of a write by an
// agent that runs as switchlet, and returns the status message for it. The
// agent refuses before any write gate or handler runs, so the outcome is
// known: nothing was written. A controller reports it with reason
// SwitchletRefusesPush and retries after switchletRefusalRetry instead of
// with error backoff.
func switchletRefused(switchName string, err error) (string, bool) {
	if err == nil || !agenterrors.IsSwitchletRefusal(err) {
		return "", false
	}
	return switchletRefusalMessage(switchName, err), true
}

// awaitSwitchConfig is the stage of the per-kind reconciler for kinds that
// SwitchConfig delivers: it leaves binding and write to the delivery. The
// object's Compiled condition, written by the compiler, tells whether a
// delivery will come at all: an object left out of the SwitchConfig (invalid,
// over the size budget, or no supported schema version) is not written.
var awaitSwitchConfig = &networkStage{run: func(obj client.Object, _ *api.Switch, _ string, _ *agent.NetworkRequest, _ func() error) (string, string) {
	compiled := meta.FindStatusCondition(*compileSourceConditions(obj), ConditionCompiled)
	switch {
	case compiled == nil || compiled.ObservedGeneration != obj.GetGeneration():
		return networkReasonAwaitingSwitchConfig, fmt.Sprintf("All checks passed; waiting for the SwitchConfig compiler to compile generation %d of this object", obj.GetGeneration())
	case compiled.Status != metav1.ConditionTrue:
		return networkReasonNotInSwitchConfig, fmt.Sprintf("Not written: the object is not part of the switch's SwitchConfig (Compiled=False, %s: %s). With SwitchConfig delivery only the delivery writes it", compiled.Reason, compiled.Message)
	default:
		return networkReasonAwaitingSwitchConfig, "All checks passed; the write is delivered with the switch's SwitchConfig generation"
	}
}}

// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchportchannels;switchvrfs;switchl3interfaces;switchstaticroutes;switchbgps;switchbgppeers;switchdhcprelays;switchfrrmigrations,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchportchannels/status;switchvrfs/status;switchl3interfaces/status;switchstaticroutes/status;switchbgps/status;switchbgppeers/status;switchdhcprelays/status;switchfrrmigrations/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchportchannels/finalizers;switchvrfs/finalizers;switchl3interfaces/finalizers;switchstaticroutes/finalizers;switchbgps/finalizers;switchbgppeers/finalizers;switchdhcprelays/finalizers;switchfrrmigrations/finalizers,verbs=update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchbufferpools;switchbufferprofiles;switchbufferpgs;switchbufferqueues,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchbufferpools/status;switchbufferprofiles/status;switchbufferpgs/status;switchbufferqueues/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchbufferpools/finalizers;switchbufferprofiles/finalizers;switchbufferpgs/finalizers;switchbufferqueues/finalizers,verbs=update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchaclpolicies;switchaclbindings;switchqosmaps;switchschedulers;switchqosbindings,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchaclpolicies/status;switchaclbindings/status;switchqosmaps/status;switchschedulers/status;switchqosbindings/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchaclpolicies/finalizers;switchaclbindings/finalizers;switchqosmaps/finalizers;switchschedulers/finalizers;switchqosbindings/finalizers,verbs=update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchmlags;switchvxlantunnels;switchvlanvnis;switchevpnpeers,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchmlags/status;switchvxlantunnels/status;switchvlanvnis/status;switchevpnpeers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchmlags/finalizers;switchvxlantunnels/finalizers;switchvlanvnis/finalizers;switchevpnpeers/finalizers,verbs=update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchevpns,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchevpns/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchevpns/finalizers,verbs=update;patch

func (r *NetworkReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var stage *networkStage
	if r.DeliverThroughSwitchConfig && switchConfigDelivers(r.Kind) {
		stage = awaitSwitchConfig
	}
	return r.reconcileNetwork(ctx, req, stage, nil)
}

// reconcileNetwork is the per-kind safety-check sequence. With a nil stage it
// writes through EnsureNetworkResource; otherwise stage replaces that write.
// out, when set, receives the outcome.
//
//nolint:gocyclo // Existing safety-check sequence; split only with dedicated tests.
func (r *NetworkReconciler) reconcileNetwork(ctx context.Context, req ctrl.Request, stage *networkStage, out *networkOutcome) (result ctrl.Result, retErr error) {
	if r.APIReader == nil {
		return result, fmt.Errorf("network resources require an uncached APIReader")
	}
	obj, _, err := networkObjects(r.Kind)
	if err != nil {
		return result, err
	}
	if err := r.APIReader.Get(ctx, req.NamespacedName, obj); err != nil {
		return result, client.IgnoreNotFound(err)
	}
	if port, ok := obj.(*api.SwitchInterface); ok && port.Spec.Speed == nil && port.Spec.MTU == nil && port.Spec.FEC == "" && !controllerutil.ContainsFinalizer(obj, networkRecoveryFinalizer) && (stage == nil || !portAdminManaged(obj)) {
		return result, nil
	}
	if !obj.GetDeletionTimestamp().IsZero() {
		if !controllerutil.ContainsFinalizer(obj, networkRecoveryFinalizer) {
			return result, nil
		}
		if reason, message, held, err := r.recoveryHeld(ctx, obj); err != nil || held {
			if err != nil {
				return result, err
			}
			return ctrl.Result{RequeueAfter: time.Minute}, r.networkRecoveryHeld(ctx, obj, reason, message)
		}
		if err := r.recoverNetwork(ctx, obj); err != nil {
			return ctrl.Result{}, r.networkRecoveryFailed(ctx, obj, err)
		}
		patch := client.MergeFromWithOptions(obj.DeepCopyObject().(client.Object), client.MergeFromWithOptimisticLock{})
		controllerutil.RemoveFinalizer(obj, networkRecoveryFinalizer)
		return result, r.Patch(ctx, obj, patch)
	}
	original := obj.DeepCopyObject().(client.Object)
	_, status, common := networkFields(obj)
	_, oldStatus, _ := networkFields(original)
	status.ObservedGeneration = obj.GetGeneration()
	status.Exists, status.ConfigurationVerified, status.RuntimeVerified, status.PersistenceVerified = false, false, false, false
	status.Observed.Raw = nil
	status.Observed.Object = nil
	observed := false
	// refusedWrite: a switchlet refused the write. Nothing was written and
	// nothing was confirmed.
	refusedWrite := false
	reason, message := "ObservationFailed", "Network observation could not be verified"
	defer func() {
		if retErr != nil {
			message = retErr.Error()
		}
		for _, condition := range []struct {
			name     string
			verified bool
		}{
			{"Ready", !refusedWrite && status.Exists && status.ConfigurationVerified && status.RuntimeVerified && status.PersistenceVerified},
			{"Synced", !refusedWrite && status.ConfigurationVerified && status.PersistenceVerified},
			{"ConfigurationReady", status.ConfigurationVerified}, {"RuntimeReady", status.RuntimeVerified}, {"PersistenceReady", status.PersistenceVerified},
		} {
			state := metav1.ConditionUnknown
			if observed && retErr == nil {
				state = metav1.ConditionFalse
				if condition.verified {
					state = metav1.ConditionTrue
				}
			} else if observed && condition.verified && condition.name != "Ready" && condition.name != "Synced" {
				state = metav1.ConditionTrue
			}
			meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: condition.name, Status: state, Reason: reason, Message: message, ObservedGeneration: obj.GetGeneration()})
		}
		if !reflect.DeepEqual(oldStatus, status) {
			if err := r.Status().Patch(ctx, obj, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("update network status: %w", err))
			}
		}
		if out != nil {
			out.Reason, out.Message, out.Err = reason, message, retErr
			status.DeepCopyInto(&out.Status)
		}
	}()
	result.RequeueAfter = time.Minute
	onSwitch := r.recoveryOnSwitch(stage)
	// Resolve the recorded operation before validating a newer desired spec.
	// Recovery never applies that newer spec or replaces durable ownership.
	if controllerutil.ContainsFinalizer(obj, networkRecoveryFinalizer) {
		if heldReason, heldMessage, held, err := r.recoveryHeld(ctx, obj); err != nil || held {
			if err != nil {
				return result, err
			}
			reason, message = heldReason, truncateMessage(heldMessage)
			return result, nil
		}
		if err := r.recoverNetwork(ctx, obj); err != nil {
			if agenterrors.IsSwitchletRefusal(err) {
				reason, message = networkReasonSwitchletRefusesPush, switchletRefusalMessage(common.SwitchRef.Name, err)
				return ctrl.Result{RequeueAfter: switchletRefusalRetry}, nil
			}
			reason = "RecoveryBlocked"
			return result, err
		}
		if onSwitch {
			// Drain: the operation recorded by the per-kind path is
			// complete. From now on the switch's transaction engine
			// recovers this object's writes. A pending record left behind
			// would block every transaction on the switch, so the
			// finalizer goes only after the recovery succeeded.
			patch := client.MergeFromWithOptions(obj.DeepCopyObject().(client.Object), client.MergeFromWithOptimisticLock{})
			annotations := obj.GetAnnotations()
			delete(annotations, networkRequestAnnotation)
			obj.SetAnnotations(annotations)
			controllerutil.RemoveFinalizer(obj, networkRecoveryFinalizer)
			if err := r.Patch(ctx, obj, patch); err != nil {
				return result, err
			}
			original.SetResourceVersion(obj.GetResourceVersion())
			reason, message = "RecoveryDrained", "Recorded operation recovered; recovery finalizer removed, the switch's transaction engine recovers further writes"
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
	}
	desired, target, err := networkDesired(r.Kind, obj)
	if err == nil && r.Kind == "Port" && stage != nil && portAdminManaged(obj) {
		// With SwitchConfig delivery the admin state is part of the Port
		// entry, and so of the generation (#146).
		desired, err = withManagedAdminState(desired, obj.(*api.SwitchInterface))
		if err == nil {
			manage := *common
			manage.ManagementPolicy = api.NetworkManagementPolicyManage
			common = &manage
		}
	}
	if err != nil {
		reason = "InvalidConfiguration"
		return result, err
	}
	sw := &api.Switch{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: common.SwitchRef.Name}, sw); err != nil {
		return result, err
	}
	port, err := strconv.Atoi(sw.Spec.Management.Port)
	if sw.UID == "" || !sw.DeletionTimestamp.IsZero() || sw.Spec.Management.Host == "" || err != nil || port < 1 || port > 65535 {
		return result, fmt.Errorf("a live Switch UID and explicit agent endpoint are required")
	}
	binding := networkBinding(obj, sw, r.Kind, target)
	if saved := obj.GetAnnotations()[networkTargetAnnotation]; saved != "" && saved != binding {
		reason = "TargetChanged"
		return result, fmt.Errorf("switch identity, endpoint or target binding changed; restore the original target")
	}
	if err := r.checkNetworkClaims(ctx, obj, sw, target); err != nil {
		reason = "ConflictingClaim"
		return result, err
	}
	dependenciesFresh, err := r.resolveEVPNRequest(ctx, obj, sw, desired)
	if errors.Is(err, errSelectorAwaitsCompiler) && stage == awaitSwitchConfig {
		// The SwitchConfig delivery checks and writes the object with the
		// mappings the compiler selected (#147).
		reason, message = networkReasonAwaitingSwitchConfig, "The mappings of the mappingSelector are resolved by the SwitchConfig compiler; the object is checked and written with the switch's SwitchConfig generation"
		return result, nil
	}
	if err != nil {
		reason = "DependencyNotReady"
		return result, err
	}
	factory := r.NewAgentClient
	if factory == nil {
		factory = switchutil.NewAgentClientFromSwitchRef
	}
	a, err := factory(ctx, networkBoundReader{Reader: r.APIReader, target: sw}, &corev1.LocalObjectReference{Name: sw.Name}, "")
	if err != nil {
		return result, err
	}
	if a == nil || (reflect.ValueOf(a).Kind() == reflect.Pointer && reflect.ValueOf(a).IsNil()) {
		return result, fmt.Errorf("agent client is nil")
	}
	defer func() { retErr = errors.Join(retErr, closeAgentClient(a)) }()
	nc, ok := a.(agentclient.NetworkClient)
	if !ok {
		return result, fmt.Errorf("agent client does not support network resources")
	}
	readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	current, err := nc.GetNetworkResource(readCtx, desired)
	cancel()
	if err != nil {
		// A failed runtime probe can still carry independent configuration/save
		// proof. Preserve it without allowing a failed observation to cause writes.
		if current != nil && observeNetwork(status, current) == nil {
			observed = true
		}
		return result, fmt.Errorf("observe network resource: %w", err)
	}
	if err := observeNetwork(status, current); err != nil {
		return result, err
	}
	observed = true
	bufferRepair, err := networkBufferRepairEligible(obj, current)
	if err != nil {
		return result, err
	}
	reason, message = "Observed", current.Message
	if message == "" {
		message = "Configuration, runtime and persistence are reported independently"
	}
	var peerFresh func() error
	if mlag, ok := obj.(*api.SwitchMLAG); ok {
		peerFresh, err = r.checkMLAGPeer(ctx, mlag, sw, current, !r.networkWritesDisabled(common))
		if err != nil {
			reason, message = "PeerNotReady", err.Error()
			// Observe keeps local evidence and reports missing/asymmetric peers.
			if r.networkWritesDisabled(common) {
				status.RuntimeVerified = false
				return result, nil
			}
			if out != nil && current.Exists && current.ConfigurationVerified && current.PersistenceVerified {
				// Nothing is left to write: the pair is not ready, but this
				// side's configuration is applied and saved.
				out.InSync = true
			}
			return result, err
		}
	}
	if r.networkWritesDisabled(common) {
		reason = "WritesDisabled"
		return result, nil
	}
	// A matching running config without durable save proof still needs Ensure.
	// Traditional BGP owns native regeneration; its agent journals dispatch and
	// never blindly repeats an uncertain restart. Only the explicit fresh buffer
	// repair contract can otherwise authorize a runtime-only repair; unknown
	// failures and other resource kinds retain the no-write rule.
	runtimeManaged := false
	if bgp, ok := obj.(*api.SwitchBGP); ok {
		runtimeManaged = bgp.Spec.Mode == "Traditional"
	}
	if !bufferRepair && current.Exists && current.ConfigurationVerified && current.PersistenceVerified && (!runtimeManaged || current.RuntimeVerified) {
		if out != nil {
			out.InSync = true
		}
		return result, nil
	}
	if why := networkUnderlayDown(current); why != "" {
		// The switch's preflight would refuse the write and roll back the
		// whole generation. The object waits; the rest of the generation is
		// delivered without it.
		reason = "UnderlayNotReady"
		return result, fmt.Errorf("the EVPN underlay is down on the switch (%s); the write waits until it is up", why)
	}
	if evpn, ok := obj.(*api.SwitchEVPNPeer); ok {
		peerFresh, err = r.checkEVPNStaged(ctx, evpn, sw, nc, stage != nil && current.Exists && current.ConfigurationVerified)
		if err != nil {
			reason = "SharedNeighborNotReady"
			return result, err
		}
	}
	if migration, ok := obj.(*api.SwitchFRRMigration); ok {
		if err := approveNetworkFRRMigration(migration, sw, current); err != nil {
			reason = "ApprovalRequired"
			return result, err
		}
	}
	if _, ok := a.(agentclient.NetworkRecoveryClient); !ok {
		reason = "RecoveryUnsupported"
		return result, fmt.Errorf("agent client must support network recovery before Ensure")
	}
	if err := r.checkNetworkClaims(ctx, obj, sw, target); err != nil {
		reason = "ConflictingClaim"
		return result, err
	}
	if err := r.checkNetworkCurrent(ctx, obj, sw, target); err != nil {
		reason = "TargetChanged"
		return result, err
	}
	unbound := obj.GetAnnotations()[networkTargetAnnotation] == "" || !controllerutil.ContainsFinalizer(obj, networkRecoveryFinalizer) || obj.GetAnnotations()[networkRequestAnnotation] != string(desired.Spec)
	if onSwitch {
		// The switch's transaction engine recovers the write: only the
		// target binding is persisted.
		unbound = obj.GetAnnotations()[networkTargetAnnotation] == ""
	}
	if unbound {
		if stage != nil && !stage.bind {
			reason, message = stage.run(obj, sw, target, desired, nil)
			return result, nil
		}
		patch := client.MergeFromWithOptions(obj.DeepCopyObject().(client.Object), client.MergeFromWithOptimisticLock{})
		annotations := obj.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[networkTargetAnnotation] = binding
		reason, message = "TargetBound", "Target, request and recovery finalizer persisted; retry before writing"
		if onSwitch {
			reason, message = "TargetBound", "Target persisted; retry before writing"
		} else {
			annotations[networkRequestAnnotation] = string(desired.Spec)
			controllerutil.AddFinalizer(obj, networkRecoveryFinalizer)
		}
		obj.SetAnnotations(annotations)
		if err := r.Patch(ctx, obj, patch); err != nil {
			return result, err
		}
		original.SetResourceVersion(obj.GetResourceVersion())
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	// Once Ensure starts, the pre-write snapshot no longer proves current state.
	if err := dependenciesFresh(); err != nil {
		reason = "DependencyChanged"
		return result, err
	}
	if peerFresh == nil {
		peerFresh = func() error { return nil }
	}
	if err := peerFresh(); err != nil {
		reason = "PeerChanged"
		return result, err
	}
	if stage != nil {
		// The write is delivered elsewhere; keep the fresh observation.
		reason, message = stage.run(obj, sw, target, desired, func() error { return errors.Join(dependenciesFresh(), peerFresh()) })
		return result, nil
	}
	if err := pausedNow(ctx, r.APIReader, sw.Name); err != nil {
		if held, paused := switchPaused(err); paused {
			// Nothing is written; the observation stands.
			reason, message = reasonSwitchPaused, held
			return ctrl.Result{RequeueAfter: switchPausedRetry}, nil
		}
		return result, err
	}
	observed = false
	status.Exists, status.ConfigurationVerified, status.RuntimeVerified, status.PersistenceVerified = false, false, false, false
	status.Observed.Raw = nil
	writeCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	response, err := nc.EnsureNetworkResource(writeCtx, desired)
	cancel()
	if err != nil {
		if agenterrors.IsSwitchletRefusal(err) {
			// Refused before any handler ran: the outcome is known and
			// nothing was written. Whatever came with the refusal is not
			// evidence, and the refused write confirmed nothing.
			refusedWrite = true
			reason, message = networkReasonSwitchletRefusesPush, switchletRefusalMessage(sw.Name, err)
			return ctrl.Result{RequeueAfter: switchletRefusalRetry}, nil
		}
		if held, paused := switchPaused(err); paused {
			// The pause gate of the connection refused the write before it
			// left the manager: nothing was written.
			refusedWrite = true
			reason, message = reasonSwitchPaused, held
			return ctrl.Result{RequeueAfter: switchPausedRetry}, nil
		}
		if response != nil && observeNetwork(status, response) == nil {
			observed = true
		}
		reason = "WriteOutcomeUnknown"
		return result, fmt.Errorf("ensure network resource (outcome may be pending): %w", err)
	}
	if err := observeNetwork(status, response); err != nil {
		return result, err
	}
	observed = true
	reason, message = "Reconciled", response.Message
	if message == "" {
		message = "Agent completed additive reconciliation; verification results are independent"
	}
	return result, nil
}

// networkUnderlayDown returns why the switch reports the EVPN underlay of an
// object down (observation field underlayReady false), or "". An agent that
// does not report the underlay reports it up.
func networkUnderlayDown(current *agent.NetworkResult) string {
	if current == nil {
		return ""
	}
	var observed struct {
		Ready  *bool  `json:"underlayReady"`
		Reason string `json:"underlayReason"`
	}
	if json.Unmarshal(current.Observed, &observed) != nil || observed.Ready == nil || *observed.Ready {
		return ""
	}
	if observed.Reason == "" {
		return "no reason given"
	}
	return observed.Reason
}

// recoveryOnSwitch reports whether this reconcile leaves recovery to the
// switch's transaction engine: RecoveryOnSwitch is set, the kind is delivered
// through SwitchConfig and the reconcile does not write (it has a stage).
func (r *NetworkReconciler) recoveryOnSwitch(stage *networkStage) bool {
	return r.RecoveryOnSwitch && stage != nil && switchConfigDelivers(r.Kind)
}

func observeNetwork(status *api.NetworkResourceStatus, result *agent.NetworkResult) error {
	if result == nil {
		return fmt.Errorf("agent returned a nil network result")
	}
	var object map[string]json.RawMessage
	if len(result.Observed) != 0 {
		if err := json.Unmarshal(result.Observed, &object); err != nil || object == nil {
			return fmt.Errorf("agent observation must be a JSON object")
		}
	}
	status.Exists = result.Exists
	status.ConfigurationVerified = result.ConfigurationVerified
	status.RuntimeVerified = result.RuntimeVerified
	status.PersistenceVerified = result.PersistenceVerified
	status.Observed.Raw = append([]byte(nil), result.Observed...)
	return nil
}

func (r *NetworkReconciler) SetupWithManager(mgr ctrl.Manager) error {
	obj, _, err := networkObjects(r.Kind)
	if err != nil {
		return err
	}
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	return ctrl.NewControllerManagedBy(mgr).For(obj).
		Watches(&api.Switch{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, sw client.Object) []reconcile.Request {
			_, list, _ := networkObjects(r.Kind)
			if err := r.List(ctx, list); err != nil {
				ctrl.LoggerFrom(ctx).Error(err, "list network claims for switch event")
				return nil
			}
			var requests []reconcile.Request
			_ = meta.EachListItem(list, func(item runtime.Object) error {
				obj := item.(client.Object)
				_, _, common := networkFields(obj)
				mlag, isMLAG := obj.(*api.SwitchMLAG)
				if common.SwitchRef.Name == sw.GetName() || (isMLAG && mlag.Spec.PeerSwitchRef.Name == sw.GetName()) {
					requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
				}
				return nil
			})
			return requests
		})).WithEventFilter(predicate.Or(predicate.GenerationChangedPredicate{}, predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		return !e.ObjectOld.GetDeletionTimestamp().Equal(e.ObjectNew.GetDeletionTimestamp()) || !reflect.DeepEqual(e.ObjectOld.GetFinalizers(), e.ObjectNew.GetFinalizers())
	}})).Named("switch" + strings.ToLower(r.Kind)).Complete(r)
}
