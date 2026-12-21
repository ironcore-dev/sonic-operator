// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// recoverNetwork only completes an already journaled operation. The request
// persisted before Ensure avoids validating or applying subsequently edited intent.
//
//nolint:gocyclo // Existing safety-check sequence; split only with dedicated tests.
func (r *NetworkReconciler) recoverNetwork(ctx context.Context, obj client.Object) (retErr error) {
	_, _, common := networkFields(obj)
	recordedAdmin := r.Kind == "Port" && recordedManagedAdminState(obj.GetAnnotations()[networkRequestAnnotation])
	if recordedAdmin {
		// The recorded request manages the port's admin state, whatever
		// the object's managementPolicy (withManagedAdminState).
		manage := *common
		manage.ManagementPolicy = api.NetworkManagementPolicyManage
		common = &manage
	}
	if r.networkWritesDisabled(common) {
		return fmt.Errorf("network recovery requires all manager and resource write gates; retaining finalizer")
	}
	saved, _, err := networkObjects(r.Kind)
	if err != nil {
		return err
	}
	raw := obj.GetAnnotations()[networkRequestAnnotation]
	if raw == "" {
		return fmt.Errorf("missing recorded network request; retaining finalizer")
	}
	saved.SetUID(obj.GetUID())
	if recordedAdmin {
		// The recorded request may manage only the admin state.
		saved.SetAnnotations(map[string]string{interfaceManageAdminAnnotation: "true"})
	}
	spec, _, _ := networkFields(saved)
	if err := json.Unmarshal([]byte(raw), spec); err != nil {
		return fmt.Errorf("invalid recorded request: %w", err)
	}
	// SwitchInterface projects the common selectors from its existing spec.
	_, _, savedCommon := networkFields(saved)
	request, target, err := networkDesired(r.Kind, saved)
	if err != nil {
		return fmt.Errorf("invalid recorded request: %w", err)
	}
	if recordedAdmin {
		// The API type has no managedAdminState: recover the recorded
		// request as it was sent.
		request.Spec = json.RawMessage(raw)
	}
	if r.Kind == "EVPNPeer" || r.Kind == "EVPN" {
		// Preserve the originally resolved mapping snapshot. Recovery must not
		// silently replace it with today's dependency state or drop it by
		// unmarshalling the internal payload into the public API type.
		var recorded map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &recorded); err != nil {
			return err
		}
		if mappings, ok := recorded["mappings"]; ok {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(request.Spec, &fields); err != nil {
				return err
			}
			fields["mappings"] = mappings
			request.Spec, err = json.Marshal(fields)
			if err != nil {
				return err
			}
		}
	}
	// Only immutable selectors must agree. Mutable fields may be invalid or new.
	currentSpec, _, _ := networkFields(obj)
	currentRaw, err := json.Marshal(currentSpec)
	if err != nil {
		return err
	}
	var currentFields, savedFields map[string]any
	if err := json.Unmarshal(currentRaw, &currentFields); err != nil {
		return err
	}
	if err := json.Unmarshal(request.Spec, &savedFields); err != nil {
		return err
	}
	// FRR mode is mutable intent, not a target selector. Always recover the
	// saved mode and approval before considering a transition in either direction.
	for _, field := range []string{"switchRef", "name", "nativeName", "vrf", "prefix", "address", "vlanID", "policy", "type", "interfaceName", "range", "domainID", "peerSwitchRef", "tunnel"} {
		// Buffer pool direction is mutable intent; the durable name is its
		// identity. QoSMap type remains an immutable selector.
		if field == "type" && r.Kind == "BufferPool" {
			continue
		}
		current, previous := currentFields[field], savedFields[field]
		if field == "address" && r.Kind == "EVPNPeer" {
			canonical := func(value any) any {
				if s, ok := value.(string); ok {
					if ip, err := netip.ParseAddr(s); err == nil {
						return ip.String()
					}
				}
				return value
			}
			current, previous = canonical(current), canonical(previous)
		}
		if field == "vrf" {
			if current == nil || current == "" {
				current = "default"
			}
			if previous == nil || previous == "" {
				previous = "default"
			}
		}
		if !reflect.DeepEqual(current, previous) {
			return fmt.Errorf("recorded network target selector %s changed; retaining finalizer", field)
		}
	}
	if r.Kind == "EVPNPeer" {
		role := func(v any) any {
			if v == nil || v == "" {
				return "Leaf"
			}
			return v
		}
		if role(currentFields["role"]) != role(savedFields["role"]) {
			return fmt.Errorf("EVPN peer role changed during recovery")
		}
	}
	sw := &api.Switch{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: savedCommon.SwitchRef.Name}, sw); err != nil {
		return err
	}
	binding := obj.GetAnnotations()[networkTargetAnnotation]
	if binding == "" || sw.UID == "" || !sw.DeletionTimestamp.IsZero() || networkBinding(obj, sw, r.Kind, target) != binding {
		return fmt.Errorf("recorded Switch identity or endpoint changed; retaining finalizer")
	}
	checkCurrent := func() error {
		latest, _, _ := networkObjects(r.Kind)
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(obj), latest); err != nil {
			return err
		}
		if latest.GetUID() != obj.GetUID() || latest.GetResourceVersion() != obj.GetResourceVersion() {
			return fmt.Errorf("network claim changed during recovery; retaining finalizer")
		}
		current := &api.Switch{}
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(sw), current); err != nil {
			return err
		}
		if !current.DeletionTimestamp.IsZero() || networkBinding(obj, current, r.Kind, target) != binding {
			return fmt.Errorf("switch changed during recovery; retaining finalizer")
		}
		return nil
	}
	factory := r.NewAgentClient
	if factory == nil {
		factory = switchutil.NewAgentClientFromSwitchRef
	}
	a, err := factory(ctx, networkBoundReader{Reader: r.APIReader, target: sw}, &corev1.LocalObjectReference{Name: sw.Name}, "")
	if err != nil {
		return err
	}
	if a == nil || (reflect.ValueOf(a).Kind() == reflect.Pointer && reflect.ValueOf(a).IsNil()) {
		return fmt.Errorf("nil network recovery client")
	}
	defer func() { retErr = errors.Join(retErr, closeAgentClient(a)) }()
	nc, ok := a.(agentclient.NetworkRecoveryClient)
	if !ok {
		return fmt.Errorf("agent client does not support network recovery")
	}
	if err := checkCurrent(); err != nil {
		return err
	}
	recoveryCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	result, err := nc.RecoverNetworkResource(recoveryCtx, request)
	cancel()
	if err != nil {
		return fmt.Errorf("recover recorded network operation: %w", err)
	}
	// Recover's successful outcome guarantees pending persistence was completed
	// or no pending operation exists. A no-record/no-pending result deliberately
	// has empty verification flags: it is not an observation of desired state.
	if result == nil {
		return fmt.Errorf("network recovery returned no completion result; retaining finalizer")
	}
	if err := observeNetwork(&api.NetworkResourceStatus{}, result); err != nil {
		return err
	}
	return checkCurrent()
}

