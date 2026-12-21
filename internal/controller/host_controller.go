// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

type HostReconciler struct {
	client.Client
	APIReader       client.Reader
	Kind            string
	ObserveOnly     bool
	AllowHostConfig bool
	// DeliverThroughSwitchConfig: the SwitchConfig delivery writes managed
	// objects of this kind through the switch's transaction engine (the
	// manager runs with --deliver-switchconfig). The reconciler then only
	// reads the switch and reports status; it never writes or confirms.
	DeliverThroughSwitchConfig bool
	NewAgentClient             func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error)
}

// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchmanagements;switchsystems,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchmanagements/status;switchsystems/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get

//nolint:gocyclo // Existing safety-check sequence; split only with dedicated tests.
func (r *HostReconciler) Reconcile(ctx context.Context, key ctrl.Request) (result ctrl.Result, retErr error) {
	if r.APIReader == nil {
		return result, fmt.Errorf("host resources require uncached APIReader")
	}
	obj, _, err := hostObjects(r.Kind)
	if err != nil {
		return result, err
	}
	if err = r.APIReader.Get(ctx, key.NamespacedName, obj); err != nil {
		return result, client.IgnoreNotFound(err)
	}
	// Deletion is Orphan. Pending management transactions are independently
	// rolled back by the local watchdog even after the Kubernetes object is gone.
	if !obj.GetDeletionTimestamp().IsZero() {
		return result, nil
	}
	common, st := hostFields(obj)
	original := obj.DeepCopyObject().(client.Object)
	*st = api.HostResourceStatus{ObservedGeneration: obj.GetGeneration(), Conditions: append([]metav1.Condition{}, st.Conditions...)}
	observed := host.Result{}
	managed := false
	defer func() {
		refused, isRefusal := switchletRefused(common.SwitchRef.Name, retErr)
		if isRefusal {
			// A definite refusal, not an error: retried slowly.
			retErr, result = nil, ctrl.Result{RequeueAfter: switchletRefusalRetry}
		}
		held, paused := switchPaused(retErr)
		if paused {
			// Held by the switch's pause: nothing was written.
			retErr, result = nil, ctrl.Result{RequeueAfter: switchPausedRetry}
		}
		st.ConfigurationVerified = observed.ConfigurationVerified
		st.RuntimeVerified = observed.RuntimeVerified
		st.PersistenceVerified = observed.PersistenceVerified
		st.GatewayVerified = observed.GatewayVerified
		st.Recovery = observed.Recovery
		for _, v := range []struct {
			name string
			ok   bool
		}{{"Ready", managed && observed.Ready()}, {"ConfigurationReady", observed.ConfigurationVerified}, {"RuntimeReady", observed.RuntimeVerified}, {"PersistenceReady", observed.PersistenceVerified}, {"RecoveryReady", observed.Recovery != "Pending" && observed.Recovery != "RollbackRequired" && observed.Recovery != ""}} {
			state := metav1.ConditionFalse
			reason, message := "Unverified", "Host evidence is incomplete"
			if isRefusal {
				reason, message = networkReasonSwitchletRefusesPush, truncateMessage(refused)
			} else if paused && !v.ok {
				reason, message = reasonSwitchPaused, held
			} else if retErr != nil {
				reason = "HostOperationFailed"
				message = "Typed host configuration could not be verified"
			} else if v.ok {
				state = metav1.ConditionTrue
				reason = "Verified"
				message = "Independent host evidence verified"
			}
			meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: v.name, Status: state, Reason: reason, Message: message, ObservedGeneration: obj.GetGeneration()})
		}
		_, oldStatus := hostFields(original)
		if reflect.DeepEqual(*oldStatus, *st) {
			return
		}
		if e := r.Status().Patch(ctx, obj, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); e != nil && retErr == nil {
			retErr = e
		}
	}()
	result.RequeueAfter = 30 * time.Second
	sw := &api.Switch{}
	if r.APIReader.Get(ctx, client.ObjectKey{Name: common.SwitchRef.Name}, sw) != nil {
		return result, fmt.Errorf("host Switch reference unavailable")
	}
	port, e := strconv.Atoi(sw.Spec.Management.Port)
	if e != nil || port < 1 || port > 65535 || sw.UID == "" || sw.Spec.MacAddress == "" || sw.Spec.Management.Host == "" || !sw.DeletionTimestamp.IsZero() {
		return result, fmt.Errorf("host target identity and endpoint required")
	}
	q, inputs, err := r.hostDesired(ctx, obj, string(sw.UID))
	if err != nil {
		return result, err
	}
	write := r.AllowHostConfig && !r.ObserveOnly && common.ManagementPolicy == api.NetworkManagementPolicyManage && !r.DeliverThroughSwitchConfig
	if err = r.checkHostClaims(ctx, obj, common.SwitchRef.Name); err != nil {
		return result, err
	}
	bound := bindingForHost(sw)
	saved := obj.GetAnnotations()[hostBindingAnnotation]
	if saved != "" {
		var prior hostBinding
		if json.Unmarshal([]byte(saved), &prior) != nil || !sameHostIdentity(prior, bound) || (prior.Host != bound.Host && candidateHost(q, prior.Host) != bound.Host) {
			return result, fmt.Errorf("host target binding changed")
		}
	}
	if write && saved == "" {
		patch := client.MergeFromWithOptions(obj.DeepCopyObject().(client.Object), client.MergeFromWithOptimisticLock{})
		annotations := obj.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[hostBindingAnnotation] = encodeHostBinding(bound)
		obj.SetAnnotations(annotations)
		if err = r.Patch(ctx, obj, patch); err != nil {
			return result, err
		}
		original = obj.DeepCopyObject().(client.Object)
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	fresh := func() error {
		latest := obj.DeepCopyObject().(client.Object)
		if r.APIReader.Get(ctx, client.ObjectKeyFromObject(obj), latest) != nil || latest.GetUID() != obj.GetUID() || latest.GetGeneration() != obj.GetGeneration() || latest.GetResourceVersion() != obj.GetResourceVersion() || !latest.GetDeletionTimestamp().IsZero() {
			return fmt.Errorf("host declaration changed before write")
		}
		latestSW := &api.Switch{}
		if r.APIReader.Get(ctx, client.ObjectKeyFromObject(sw), latestSW) != nil || !sameSwitchSpecIgnoringPause(latestSW, sw) || latestSW.UID != sw.UID || !latestSW.DeletionTimestamp.IsZero() {
			return fmt.Errorf("host Switch changed before write")
		}
		if r.checkHostClaims(ctx, obj, common.SwitchRef.Name) != nil {
			return host.ErrConflict
		}
		if q.Management != nil {
			if err := validateHostRetainedSources(ctx, inputs, common.SwitchRef.Name, q); err != nil {
				return err
			}
		}
		return inputs.fresh(ctx)
	}
	a, nc, err := r.hostClient(ctx, inputs, sw, sw.Spec.Management.Host)
	if err != nil && q.Kind == hostKindManagement && candidateHost(q, sw.Spec.Management.Host) != sw.Spec.Management.Host {
		a, nc, err = r.hostClient(ctx, inputs, sw, candidateHost(q, sw.Spec.Management.Host))
	}
	if err != nil {
		return result, err
	}
	defer func() { _ = closeAgentClient(a) }()
	observed, err = nc.GetHost(ctx, q)
	if err != nil {
		return result, err
	}
	if r.DeliverThroughSwitchConfig && common.ManagementPolicy == api.NetworkManagementPolicyManage {
		// The delivery wrote it; Ready reports whether the switch holds it
		// for this object.
		managed = observed.Owner == q.Owner && observed.Ready()
		return result, nil
	}
	if !write {
		return result, nil
	}
	if err = fresh(); err != nil {
		return result, err
	}
	// Ensure starts a host transaction. Its confirmation below is not held:
	// the switch rolls back a transaction that is not confirmed.
	if err = pausedNow(ctx, r.APIReader, sw.Name); err != nil {
		return result, err
	}
	ensured, err := nc.EnsureHost(ctx, q)
	if err != nil {
		if _, refusal := switchletRefused(common.SwitchRef.Name, err); refusal {
			// Nothing was written: what GetHost read before the refused
			// write is still the switch's state and stays in the status.
			// Ready stays False (managed is not set).
			return result, err
		}
		if _, paused := switchPaused(err); paused {
			// The pause gate refused the call before it left the manager.
			return result, err
		}
		observed = ensured
		return result, err
	}
	observed = ensured
	if observed.Recovery == "Pending" {
		// The first transport must close before obtaining native readback and
		// confirmation on a newly authenticated connection at the desired address.
		if err = closeAgentClient(a); err != nil {
			return result, err
		}
		freshAgent, freshHost, e := r.hostClient(ctx, inputs, sw, candidateHost(q, sw.Spec.Management.Host))
		if e != nil {
			return result, e
		}
		defer func() { _ = closeAgentClient(freshAgent) }()
		observed, e = freshHost.GetHost(ctx, q)
		if e != nil {
			return result, e
		}
		if observed.Challenge == "" {
			return result, fmt.Errorf("fresh host runtime/gateway confirmation is incomplete")
		}
		if e = fresh(); e != nil {
			return result, e
		}
		confirmed, e := freshHost.ConfirmHost(ctx, host.Confirmation{Owner: q.Owner, Target: q.Target, Transaction: observed.Transaction, Challenge: observed.Challenge})
		if e != nil {
			if _, refusal := switchletRefused(common.SwitchRef.Name, e); !refusal {
				observed = confirmed
			}
			// A refused confirmation confirmed nothing: what GetHost read
			// over the fresh connection stays in the status.
			return result, e
		}
		observed = confirmed
	}
	managed = observed.Owner == q.Owner && observed.Ready()
	if managed && q.Kind == hostKindManagement && candidateHost(q, sw.Spec.Management.Host) != sw.Spec.Management.Host {
		if err = fresh(); err != nil {
			return result, err
		}
		patch := client.MergeFromWithOptions(sw.DeepCopy(), client.MergeFromWithOptimisticLock{})
		sw.Spec.Management.Host = candidateHost(q, sw.Spec.Management.Host)
		if err = r.Patch(ctx, sw, patch); err != nil {
			return result, err
		}
	}
	if managed && q.Kind == hostKindManagement && obj.GetAnnotations()[hostBindingAnnotation] != encodeHostBinding(bindingForHost(sw)) {
		patch := client.MergeFromWithOptions(obj.DeepCopyObject().(client.Object), client.MergeFromWithOptimisticLock{})
		annotations := obj.GetAnnotations()
		annotations[hostBindingAnnotation] = encodeHostBinding(bindingForHost(sw))
		obj.SetAnnotations(annotations)
		if err = r.Patch(ctx, obj, patch); err != nil {
			return result, err
		}
		original = obj.DeepCopyObject().(client.Object)
	}
	return result, nil
}
func (r *HostReconciler) hostClient(ctx context.Context, reader client.Reader, sw *api.Switch, address string) (agentclient.SwitchAgentClient, agentclient.HostClient, error) {
	factory := r.NewAgentClient
	if factory == nil {
		factory = switchutil.NewAgentClientFromSwitchRef
	}
	target := sw.DeepCopy()
	target.Spec.Management.Host = address
	a, e := factory(ctx, networkBoundReader{Reader: reader, target: target}, &corev1.LocalObjectReference{Name: sw.Name}, "")
	if e != nil || a == nil {
		return nil, nil, fmt.Errorf("host agent connection unavailable")
	}
	nc, ok := a.(agentclient.HostClient)
	if !ok {
		_ = closeAgentClient(a)
		return nil, nil, fmt.Errorf("host agent capability unavailable")
	}
	d, e := a.GetDeviceInfo(ctx)
	if e != nil || d == nil || !strings.EqualFold(d.LocalMacAddress, sw.Spec.MacAddress) {
		_ = closeAgentClient(a)
		return nil, nil, fmt.Errorf("host agent identity mismatch")
	}
	return a, nc, nil
}
func (r *HostReconciler) checkHostClaims(ctx context.Context, obj client.Object, sw string) error {
	_, list, e := hostObjects(r.Kind)
	if e != nil {
		return e
	}
	if r.APIReader.List(ctx, list) != nil {
		return host.ErrConflict
	}
	var items []client.Object
	switch l := list.(type) {
	case *api.SwitchManagementList:
		for i := range l.Items {
			items = append(items, &l.Items[i])
		}
	case *api.SwitchSystemList:
		for i := range l.Items {
			items = append(items, &l.Items[i])
		}
	}
	for _, other := range items {
		common, _ := hostFields(other)
		if other.GetUID() != obj.GetUID() && common.SwitchRef.Name == sw {
			return host.ErrConflict
		}
	}
	return nil
}
func (r *HostReconciler) SetupWithManager(mgr ctrl.Manager) error {
	obj, _, e := hostObjects(r.Kind)
	if e != nil {
		return e
	}
	return ctrl.NewControllerManagedBy(mgr).Named("host-" + strings.ToLower(r.Kind)).For(obj).WithEventFilter(predicate.GenerationChangedPredicate{}).Complete(r)
}
