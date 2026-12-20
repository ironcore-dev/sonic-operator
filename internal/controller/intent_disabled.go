// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// intentReasonCompilerDisabled reports a deleted Subnet whose finalizer the
// manager cannot complete because the intent compiler is disabled.
const intentReasonCompilerDisabled = "IntentCompilerDisabled"

// IntentDisabledSubnetReconciler runs when the intent compiler is disabled.
// It finalizes a deleted Subnet that still carries the finalizer
// sonic.k8c.io/intent-subnet exactly as the intent compiler does
// (finalizeSubnet): it releases the Subnet's SwitchVLANs with members (by the
// Subnet's status) to Observe, holds the recorded members of a SwitchVLAN
// that is gone with a placeholder, deletes the Subnet's other products and
// then removes the finalizer. Releasing changes nothing on the switch: a
// released SwitchVLAN is in Observe policy, and the VLAN write path never
// removes a VLAN or a member. A member of the release group (see
// config/intent-products) deletes the released SwitchVLANs and placeholders
// once the VLANs are removed from the switches. When a step fails, it keeps
// the finalizer and reports why in the Subnet's Compiled condition (reason
// IntentCompilerDisabled), and tries again every minute. A deleted Subnet
// whose tenant removed the finalizer but that still has a product that is
// not released (a foreground deletion waits for them) is finalized the same
// way, once: afterwards its status records the condition Finalized.
//
// It looks only at Subnets that are being deleted and carry the finalizer,
// which only the intent compiler adds, so it writes nothing in a cluster that
// never used the intent layer. It needs no RBAC beyond the intent compiler's.
type IntentDisabledSubnetReconciler struct {
	client.Client
	// APIReader lists SwitchVLANs without the cache, so that a SwitchVLAN
	// with members is never missed because the cache lags.
	APIReader client.Reader
	// ReleaseGroup is the group named in messages (DefaultIntentReleaseGroup
	// when empty).
	ReleaseGroup string
}

func (r *IntentDisabledSubnetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	subnet := &api.Subnet{}
	if err := r.Get(ctx, req.NamespacedName, subnet); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !finalizing(subnet) {
		return ctrl.Result{}, nil
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	compiler := &SubnetReconciler{&IntentCompiler{Client: r.Client, APIReader: reader, ReleaseGroup: r.ReleaseGroup}}
	owner := intentOwner{kind: intentKindSubnet, obj: subnet, status: subnet.Status.IntentStatus.DeepCopy(),
		recordRelease: compiler.recordRelease(subnet), recorded: recordedVLANMembers(subnet)}
	err := compiler.finalizeSubnet(ctx, owner, subnet)
	if err == nil {
		return ctrl.Result{}, nil
	}
	current := &api.Subnet{}
	if getErr := r.Get(ctx, req.NamespacedName, current); getErr != nil {
		return ctrl.Result{}, errors.Join(err, client.IgnoreNotFound(getErr))
	}
	status := current.Status.DeepCopy()
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type: api.IntentConditionCompiled, Status: metav1.ConditionFalse, ObservedGeneration: current.Generation, Reason: intentReasonCompilerDisabled,
		Message: truncateMessage(fmt.Sprintf("The Subnet is being deleted and the intent compiler is disabled; the manager releases its SwitchVLANs itself, but this failed: %v. "+
			"It tries again every minute; enabling --enable-intent-compiler does the same. Released SwitchVLANs and placeholders are deleted by a member of the group %s once the VLAN is removed from the switch",
			err, compiler.releaseGroup())),
	})
	if !equality.Semantic.DeepEqual(status, &current.Status) {
		current.Status = *status
		if updateErr := r.Status().Update(ctx, current); updateErr != nil {
			return ctrl.Result{}, errors.Join(err, client.IgnoreNotFound(updateErr))
		}
	}
	return ctrl.Result{RequeueAfter: intentRetry}, nil
}

// SetupWithManager registers the controller. Only Subnets that are being
// deleted and carry the intent finalizer are reconciled.
func (r *IntentDisabledSubnetReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	return ctrl.NewControllerManagedBy(mgr).Named("intent-subnet-finalizer").
		WithOptions(crcontroller.Options{MaxConcurrentReconciles: 1}).
		For(&api.Subnet{}, builder.WithPredicates(predicate.NewPredicateFuncs(finalizing))).
		Complete(r)
}

// finalizing reports whether a Subnet is being deleted and may have something
// to finalize: the intent finalizer, or recorded device objects while its
// status does not record that it was finalized (the condition Finalized; see
// finalizeSubnet, which checks the device objects themselves).
func finalizing(o client.Object) bool {
	s, ok := o.(*api.Subnet)
	return ok && !s.DeletionTimestamp.IsZero() &&
		(controllerutil.ContainsFinalizer(s, intentSubnetFinalizer) || (len(s.Status.DeviceObjects) > 0 && !subnetFinalized(s)))
}

// SubnetCRDInstalled reports whether the API server serves the Subnet kind,
// so that a manager that runs without the intent CRDs does not register
// watches on it, which would keep it from starting.
func SubnetCRDInstalled(mapper meta.RESTMapper) (bool, error) {
	missing, err := missingKinds(mapper, intentKindSubnet)
	return err == nil && len(missing) == 0, err
}

// MissingIntentCRDs returns the intent kinds (VPC, Subnet, VPCPeering,
// External) that the API server does not serve. The intent compiler watches
// all four; a missing one would keep the manager from starting with an error
// that does not name the cause.
func MissingIntentCRDs(mapper meta.RESTMapper) ([]string, error) {
	return missingKinds(mapper, intentKindVPC, intentKindSubnet, intentKindVPCPeering, intentKindExternal)
}

func missingKinds(mapper meta.RESTMapper, kinds ...string) ([]string, error) {
	var missing []string
	for _, kind := range kinds {
		_, err := mapper.RESTMapping(schema.GroupKind{Group: api.GroupVersion.Group, Kind: kind}, api.GroupVersion.Version)
		switch {
		case meta.IsNoMatchError(err):
			missing = append(missing, kind)
		case err != nil:
			return nil, err
		}
	}
	return missing, nil
}
