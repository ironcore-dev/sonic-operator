// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// IntentOrphanReconciler takes care of device objects of one kind that carry
// the intent layer's marks (an owner reference to an intent object, an
// intent label, the finalizer sonic.k8c.io/intent-vlan; see hasIntentMarks)
// but whose intent object is gone, so that no status records them any more:
// for example after kubectl delete --cascade=orphan, which makes the garbage
// collector strip the owner references, or after somebody removed a Subnet's
// finalizer. With config/intent-products installed, only the manager and the
// garbage collector may delete or change an object with these marks, so
// without this sweeper such an object could only be removed by breaking the
// glass.
//
// An object is left to its intent object when a live intent object's status
// records it (intentIndex) or its controller reference names a live intent
// object (that object's reconcile freezes the switch for it, or holds it when
// it is deleted). Otherwise it is an orphan:
//
//   - a SwitchVLAN with members is released in place (releaseVLAN: no owner
//     reference, no intent labels, Observe, annotated), or, when it is being
//     deleted, held by a placeholder with its VLAN ID and members before its
//     finalizer is removed. Its VLAN may be on the switch with these
//     members; holding them only keeps them from other tenants. A SwitchVLAN
//     without members loses the finalizer and is deleted;
//   - any other orphan is deleted.
//
// What the marks prove depends on the policy (ProductPolicyState.InForce, the
// result of the manager's last check): with the policy in force, only the
// manager can have set them, so the sweeper acts on any marked orphan as
// above. Without it, anybody who may write device objects can have set them,
// and anybody who may delete device objects can delete such an object, so
// nothing is wedged: the sweeper then only releases or holds a SwitchVLAN
// that carries the finalizer sonic.k8c.io/intent-vlan (which would otherwise
// stay Terminating, or free its VLAN ID while its ports may still be in it),
// and never deletes an object it cannot know it created.
type IntentOrphanReconciler struct {
	client.Client
	// APIReader reads without the cache before anything is changed.
	APIReader client.Reader
	// Kind is the compile kind, for example VLAN.
	Kind string
	// Policy is the result of the last policy check.
	Policy *ProductPolicyState
	// ReleaseGroup is named in the annotations of a hold.
	ReleaseGroup string
	// Lock is the intent compiler's port lock, or nil while it is disabled.
	Lock sync.Locker
}