// switchletHoldsRecovery reports whether the recorded operation of obj, which
// carries the recovery finalizer, targets a Switch the manager delivers by
// switchlet (spec.configDelivery: Switchlet with --enable-switchlet-delivery).
// The manager never dials such a switch, so it cannot recover the operation,
// and only the switch knows whether the operation is still pending in its
// network journal: the finalizer then stays, and the returned message says
// why and how to release it. Without --enable-switchlet-delivery it reports
// false without reading anything, so recovery is unchanged.
//
// The finalizer and the recorded request come only from the per-kind push
// path: a switchlet switch is never bound, so the object was written while
// the switch was delivered by push (the switch was moved, or the manager ran
// without the flag).
func (r *NetworkReconciler) switchletHoldsRecovery(ctx context.Context, obj client.Object) (string, bool, error) {
	if !switchutil.SwitchletDeliveryEnabled() {
		return "", false, nil
	}
	name := r.recoverySwitch(obj)
	sw := &api.Switch{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: name}, sw); err != nil {
		// Recovery reports a missing Switch itself.
		return "", false, client.IgnoreNotFound(err)
	}
	if !switchutil.DeliveredBySwitchlet(sw) {
		return "", false, nil
	}
	return fmt.Sprintf("The recovery finalizer %s holds the operation the manager recorded (annotation %s) while it delivered Switch %s by push. "+
		"The switch is now delivered by its switchlet (spec.configDelivery: Switchlet), which the manager never dials, and only the switch knows whether that operation is still pending in its network journal, so the finalizer stays. "+
		"To release it, set spec.configDelivery of Switch %s back to Push: the manager then recovers the operation and removes the finalizer. "+
		"Or reprovision the switch, which clears its journals (the switchlet refuses a switch holding push-delivery state with reason PushDeliveryState), and then remove the finalizer by hand",
		networkRecoveryFinalizer, networkRequestAnnotation, sw.Name, sw.Name), true, nil
}

