// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"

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
// It lets a deleted Subnet that still carries the finalizer
// sonic.k8c.io/intent-subnet go, but only when the Subnet no longer controls a
// SwitchVLAN with members: that is the only thing the finalizer protects (see
// releaseVLAN), and garbage collection deletes the Subnet's other products.
// Otherwise it keeps the finalizer and reports the SwitchVLANs that are left.
// It never writes a device object and never releases a VLAN itself: with the
// intent compiler disabled, the intent layer changes nothing on the switches.
//
// It looks only at Subnets that are being deleted and carry the finalizer,
// which only the intent compiler adds, so it writes nothing in a cluster that
// never used the intent layer. It needs no RBAC beyond the intent compiler's.
type IntentDisabledSubnetReconciler struct {
	client.Client
	// APIReader lists SwitchVLANs without the cache, so that a SwitchVLAN
	// with members is never missed because the cache lags.
	APIReader client.Reader
}

func (r *IntentDisabledSubnetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	subnet := &api.Subnet{}
	if err := r.Get(ctx, req.NamespacedName, subnet); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if subnet.DeletionTimestamp.IsZero() || !controllerutil.ContainsFinalizer(subnet, intentSubnetFinalizer) {
		return ctrl.Result{}, nil
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	vlans := &api.SwitchVLANList{}
	if err := reader.List(ctx, vlans); err != nil {
		return ctrl.Result{}, err
	}
	var left []string
	for i := range vlans.Items {
		v := &vlans.Items[i]
		if _, uid := intentControllerOf(v); uid == subnet.UID && len(v.Spec.Members) > 0 {
			left = append(left, fmt.Sprintf("%s (VLAN %d on switch %s)", v.Name, v.Spec.VLANID, v.Spec.SwitchRef.Name))
		}
	}
	if len(left) == 0 {
		controllerutil.RemoveFinalizer(subnet, intentSubnetFinalizer)
		return ctrl.Result{}, client.IgnoreNotFound(r.Update(ctx, subnet))
	}
	sort.Strings(left)
	status := subnet.Status.DeepCopy()
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type: api.IntentConditionCompiled, Status: metav1.ConditionFalse, ObservedGeneration: subnet.Generation, Reason: intentReasonCompilerDisabled,
		Message: truncateMessage(fmt.Sprintf("The Subnet is being deleted, but the intent compiler is disabled, so its SwitchVLANs with members are not released: %s. "+
			"Enable --enable-intent-compiler to release them, or remove each VLAN from its switch and delete the SwitchVLAN; the finalizer %s is removed once none is left",
			strings.Join(left, ", "), intentSubnetFinalizer)),
	})
	if !equality.Semantic.DeepEqual(status, &subnet.Status) {
		subnet.Status = *status
		if err := r.Status().Update(ctx, subnet); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}
	// SwitchVLANs are not watched here: check again later.
	return ctrl.Result{RequeueAfter: intentRetry}, nil
}

// SetupWithManager registers the controller. Only Subnets that are being
// deleted and carry the intent finalizer are reconciled.
func (r *IntentDisabledSubnetReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	finalizing := predicate.NewPredicateFuncs(func(o client.Object) bool {
		return !o.GetDeletionTimestamp().IsZero() && controllerutil.ContainsFinalizer(o, intentSubnetFinalizer)
	})
	return ctrl.NewControllerManagedBy(mgr).Named("intent-subnet-finalizer").
		WithOptions(crcontroller.Options{MaxConcurrentReconciles: 1}).
		For(&api.Subnet{}, builder.WithPredicates(finalizing)).
		Complete(r)
}

// SubnetCRDInstalled reports whether the API server serves the Subnet kind,
// so that a manager that runs without the intent CRDs does not register
// watches on it, which would keep it from starting.
func SubnetCRDInstalled(mapper meta.RESTMapper) (bool, error) {
	_, err := mapper.RESTMapping(schema.GroupKind{Group: api.GroupVersion.Group, Kind: intentKindSubnet}, api.GroupVersion.Version)
	if meta.IsNoMatchError(err) {
		return false, nil
	}
	return err == nil, err
}