func (r *IntentOrphanReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// claimedOwner is the intent object that the marks of obj name: from its
// controller reference, or from its labels when it has none (the garbage
// collector strips owner references, not labels). uid is "" when only the
// labels name it.
func claimedOwner(obj client.Object) (kind, name string, uid types.UID) {
	if ref := metav1.GetControllerOf(obj); ref != nil {
		if k, u := intentControllerOf(obj); k != "" {
			return k, ref.Name, u
		}
	}
	l := obj.GetLabels()
	return l[api.IntentKindLabel], l[api.IntentNameLabel], ""
}

func (r *IntentOrphanReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// The common case first, without the lock and without reading from the
	// API server: a live product is left to its intent object (see
	// leftToOwner). The deletion of the intent object, or the garbage
	// collector's change of the object, brings it back here.
	if cached, _ := compileObjects(r.Kind); r.Get(ctx, req.NamespacedName, cached) == nil {
		switch r.leftToOwner(ctx, cached) {
		case ownerLive:
			return ctrl.Result{}, nil
		case ownerDeleting:
			// The owner is going; no event of the object may come when it
			// is gone (an orphaning deletion strips the owner references
			// while the owner still exists), and the cache may show it for
			// a while after. Looked at again shortly.
			return ctrl.Result{RequeueAfter: intentOrphanRecheck}, nil
		}
	}
	if r.Lock != nil {
		r.Lock.Lock()
		defer r.Lock.Unlock()
	}
	obj, _ := compileObjects(r.Kind)
	if err := r.reader().Get(ctx, req.NamespacedName, obj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !hasIntentMarks(obj) {
		return ctrl.Result{}, nil
	}
	compiler := &IntentCompiler{Client: r.Client, APIReader: r.reader(), ReleaseGroup: r.ReleaseGroup}
	index, err := compiler.intentIndex(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	if o, ok := index.owner(obj); ok {
		return recheckIf(o.deleting), nil
	}
	kind, name, uid := claimedOwner(obj)
	if uid != "" {
		live, deleting, err := liveOwner(ctx, r.reader(), kind, name, uid)
		if err != nil || live {
			return recheckIf(deleting), err
		}
	}
	inForce := r.Policy.InForce()
	log := logf.FromContext(ctx).WithValues("kind", productDeviceKind(r.Kind), "name", obj.GetName())
	v, isVLAN := obj.(*api.SwitchVLAN)
	if !isVLAN {
		if !inForce {
			log.Info("device object with the intent layer's marks has no intent object; it is left as it is, because without the admission policy the marks prove nothing (delete it if it is not needed)")
			return ctrl.Result{}, nil
		}
		log.Info("deleting the product of an intent object that is gone")
		return ctrl.Result{}, client.IgnoreNotFound(r.Delete(ctx, obj, client.Preconditions{UID: ptrTo(obj.GetUID())}))
	}
	if !inForce && !controllerutil.ContainsFinalizer(v, intentVLANFinalizer) {
		return ctrl.Result{}, nil
	}
	if kind == "" {
		kind = intentKindSubnet
	}
	dead := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: name, UID: uid}}
	owner := intentOwner{kind: kind, obj: dead}
	subnets := &SubnetReconciler{compiler}
	switch {
	case !v.DeletionTimestamp.IsZero():
		if len(v.Spec.Members) > 0 {
			vlans := &api.SwitchVLANList{}
			if err := r.reader().List(ctx, vlans); err != nil {
				return ctrl.Result{}, err
			}
			if _, err := subnets.holdVLAN(ctx, owner, v.Spec.SwitchRef.Name, v.Spec.VLANID, v.Spec.Members, &vlans.Items); err != nil {
				return ctrl.Result{}, err
			}
		}
		log.Info("orphaned SwitchVLAN is being deleted; its VLAN and members are held", "vlan", v.Spec.VLANID, "members", memberNames(v.Spec.Members))
		return ctrl.Result{}, compiler.dropVLANFinalizer(ctx, v)
	case len(v.Spec.Members) > 0:
		log.Info("releasing an orphaned SwitchVLAN", "vlan", v.Spec.VLANID, "members", memberNames(v.Spec.Members))
		return ctrl.Result{}, compiler.releaseVLAN(ctx, owner, v)
	default:
		if err := compiler.dropVLANFinalizer(ctx, v); err != nil {
			return ctrl.Result{}, err
		}
		if !inForce {
			return ctrl.Result{}, nil
		}
		log.Info("deleting an orphaned SwitchVLAN without members")
		return ctrl.Result{}, client.IgnoreNotFound(r.Delete(ctx, v, client.Preconditions{UID: ptrTo(v.UID)}))
	}
}

// intentOrphanRecheck is how long the sweeper waits before it looks again at
// an object whose intent object is being deleted.
const intentOrphanRecheck = 15 * time.Second

// recheckIf requeues the object after intentOrphanRecheck when its intent
// object is being deleted.
func recheckIf(deleting bool) ctrl.Result {
	if deleting {
		return ctrl.Result{RequeueAfter: intentOrphanRecheck}
	}
	return ctrl.Result{}
}

// ownerState is what the cache says about the intent object that obj's marks
// name.
type ownerState int

const (
	// ownerUnknown: no such intent object in the cache, or it does not
	// claim obj; the sweeper reads the API server.
	ownerUnknown ownerState = iota
	// ownerLive: obj is left to its intent object.
	ownerLive
	// ownerDeleting: as ownerLive, but the intent object is being deleted.
	ownerDeleting
)

// leftToOwner reports, from the cache, whether obj is left to an intent
// object as in Reconcile: its controller reference names an intent object
// that exists, or, without one, the intent object its labels name exists and
// its status records obj. It only ever makes the sweeper leave an object
// alone, which is what it would do for a live product anyway. When the
// intent object is being deleted, the sweeper looks again after
// intentOrphanRecheck rather than waiting for an event of the object that may
// not come (ownerDeleting), so that a cache that lags behind the deletion of
// the intent object delays the sweep only briefly.
func (r *IntentOrphanReconciler) leftToOwner(ctx context.Context, obj client.Object) ownerState {
	kind, name, uid := claimedOwner(obj)
	owner := newIntentObject(kind)
	if owner == nil || name == "" || r.Get(ctx, client.ObjectKey{Name: name}, owner) != nil {
		return ownerUnknown
	}
	if (uid != "" && owner.GetUID() != uid) || (uid == "" && !provenBy(intentStatusOf(owner), obj)) {
		return ownerUnknown
	}
	if !owner.GetDeletionTimestamp().IsZero() {
		return ownerDeleting
	}
	return ownerLive
}

// newIntentObject returns an empty intent object of the kind, or nil.
func newIntentObject(kind string) client.Object {
	switch kind {
	case intentKindVPC:
		return &api.VPC{}
	case intentKindSubnet:
		return &api.Subnet{}
	case intentKindExternal:
		return &api.External{}
	}
	return nil
}

// intentStatusOf returns the intent status of an intent object.
func intentStatusOf(obj client.Object) *api.IntentStatus {
	switch o := obj.(type) {
	case *api.VPC:
		return &o.Status.IntentStatus
	case *api.Subnet:
		return &o.Status.IntentStatus
	case *api.External:
		return &o.Status
	}
	return nil
}

// liveOwner reports whether the intent object kind/name exists with the UID,
// and whether it is being deleted.
func liveOwner(ctx context.Context, reader client.Reader, kind, name string, uid types.UID) (live, deleting bool, err error) {
	obj := newIntentObject(kind)
	if obj == nil {
		return false, false, nil
	}
	if err := reader.Get(ctx, client.ObjectKey{Name: name}, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return false, false, nil
		}
		return false, false, err
	}
	live = obj.GetUID() == uid
	return live, live && !obj.GetDeletionTimestamp().IsZero(), nil
}