// recoverySwitch names the Switch that recovery of obj dials: the switch of
// the recorded request, else the object's own.
func (r *NetworkReconciler) recoverySwitch(obj client.Object) string {
	_, _, common := networkFields(obj)
	name := common.SwitchRef.Name
	if raw := obj.GetAnnotations()[networkRequestAnnotation]; raw != "" {
		if saved, _, err := networkObjects(r.Kind); err == nil {
			spec, _, _ := networkFields(saved)
			if json.Unmarshal([]byte(raw), spec) == nil {
				if _, _, savedCommon := networkFields(saved); savedCommon.SwitchRef.Name != "" {
					name = savedCommon.SwitchRef.Name
				}
			}
		}
	}
	return name
}

// recoveryHeld reports why the recorded operation of obj must not be
// recovered now, with the reason to report: the Switch it targets is paused
// (spec.paused; recovery writes to the switch, and waits until the switch
// is resumed), or delivered by switchlet (switchletHoldsRecovery). The
// recovery finalizer then stays.
func (r *NetworkReconciler) recoveryHeld(ctx context.Context, obj client.Object) (string, string, bool, error) {
	if err := pausedNow(ctx, r.APIReader, r.recoverySwitch(obj)); err != nil {
		if held, paused := switchPaused(err); paused {
			return reasonSwitchPaused, fmt.Sprintf("The recovery finalizer %s holds the operation the manager recorded (annotation %s); it is recovered, and a deletion completed, once the switch is resumed. %s", networkRecoveryFinalizer, networkRequestAnnotation, held), true, nil
		}
		return "", "", false, err
	}
	message, held, err := r.switchletHoldsRecovery(ctx, obj)
	return networkReasonSwitchletRecoveryPending, message, held, err
}

// networkRecoveryHeld reports on a deleted object that switchletHoldsRecovery
// holds its finalizer. It is not an error: nothing changes until the Switch
// does, and the Switch watch requeues the object then.
func (r *NetworkReconciler) networkRecoveryHeld(ctx context.Context, obj client.Object, reason, message string) error {
	before := obj.DeepCopyObject().(client.Object)
	_, status, _ := networkFields(obj)
	status.ObservedGeneration = obj.GetGeneration()
	status.Exists, status.ConfigurationVerified, status.RuntimeVerified, status.PersistenceVerified = false, false, false, false
	status.Observed.Raw = nil
	status.Observed.Object = nil
	for _, name := range []string{"Ready", "Synced", "ConfigurationReady", "RuntimeReady", "PersistenceReady"} {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: name, Status: metav1.ConditionUnknown, Reason: reason, Message: truncateMessage(message), ObservedGeneration: obj.GetGeneration()})
	}
	_, beforeStatus, _ := networkFields(before)
	if reflect.DeepEqual(beforeStatus, status) {
		return nil
	}
	return r.Status().Patch(ctx, obj, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

func (r *NetworkReconciler) networkRecoveryFailed(ctx context.Context, obj client.Object, cause error) error {
	before := obj.DeepCopyObject().(client.Object)
	_, status, _ := networkFields(obj)
	status.ObservedGeneration = obj.GetGeneration()
	status.Exists, status.ConfigurationVerified, status.RuntimeVerified, status.PersistenceVerified = false, false, false, false
	status.Observed.Raw = nil
	status.Observed.Object = nil
	for _, name := range []string{"Ready", "Synced", "ConfigurationReady", "RuntimeReady", "PersistenceReady"} {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: name, Status: metav1.ConditionUnknown, Reason: "RecoveryBlocked", Message: cause.Error(), ObservedGeneration: obj.GetGeneration()})
	}
	return errors.Join(cause, r.Status().Patch(ctx, obj, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})))
}

// recordedManagedAdminState reports whether a recorded Port request carries a
// managed admin state.
func recordedManagedAdminState(raw string) bool {
	var recorded map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &recorded) != nil {
		return false
	}
	_, ok := recorded["managedAdminState"]
	return ok
}
