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
// SwitchVLAN with members and its status records no members
// (SubnetStatus.VLANMembers): that is the only thing the finalizer protects
// (see finalizeSubnet), and garbage collection deletes the Subnet's other
// products. Otherwise it keeps the finalizer and reports what is left. It
// never changes the spec of a device object and never releases a VLAN
// itself: with the intent compiler disabled, the intent layer changes nothing
// on the switches. It only removes the finalizer sonic.k8c.io/intent-vlan
// from the Subnet's SwitchVLANs without members when it lets the Subnet go.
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
	var memberless []*api.SwitchVLAN
	for i := range vlans.Items {
		v := &vlans.Items[i]
		if _, uid := intentControllerOf(v); uid != subnet.UID {
			continue
		}
		if len(v.Spec.Members) > 0 {
			left = append(left, fmt.Sprintf("%s (VLAN %d on switch %s)", v.Name, v.Spec.VLANID, v.Spec.SwitchRef.Name))
		} else {
			memberless = append(memberless, v)
		}
	}
	for _, e := range subnet.Status.VLANMembers {
		if len(e.Members) > 0 {
			left = append(left, fmt.Sprintf("the recorded members of VLAN %d on switch %s", subnet.Status.VLANID, e.Switch))
		}
	}
	if len(left) == 0 {
		// Nothing to hold: the finalizer sonic.k8c.io/intent-vlan of the
		// Subnet's SwitchVLANs without members would only keep the garbage
		// collector from deleting them.
		for _, v := range memberless {
			if controllerutil.RemoveFinalizer(v, intentVLANFinalizer) {
				if err := r.Update(ctx, v); client.IgnoreNotFound(err) != nil {
					return ctrl.Result{}, err
				}
			}
		}
		controllerutil.RemoveFinalizer(subnet, intentSubnetFinalizer)
		return ctrl.Result{}, client.IgnoreNotFound(r.Update(ctx, subnet))
	}
	sort.Strings(left)
	status := subnet.Status.DeepCopy()
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type: api.IntentConditionCompiled, Status: metav1.ConditionFalse, ObservedGeneration: subnet.Generation, Reason: intentReasonCompilerDisabled,
		Message: truncateMessage(fmt.Sprintf("The Subnet is being deleted, but the intent compiler is disabled, so its SwitchVLANs with members are not released: %s. "+
			"Enable --enable-intent-compiler to release them, or remove each VLAN from its switch, then delete the SwitchVLAN (removing its finalizer %s) or the record in the Subnet's status; the finalizer %s is removed once none is left",
			strings.Join(left, ", "), intentVLANFinalizer, intentSubnetFinalizer)),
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