// orphanCandidate passes the events of objects with the intent layer's marks
// that can make one an orphan or change what the sweeper does with it:
// creation, deletion, and updates of the metadata (owner references, labels,
// annotations, finalizers, deletion timestamp) or the spec (generation).
// Status-only updates, which the per-kind reconcilers and the delivery write
// often and which change nothing the sweeper looks at, are dropped; the
// periodic resync (an update without a new resourceVersion) passes.
var orphanCandidate = predicate.Funcs{
	CreateFunc:  func(e event.CreateEvent) bool { return hasIntentMarks(e.Object) },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(e event.GenericEvent) bool { return hasIntentMarks(e.Object) },
	UpdateFunc: func(e event.UpdateEvent) bool {
		o, n := e.ObjectOld, e.ObjectNew
		if !hasIntentMarks(o) && !hasIntentMarks(n) {
			return false
		}
		return o.GetResourceVersion() == n.GetResourceVersion() || o.GetGeneration() != n.GetGeneration() ||
			!equality.Semantic.DeepEqual(o.GetOwnerReferences(), n.GetOwnerReferences()) || !maps.Equal(o.GetLabels(), n.GetLabels()) ||
			!maps.Equal(o.GetAnnotations(), n.GetAnnotations()) || !slices.Equal(o.GetFinalizers(), n.GetFinalizers()) ||
			!o.GetDeletionTimestamp().Equal(n.GetDeletionTimestamp())
	},
}

// SetupIntentOrphanSweeper registers one IntentOrphanReconciler per product
// kind. It runs whether or not the intent compiler is enabled; lock is the
// compiler's port lock (IntentCompiler.PortLock), or nil. When the policy
// comes into force, every marked object is looked at again: with the policy
// the sweeper acts on orphans it left alone without it.
func SetupIntentOrphanSweeper(mgr ctrl.Manager, policy *ProductPolicyState, group string, lock sync.Locker) error {
	for _, kind := range []string{"VRF", compileKindVLAN, "VLANVNI", "L3Interface", "BGP", "BGPPeer"} {
		obj, _ := compileObjects(kind)
		r := &IntentOrphanReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Kind: kind, Policy: policy, ReleaseGroup: group, Lock: lock}
		b := ctrl.NewControllerManagedBy(mgr).Named("intent-orphans-"+strings.ToLower(productDeviceKind(kind))).
			WithOptions(crcontroller.Options{MaxConcurrentReconciles: 1}).
			For(obj, builder.WithPredicates(orphanCandidate))
		if policy != nil {
			b = b.WatchesRawSource(source.Channel(policy.WhenInForce(), r.allMarked()))
		}
		if err := b.Complete(r); err != nil {
			return fmt.Errorf("intent orphan sweeper for %s: %w", productDeviceKind(kind), err)
		}
	}
	return nil
}

// allMarked enqueues every object of the sweeper's kind with the intent
// layer's marks.
func (r *IntentOrphanReconciler) allMarked() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		_, list := compileObjects(r.Kind)
		if err := r.List(ctx, list); err != nil {
			return nil
		}
		var reqs []reconcile.Request
		_ = meta.EachListItem(list, func(item runtime.Object) error {
			if obj := item.(client.Object); hasIntentMarks(obj) {
				reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
			}
			return nil
		})
		return reqs
	})
}

// PortLock is the lock that serializes the port checks of the intent
// compiler; the orphan sweeper takes it before it releases a SwitchVLAN.
func (c *IntentCompiler) PortLock() sync.Locker { return &c.ports }
