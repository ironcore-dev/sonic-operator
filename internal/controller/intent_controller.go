// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// Kinds of the intent layer, as they appear in owner references and in the
// sonic.k8c.io/intent label.
const (
	intentKindVPC        = "VPC"
	intentKindSubnet     = "Subnet"
	intentKindVPCPeering = "VPCPeering"
	intentKindExternal   = "External"
)

// Reasons of the intent conditions.
const (
	intentReasonCompiled            = "Compiled"
	intentReasonApplied             = "Applied"
	intentReasonPending             = "Pending"
	intentReasonDeviceNotCompiled   = "DeviceObjectNotCompiled"
	intentReasonDeviceNotApplied    = "DeviceObjectNotApplied"
	intentReasonNotCompiled         = "NotCompiled"
	intentReasonNoSwitches          = "NoSwitches"
	intentReasonDependencyMissing   = compiledReasonDependencyMissing
	intentReasonConflict            = compiledReasonConflict
	intentReasonInvalid             = compiledReasonInvalid
	intentReasonNotRepresentable    = compiledReasonNotRepresentable
	intentReasonAllocationExhausted = "AllocationExhausted"
	intentReasonIRBNotSupported     = "IRBNotSupported"
)

// Defaults of the intent allocator.
const (
	defaultIntentVLANMin       = 1000
	defaultIntentVLANMax       = 2999
	defaultIntentVNIMin        = 100000
	defaultIntentVNIMax        = 199999
	defaultIntentRouteTargetAS = 65000
	intentVRFMax               = 999999
	// intentRetry re-checks intent objects that wait for something the
	// controllers do not watch, such as a foreign device object going away.
	intentRetry = time.Minute
)

// The intent compiler's trust rule. The only evidence it has of its own past
// is what the manager wrote into the status of the intent objects, which
// nobody else may write (subnets/status etc.; config/intent-products refuses
// it to everybody else): the allocation (status.vlanID, vni, routeTarget,
// vrf), the device objects it created, by UID (status.deviceObjects), the
// ports it decided to put into a Subnet's VLAN on each switch
// (status.vlanMembers, recorded before the SwitchVLAN of that switch is
// written) and the SwitchVLANs it released (status.releasedVLANs, by UID).
//
//   - It never treats anything else as evidence: not the intent object's
//     metadata (a tenant may set finalizers, labels and annotations on its own
//     Subnet), and nothing on a device object (name, labels, owner
//     references, finalizers, spec, members), which whoever may write device
//     objects can forge.
//   - It never learns membership or values from a device object. The members
//     of a Subnet's SwitchVLAN on a switch are the attachments its spec asks
//     for that pass the port checks, plus the members its status records
//     (which must stay held, see below). An object at a product name is made
//     equal to that or left alone; nothing in it is adopted.
//   - An object is its product only when its UID is listed in the intent
//     object's status.deviceObjects. One that is not listed is taken only
//     when its spec is a part of what the compiler writes anyway (harmless,
//     see takeable): this is how a crash between creating an object and
//     recording its UID is survived. An unlisted object that names the
//     intent object as its controller but is not harmless (a forged product,
//     or the product of an intent object whose status was lost) freezes that
//     switch for the intent object: nothing is written there, and the
//     condition says so. Any other unlisted object at the product name is
//     left as it is, and the product is created under a generated name.
//   - Every port check that skips an object because it is the claimant's own
//     product, or that attributes a SwitchVLAN to a Subnet and its VPC, does
//     so by the UIDs that the intent objects' statuses record (intentIndex),
//     never by an owner reference.
//   - Denying is allowed on weaker evidence than granting: a VLAN ID or port
//     that a device object uses is never allocated or attached, and a
//     SwitchVLAN that carries the intent layer's finalizer is held (its VLAN
//     ID and members kept from other tenants) rather than freed. Holding
//     never puts a port anywhere.
//
// A status written by an earlier manager is evidence as well (the upgrade
// path): a device object listed there without UID is taken by its name once,
// and its UID recorded. A status that was lost (restored without status,
// edited) is not reconstructed from device objects: see the documentation for
// what happens and what to do.
//
// SwitchVLAN members are written by the per-kind VLAN reconciler, which only
// adds members (reconcile policy Additive), or, with --deliver-switchconfig,
// by the SwitchConfig delivery, which also removes those it added (Owned).
// Neither deletes a VLAN (deletion policy Orphan). A member the intent layer
// wrote therefore may stay on the switch until someone removes it there. The
// intent layer keeps such a VLAN visible instead of losing track of it:
//
//   - a member the intent compiler put into a produced SwitchVLAN is never
//     taken out without delivery, and with it stays recorded until it is
//     proven to be off the switch (memberGone), so that the port cannot be attached to another tenant's
//     Subnet while it is still in this one on the switch (see
//     SubnetStatus.VLANMembers). A recorded port is held also while the
//     SwitchVLAN does not exist, and a produced SwitchVLAN carries the
//     finalizer intentVLANFinalizer, so that it cannot disappear before its
//     members are recorded or held by a released SwitchVLAN;
//   - a produced SwitchVLAN with members that is no longer needed (Subnet
//     deleted, switch left the VPC) is released instead of deleted: it loses
//     its owner reference and intent labels, is set to Observe and is
//     annotated. As a device object outside the intent layer it keeps its
//     VLAN ID from being allocated again and its ports from being attached to
//     another Subnet, until an administrator who may release holds (the
//     release group, see config/intent-products) has cleaned up the switch
//     and deletes it.
//   - a released SwitchVLAN is never adopted. The one exception is the
//     Subnet that released it, while it still exists: when the switch is in
//     its VPC again, it takes the SwitchVLAN back, but only when the Subnet's
//     own status records the release of exactly that object (UID), the
//     released-by annotation names the Subnet (name and UID), the VLAN ID,
//     switch, members and Observe policy are unchanged since the release, and
//     no other object has claimed one of its ports in the meantime (see
//     reclaimRefusal and checkMembers).
const (
	// intentSubnetFinalizer holds a Subnet's deletion until its SwitchVLANs
	// with members are released.
	intentSubnetFinalizer = "sonic.k8c.io/intent-subnet"
	// IntentReleasedAnnotation marks a SwitchVLAN that the intent layer
	// released. Its value names the former owner and what to do.
	IntentReleasedAnnotation = "sonic.k8c.io/intent-released"
	// IntentReleasedByAnnotation names the intent object that released a
	// SwitchVLAN, as <kind>/<name>/<uid>.
	IntentReleasedByAnnotation = "sonic.k8c.io/intent-released-by"
)

// IntentCompiler turns the intent kinds VPC, Subnet, VPCPeering and External
// into device objects (SwitchVRF, SwitchVLAN, SwitchVLANVNI,
// SwitchL3Interface, SwitchBGP, SwitchBGPPeer), which the SwitchConfig
// compiler then compiles per switch. Produced objects are always in Manage
// policy and carry a controller reference to the intent object, so the
// garbage collector removes them with it; the intent object's status records
// them by UID (see the trust rule above). The compiler never changes or
// deletes a device object that its status does not record, and does not
// create one whose switch target a device object it did not create already
// claims.
//
// VLAN IDs, VNIs, route targets and VRF names are allocated once, written to
// the intent object's status before any device object refers to them, and
// never changed afterwards: they are stable across manager restarts. Each is
// the lowest free value of its range that no other intent object records and
// no device object uses on any switch, except the intent object's own
// recorded products. A lost status is not re-learned from device objects.
type IntentCompiler struct {
	client.Client
	// APIReader reads intent objects for allocation without the cache, so
	// that a value recorded a moment ago is never handed out twice.
	APIReader client.Reader
	// VLANMin and VLANMax bound the VLAN IDs allocated to Subnets.
	VLANMin, VLANMax uint32
	// VNIMin and VNIMax bound the VNIs allocated to Subnets.
	VNIMin, VNIMax uint32
	// RouteTargetASN is the two-octet ASN of the route targets allocated to
	// Subnets (<asn>:<vni>).
	RouteTargetASN uint32

	// ports serializes the Subnet and External reconcilers and the orphan
	// sweeper. Each checks which ports other objects use (read from the API
	// server) and then writes its own products; without a common lock, a
	// Subnet attachment and an External on the same port, reconciled at the
	// same time by their own workers, could both pass the check and the port
	// would end up in two VPCs. The manager runs with leader election, so one
	// process writes at a time.
	ports sync.Mutex

	// ProductPolicy tells whether the admission policy that reserves the
	// intent layer's device objects for the manager (config/intent-products)
	// is in force (see CheckIntentProductPolicy and IntentPolicyMonitor).
	// Every intent object reports a problem in its condition
	// ProductPolicy=False. nil reports nothing.
	ProductPolicy *ProductPolicyState
	// policyNotify are the channels NotifyPolicyChanged sends on.
	policyNotify []chan event.GenericEvent
	// ReleaseGroup is the group whose members the policy lets delete a
	// released SwitchVLAN or a placeholder (see config/intent-products). It
	// is only named in messages.
	ReleaseGroup string
	// DeliverThroughSwitchConfig tells that SwitchVLANs are written by the
	// SwitchConfig delivery, which can take a member off a switch. Produced
	// SwitchVLANs then have the reconcile policy Owned, and a port that no
	// attachment asks for any more leaves its SwitchVLAN.
	DeliverThroughSwitchConfig bool
}

// vlanPolicy is the reconcile policy of produced SwitchVLANs.
func (c *IntentCompiler) vlanPolicy() api.VLANReconcilePolicy {
	if c.DeliverThroughSwitchConfig {
		return api.VLANReconcilePolicyOwned
	}
	return api.VLANReconcilePolicyAdditive
}

// sameVLANProductSpec compares two specs of a produced SwitchVLAN without
// their members. The policies Additive and Owned are equal here: which one a
// product has depends on a manager flag, and the product is rewritten when
// that changes.
func sameVLANProductSpec(a, b api.SwitchVLANSpec) bool {
	for _, s := range []*api.SwitchVLANSpec{&a, &b} {
		s.Members = nil
		if s.ReconcilePolicy == "" || s.ReconcilePolicy == api.VLANReconcilePolicyOwned {
			s.ReconcilePolicy = api.VLANReconcilePolicyAdditive
		}
	}
	return equality.Semantic.DeepEqual(a, b)
}

// memberGone reports whether the port is proven to be off the switch's VLAN:
// the SwitchVLAN does not list it, the SwitchConfig delivery confirmed that
// generation of it, and the VLAN was read from the switch after that without
// the port. Only Ready tells that the read came after the confirmation: an
// earlier one may have missed a port that a delivery in flight was adding. An
// unknown observation proves nothing.
func memberGone(v *api.SwitchVLAN, port string) bool {
	if v == nil || !v.DeletionTimestamp.IsZero() || v.Status.ObservedGeneration != v.Generation || v.Status.Exists == nil ||
		slices.ContainsFunc(v.Spec.Members, func(m api.SwitchVLANMember) bool { return m.InterfaceName == port }) ||
		slices.ContainsFunc(v.Status.Members, func(m api.SwitchVLANObservedMember) bool { return m.InterfaceName == port }) {
		return false
	}
	ready := meta.FindStatusCondition(v.Status.Conditions, "Ready")
	applied, _, _ := vlanDeliveryState(v)
	return applied && ready != nil && ready.Status == metav1.ConditionTrue && ready.ObservedGeneration == v.Generation
}

// releaseGroup is the release group named in messages.
func (c *IntentCompiler) releaseGroup() string {
	if c.ReleaseGroup != "" {
		return c.ReleaseGroup
	}
	return DefaultIntentReleaseGroup
}

// productPolicyCondition is the ProductPolicy condition intent objects
// report, or nil when the policy is in place.
func (c *IntentCompiler) productPolicyCondition(generation int64) *metav1.Condition {
	problem := c.ProductPolicy.Problem()
	if problem == "" {
		return nil
	}
	return &metav1.Condition{
		Type: api.IntentConditionProductPolicy, Status: metav1.ConditionFalse, ObservedGeneration: generation, Reason: "PolicyMissing",
		Message: truncateMessage(problem + ": whoever may write SwitchVLANs and the other device objects may change which ports are in a tenant's Subnet; install config/intent-products"),
	}
}

// withPolicyCondition sets or removes the ProductPolicy condition.
func (c *IntentCompiler) withPolicyCondition(conditions *[]metav1.Condition, generation int64) {
	meta.RemoveStatusCondition(conditions, api.IntentConditionProductPolicy)
	if cond := c.productPolicyCondition(generation); cond != nil {
		meta.SetStatusCondition(conditions, *cond)
	}
}

// +kubebuilder:rbac:groups=sonic.k8c.io,resources=vpcs;subnets;vpcpeerings;externals,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=subnets,verbs=update
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=vpcs/status;subnets/status;vpcpeerings/status;externals/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=vpcs/finalizers;subnets/finalizers;externals/finalizers,verbs=update
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchvrfs;switchvlans;switchvlanvnis;switchl3interfaces;switchbgps;switchbgppeers,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchvxlantunnels;switches;switchportchannels,verbs=get;list;watch

func (c *IntentCompiler) reader() client.Reader {
	if c.APIReader != nil {
		return c.APIReader
	}
	return c.Client
}

func (c *IntentCompiler) defaults() {
	if c.VLANMin == 0 && c.VLANMax == 0 {
		c.VLANMin, c.VLANMax = defaultIntentVLANMin, defaultIntentVLANMax
	}
	if c.VNIMin == 0 && c.VNIMax == 0 {
		c.VNIMin, c.VNIMax = defaultIntentVNIMin, defaultIntentVNIMax
	}
	if c.RouteTargetASN == 0 {
		c.RouteTargetASN = defaultIntentRouteTargetAS
	}
}

// Validate checks the allocator ranges.
func (c *IntentCompiler) Validate() error {
	c.defaults()
	if c.VLANMin < 2 || c.VLANMax > 4094 || c.VLANMin > c.VLANMax {
		return fmt.Errorf("intent VLAN range %d-%d must be within 2-4094", c.VLANMin, c.VLANMax)
	}
	if c.VNIMin < 1 || c.VNIMax > 16777215 || c.VNIMin > c.VNIMax {
		return fmt.Errorf("intent VNI range %d-%d must be within 1-16777215", c.VNIMin, c.VNIMax)
	}
	if c.RouteTargetASN < 1 || c.RouteTargetASN > 65535 {
		return fmt.Errorf("intent route target ASN %d must be a two-octet ASN (1-65535)", c.RouteTargetASN)
	}
	return nil
}

// intentProblem is a reason the intent object, or part of it, could not be
// turned into device objects.
type intentProblem struct {
	reason, message string
}

// intentProduct is one device object an intent object should have.
type intentProduct struct {
	kind   string // compile kind, for example VLAN or VRF
	sw     string
	object client.Object
}

// intentOwner is the intent object whose products are being written.
type intentOwner struct {
	kind string
	obj  client.Object
	// status is the owner's status as the manager last wrote it: its
	// deviceObjects are the only proof that an object is the owner's product
	// (see provenBy).
	status *api.IntentStatus
	// reclaim maps switches to the released SwitchVLAN the owner may take
	// back there (see reclaimRefusal and checkMembers) and the
	// resourceVersion that was verified; only a Subnet sets it. The object is
	// taken back only in that version, and the update is refused if it
	// changed since.
	reclaim map[string]reclaimRef
	// recordRelease, when set, records a release in the owner's status
	// before the SwitchVLAN is released (write-ahead), so that a release is
	// never done without its record; only a Subnet sets it.
	recordRelease func(context.Context, api.SubnetReleasedVLAN) error
	// recordCreation, when set, writes a write-ahead record of a device
	// object into the owner's status before the object is created (see
	// ownCreation).
	recordCreation func(context.Context, api.IntentCreation) error
	// recorded are the members the Subnet's status records per switch (see
	// SubnetStatus.VLANMembers); only a Subnet sets it. A released SwitchVLAN
	// keeps them, also those its spec lost.
	recorded map[string][]api.SwitchVLANMember
}

// reclaimRef names a released SwitchVLAN in the version that was verified.
type reclaimRef struct {
	name, resourceVersion string
}

// provenBy reports whether the status proves that obj is the intent object's
// product: status.deviceObjects lists its kind and name with its UID, or,
// written by an earlier version that did not record UIDs, without one. Only
// the manager writes the status; nothing on obj itself is evidence.
func provenBy(status *api.IntentStatus, obj client.Object) bool {
	if status == nil {
		return false
	}
	kind := deviceKindOf(obj)
	for _, d := range status.DeviceObjects {
		if d.Kind == kind && d.Name == obj.GetName() && (d.UID == obj.GetUID() || d.UID == "") {
			return true
		}
	}
	return false
}

// claimsOwner reports whether obj names the intent object as its controller.
// This is no evidence that the compiler wrote obj; it only makes the compiler
// more careful (it freezes the switch, or holds the object's VLAN).
func claimsOwner(obj client.Object, owner client.Object) bool {
	_, uid := intentControllerOf(obj)
	return uid != "" && uid == owner.GetUID()
}

// productOwner is the intent object whose status records a product.
type productOwner struct {
	kind string
	uid  types.UID
	name string
	// vpc is the VPC of a Subnet or External, or the VPC itself.
	vpc string
	// deleting is whether the intent object is being deleted.
	deleting bool
}

// intentIndex maps device objects to the intent objects whose statuses
// record them as their products (by UID; by kind and name for an entry an
// earlier version wrote without UID). It is the only way the port and target
// checks attribute a device object to an intent object.
type intentIndex struct {
	byUID  map[types.UID]productOwner
	byName map[string]productOwner
}

// owner returns the intent object that records obj as its product.
func (x *intentIndex) owner(obj client.Object) (productOwner, bool) {
	if x == nil {
		return productOwner{}, false
	}
	if o, ok := x.byUID[obj.GetUID()]; ok && obj.GetUID() != "" {
		return o, true
	}
	o, ok := x.byName[deviceKindOf(obj)+"/"+obj.GetName()]
	return o, ok
}

// owns reports whether the intent object with the UID records obj as its
// product.
func (x *intentIndex) owns(uid types.UID, obj client.Object) bool {
	o, ok := x.owner(obj)
	return ok && o.uid == uid
}

// reconcileReads holds, for one reconcile of a Subnet or an External (which
// run under the port lock), the cluster-wide reads from the API server that
// several of its checks share: all Subnets, all SwitchVLANs and the index of
// recorded products. Each is read once, at its first use, and is as fresh as
// a read at that point: nothing else writes intent statuses or SwitchVLANs
// while the lock is held, and this reconcile changes only its own object's
// member and write-ahead records before it uses them, which none of the
// shared checks reads (they skip the reconciled object by UID). Reads after
// the products are written (releasedRecords) are not shared.
type reconcileReads struct {
	subnets *api.SubnetList
	vlans   *api.SwitchVLANList
	index   *intentIndex
	// products are the device objects of a kind as frozenSwitches listed
	// them, for writeProducts (with the same reader: see productLister).
	// Whatever changes device objects between the two drops them
	// (forgetProducts).
	products map[string][]client.Object
}

// forgetProducts drops the device objects listProducts keeps for the
// reconcile.
func forgetProducts(ctx context.Context) {
	if m := reconcileReadsOf(ctx); m != nil {
		m.products = nil
	}
}

// listProducts lists the device objects of a kind with the owner's
// productLister, once per reconcile.
func (c *IntentCompiler) listProducts(ctx context.Context, owner intentOwner, kind string) ([]client.Object, error) {
	m := reconcileReadsOf(ctx)
	key := kind
	if owner.status != nil && len(owner.status.Creating) > 0 {
		key += "/fresh"
	}
	if m != nil && m.products[key] != nil {
		return m.products[key], nil
	}
	_, list := compileObjects(kind)
	if err := c.productLister(owner).List(ctx, list); err != nil {
		return nil, fmt.Errorf("list %s: %w", kind, err)
	}
	objs := []client.Object{}
	if err := meta.EachListItem(list, func(item runtime.Object) error {
		objs = append(objs, item.(client.Object))
		return nil
	}); err != nil {
		return nil, err
	}
	if m != nil {
		if m.products == nil {
			m.products = map[string][]client.Object{}
		}
		m.products[key] = objs
	}
	return objs, nil
}

type reconcileReadsKey struct{}

// withReconcileReads returns a context in which the shared reads are made
// once.
func withReconcileReads(ctx context.Context) context.Context {
	return context.WithValue(ctx, reconcileReadsKey{}, &reconcileReads{})
}

func reconcileReadsOf(ctx context.Context) *reconcileReads {
	r, _ := ctx.Value(reconcileReadsKey{}).(*reconcileReads)
	return r
}

// allSubnets lists every Subnet from the API server, once per reconcile.
func (c *IntentCompiler) allSubnets(ctx context.Context) ([]api.Subnet, error) {
	m := reconcileReadsOf(ctx)
	if m != nil && m.subnets != nil {
		return m.subnets.Items, nil
	}
	list := &api.SubnetList{}
	if err := c.reader().List(ctx, list); err != nil {
		return nil, err
	}
	if m != nil {
		m.subnets = list
	}
	return list.Items, nil
}

// allVLANs lists every SwitchVLAN from the API server, once per reconcile.
func (c *IntentCompiler) allVLANs(ctx context.Context) ([]api.SwitchVLAN, error) {
	m := reconcileReadsOf(ctx)
	if m != nil && m.vlans != nil {
		return m.vlans.Items, nil
	}
	list := &api.SwitchVLANList{}
	if err := c.reader().List(ctx, list); err != nil {
		return nil, err
	}
	if m != nil {
		m.vlans = list
	}
	return list.Items, nil
}

// intentIndex reads every VPC, Subnet and External from the API server and
// indexes the products their statuses record, once per reconcile.
func (c *IntentCompiler) intentIndex(ctx context.Context) (*intentIndex, error) {
	m := reconcileReadsOf(ctx)
	if m != nil && m.index != nil {
		return m.index, nil
	}
	x, err := c.buildIntentIndex(ctx)
	if err == nil && m != nil {
		m.index = x
	}
	return x, err
}

func (c *IntentCompiler) buildIntentIndex(ctx context.Context) (*intentIndex, error) {
	x := &intentIndex{byUID: map[types.UID]productOwner{}, byName: map[string]productOwner{}}
	add := func(o productOwner, status *api.IntentStatus) {
		for _, d := range status.DeviceObjects {
			if d.UID != "" {
				x.byUID[d.UID] = o
			} else {
				x.byName[d.Kind+"/"+d.Name] = o
			}
		}
	}
	vpcs := &api.VPCList{}
	if err := c.reader().List(ctx, vpcs); err != nil {
		return nil, err
	}
	for i := range vpcs.Items {
		v := &vpcs.Items[i]
		add(productOwner{kind: intentKindVPC, uid: v.UID, name: v.Name, vpc: v.Name, deleting: !v.DeletionTimestamp.IsZero()}, &v.Status.IntentStatus)
	}
	subnets, err := c.allSubnets(ctx)
	if err != nil {
		return nil, err
	}
	for i := range subnets {
		s := &subnets[i]
		add(productOwner{kind: intentKindSubnet, uid: s.UID, name: s.Name, vpc: s.Spec.VPC, deleting: !s.DeletionTimestamp.IsZero()}, &s.Status.IntentStatus)
	}
	externals := &api.ExternalList{}
	if err := c.reader().List(ctx, externals); err != nil {
		return nil, err
	}
	for i := range externals.Items {
		e := &externals.Items[i]
		add(productOwner{kind: intentKindExternal, uid: e.UID, name: e.Name, vpc: e.Spec.VPC, deleting: !e.DeletionTimestamp.IsZero()}, &e.Status)
	}
	return x, nil
}

// intentVLANFinalizer holds the deletion of a SwitchVLAN that the intent
// compiler produced until the compiler has recorded its members in the
// Subnet's status, or, when the Subnet itself goes, until another object
// holds them (see finalizeSubnet). The VLAN write path never removes a
// member or a VLAN from the switch, so a SwitchVLAN with members that simply
// disappeared would free its VLAN ID and ports while they are still in use on
// the switch.
const intentVLANFinalizer = "sonic.k8c.io/intent-vlan"

// recordedVLANMembers returns the members the Subnet's status records, by
// switch. A switch with an entry is in the map, also without members.
func recordedVLANMembers(subnet *api.Subnet) map[string][]api.SwitchVLANMember {
	out := map[string][]api.SwitchVLANMember{}
	for _, e := range subnet.Status.VLANMembers {
		out[e.Switch] = slices.Clone(e.Members)
	}
	return out
}

// vlanMembersList is the status form of a member record.
func vlanMembersList(record map[string][]api.SwitchVLANMember) []api.SubnetVLANMembers {
	out := make([]api.SubnetVLANMembers, 0, len(record))
	for _, sw := range sortedStrings(slices.Collect(maps.Keys(record))) {
		out = append(out, api.SubnetVLANMembers{Switch: sw, Members: record[sw]})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// unionMembers returns the members of all lists, sorted by port. A port
// keeps the tagging mode of the first list it is in: a member's tagging mode
// cannot be changed on the switch.
func unionMembers(lists ...[]api.SwitchVLANMember) []api.SwitchVLANMember {
	seen := map[string]bool{}
	var out []api.SwitchVLANMember
	for _, list := range lists {
		for _, m := range list {
			if !seen[m.InterfaceName] {
				seen[m.InterfaceName] = true
				out = append(out, m)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].InterfaceName < out[j].InterfaceName })
	return out
}

// containsMembers reports whether have holds every member of want, in the
// same tagging mode.
func containsMembers(have, want []api.SwitchVLANMember) bool {
	set := map[api.SwitchVLANMember]bool{}
	for _, m := range have {
		set[m] = true
	}
	for _, m := range want {
		if !set[m] {
			return false
		}
	}
	return true
}

// releasedBy is the value of IntentReleasedByAnnotation for an owner.
func releasedBy(kind string, obj client.Object) string {
	return kind + "/" + obj.GetName() + "/" + string(obj.GetUID())
}

func (o intentOwner) ref() metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: api.GroupVersion.String(), Kind: o.kind, Name: o.obj.GetName(), UID: o.obj.GetUID(),
		Controller: ptrTo(true), BlockOwnerDeletion: ptrTo(true),
	}
}

// intentControllerOf returns the intent kind and UID of the object's
// controller, or "" when its controller is not an intent object.
func intentControllerOf(obj client.Object) (string, types.UID) {
	ref := metav1.GetControllerOf(obj)
	if ref == nil {
		return "", ""
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	if err != nil || gv.Group != api.GroupVersion.Group {
		return "", ""
	}
	switch ref.Kind {
	case intentKindVPC, intentKindSubnet, intentKindExternal:
		return ref.Kind, ref.UID
	}
	return "", ""
}

// intentObjectName builds a deterministic device object name: the parts
// joined with "-", for readability, and a hash of the parts, so that
// different parts never yield the same name ("a-b"+"c" and "a"+"b-c").
// Long names are shortened before the hash.
func intentObjectName(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "/")))
	suffix := "-" + hex.EncodeToString(sum[:])[:10]
	name := strings.Join(parts, "-")
	if limit := validation.DNS1123SubdomainMaxLength - len(suffix); len(name) > limit {
		name = strings.TrimRight(name[:limit], "-.")
	}
	return name + suffix
}

// Every device object the intent compiler creates is named
// intentObjectName(<base>, ...) with one of these bases, so that its name
// starts with "<base>-". These names are the intent layer's reserved name
// space: the admission policy config/intent-products/policy.yaml lets only
// the manager create or change a device object whose name starts with one of
// intentProductNamePrefixes, and TestIntentProductNamesAreReserved checks
// that the policy reserves exactly these prefixes and that every name the
// compiler can generate starts with one of them. Change both together.
const (
	productBaseVPC        = "vpc"
	productBaseSubnet     = "subnet"
	productBaseSubnetHeld = "subnet-held"
	productBaseExternal   = "external"
)

// intentProductNamePrefixes are the name prefixes reserved for the intent
// compiler's products (see productBaseVPC). productBaseSubnetHeld starts with
// productBaseSubnet's prefix.
var intentProductNamePrefixes = []string{productBaseVPC + "-", productBaseSubnet + "-", productBaseExternal + "-"}

// vpcProductName is the name of a VPC's SwitchVRF on a switch.
func vpcProductName(vpc, sw string) string { return intentObjectName(productBaseVPC, vpc, sw) }

// subnetProductName is the name of a Subnet's SwitchVLAN and SwitchVLANVNI on
// a switch.
func subnetProductName(subnet, sw string) string {
	return intentObjectName(productBaseSubnet, subnet, sw)
}

// externalProductName is the name of an External's SwitchL3Interface,
// SwitchBGP and SwitchBGPPeer.
func externalProductName(ext string) string { return intentObjectName(productBaseExternal, ext) }

// intentLabelValue returns a valid label value for an intent object name.
func intentLabelValue(name string) string {
	if len(validation.IsValidLabelValue(name)) == 0 {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return "h-" + hex.EncodeToString(sum[:])[:32]
}

func (c *IntentCompiler) newProduct(owner intentOwner, kind, sw, name string) intentProduct {
	obj, _ := compileObjects(kind)
	obj.SetName(name)
	obj.SetLabels(map[string]string{api.IntentKindLabel: owner.kind, api.IntentNameLabel: intentLabelValue(owner.obj.GetName())})
	obj.SetOwnerReferences([]metav1.OwnerReference{owner.ref()})
	if kind == compileKindVLAN {
		obj.SetFinalizers([]string{intentVLANFinalizer})
	}
	return intentProduct{kind: kind, sw: sw, object: obj}
}

func manageOn(sw string) api.NetworkResourceSpec {
	return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
}

// productTarget is the switch target a device object claims, in the form
// the SwitchConfig compiler uses for conflicting claims.
func productTarget(kind string, obj client.Object) (string, bool) {
	if v, ok := obj.(*api.SwitchVLAN); ok {
		return strconv.FormatUint(uint64(v.Spec.VLANID), 10), true
	}
	probe := obj.DeepCopyObject().(client.Object)
	if probe.GetUID() == "" {
		probe.SetUID("intent-probe")
	}
	_, target, err := networkDesired(kind, probe)
	if err != nil {
		return "", false
	}
	return target, true
}

// productDeviceKinds maps the compile kinds the intent layer produces to
// their API kinds.
var productDeviceKinds = map[string]string{
	"VRF": "SwitchVRF", compileKindVLAN: "SwitchVLAN", "VLANVNI": "SwitchVLANVNI",
	"L3Interface": "SwitchL3Interface", "BGP": "SwitchBGP", "BGPPeer": "SwitchBGPPeer",
}

// productDeviceKind is the API kind of a produced device object.
func productDeviceKind(kind string) string {
	if k, ok := productDeviceKinds[kind]; ok {
		return k
	}
	return kind
}

// deviceKindOf is the API kind of a produced device object.
func deviceKindOf(obj client.Object) string {
	switch obj.(type) {
	case *api.SwitchVLAN:
		return "SwitchVLAN"
	case *api.SwitchVRF:
		return "SwitchVRF"
	case *api.SwitchVLANVNI:
		return "SwitchVLANVNI"
	case *api.SwitchL3Interface:
		return "SwitchL3Interface"
	case *api.SwitchBGP:
		return "SwitchBGP"
	case *api.SwitchBGPPeer:
		return "SwitchBGPPeer"
	}
	return ""
}

// setProductSpec copies the spec of src into dst, which are of the same
// device kind.
func setProductSpec(dst, src client.Object) {
	switch d := dst.(type) {
	case *api.SwitchVLAN:
		d.Spec = *src.(*api.SwitchVLAN).Spec.DeepCopy()
	case *api.SwitchVRF:
		d.Spec = *src.(*api.SwitchVRF).Spec.DeepCopy()
	case *api.SwitchVLANVNI:
		d.Spec = *src.(*api.SwitchVLANVNI).Spec.DeepCopy()
	case *api.SwitchL3Interface:
		d.Spec = *src.(*api.SwitchL3Interface).Spec.DeepCopy()
	case *api.SwitchBGP:
		d.Spec = *src.(*api.SwitchBGP).Spec.DeepCopy()
	case *api.SwitchBGPPeer:
		d.Spec = *src.(*api.SwitchBGPPeer).Spec.DeepCopy()
	default:
		panic(fmt.Sprintf("unsupported intent product %T", dst))
	}
}

// writeResult is the state of one written product.
type writeResult struct {
	product intentProduct
	current client.Object // nil when the product was not written
	// held is an existing product that is not written now (it is being
	// deleted), but stays recorded in the owner's status while it exists.
	held client.Object
}

// ownFinalizersOnly reports whether obj carries no finalizer but those the
// manager's own controllers set on a product: intentVLANFinalizer, and
// networkRecoveryFinalizer, which the per-kind NetworkReconciler adds (with
// its annotations, which takeable does not look at) before it first writes
// the object's target to the switch. Neither says anything about what the
// object configures, and taking the object keeps both: writeProducts changes
// only the spec, the intent labels and the controller reference.
func ownFinalizersOnly(obj client.Object) bool {
	for _, f := range obj.GetFinalizers() {
		if f != intentVLANFinalizer && f != networkRecoveryFinalizer {
			return false
		}
	}
	return true
}

// releaseMarked reports whether obj carries a release annotation.
func releaseMarked(obj client.Object) bool {
	a := obj.GetAnnotations()
	return a[IntentReleasedAnnotation] != "" || a[IntentReleasedByAnnotation] != ""
}

// onlyOwnedBy reports whether every owner reference of obj names the owner.
func onlyOwnedBy(owner intentOwner, obj client.Object) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.UID != owner.obj.GetUID() {
			return false
		}
	}
	return true
}

// creationMatches reports whether obj is an object the write-ahead record
// rec announced: of its kind, on its switch, and under its name, or under its
// generateName with the five characters the API server appends.
func creationMatches(rec api.IntentCreation, obj client.Object) bool {
	if rec.Kind != deviceKindOf(obj) || rec.Switch != compileSourceSwitch(obj) {
		return false
	}
	if rec.Name != "" {
		return obj.GetName() == rec.Name
	}
	return rec.GenerateName != "" && strings.HasPrefix(obj.GetName(), rec.GenerateName) && len(obj.GetName()) == len(rec.GenerateName)+5
}

// announced reports whether a write-ahead record of the status matches obj.
func announced(status *api.IntentStatus, obj client.Object) bool {
	if status == nil {
		return false
	}
	return slices.ContainsFunc(status.Creating, func(rec api.IntentCreation) bool { return creationMatches(rec, obj) })
}

// ownCreation reports whether obj, which the owner's status does not record
// by UID, is an object the compiler created for the owner and could not
// record (the status write after the create failed): a write-ahead record of
// the owner's status (status.creating, written before the create) announces
// it, it names the owner as its controller and nothing else as an owner, is
// not being deleted, carries no finalizer but the manager's own and no
// release annotation, and, for a SwitchVLAN, carries no member that the
// owner's status does not record or that want (the product the compiler
// writes now, nil when there is none) does not ask for, and its spec is
// otherwise want's (or, without want, its VLAN ID is the Subnet's). Any other
// spec of another kind is the compiler's own earlier spec, which inputs that
// are not the object's changed since (a tunnel's source address, a VPC's
// prefixes); it is overwritten with the desired one.
//
// With the admission policy in force only the manager can create an object
// that names an intent object as its controller, so such an object is the
// compiler's own. Without it, anybody who may write device objects can create
// one at an announced name; taking it then gives that person nothing they
// could not do by editing a recorded product, which is also allowed without
// the policy and is undone the same way: every spec field is overwritten, and
// a SwitchVLAN is taken only when every member it carries is one the owner
// records or asks for, so no port that may be on the switch is lost from
// sight (the per-kind VLAN reconciler never removes a member).
func ownCreation(owner intentOwner, obj client.Object, want client.Object) bool {
	if !announced(owner.status, obj) || !claimsOwner(obj, owner.obj) || !obj.GetDeletionTimestamp().IsZero() ||
		!onlyOwnedBy(owner, obj) || !ownFinalizersOnly(obj) || releaseMarked(obj) {
		return false
	}
	v, ok := obj.(*api.SwitchVLAN)
	if !ok {
		return true
	}
	allowed := owner.recorded[v.Spec.SwitchRef.Name]
	if w, ok := want.(*api.SwitchVLAN); ok && w != nil {
		allowed = unionMembers(w.Spec.Members, allowed)
		if !sameVLANProductSpec(v.Spec, w.Spec) {
			return false
		}
	} else {
		subnet, isSubnet := owner.obj.(*api.Subnet)
		if !isSubnet || subnet.Status.VLANID == 0 || v.Spec.VLANID != subnet.Status.VLANID {
			return false
		}
	}
	return containsMembers(allowed, v.Spec.Members)
}

// policyCreated reports whether obj, which no status records and no
// write-ahead record announces, is nevertheless the product p that the
// compiler created for the owner, on the evidence of the admission policy
// alone: the policy is in force (config/intent-products, as the manager last
// checked it), under which only the manager can create or change an object
// that names an intent object in an owner reference or whose name is in the
// reserved name space; obj names the owner (by UID, which is never reused) as
// its only owner and controller, under p's deterministic name or its
// generated form (productGenerateName); it is on p's switch, not being
// deleted, carries no finalizer but the manager's own and no release
// annotation, and claims the same target on the switch as p (so taking it
// moves nothing on the switch); a SwitchVLAN in addition has p's spec apart
// from its members, which are all ones the owner records or asks for (as in
// ownCreation).
//
// It recovers an owner whose status dropped the record of its own products
// (an earlier version rebuilt the status of an owner kept Pending from a
// lagging cache, see currentProducts); such products would otherwise freeze
// their switch, or refuse an External its own port, for good, and with the
// policy in force nobody but the manager may delete them. Without the policy
// nothing is taken on this evidence: anybody who may write device objects can
// write such an object, and anybody who may delete device objects can delete
// it, which is the way out documented in docs/usage/intent.md.
func (c *IntentCompiler) policyCreated(owner intentOwner, obj client.Object, p intentProduct) bool {
	if !c.ProductPolicy.InForce() || !claimsOwner(obj, owner.obj) || !onlyOwnedBy(owner, obj) || !obj.GetDeletionTimestamp().IsZero() ||
		!ownFinalizersOnly(obj) || releaseMarked(obj) || compileSourceSwitch(obj) != p.sw || deviceKindOf(obj) != deviceKindOf(p.object) {
		return false
	}
	name := p.object.GetName()
	if name == "" {
		return false
	}
	generated := productGenerateName(name)
	if obj.GetName() != name && (!strings.HasPrefix(obj.GetName(), generated) || len(obj.GetName()) != len(generated)+5) {
		return false
	}
	have, ok := productTarget(p.kind, obj)
	want, wantOK := productTarget(p.kind, p.object)
	if !ok || !wantOK || have != want {
		return false
	}
	if v, ok := obj.(*api.SwitchVLAN); ok {
		w := p.object.(*api.SwitchVLAN)
		return sameVLANProductSpec(v.Spec, w.Spec) && containsMembers(unionMembers(w.Spec.Members, owner.recorded[p.sw]), v.Spec.Members)
	}
	return true
}

// productLister is the reader writeProducts and frozenSwitches list device
// objects with: the cache, unless the owner's status has write-ahead records.
// Then an object the compiler created in an earlier reconcile may not be in
// the cache yet, and a second one would be created (under a generated name
// nothing refuses it).
func (c *IntentCompiler) productLister(owner intentOwner) client.Reader {
	if owner.status != nil && len(owner.status.Creating) > 0 {
		return c.reader()
	}
	return c.Client
}

// creationRecorder returns the write-ahead recorder of an intent object:
// it adds the record to status, which is the status of obj, and writes it.
func (c *IntentCompiler) creationRecorder(obj client.Object, status *api.IntentStatus) func(context.Context, api.IntentCreation) error {
	return func(ctx context.Context, rec api.IntentCreation) error {
		if slices.Contains(status.Creating, rec) {
			return nil
		}
		status.Creating = append(slices.Clone(status.Creating), rec)
		sortCreations(status.Creating)
		if err := c.Status().Update(ctx, obj); err != nil {
			return fmt.Errorf("record the creation of a %s on switch %s: %w", rec.Kind, rec.Switch, err)
		}
		return nil
	}
}

func sortCreations(list []api.IntentCreation) {
	sort.Slice(list, func(i, j int) bool {
		a, b := list[i], list[j]
		return a.Kind+"/"+a.Switch+"/"+a.Name+"/"+a.GenerateName < b.Kind+"/"+b.Switch+"/"+b.Name+"/"+b.GenerateName
	})
}

// takeable reports whether obj, which the owner's status does not record,
// may be taken as the product p: it is on p's switch, not being deleted, has
// no owner reference of anybody else, no finalizer but the manager's own
// (ownFinalizersOnly) and no release annotation, and its spec is a part of
// what the compiler writes for p
// anyway (for a SwitchVLAN: the same spec with a subset of the members, in
// the same tagging modes; for the others: the same spec). Taking it then
// changes nothing that the compiler would not write itself, so nothing is
// adopted from it. This is how the compiler finds an object it created
// before a crash kept it from recording the UID.
func takeable(owner intentOwner, p intentProduct, obj client.Object) bool {
	if !obj.GetDeletionTimestamp().IsZero() || compileSourceSwitch(obj) != p.sw || deviceKindOf(obj) != deviceKindOf(p.object) || !onlyOwnedBy(owner, obj) {
		return false
	}
	if !ownFinalizersOnly(obj) || releaseMarked(obj) {
		return false
	}
	if want, ok := p.object.(*api.SwitchVLAN); ok {
		have := obj.(*api.SwitchVLAN)
		return containsMembers(want.Spec.Members, have.Spec.Members) && sameVLANProductSpec(have.Spec, want.Spec)
	}
	probe := obj.DeepCopyObject().(client.Object)
	setProductSpec(probe, p.object)
	return equality.Semantic.DeepEqual(probe, obj)
}

// productGenerateName is the generateName under which a product is created
// when an object that is not the owner's has its deterministic name: the API
// server appends five random characters, so the name cannot be taken before.
// It keeps the readable part and the hash of the deterministic name, within
// the 58 characters the API server keeps of a generateName, so that it stays
// in the reserved name space (see intentProductNamePrefixes).
func productGenerateName(full string) string {
	const maxGenerateName = 58
	hash := full[len(full)-10:]
	head := strings.TrimRight(full[:len(full)-11], "-.")
	if limit := maxGenerateName - len(hash) - 2; len(head) > limit {
		head = strings.TrimRight(head[:limit], "-.")
	}
	return head + "-" + hash + "-"
}

// frozenSwitches returns the switches of desired on which an object of one
// of the kinds names the owner as its controller but is not the owner's
// product by its status and cannot be taken (takeable), with the reason. It
// is a forged product, or the product of an owner whose status was lost: the
// compiler cannot tell which, and does not guess. Nothing is written on such
// a switch for the owner (its recorded products there stay as they are)
// until the object is gone. An object the compiler created for the owner but
// could not record (ownCreation) never freezes a switch: writeProducts takes
// it, or deletes it when it is a second one.
func (c *IntentCompiler) frozenSwitches(ctx context.Context, owner intentOwner, kinds []string, desired []intentProduct) (map[string]string, error) {
	bySwitch := map[string]map[string]intentProduct{}
	for _, p := range desired {
		if bySwitch[p.sw] == nil {
			bySwitch[p.sw] = map[string]intentProduct{}
		}
		bySwitch[p.sw][p.kind] = p
	}
	frozen := map[string]string{}
	for _, kind := range kinds {
		objs, err := c.listProducts(ctx, owner, kind)
		if err != nil {
			return nil, err
		}
		for _, obj := range objs {
			sw := compileSourceSwitch(obj)
			if bySwitch[sw] == nil || frozen[sw] != "" || !claimsOwner(obj, owner.obj) || provenBy(owner.status, obj) {
				continue
			}
			p, wanted := bySwitch[sw][kind]
			var want client.Object
			if wanted {
				want = p.object
			}
			if ownCreation(owner, obj, want) {
				continue
			}
			if wanted && (takeable(owner, p, obj) || c.policyCreated(owner, obj, p)) && !slices.ContainsFunc(objs, func(o client.Object) bool {
				return o.GetUID() != obj.GetUID() && compileSourceSwitch(o) == sw && provenBy(owner.status, o)
			}) {
				continue
			}
			frozen[sw] = fmt.Sprintf("%s %s on switch %s names %s %s as its controller, but the %s's status does not record it as its product "+
				"(the intent compiler did not create it, or the status was lost); nothing is written on switch %s for this %s until it is gone "+
				"(see \"A lost status\" in docs/usage/intent.md)",
				productDeviceKind(kind), obj.GetName(), sw, owner.kind, owner.obj.GetName(), owner.kind, sw, owner.kind)
		}
	}
	return frozen, nil
}

// writeProducts creates or updates the owner's device objects and deletes
// those it no longer needs. Only an object that the owner's status records
// (provenBy), that it takes back (reclaim), that the owner's write-ahead
// record announces (ownCreation) or that it may take (takeable) is changed;
// it never touches any other object. Each create is announced in the owner's
// status first (owner.recordCreation); the write-ahead records still needed
// are returned, for the status write at the end of the reconcile. Of two
// unrecorded objects for the same product (a retry that did not see the
// first create) one is taken and the other deleted (deleteExtra). A product whose target a
// device object that is not the owner's claims on the same switch is left
// out, and so is a SwitchVLANVNI whose SwitchVLAN is left out. When an object
// that is not the owner's has the product's name, the product is created
// under a generated name (productGenerateName). The owner's existing objects
// on a switch in keepOn are left exactly as they are, neither updated nor
// deleted nor released: the caller could not build that switch's products
// because of a transient problem, or froze it (frozenSwitches), and desired
// holds none for it.
//
//nolint:gocyclo // One pass over desired, existing and foreign objects.
func (c *IntentCompiler) writeProducts(ctx context.Context, owner intentOwner, kinds []string, desired []intentProduct, keepOn map[string]bool) ([]writeResult, []api.IntentCreation, []intentProblem, error) {
	index, err := c.intentIndex(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	var problems []intentProblem
	fresh := owner.status != nil && len(owner.status.Creating) > 0 && c.APIReader != nil
	existing := map[string][]client.Object{}
	for _, kind := range kinds {
		objs, err := c.listProducts(ctx, owner, kind)
		if err != nil {
			return nil, nil, nil, err
		}
		existing[kind] = objs
	}
	var creating []api.IntentCreation
	if owner.status != nil {
		creating = slices.Clone(owner.status.Creating)
	}
	used := map[types.UID]bool{}
	removed := map[types.UID]bool{}
	vlanLeftOut := map[string]bool{}
	var results []writeResult
	for _, p := range desired {
		target, ok := productTarget(p.kind, p.object)
		if !ok {
			problems = append(problems, intentProblem{intentReasonInvalid, fmt.Sprintf("%s %s is not a valid device object", productDeviceKind(p.kind), p.object.GetName())})
			continue
		}
		var mine client.Object
		reclaimed, taken := false, false
		if ref := owner.reclaim[p.sw]; p.kind == compileKindVLAN && ref.name != "" {
			for _, obj := range existing[p.kind] {
				if obj.GetName() == ref.name && obj.GetResourceVersion() == ref.resourceVersion && metav1.GetControllerOf(obj) == nil {
					// Released by this owner and verified by the caller.
					mine, reclaimed = obj, true
				}
			}
		}
		for _, obj := range existing[p.kind] {
			if mine == nil && !used[obj.GetUID()] && compileSourceSwitch(obj) == p.sw && provenBy(owner.status, obj) {
				mine = obj
			}
		}
		if mine == nil {
			// An object this owner's write-ahead record announced, which the
			// status write after its creation did not record.
			for _, obj := range existing[p.kind] {
				if _, other := index.owner(obj); mine == nil && !other && !used[obj.GetUID()] && compileSourceSwitch(obj) == p.sw && ownCreation(owner, obj, p.object) {
					mine, taken = obj, true
				}
			}
		}
		if mine == nil {
			for _, obj := range existing[p.kind] {
				if _, other := index.owner(obj); mine == nil && !other && !used[obj.GetUID()] &&
					(claimsOwner(obj, owner.obj) || obj.GetName() == p.object.GetName()) && takeable(owner, p, obj) {
					mine, taken = obj, true
				}
			}
		}
		if mine == nil {
			// The owner's own product whose record was dropped, by the
			// admission policy's evidence (policyCreated).
			for _, obj := range existing[p.kind] {
				if _, other := index.owner(obj); mine == nil && !other && !used[obj.GetUID()] && c.policyCreated(owner, obj, p) {
					mine, taken = obj, true
				}
			}
		}
		if mine != nil {
			used[mine.GetUID()] = true
			// A second object for the same product, which the compiler
			// created when a retry did not see the first one yet (a stale
			// cache, under a generated name), would claim the same target on
			// the switch and block the first. It is deleted: it names this
			// owner as its controller, no status records it, and it carries
			// nothing the compiler would not write for this product (the
			// same VLAN ID, and only members that the owner records or asks
			// for, which stay held by the owner's member record). One that
			// only the admission policy's evidence accepts (policyCreated) is
			// the compiler's too, and is deleted the same way; left, it would
			// freeze the switch (kubermatic-labs/sonic-operator#131).
			for _, obj := range existing[p.kind] {
				if _, other := index.owner(obj); other || used[obj.GetUID()] || removed[obj.GetUID()] || compileSourceSwitch(obj) != p.sw || !claimsOwner(obj, owner.obj) ||
					(!ownCreation(owner, obj, p.object) && !takeable(owner, p, obj) && !c.policyCreated(owner, obj, p)) {
					continue
				}
				if err := c.deleteExtra(ctx, obj); err != nil {
					return nil, nil, nil, fmt.Errorf("delete the second %s %s: %w", productDeviceKind(p.kind), obj.GetName(), err)
				}
				removed[obj.GetUID()] = true
			}
		}
		nameTaken := false
		blocked, blockedByIntent := "", ""
		for _, obj := range existing[p.kind] {
			if (mine != nil && obj.GetUID() == mine.GetUID()) || removed[obj.GetUID()] {
				continue
			}
			if obj.GetName() == p.object.GetName() {
				nameTaken = true
			}
			if compileSourceSwitch(obj) != p.sw || index.owns(owner.obj.GetUID(), obj) {
				continue
			}
			if t, ok := productTarget(p.kind, obj); ok && t == target {
				if o, ok := index.owner(obj); ok {
					// Allocation and the per-kind duplicate checks keep intent
					// objects from sharing a target; only an edited or
					// restored status gets here. The other object's product
					// runs and is never displaced, and ours is not changed to
					// its target (a SwitchVLANVNI would map its VLAN, with its
					// ports, into our VNI).
					blockedByIntent = fmt.Sprintf("%s %s of %s %s already claims %s on switch %s; this %s's %s is kept unchanged",
						productDeviceKind(p.kind), obj.GetName(), o.kind, o.name, target, p.sw, owner.kind, productDeviceKind(p.kind))
					continue
				}
				blocked = fmt.Sprintf("%s %s already claims %s on switch %s; the intent layer does not override it", productDeviceKind(p.kind), obj.GetName(), target, p.sw)
			}
		}
		if p.kind == "VLANVNI" && vlanLeftOut[p.sw] && blocked == "" && blockedByIntent == "" {
			blocked = fmt.Sprintf("the SwitchVLAN of switch %s is left out, so its VLAN is not mapped into the VNI there", p.sw)
		}
		if blocked == "" && blockedByIntent != "" {
			blocked = blockedByIntent
		}
		if blocked != "" {
			problems = append(problems, intentProblem{intentReasonConflict, blocked})
			if p.kind == compileKindVLAN {
				vlanLeftOut[p.sw] = true
			}
			// The owner's own object, if any, is kept as it is: deleting it
			// could take a running tenant's VLAN or route off the switch.
			// The SwitchConfig compiler refuses both conflicting claims
			// until one of them goes.
			if mine != nil && !reclaimed && !taken && mine.GetDeletionTimestamp().IsZero() {
				results = append(results, writeResult{product: p, current: mine})
			} else {
				results = append(results, writeResult{product: p})
			}
			continue
		}
		if mine == nil {
			rec := api.IntentCreation{Kind: productDeviceKind(p.kind), Switch: p.sw, Name: p.object.GetName()}
			if nameTaken {
				// Somebody else's object has the name: the product is created
				// under a generated name, which nobody can take before, and
				// recorded by UID. A squatted name never blocks a tenant.
				p.object.SetGenerateName(productGenerateName(p.object.GetName()))
				p.object.SetName("")
				rec.Name, rec.GenerateName = "", p.object.GetGenerateName()
			}
			// Announced in the owner's status before it exists, so that the
			// next reconcile recognizes it if this one cannot record it.
			if owner.recordCreation != nil {
				if err := owner.recordCreation(ctx, rec); err != nil {
					return nil, nil, nil, err
				}
				if !slices.Contains(creating, rec) {
					creating = append(creating, rec)
				}
			}
			if err := c.Create(ctx, p.object); err != nil {
				return nil, nil, nil, fmt.Errorf("create %s %s%s: %w", p.kind, p.object.GetName(), p.object.GetGenerateName(), err)
			}
			results = append(results, writeResult{product: p, current: p.object})
			continue
		}
		if !mine.GetDeletionTimestamp().IsZero() {
			// Recreated once the old object is gone.
			problems = append(problems, intentProblem{intentReasonPending, fmt.Sprintf("%s %s is being deleted", productDeviceKind(p.kind), mine.GetName())})
			if p.kind == compileKindVLAN {
				vlanLeftOut[p.sw] = true
			}
			results = append(results, writeResult{product: p, held: mine})
			continue
		}
		if have, ok := productTarget(p.kind, mine); p.kind != compileKindVLAN && ok && have != target {
			// The product moves to another target on the switch (an
			// External's interface, the VRF of a VPC it moved to). The
			// per-kind binding refuses to rewrite an object's target in
			// place, so the old target would stay configured on the switch
			// while the object claimed the new one, and nothing would count
			// the old one (a routed port would look free to another VPC's
			// Subnet). The old object is deleted instead and stays recorded,
			// claiming its target, until it is gone; the new one is created
			// then.
			if err := client.IgnoreNotFound(c.Delete(ctx, mine, client.Preconditions{UID: ptrTo(mine.GetUID())})); err != nil {
				return nil, nil, nil, fmt.Errorf("delete %s %s to replace it: %w", productDeviceKind(p.kind), mine.GetName(), err)
			}
			problems = append(problems, intentProblem{intentReasonPending, fmt.Sprintf("%s %s is being replaced: its target on switch %s changes from %s to %s; the new one is created once the old one is gone",
				productDeviceKind(p.kind), mine.GetName(), p.sw, have, target)})
			results = append(results, writeResult{product: p, held: mine})
			continue
		}
		updated := mine.DeepCopyObject().(client.Object)
		// Only the spec, our labels and our controller reference are ours.
		// Finalizers, annotations and status that the per-kind reconcilers
		// keep on the object are left as they are.
		setProductSpec(updated, p.object)
		objLabels := updated.GetLabels()
		if objLabels == nil {
			objLabels = map[string]string{}
		}
		for k, v := range p.object.GetLabels() {
			objLabels[k] = v
		}
		updated.SetLabels(objLabels)
		if p.kind == compileKindVLAN {
			// Also on a SwitchVLAN written by an earlier version.
			controllerutil.AddFinalizer(updated, intentVLANFinalizer)
		}
		switch {
		case reclaimed:
			updated.SetOwnerReferences(append(slices.Clone(updated.GetOwnerReferences()), owner.ref()))
			annotations := maps.Clone(updated.GetAnnotations())
			delete(annotations, IntentReleasedAnnotation)
			delete(annotations, IntentReleasedByAnnotation)
			updated.SetAnnotations(annotations)
		case taken:
			updated.SetOwnerReferences([]metav1.OwnerReference{owner.ref()})
		}
		if equality.Semantic.DeepEqual(updated, mine) {
			results = append(results, writeResult{product: p, current: mine})
			continue
		}
		if err := c.Update(ctx, updated); err != nil {
			return nil, nil, nil, fmt.Errorf("update %s %s: %w", p.kind, mine.GetName(), err)
		}
		results = append(results, writeResult{product: p, current: updated})
	}
	for _, kind := range kinds {
		for _, obj := range existing[kind] {
			if used[obj.GetUID()] || removed[obj.GetUID()] {
				continue
			}
			own := ownCreation(owner, obj, nil)
			if _, other := index.owner(obj); !provenBy(owner.status, obj) && (!own || other) {
				continue
			}
			if sw := compileSourceSwitch(obj); keepOn[sw] {
				if own && !provenBy(owner.status, obj) {
					// Not recorded; its write-ahead record stays.
					continue
				}
				// Kept as it is, and still recorded.
				results = append(results, writeResult{product: intentProduct{kind: kind, sw: sw, object: obj}, current: obj})
				continue
			}
			if !obj.GetDeletionTimestamp().IsZero() {
				// Recorded until it is gone.
				results = append(results, writeResult{product: intentProduct{kind: kind, sw: compileSourceSwitch(obj), object: obj}, held: obj})
				continue
			}
			// An object the owner no longer needs: a recorded product, or one
			// it created and could not record, which is treated the same.
			if err := c.removeProduct(ctx, owner, obj); err != nil {
				return nil, nil, nil, fmt.Errorf("remove %s %s: %w", kind, obj.GetName(), err)
			}
			removed[obj.GetUID()] = true
		}
	}
	carried, err := c.unlistedRecords(ctx, owner, kinds, existing, results, removed)
	if err != nil {
		return nil, nil, nil, err
	}
	results = append(results, carried...)
	return results, pendingCreations(owner, creating, existing, results, removed, fresh), problems, nil
}

// unlistedRecords returns the owner's recorded products (by its status) of
// the kinds that the listing did not show and that no result or removal
// covers, when the API server still has them: a cache that has not delivered
// their create events yet never drops a record (see currentProducts). They
// are carried over unchanged; the next reconcile, on a cache that shows them,
// writes or removes them.
func (c *IntentCompiler) unlistedRecords(ctx context.Context, owner intentOwner, kinds []string, existing map[string][]client.Object, results []writeResult, removed map[types.UID]bool) ([]writeResult, error) {
	if owner.status == nil {
		return nil, nil
	}
	covered := map[types.UID]bool{}
	for uid := range removed {
		covered[uid] = true
	}
	for _, r := range results {
		for _, obj := range []client.Object{r.current, r.held} {
			if obj != nil {
				covered[obj.GetUID()] = true
			}
		}
	}
	var out []writeResult
	for _, kind := range kinds {
		listed := map[string]bool{}
		for _, obj := range existing[kind] {
			if provenBy(owner.status, obj) {
				listed[obj.GetName()] = true
			}
		}
		for _, d := range owner.status.DeviceObjects {
			if d.Kind != productDeviceKind(kind) || listed[d.Name] || (d.UID != "" && covered[d.UID]) {
				continue
			}
			obj, _ := compileObjects(kind)
			err := c.reader().Get(ctx, client.ObjectKey{Name: d.Name}, obj)
			switch {
			case apierrors.IsNotFound(err):
				continue
			case err != nil:
				return nil, err
			case !provenBy(owner.status, obj) || covered[obj.GetUID()]:
				continue
			}
			res := writeResult{product: intentProduct{kind: kind, sw: compileSourceSwitch(obj), object: obj}, current: obj}
			if !obj.GetDeletionTimestamp().IsZero() {
				res.current, res.held = nil, obj
			}
			out = append(out, res)
		}
	}
	return out, nil
}

// deleteExtra deletes a second object the compiler created for a product
// (see writeProducts): a SwitchVLAN loses its intentVLANFinalizer first. Its
// VLAN ID is the owner's and its members are recorded by the owner, so
// nothing it may have put on the switch is lost from sight.
func (c *IntentCompiler) deleteExtra(ctx context.Context, obj client.Object) error {
	if v, ok := obj.(*api.SwitchVLAN); ok {
		if err := c.dropVLANFinalizer(ctx, v); err != nil {
			return err
		}
	}
	return client.IgnoreNotFound(c.Delete(ctx, obj, client.Preconditions{UID: ptrTo(obj.GetUID())}))
}

// pendingCreations returns the write-ahead records that are still needed:
// those whose object exists, is not recorded by the results and was not
// deleted. A record whose object was recorded or removed is dropped; so is
// one that matches no object, when the objects were listed from the API
// server (fresh), because then its create failed. So is one, when fresh, whose
// every match does not name the owner as its controller: an object the
// compiler creates names the owner from the start, so the create failed (an
// object that is not the owner's had the name, for example a predecessor's
// released SwitchVLAN that a lagging cache did not show) and the match is
// somebody else's object, which a record must never announce.
func pendingCreations(owner intentOwner, creating []api.IntentCreation, existing map[string][]client.Object, results []writeResult, removed map[types.UID]bool, fresh bool) []api.IntentCreation {
	recorded := map[types.UID]bool{}
	var objs []client.Object
	for _, r := range results {
		for _, obj := range []client.Object{r.current, r.held} {
			if obj != nil {
				recorded[obj.GetUID()] = true
				objs = append(objs, obj)
			}
		}
	}
	for _, list := range existing {
		objs = append(objs, list...)
	}
	var out []api.IntentCreation
	for _, rec := range creating {
		matched, done := false, false
		for _, obj := range objs {
			if !creationMatches(rec, obj) || (fresh && !claimsOwner(obj, owner.obj)) {
				continue
			}
			matched = true
			done = done || recorded[obj.GetUID()] || removed[obj.GetUID()]
		}
		if done || (!matched && fresh) {
			continue
		}
		out = append(out, rec)
	}
	sortCreations(out)
	return out
}

// removeProduct deletes a product the owner no longer needs. A SwitchVLAN
// with members is released instead, because the per-kind VLAN write path
// leaves its members on the switch.
func (c *IntentCompiler) removeProduct(ctx context.Context, owner intentOwner, obj client.Object) error {
	if v, ok := obj.(*api.SwitchVLAN); ok {
		if !v.DeletionTimestamp.IsZero() {
			// Its finalizer is removed once its members are held elsewhere
			// (see releaseDeletedVLANs and finalizeSubnet).
			return nil
		}
		if len(v.Spec.Members) > 0 || len(owner.recorded[v.Spec.SwitchRef.Name]) > 0 {
			return c.releaseVLAN(ctx, owner, v)
		}
		if err := c.dropVLANFinalizer(ctx, v); err != nil {
			return err
		}
	}
	return client.IgnoreNotFound(c.Delete(ctx, obj, client.Preconditions{UID: ptrTo(obj.GetUID())}))
}

// dropVLANFinalizer removes intentVLANFinalizer from a SwitchVLAN. The update
// fails if the object changed since it was read.
func (c *IntentCompiler) dropVLANFinalizer(ctx context.Context, v *api.SwitchVLAN) error {
	if !controllerutil.ContainsFinalizer(v, intentVLANFinalizer) {
		return nil
	}
	updated := v.DeepCopy()
	controllerutil.RemoveFinalizer(updated, intentVLANFinalizer)
	if err := c.Update(ctx, updated); err != nil {
		return client.IgnoreNotFound(err)
	}
	*v = *updated
	return nil
}

// releaseVLAN turns a produced SwitchVLAN into a device object outside the
// intent layer: no owner reference, no intent labels, Observe policy, and an
// annotation that says why it is kept.
//
// The release is recorded in the owner's status first. If the SwitchVLAN
// update then fails, the record names an object that the owner still
// controls: it never allows a take-back (reclaimRefusal requires an object
// without controller, released by this owner, with the recorded UID), the
// next reconcile releases the object again under the same record, and a
// record whose object is still controlled at the end of a reconcile is
// dropped (releasedRecords). If the status write after the release fails
// instead, the record is already there.
func (c *IntentCompiler) releaseVLAN(ctx context.Context, owner intentOwner, v *api.SwitchVLAN) error {
	released := v.DeepCopy()
	var refs []metav1.OwnerReference
	for _, ref := range released.OwnerReferences {
		if ref.UID != owner.obj.GetUID() {
			refs = append(refs, ref)
		}
	}
	released.OwnerReferences = refs
	// The released object holds the VLAN and its ports; deleting it is the
	// administrator's statement that the switch is clean.
	controllerutil.RemoveFinalizer(released, intentVLANFinalizer)
	// Ports the owner recorded stay in the VLAN on the switch, also when the
	// object lost them.
	released.Spec.Members = unionMembers(v.Spec.Members, owner.recorded[v.Spec.SwitchRef.Name])
	delete(released.Labels, api.IntentKindLabel)
	delete(released.Labels, api.IntentNameLabel)
	released.Annotations = releaseAnnotations(owner, released, c.releaseGroup())
	released.Spec.ManagementPolicy = api.VLANManagementPolicyObserve
	if owner.recordRelease != nil {
		if err := owner.recordRelease(ctx, api.SubnetReleasedVLAN{
			Name: released.Name, UID: released.UID, Switch: released.Spec.SwitchRef.Name, VLANID: released.Spec.VLANID, Members: slices.Clone(released.Spec.Members),
		}); err != nil {
			return err
		}
	}
	// Update, not patch: the resourceVersion makes the update fail if the
	// object changed since it was read, so the members are the recorded ones.
	return client.IgnoreNotFound(c.Update(ctx, released))
}

// releaseAnnotations returns the annotations of v with those that mark it
// as released by the owner.
func releaseAnnotations(owner intentOwner, v *api.SwitchVLAN, group string) map[string]string {
	annotations := maps.Clone(v.Annotations)
	if annotations == nil {
		annotations = map[string]string{}
	}
	members := make([]string, 0, len(v.Spec.Members))
	for _, m := range v.Spec.Members {
		members = append(members, m.InterfaceName)
	}
	annotations[IntentReleasedAnnotation] = fmt.Sprintf("released by %s %s (UID %s): VLAN %d with members %s stays on switch %s, because the per-kind VLAN reconciler never removes members or VLANs. "+
		"Remove the VLAN from the switch, then delete this object (with config/intent-products installed, only members of the group %s may); until then its VLAN ID is not allocated again and its ports cannot be attached to another Subnet. "+
		"While the %s exists and this object is unchanged, it takes the object back when the switch is in its VPC again",
		owner.kind, owner.obj.GetName(), owner.obj.GetUID(), v.Spec.VLANID, strings.Join(members, ","), v.Spec.SwitchRef.Name, group, owner.kind)
	annotations[IntentReleasedByAnnotation] = releasedBy(owner.kind, owner.obj)
	return annotations
}

// recordRelease returns the write-ahead recorder of a Subnet's releases: it
// adds or replaces the record of the SwitchVLAN in the Subnet's status and
// writes the status, unless it records exactly that already.
func (r *SubnetReconciler) recordRelease(subnet *api.Subnet) func(context.Context, api.SubnetReleasedVLAN) error {
	return func(ctx context.Context, rec api.SubnetReleasedVLAN) error {
		records := []api.SubnetReleasedVLAN{rec}
		for _, old := range subnet.Status.ReleasedVLANs {
			if old.Name != rec.Name {
				records = append(records, old)
			} else if equality.Semantic.DeepEqual(old, rec) {
				return nil
			}
		}
		sort.Slice(records, func(i, j int) bool { return records[i].Name < records[j].Name })
		subnet.Status.ReleasedVLANs = records
		if err := r.Status().Update(ctx, subnet); err != nil {
			return fmt.Errorf("record the release of SwitchVLAN %s: %w", rec.Name, err)
		}
		return nil
	}
}

// reclaimRefusal says why the Subnet may not take back the SwitchVLAN v,
// which has the Subnet's product name for switch sw, or "" when it may: it
// must be exactly the object the Subnet released, unchanged since then.
//
// The released-by annotation alone proves nothing: anyone who can update a
// SwitchVLAN can write it. The proof is the record in the Subnet's status,
// which only the intent compiler can write (subnets/status): it names the
// object's UID, so a SwitchVLAN created later under the same name, with any
// annotation, is never taken. The annotation must still name the Subnet
// (name and UID), so that a Subnet recreated under the same name never takes
// its predecessor's VLAN. The ports are checked by the caller (checkMembers).
func reclaimRefusal(subnet *api.Subnet, sw string, v *api.SwitchVLAN) string {
	switch {
	case metav1.GetControllerOf(v) != nil:
		return "it has a controller"
	case !v.DeletionTimestamp.IsZero():
		return "it is being deleted"
	case v.Annotations[IntentReleasedByAnnotation] != releasedBy(intentKindSubnet, subnet):
		return fmt.Sprintf("its annotation %s does not name this Subnet (name and UID)", IntentReleasedByAnnotation)
	}
	var record *api.SubnetReleasedVLAN
	for i := range subnet.Status.ReleasedVLANs {
		if subnet.Status.ReleasedVLANs[i].Name == v.Name {
			record = &subnet.Status.ReleasedVLANs[i]
		}
	}
	switch {
	case record == nil || record.UID != v.UID:
		return "the Subnet's status records no release of this object"
	case record.Switch != sw || v.Spec.SwitchRef.Name != sw:
		return fmt.Sprintf("it is not on switch %s as released", sw)
	case v.Spec.VLANID != record.VLANID || v.Spec.VLANID != subnet.Status.VLANID:
		return fmt.Sprintf("its VLAN %d is not the Subnet's VLAN %d as released", v.Spec.VLANID, subnet.Status.VLANID)
	case v.Spec.ManagementPolicy != api.VLANManagementPolicyObserve:
		return "its managementPolicy was changed after the release"
	case !sameMembers(v.Spec.Members, record.Members):
		return "its members were changed after the release"
	}
	return ""
}

// sameMembers reports whether two member lists hold the same ports in the
// same tagging modes, in any order.
func sameMembers(a, b []api.SwitchVLANMember) bool {
	if len(a) != len(b) {
		return false
	}
	set := map[api.SwitchVLANMember]int{}
	for _, m := range a {
		set[m]++
	}
	for _, m := range b {
		if set[m] == 0 {
			return false
		}
		set[m]--
	}
	return true
}

// aggregate derives the intent object's Compiled and Applied conditions from
// its problems and the conditions of the device objects it produced.
func aggregate(generation int64, problems []intentProblem, results []writeResult) (metav1.Condition, metav1.Condition) {
	compiled := metav1.Condition{Type: api.IntentConditionCompiled, ObservedGeneration: generation}
	applied := metav1.Condition{Type: api.IntentConditionApplied, ObservedGeneration: generation}
	var notCompiled, compilePending, notApplied, applyPending []string
	for _, r := range results {
		label := productDeviceKind(r.product.kind) + " " + r.product.object.GetName()
		if r.current == nil {
			continue
		}
		conditions := *compileSourceConditions(r.current)
		cc := meta.FindStatusCondition(conditions, ConditionCompiled)
		switch {
		case cc == nil || cc.ObservedGeneration != r.current.GetGeneration():
			compilePending = append(compilePending, label)
		case cc.Status == metav1.ConditionFalse:
			notCompiled = append(notCompiled, label+": "+cc.Reason+": "+cc.Message)
		case cc.Status != metav1.ConditionTrue:
			compilePending = append(compilePending, label)
		}
		ac := meta.FindStatusCondition(conditions, ConditionApplied)
		switch {
		case ac == nil || ac.ObservedGeneration != r.current.GetGeneration() || ac.Status == metav1.ConditionUnknown:
			applyPending = append(applyPending, label)
		case ac.Status == metav1.ConditionFalse:
			notApplied = append(notApplied, label+": "+ac.Reason+": "+ac.Message)
		}
	}
	summary := func(items []string) string {
		sort.Strings(items)
		if len(items) > 5 {
			items = append(items[:5], fmt.Sprintf("and %d more", len(items)-5))
		}
		return strings.Join(items, "; ")
	}
	switch {
	case len(problems) > 0:
		reason := problems[0].reason
		messages := make([]string, 0, len(problems))
		for _, p := range problems {
			messages = append(messages, p.message)
		}
		compiled.Status, compiled.Reason, compiled.Message = metav1.ConditionFalse, reason, summary(messages)
		if reason == intentReasonPending {
			compiled.Status = metav1.ConditionUnknown
		}
	case len(notCompiled) > 0:
		compiled.Status, compiled.Reason, compiled.Message = metav1.ConditionFalse, intentReasonDeviceNotCompiled, summary(notCompiled)
	case len(results) == 0:
		compiled.Status, compiled.Reason, compiled.Message = metav1.ConditionFalse, intentReasonNoSwitches, "No switch is selected, so no device object is produced"
	case len(compilePending) > 0:
		compiled.Status, compiled.Reason, compiled.Message = metav1.ConditionUnknown, intentReasonPending, "Waiting for the SwitchConfig compiler: "+summary(compilePending)
	default:
		compiled.Status, compiled.Reason, compiled.Message = metav1.ConditionTrue, intentReasonCompiled, fmt.Sprintf("All %d device objects are compiled into their switches' SwitchConfig", len(results))
	}
	switch {
	case compiled.Status == metav1.ConditionFalse:
		applied.Status, applied.Reason, applied.Message = metav1.ConditionFalse, intentReasonNotCompiled, "Not all device objects are compiled"
	case len(notApplied) > 0:
		applied.Status, applied.Reason, applied.Message = metav1.ConditionFalse, intentReasonDeviceNotApplied, summary(notApplied)
	case compiled.Status != metav1.ConditionTrue || len(applyPending) > 0:
		applied.Status, applied.Reason, applied.Message = metav1.ConditionUnknown, intentReasonPending, "Waiting for the switches: "+summary(applyPending)
	default:
		applied.Status, applied.Reason, applied.Message = metav1.ConditionTrue, intentReasonApplied, fmt.Sprintf("All %d device objects are applied", len(results))
	}
	compiled.Message, applied.Message = truncateMessage(compiled.Message), truncateMessage(applied.Message)
	return compiled, applied
}

// intentStatus builds the shared status of an intent object.
func intentStatus(current api.IntentStatus, generation int64, switches []string, problems []intentProblem, results []writeResult) api.IntentStatus {
	status := api.IntentStatus{ObservedGeneration: generation, Conditions: append([]metav1.Condition(nil), current.Conditions...), Creating: slices.Clone(current.Creating)}
	status.Switches = append([]string(nil), switches...)
	sort.Strings(status.Switches)
	for _, r := range results {
		obj := r.current
		if obj == nil {
			obj = r.held
		}
		if obj != nil {
			status.DeviceObjects = append(status.DeviceObjects, api.IntentDeviceObject{Kind: productDeviceKind(r.product.kind), Name: obj.GetName(), Switch: r.product.sw, UID: obj.GetUID()})
		}
	}
	sort.Slice(status.DeviceObjects, func(i, j int) bool {
		a, b := status.DeviceObjects[i], status.DeviceObjects[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Name < b.Name
	})
	compiled, applied := aggregate(generation, problems, results)
	meta.SetStatusCondition(&status.Conditions, compiled)
	meta.SetStatusCondition(&status.Conditions, applied)
	return status
}

// retryAfter requeues an intent object with problems that no watch resolves.
func retryAfter(problems []intentProblem) ctrl.Result {
	if len(problems) > 0 {
		return ctrl.Result{RequeueAfter: intentRetry}
	}
	return ctrl.Result{}
}

// selectedSwitches lists the live switches a VPC selects, in name order.
func (c *IntentCompiler) selectedSwitches(ctx context.Context, vpc *api.VPC) ([]string, error) {
	sel, err := metav1.LabelSelectorAsSelector(&vpc.Spec.SwitchSelector)
	if err != nil {
		return nil, err
	}
	if sel.Empty() {
		return nil, fmt.Errorf("switchSelector must not be empty")
	}
	list := &api.SwitchList{}
	if err := c.List(ctx, list, client.MatchingLabelsSelector{Selector: sel}); err != nil {
		return nil, err
	}
	var names []string
	for i := range list.Items {
		if list.Items[i].DeletionTimestamp.IsZero() {
			names = append(names, list.Items[i].Name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// precedes orders two intent objects that contest a value, a prefix or a
// port: a keeps it against b. aRuns and bRuns tell whether each has
// recorded products (status.deviceObjects, which only the manager writes).
// An object with products is never refused in favour of one without, so
// that a running tenant is never torn down for a newcomer. Otherwise the
// older one wins; creation timestamps have one-second resolution, so
// objects of the same second are ordered by UID, which, unlike the name,
// nobody chooses.
func precedes(a, b client.Object, aRuns, bRuns bool) bool {
	if aRuns != bRuns {
		return aRuns
	}
	ta, tb := a.GetCreationTimestamp(), b.GetCreationTimestamp()
	if !ta.Equal(&tb) {
		return ta.Before(&tb)
	}
	return a.GetUID() < b.GetUID()
}

// runs reports whether an intent object has recorded products.
func runs(status *api.IntentStatus) bool { return len(status.DeviceObjects) > 0 }

// deviceValues collects the values that device objects use on any switch,
// except the products that the status own records (provenBy). Whoever
// created them, and whatever their labels and owner references say, a value
// a device object uses is never allocated again: a released SwitchVLAN, a
// placeholder, a forged product and the product of an intent object whose
// status was lost all keep their values.
type deviceValues struct {
	vlans, vnis map[uint32]bool
	rts         map[api.RouteIdentifier]bool
	vrfs        map[string]bool
}

func (c *IntentCompiler) deviceValues(ctx context.Context, own *api.IntentStatus) (*deviceValues, error) {
	f := &deviceValues{vlans: map[uint32]bool{}, vnis: map[uint32]bool{}, rts: map[api.RouteIdentifier]bool{}, vrfs: map[string]bool{}}
	vlans := &api.SwitchVLANList{}
	if err := c.reader().List(ctx, vlans); err != nil {
		return nil, err
	}
	for i := range vlans.Items {
		if !provenBy(own, &vlans.Items[i]) {
			f.vlans[vlans.Items[i].Spec.VLANID] = true
		}
	}
	vnis := &api.SwitchVLANVNIList{}
	if err := c.reader().List(ctx, vnis); err != nil {
		return nil, err
	}
	for i := range vnis.Items {
		m := &vnis.Items[i]
		if provenBy(own, m) {
			continue
		}
		f.vlans[m.Spec.VLANID], f.vnis[m.Spec.VNI] = true, true
		for _, rt := range append(append([]api.RouteIdentifier(nil), m.Spec.ImportRouteTargets...), m.Spec.ExportRouteTargets...) {
			f.rts[rt] = true
		}
	}
	vrfs := &api.SwitchVRFList{}
	if err := c.reader().List(ctx, vrfs); err != nil {
		return nil, err
	}
	for i := range vrfs.Items {
		if !provenBy(own, &vrfs.Items[i]) {
			f.vrfs[vrfs.Items[i].Spec.Name] = true
		}
	}
	return f, nil
}

// ---------------------------------------------------------------------------
// VPC

// VPCReconciler compiles VPCs.
type VPCReconciler struct{ *IntentCompiler }

var vpcProductKinds = []string{"VRF"}

func (r *VPCReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	vpc := &api.VPC{}
	if err := r.Get(ctx, req.NamespacedName, vpc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !vpc.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	owner := intentOwner{kind: intentKindVPC, obj: vpc, status: vpc.Status.IntentStatus.DeepCopy(), recordCreation: r.creationRecorder(vpc, &vpc.Status.IntentStatus)}
	var problems []intentProblem
	keep := false
	if vpc.Status.VRF == "" {
		vrf, err := r.allocateVRF(ctx, vpc)
		switch {
		case err != nil:
			return ctrl.Result{}, err
		case vrf == "":
			problems = append(problems, intentProblem{intentReasonAllocationExhausted, "no free VRF name"})
		default:
			// Recorded before any device object refers to it.
			vpc.Status.VRF = vrf
			if err := r.Status().Update(ctx, vpc); err != nil {
				return ctrl.Result{}, fmt.Errorf("record VRF allocation: %w", err)
			}
		}
	}
	var desired []intentProduct
	switches, err := r.selectedSwitches(ctx, vpc)
	if err != nil {
		// An invalid selector leaves the running VPC as it is.
		problems = append(problems, intentProblem{intentReasonInvalid, err.Error()})
		keep = true
	}
	if dup, err := r.duplicateVRF(ctx, vpc); err != nil {
		return ctrl.Result{}, err
	} else if dup != "" {
		problems = append(problems, intentProblem{intentReasonConflict, dup})
		switches = nil
	}
	if vpc.Status.VRF != "" {
		for _, sw := range switches {
			p := r.newProduct(owner, "VRF", sw, vpcProductName(vpc.Name, sw))
			p.object.(*api.SwitchVRF).Spec = api.SwitchVRFSpec{NetworkResourceSpec: manageOn(sw), Name: vpc.Status.VRF}
			desired = append(desired, p)
		}
	}
	var results []writeResult
	creating := vpc.Status.Creating
	if keep {
		if results, err = r.currentProducts(ctx, owner, vpcProductKinds); err != nil {
			return ctrl.Result{}, err
		}
		switches = vpc.Status.Switches
	} else {
		desired, keepOn, frozenProblems, err := r.freeze(ctx, owner, vpcProductKinds, desired)
		if err != nil {
			return ctrl.Result{}, err
		}
		problems = append(problems, frozenProblems...)
		var writeProblems []intentProblem
		if results, creating, writeProblems, err = r.writeProducts(ctx, owner, vpcProductKinds, desired, keepOn); err != nil {
			return ctrl.Result{}, err
		}
		problems = append(problems, writeProblems...)
	}
	status := vpc.Status.DeepCopy()
	status.IntentStatus = intentStatus(vpc.Status.IntentStatus, vpc.Generation, switches, problems, results)
	status.Creating = slices.Clone(creating)
	r.withPolicyCondition(&status.Conditions, vpc.Generation)
	if !equality.Semantic.DeepEqual(status, &vpc.Status) {
		vpc.Status = *status
		if err := r.Status().Update(ctx, vpc); err != nil {
			return ctrl.Result{}, fmt.Errorf("update VPC status: %w", err)
		}
	}
	return retryAfter(problems), nil
}

// freeze drops the products of the switches that frozenSwitches finds from
// desired and returns them as switches to keep unchanged, with a problem
// each.
func (c *IntentCompiler) freeze(ctx context.Context, owner intentOwner, kinds []string, desired []intentProduct) ([]intentProduct, map[string]bool, []intentProblem, error) {
	frozen, err := c.frozenSwitches(ctx, owner, kinds, desired)
	if err != nil {
		return nil, nil, nil, err
	}
	keepOn := map[string]bool{}
	var problems []intentProblem
	for _, sw := range sortedStrings(slices.Collect(maps.Keys(frozen))) {
		keepOn[sw] = true
		problems = append(problems, intentProblem{intentReasonConflict, frozen[sw]})
	}
	var out []intentProduct
	for _, p := range desired {
		if !keepOn[p.sw] {
			out = append(out, p)
		}
	}
	return out, keepOn, problems, nil
}

// allocateVRF returns the lowest free VRF name for a VPC whose status
// records none: not recorded by another VPC and not used by any SwitchVRF
// (whoever created it). A VPC whose status was lost is not re-learned from
// the SwitchVRFs that claim to be its products: it gets a new name, and the
// switches where those objects are are frozen for it (frozenSwitches) until
// they are gone.
func (r *VPCReconciler) allocateVRF(ctx context.Context, vpc *api.VPC) (string, error) {
	list := &api.VPCList{}
	if err := r.reader().List(ctx, list); err != nil {
		return "", err
	}
	used := map[string]bool{}
	for i := range list.Items {
		if list.Items[i].UID != vpc.UID && list.Items[i].Status.VRF != "" {
			used[list.Items[i].Status.VRF] = true
		}
	}
	devices, err := r.deviceValues(ctx, &vpc.Status.IntentStatus)
	if err != nil {
		return "", err
	}
	for i := 1; i <= intentVRFMax; i++ {
		name := "VrfVpc" + strconv.Itoa(i)
		if !used[name] && !devices.vrfs[name] {
			return name, nil
		}
	}
	return "", nil
}

// duplicateVRF names a VPC that records the same VRF and keeps it against
// this one (precedes), which can only happen when status was restored or
// edited.
func (r *VPCReconciler) duplicateVRF(ctx context.Context, vpc *api.VPC) (string, error) {
	if vpc.Status.VRF == "" {
		return "", nil
	}
	list := &api.VPCList{}
	if err := r.reader().List(ctx, list); err != nil {
		return "", err
	}
	return vpcDuplicate(list.Items, vpc), nil
}

// vpcDuplicate is duplicateVRF on a list of VPCs.
func vpcDuplicate(vpcs []api.VPC, vpc *api.VPC) string {
	for i := range vpcs {
		other := &vpcs[i]
		if other.UID != vpc.UID && other.Status.VRF == vpc.Status.VRF && precedes(other, vpc, runs(&other.Status.IntentStatus), runs(&vpc.Status.IntentStatus)) {
			return fmt.Sprintf("VRF %s is also recorded by VPC %s, which keeps it (it has device objects and this VPC has none, or it is older)", vpc.Status.VRF, other.Name)
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Subnet

// SubnetReconciler compiles Subnets.
type SubnetReconciler struct{ *IntentCompiler }

// subnetProductKinds are the kinds a Subnet may own. L3Interface is listed
// although a Subnet no longer produces a gateway, so that a gateway
// SwitchL3Interface written by an earlier version is deleted.
var subnetProductKinds = []string{compileKindVLAN, "VLANVNI", "L3Interface"}

//nolint:gocyclo // Allocation, dependencies and one product set per switch.
func (r *SubnetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r.ports.Lock()
	defer r.ports.Unlock()
	subnet := &api.Subnet{}
	if err := r.Get(ctx, req.NamespacedName, subnet); err != nil {
		// A Subnet that went without its finalizer leaves products that the
		// orphan sweeper (IntentOrphanReconciler) takes care of.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	owner := intentOwner{kind: intentKindSubnet, obj: subnet, status: subnet.Status.IntentStatus.DeepCopy(),
		recordRelease: r.recordRelease(subnet), recorded: recordedVLANMembers(subnet), recordCreation: r.creationRecorder(subnet, &subnet.Status.IntentStatus)}
	if !subnet.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.finalizeSubnet(ctx, owner, subnet)
	}
	// The cluster-wide reads from the API server that several checks of this
	// reconcile share are made once (see reconcileReads).
	ctx = withReconcileReads(ctx)
	// A status written by a version without member records (legacyRecord)
	// stays so until the members are recorded on every switch; any other is
	// marked at the first status write.
	legacy := legacyRecord(subnet)
	if !controllerutil.ContainsFinalizer(subnet, intentSubnetFinalizer) {
		// Set before the first SwitchVLAN exists, so that a deleted Subnet's
		// VLAN members are released, not lost. Its presence is no evidence
		// of anything: a tenant may set or remove it.
		controllerutil.AddFinalizer(subnet, intentSubnetFinalizer)
		if err := r.Update(ctx, subnet); err != nil {
			return ctrl.Result{}, fmt.Errorf("add Subnet finalizer: %w", err)
		}
	}
	var problems []intentProblem
	keep := false // keep the current products unchanged
	if subnet.Status.VLANID == 0 || subnet.Status.VNI == 0 || subnet.Status.RouteTarget == "" {
		vlan, vni, rt, err := r.allocate(ctx, subnet)
		if err != nil {
			return ctrl.Result{}, err
		}
		if vlan == 0 || vni == 0 {
			problems = append(problems, intentProblem{intentReasonAllocationExhausted, fmt.Sprintf("no free VLAN ID in %d-%d or VNI in %d-%d", r.VLANMin, r.VLANMax, r.VNIMin, r.VNIMax)})
		} else {
			// Recorded before any device object refers to them.
			subnet.Status.VLANID, subnet.Status.VNI, subnet.Status.RouteTarget = vlan, vni, rt
			subnet.Status.VLANMembersRecorded = subnet.Status.VLANMembersRecorded || !legacy
			if err := r.Status().Update(ctx, subnet); err != nil {
				return ctrl.Result{}, fmt.Errorf("record Subnet allocation: %w", err)
			}
		}
	}
	allocated := subnet.Status.VLANID != 0 && subnet.Status.VNI != 0 && subnet.Status.RouteTarget != ""
	if allocated {
		dup, err := r.duplicate(ctx, subnet)
		if err != nil {
			return ctrl.Result{}, err
		}
		if dup != "" {
			// Only an edited or restored status gets here. The products
			// this Subnet runs stay exactly as they are: releasing its
			// SwitchVLANs would make them foreign claims of their VLAN ID,
			// which would tear down the Subnet that keeps the value.
			problems = append(problems, intentProblem{intentReasonConflict, dup})
			allocated = false
			keep = true
		}
	}
	if allocated {
		overlap, err := r.overlap(ctx, subnet)
		if err != nil {
			return ctrl.Result{}, err
		}
		if overlap != "" {
			problems = append(problems, intentProblem{intentReasonConflict, overlap})
			allocated = false
		}
	}

	var switches []string
	var desired []intentProduct
	var gatewayAddress string
	var decision *memberDecision
	vpc := &api.VPC{}
	keepOn := map[string]bool{} // keep the current products of these switches unchanged
	if keep {
		// Nothing is built; the products stay as they are.
	} else if err := r.Get(ctx, client.ObjectKey{Name: subnet.Spec.VPC}, vpc); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf("VPC %s does not exist", subnet.Spec.VPC)})
	} else if !vpc.DeletionTimestamp.IsZero() {
		problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf("VPC %s is being deleted", subnet.Spec.VPC)})
	} else if vpc.Status.VRF == "" {
		problems = append(problems, intentProblem{intentReasonPending, fmt.Sprintf("VPC %s has no VRF yet", subnet.Spec.VPC)})
		keep = true
	} else if allocated {
		var err error
		switches, err = r.selectedSwitches(ctx, vpc)
		if err != nil {
			problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf("VPC %s: %v", vpc.Name, err)})
			keep = true
		}
		gateway, length, gwErr := subnetGateway(subnet)
		if gwErr != nil {
			problems = append(problems, intentProblem{intentReasonInvalid, gwErr.Error()})
			keep = true
		}
		asked, attachProblems := subnetMembers(subnet, switches)
		problems = append(problems, attachProblems...)
		candidates, reclaimProblems, err := r.reclaimCandidates(ctx, subnet, switches)
		if err != nil {
			return ctrl.Result{}, err
		}
		problems = append(problems, reclaimProblems...)
		decision, attachProblems, err = r.checkMembers(ctx, subnet, vpc, switches, asked, candidates)
		if err != nil {
			return ctrl.Result{}, err
		}
		problems = append(problems, attachProblems...)
		members := decision.members
		owner.reclaim = decision.reclaim
		for sw := range decision.keep {
			keepOn[sw] = true
		}
		tunnels, tunnelCount, err := r.tunnels(ctx)
		if err != nil {
			return ctrl.Result{}, err
		}
		for _, sw := range switches {
			tunnel := tunnels[sw]
			if keepOn[sw] {
				continue
			}
			if tunnel == nil {
				// A tunnel that is deleted, being replaced, or doubled is a
				// transient state of the underlay, not a decision to remove
				// the Subnet from the switch: deleting the SwitchVLANVNI would
				// take the L2VNI off the switch, and a released SwitchVLAN is
				// taken back only under strict conditions (reclaimRefusal).
				// The switch's products stay as they are.
				keepOn[sw] = true
				have := "no managed SwitchVXLANTunnel"
				if n := tunnelCount[sw]; n > 1 {
					have = fmt.Sprintf("%d managed SwitchVXLANTunnels", n)
				}
				problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf(
					"switch %s has %s (exactly one is needed); its existing SwitchVLAN and SwitchVLANVNI are kept unchanged until it has one", sw, have)})
				continue
			}
			name := subnetProductName(subnet.Name, sw)
			vlan := r.newProduct(owner, compileKindVLAN, sw, name)
			vlan.object.(*api.SwitchVLAN).Spec = api.SwitchVLANSpec{
				SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: subnet.Status.VLANID,
				ManagementPolicy: api.VLANManagementPolicyManage, ReconcilePolicy: r.vlanPolicy(),
				DeletionPolicy: api.VLANDeletionPolicyOrphan, Members: members[sw],
			}
			vni := r.newProduct(owner, "VLANVNI", sw, name)
			vni.object.(*api.SwitchVLANVNI).Spec = api.SwitchVLANVNISpec{
				NetworkResourceSpec: manageOn(sw), Tunnel: tunnel.Spec.Name, VLANID: subnet.Status.VLANID, VNI: subnet.Status.VNI,
				RouteDistinguisher: api.RouteIdentifier(fmt.Sprintf("%s:%d", tunnel.Spec.SourceAddress, subnet.Status.VLANID)),
				ImportRouteTargets: []api.RouteIdentifier{subnet.Status.RouteTarget}, ExportRouteTargets: []api.RouteIdentifier{subnet.Status.RouteTarget},
			}
			// No gateway SwitchL3Interface (Vlan<id>): the agent refuses
			// a VLAN interface on a VLAN with an L2VNI in either order
			// (IRB is not supported), and a SwitchConfig generation with
			// both would fail and be rolled back on every switch of the
			// VPC. See subnetGatewayCondition.
			desired = append(desired, vlan, vni)
		}
		if gwErr == nil {
			gatewayAddress = fmt.Sprintf("%s/%d", gateway, length)
		}
	}
	var results []writeResult
	creating := subnet.Status.Creating
	if keep {
		// A transient or invalid input leaves the running Subnet as it is.
		var err error
		results, err = r.currentProducts(ctx, owner, subnetProductKinds)
		if err != nil {
			return ctrl.Result{}, err
		}
		switches = subnet.Status.Switches
	} else {
		// A switch where an object claims to be the Subnet's product that
		// its status does not record is frozen before anything is recorded
		// for it.
		var frozen map[string]bool
		var frozenProblems []intentProblem
		var err error
		desired, frozen, frozenProblems, err = r.freeze(ctx, owner, subnetProductKinds, desired)
		if err != nil {
			return ctrl.Result{}, err
		}
		problems = append(problems, frozenProblems...)
		for sw := range frozen {
			keepOn[sw] = true
		}
		if decision != nil {
			if err := r.recordMembers(ctx, subnet, &owner, decision, desired, keepOn); err != nil {
				return ctrl.Result{}, err
			}
			if err := r.releaseDeletedVLANs(ctx, owner, keepOn); err != nil {
				return ctrl.Result{}, err
			}
			// Both may have changed SwitchVLANs: writeProducts lists them
			// again.
			forgetProducts(ctx)
		}
		var writeProblems []intentProblem
		results, creating, writeProblems, err = r.writeProducts(ctx, owner, subnetProductKinds, desired, keepOn)
		if err != nil {
			return ctrl.Result{}, err
		}
		problems = append(problems, writeProblems...)
	}
	status := subnet.Status.DeepCopy()
	status.IntentStatus = intentStatus(subnet.Status.IntentStatus, subnet.Generation, switches, problems, results)
	status.Creating = slices.Clone(creating)
	meta.SetStatusCondition(&status.Conditions, subnetGatewayCondition(subnet.Generation, gatewayAddress))
	released, err := r.releasedRecords(ctx, subnet)
	if err != nil {
		return ctrl.Result{}, err
	}
	status.ReleasedVLANs = released
	if !keep {
		status.VLANMembers = vlanMembersList(pruneVLANMembers(owner.recorded, results, released, keepOn))
	}
	if !legacy || (!keep && len(keepOn) == 0) {
		status.VLANMembersRecorded = true
	}
	r.withPolicyCondition(&status.Conditions, subnet.Generation)
	if !equality.Semantic.DeepEqual(status, &subnet.Status) {
		subnet.Status = *status
		if err := r.Status().Update(ctx, subnet); err != nil {
			return ctrl.Result{}, fmt.Errorf("update Subnet status: %w", err)
		}
	}
	return retryAfter(problems), nil
}

// subnetGatewayCondition reports that the Subnet's gateway is not configured.
// The switch agent refuses a VLAN interface (SVI) on a VLAN that has an L2VNI
// mapping, whichever is written first, because it does not support IRB yet.
// Until it does, a Subnet is a Layer-2 segment stretched over EVPN, without a
// routed gateway.
func subnetGatewayCondition(generation int64, gateway string) metav1.Condition {
	message := "The gateway is not configured"
	if gateway != "" {
		message = fmt.Sprintf("The gateway %s is not configured", gateway)
	}
	return metav1.Condition{
		Type: api.SubnetConditionGateway, Status: metav1.ConditionFalse, ObservedGeneration: generation, Reason: intentReasonIRBNotSupported,
		Message: message + ": the switch agent refuses a VLAN interface on a VLAN with an L2VNI (IRB is not supported), so the Subnet is a Layer-2 segment without a routed gateway",
	}
}

// currentProducts returns the owner's recorded device objects (by its status)
// unchanged, for a reconcile that keeps them as they are. A record is carried
// over unless the API server shows that its object is gone (not found, or the
// name now has another UID): an object the cache does not show yet (its
// create event has not arrived) stays recorded. A record dropped because a
// cache lagged would leave the object unrecorded and unannounced
// (status.creating was cleared when it was recorded); it would then freeze
// its switch for the owner, or, for an External's routed interface, refuse
// the owner its own port.
func (c *IntentCompiler) currentProducts(ctx context.Context, owner intentOwner, kinds []string) ([]writeResult, error) {
	var results []writeResult
	if owner.status == nil {
		return nil, nil
	}
	for _, kind := range kinds {
		deviceKind := productDeviceKind(kind)
		var records []api.IntentDeviceObject
		for _, d := range owner.status.DeviceObjects {
			if d.Kind == deviceKind {
				records = append(records, d)
			}
		}
		if len(records) == 0 {
			continue
		}
		_, list := compileObjects(kind)
		if err := c.List(ctx, list); err != nil {
			return nil, err
		}
		byName := map[string]client.Object{}
		if err := meta.EachListItem(list, func(item runtime.Object) error {
			obj := item.(client.Object)
			byName[obj.GetName()] = obj
			return nil
		}); err != nil {
			return nil, err
		}
		for _, d := range records {
			obj := byName[d.Name]
			if obj == nil || (d.UID != "" && obj.GetUID() != d.UID) {
				// The cache does not show it: only the API server tells
				// whether it is gone.
				fresh, _ := compileObjects(kind)
				err := c.reader().Get(ctx, client.ObjectKey{Name: d.Name}, fresh)
				switch {
				case apierrors.IsNotFound(err):
					continue
				case err != nil:
					return nil, err
				case d.UID != "" && fresh.GetUID() != d.UID:
					continue
				}
				obj = fresh
			}
			sw := compileSourceSwitch(obj)
			if d.Switch != "" {
				sw = d.Switch
			}
			results = append(results, writeResult{product: intentProduct{kind: kind, sw: sw, object: obj}, current: obj})
		}
	}
	return results, nil
}

// subnetGateway returns the gateway address and prefix length.
func subnetGateway(subnet *api.Subnet) (netip.Addr, int, error) {
	prefix, err := netip.ParsePrefix(string(subnet.Spec.Prefix))
	if err != nil || prefix.Masked() != prefix {
		return netip.Addr{}, 0, fmt.Errorf("prefix %q is not a canonical network prefix", subnet.Spec.Prefix)
	}
	gateway := prefix.Addr().Next()
	if subnet.Spec.Gateway != "" {
		gateway, err = netip.ParseAddr(string(subnet.Spec.Gateway))
		if err != nil {
			return netip.Addr{}, 0, fmt.Errorf("gateway %q is not an IP address", subnet.Spec.Gateway)
		}
	}
	if !prefix.Contains(gateway) || gateway == prefix.Addr() {
		return netip.Addr{}, 0, fmt.Errorf("gateway %s is not a host address of %s", gateway, prefix)
	}
	return gateway, prefix.Bits(), nil
}

// subnetMembers groups the attachments per switch. Attachments to switches
// outside the VPC are reported and left out.
func subnetMembers(subnet *api.Subnet, switches []string) (map[string][]api.SwitchVLANMember, []intentProblem) {
	inVPC := map[string]bool{}
	for _, sw := range switches {
		inVPC[sw] = true
	}
	var problems []intentProblem
	members := map[string][]api.SwitchVLANMember{}
	seen := map[string]bool{}
	for _, a := range subnet.Spec.Attachments {
		key := a.Switch + "/" + a.InterfaceName
		switch {
		case seen[key]:
			problems = append(problems, intentProblem{intentReasonInvalid, fmt.Sprintf("attachment %s is listed twice", key)})
			continue
		case !inVPC[a.Switch]:
			problems = append(problems, intentProblem{intentReasonInvalid, fmt.Sprintf("attachment %s: switch %s is not selected by VPC %s", key, a.Switch, subnet.Spec.VPC)})
			continue
		}
		seen[key] = true
		mode := "untagged"
		if a.Tagged {
			mode = "tagged"
		}
		members[a.Switch] = append(members[a.Switch], api.SwitchVLANMember{InterfaceName: a.InterfaceName, TaggingMode: mode})
	}
	for sw := range members {
		sort.Slice(members[sw], func(i, j int) bool { return members[sw][i].InterfaceName < members[sw][j].InterfaceName })
	}
	return members, problems
}

// finalizeSubnet lets a deleted Subnet go once every port that may be in one
// of its VLANs on a switch is held by an object that outlives it, and its
// other products are gone:
//
//  1. Its SwitchVLANs (by its status, provenBy) that are not being deleted
//     and have members, or whose switch has recorded members, are released
//     (releaseVLAN), with the recorded members added. Those without members
//     and without recorded members are deleted.
//  2. Its other products (by its status) are deleted. The garbage collector
//     would do the same, but not when the Subnet is deleted with
//     propagationPolicy Orphan: the products would then outlive it with the
//     intent layer's marks, which only the manager may remove.
//  3. For a switch whose SwitchVLAN is being deleted (for example by the
//     garbage collector of a foreground deletion, which deletes the
//     dependents first) or gone, while recorded members may still be on the
//     switch, a released placeholder SwitchVLAN in Observe policy is created
//     (holdVLAN) that holds the Subnet's VLAN ID and the recorded ports.
//  4. A SwitchVLAN that carries intentVLANFinalizer and names the Subnet as
//     its controller, but that the Subnet's status does not record, is not
//     recorded as the Subnet's: its members never enter the record. Its VLAN
//     may be on the switch with its members, so they are held as well before
//     its finalizer is removed: holding a port only keeps it from other
//     tenants, it never puts it anywhere. One that a write-ahead record of
//     the status announces (ownCreation's identity rules: the Subnet is its
//     only owner, and it has the Subnet's VLAN ID) is the compiler's own
//     creation whose record failed: its members are held with the Subnet's
//     own, in one placeholder. Any other (a forged product, or one of a
//     status that was lost) is reported and held with its own VLAN ID.
//  5. Only then the finalizer intentVLANFinalizer of its SwitchVLANs that are
//     being deleted, and last the Subnet's own finalizer, are removed, after
//     the condition Finalized is recorded in its status.
//
// What is held for the Subnet comes only from its status: its VLAN ID
// (status.vlanID) and the recorded members, and for a legacy status
// (legacyRecord) the members of the SwitchVLANs it lists, because that
// version did not record them. One hold is made per switch and VLAN ID, from
// a listing made after the releases, and a placeholder created here counts
// for the next.
//
// Each step is repeated from the start after a failure or crash at any point
// and finds the previous steps' work done: a released SwitchVLAN or a
// placeholder that holds the ports is recognised (holdsVLAN), and the record
// in the Subnet's status stays until the Subnet is gone.
//
// It is also run while the intent compiler is disabled
// (IntentDisabledSubnetReconciler).
//
// The steps run while the Subnet carries its finalizer, and also without it
// (its tenant may remove it) as long as the Subnet has a product that is not
// released yet (unreleasedProducts): in a foreground deletion the Subnet
// stays until the garbage collector has deleted its products, and a
// SwitchVLAN among them stays Terminating on its intentVLANFinalizer until
// step 5. Once they have run, the Subnet's status records the condition
// Finalized, and they never run again for it: a Subnet that another
// finalizer keeps would otherwise hold its VLAN and ports again on every
// event, after the release group has cleaned the switch and deleted the
// released SwitchVLANs.
//
//nolint:gocyclo // One pass over the Subnet's SwitchVLANs, then the holds.
func (r *SubnetReconciler) finalizeSubnet(ctx context.Context, owner intentOwner, subnet *api.Subnet) error {
	ownFinalizer := controllerutil.ContainsFinalizer(subnet, intentSubnetFinalizer)
	if !ownFinalizer && subnetFinalized(subnet) {
		return nil
	}
	vlans := &api.SwitchVLANList{}
	if err := r.reader().List(ctx, vlans); err != nil {
		return err
	}
	if !ownFinalizer {
		unreleased, err := r.unreleasedProducts(ctx, owner, vlans.Items)
		if err != nil {
			return err
		}
		if !unreleased {
			return r.markFinalized(ctx, subnet)
		}
	}
	type holdKey struct {
		sw   string
		vlan uint32
	}
	hold := map[string][]api.SwitchVLANMember{}
	for sw, members := range owner.recorded {
		if len(members) > 0 {
			hold[sw] = members
		}
	}
	legacy, listed := legacyRecord(subnet), listedVLANs(subnet)
	var problems []string
	var deleting []*api.SwitchVLAN
	extra := map[holdKey][]api.SwitchVLANMember{}
	var unproven []*api.SwitchVLAN
	var usedElsewhere func(sw string) (map[string]bool, error)
	for i := range vlans.Items {
		v := &vlans.Items[i]
		sw := v.Spec.SwitchRef.Name
		if !provenBy(owner.status, v) {
			if claimsOwner(v, subnet) && controllerutil.ContainsFinalizer(v, intentVLANFinalizer) {
				members := v.Spec.Members
				if len(members) > 0 {
					own := announced(owner.status, v) && onlyOwnedBy(owner, v) && subnet.Status.VLANID != 0 && v.Spec.VLANID == subnet.Status.VLANID
					if !own {
						if usedElsewhere == nil {
							usedElsewhere = r.portsRecordedByOthers(ctx, subnet)
						}
						others, err := usedElsewhere(sw)
						if err != nil {
							return err
						}
						var left []api.SwitchVLANMember
						members, left = unclaimedForeignMembers(subnet, owner.recorded[sw], sw, members, others)
						msg := fmt.Sprintf("SwitchVLAN %s (VLAN %d on switch %s) names the Subnet as its controller, but its status does not record it; its VLAN and members %s are held, never recorded",
							v.Name, v.Spec.VLANID, sw, memberNames(members))
						if len(left) > 0 {
							msg += fmt.Sprintf("; its members %s are not held: the Subnet never recorded or asked for them, and another Subnet records them",
								memberNames(left))
						}
						problems = append(problems, msg)
					}
					// The VLAN ID is held even when no member is: the VLAN
					// may be on the switch with the members left out, and
					// must not be handed to another tenant.
					k := holdKey{sw, v.Spec.VLANID}
					extra[k] = unionMembers(extra[k], members)
				}
				unproven = append(unproven, v)
			}
			continue
		}
		if legacy && listed[v.Name] && len(owner.recorded[sw]) == 0 && len(v.Spec.Members) > 0 {
			// Its version did not record members: the product its status
			// lists tells what to hold.
			hold[sw] = unionMembers(hold[sw], v.Spec.Members)
		}
		if !v.DeletionTimestamp.IsZero() {
			deleting = append(deleting, v)
			continue
		}
		if len(v.Spec.Members) == 0 && len(hold[sw]) == 0 {
			if err := r.dropVLANFinalizer(ctx, v); err != nil {
				return fmt.Errorf("remove the finalizer of SwitchVLAN %s: %w", v.Name, err)
			}
			if err := client.IgnoreNotFound(r.Delete(ctx, v, client.Preconditions{UID: ptrTo(v.UID)})); err != nil {
				return fmt.Errorf("delete SwitchVLAN %s: %w", v.Name, err)
			}
			continue
		}
		owner.recorded[sw] = hold[sw]
		if err := r.releaseVLAN(ctx, owner, v); err != nil {
			return fmt.Errorf("release SwitchVLAN %s: %w", v.Name, err)
		}
		if v.Spec.VLANID == subnet.Status.VLANID || subnet.Status.VLANID == 0 {
			delete(hold, sw) // the released SwitchVLAN holds the ports
		}
	}
	if err := r.deleteRecordedProducts(ctx, owner, []string{"VLANVNI", "L3Interface"}); err != nil {
		return err
	}
	holds := map[holdKey][]api.SwitchVLANMember{}
	for sw, members := range hold {
		k := holdKey{sw, subnet.Status.VLANID}
		holds[k] = unionMembers(holds[k], members)
	}
	for k, members := range extra {
		holds[k] = unionMembers(holds[k], members)
	}
	if len(holds) > 0 {
		// The holds are checked against the SwitchVLANs as they are now,
		// after the releases above, and against each other.
		current := &api.SwitchVLANList{}
		if err := r.reader().List(ctx, current); err != nil {
			return err
		}
		existing := current.Items
		keys := slices.Collect(maps.Keys(holds))
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].sw != keys[j].sw {
				return keys[i].sw < keys[j].sw
			}
			return keys[i].vlan < keys[j].vlan
		})
		for _, k := range keys {
			problem, err := r.holdVLAN(ctx, owner, k.sw, k.vlan, holds[k], &existing)
			if problem != "" {
				problems = append(problems, problem)
			}
			if err != nil {
				// The Subnet keeps its finalizer: nothing may be handed out
				// before a hold exists. Say why.
				problems = append(problems, err.Error())
				if reportErr := r.reportFinalizeProblems(ctx, subnet, problems); reportErr != nil {
					return errors.Join(err, reportErr)
				}
				return err
			}
		}
	}
	if err := r.reportFinalizeProblems(ctx, subnet, problems); err != nil {
		return err
	}
	for _, v := range append(deleting, unproven...) {
		if err := r.dropVLANFinalizer(ctx, v); err != nil {
			return fmt.Errorf("remove the finalizer of SwitchVLAN %s: %w", v.Name, err)
		}
	}
	if err := r.markFinalized(ctx, subnet); err != nil {
		return err
	}
	if !ownFinalizer {
		return nil
	}
	controllerutil.RemoveFinalizer(subnet, intentSubnetFinalizer)
	if err := r.Update(ctx, subnet); err != nil {
		return client.IgnoreNotFound(err)
	}
	return nil
}

// portsRecordedByOthers returns a lookup of the ports that Subnets other
// than subnet record on a switch (their status.vlanMembers). It lists the
// Subnets once, on its first call.
func (r *SubnetReconciler) portsRecordedByOthers(ctx context.Context, subnet *api.Subnet) func(sw string) (map[string]bool, error) {
	var bySwitch map[string]map[string]bool
	return func(sw string) (map[string]bool, error) {
		if bySwitch == nil {
			subnets, err := r.allSubnets(ctx)
			if err != nil {
				return nil, err
			}
			bySwitch = map[string]map[string]bool{}
			for i := range subnets {
				o := &subnets[i]
				if o.UID == subnet.UID {
					continue
				}
				for _, e := range o.Status.VLANMembers {
					if bySwitch[e.Switch] == nil {
						bySwitch[e.Switch] = map[string]bool{}
					}
					for _, m := range e.Members {
						bySwitch[e.Switch][m.InterfaceName] = true
					}
				}
			}
		}
		return bySwitch[sw], nil
	}
}

// unclaimedForeignMembers splits the members of a SwitchVLAN that names a
// deleted Subnet as its controller, but that the Subnet's status does not
// record (a forged product, or one of a status that was lost), into those
// finalizeSubnet holds and those it leaves out. A member is left out only if
// the Subnet never recorded (recorded) or asked for (an attachment on switch
// sw) its port, and another Subnet records the port on the switch (others):
// that record keeps the port from other tenants already, and a hold would
// only refuse it to the other Subnet's own VPC until the hold is released
// (kubermatic-labs/sonic-operator#132). Every other member is held: its VLAN
// may be on the switch with it, and no record keeps it.
func unclaimedForeignMembers(subnet *api.Subnet, recorded []api.SwitchVLANMember, sw string, members []api.SwitchVLANMember, others map[string]bool) (held, left []api.SwitchVLANMember) {
	claimed := map[string]bool{}
	for _, m := range recorded {
		claimed[m.InterfaceName] = true
	}
	for _, a := range subnet.Spec.Attachments {
		if a.Switch == sw {
			claimed[a.InterfaceName] = true
		}
	}
	for _, m := range members {
		if !claimed[m.InterfaceName] && others[m.InterfaceName] {
			left = append(left, m)
			continue
		}
		held = append(held, m)
	}
	return held, left
}

// subnetFinalized reports whether the Subnet's status records that
// finalizeSubnet has run to its end (the condition Finalized).
func subnetFinalized(subnet *api.Subnet) bool {
	return meta.IsStatusConditionTrue(subnet.Status.Conditions, api.SubnetConditionFinalized)
}

// markFinalized records the condition Finalized in the Subnet's status.
func (r *SubnetReconciler) markFinalized(ctx context.Context, subnet *api.Subnet) error {
	status := subnet.Status.DeepCopy()
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type: api.SubnetConditionFinalized, Status: metav1.ConditionTrue, ObservedGeneration: subnet.Generation, Reason: api.SubnetConditionFinalized,
		Message: "The Subnet's SwitchVLANs are released or held and its other device objects are deleted; nothing more is done for it. " +
			"Released SwitchVLANs and placeholders are deleted by the release group once the VLAN is removed from the switch",
	})
	if equality.Semantic.DeepEqual(status, &subnet.Status) {
		return nil
	}
	subnet.Status = *status
	if err := r.Status().Update(ctx, subnet); err != nil {
		return client.IgnoreNotFound(err)
	}
	return nil
}

// unreleasedProducts reports whether a deleted Subnet without its finalizer
// still has a product that finalizeSubnet has to release, hold or delete: a
// SwitchVLAN its status records that still names it as its controller, a
// SwitchVLAN that names it as its controller and carries intentVLANFinalizer,
// or another product its status records that is not being deleted. vlans is
// a listing from the API server.
func (r *SubnetReconciler) unreleasedProducts(ctx context.Context, owner intentOwner, vlans []api.SwitchVLAN) (bool, error) {
	for i := range vlans {
		v := &vlans[i]
		if claimsOwner(v, owner.obj) && (provenBy(owner.status, v) || controllerutil.ContainsFinalizer(v, intentVLANFinalizer)) {
			return true, nil
		}
	}
	for _, kind := range []string{"VLANVNI", "L3Interface"} {
		if !slices.ContainsFunc(owner.status.DeviceObjects, func(d api.IntentDeviceObject) bool { return d.Kind == productDeviceKind(kind) }) {
			continue
		}
		_, list := compileObjects(kind)
		if err := r.reader().List(ctx, list); err != nil {
			return false, fmt.Errorf("list %s: %w", kind, err)
		}
		found := false
		if err := meta.EachListItem(list, func(item runtime.Object) error {
			obj := item.(client.Object)
			found = found || (provenBy(owner.status, obj) && obj.GetDeletionTimestamp().IsZero())
			return nil
		}); err != nil {
			return false, err
		}
		if found {
			return true, nil
		}
	}
	return false, nil
}

// memberNames lists the ports of members.
func memberNames(members []api.SwitchVLANMember) string {
	names := make([]string, 0, len(members))
	for _, m := range members {
		names = append(names, m.InterfaceName)
	}
	return strings.Join(names, ",")
}

// deleteRecordedProducts deletes the owner's products of the kinds that its
// status records (provenBy), by UID.
func (c *IntentCompiler) deleteRecordedProducts(ctx context.Context, owner intentOwner, kinds []string) error {
	for _, kind := range kinds {
		_, list := compileObjects(kind)
		if err := c.reader().List(ctx, list); err != nil {
			return fmt.Errorf("list %s: %w", kind, err)
		}
		if err := meta.EachListItem(list, func(item runtime.Object) error {
			obj := item.(client.Object)
			if !provenBy(owner.status, obj) || !obj.GetDeletionTimestamp().IsZero() {
				return nil
			}
			if err := c.Delete(ctx, obj, client.Preconditions{UID: ptrTo(obj.GetUID())}); client.IgnoreNotFound(err) != nil {
				return fmt.Errorf("delete %s %s: %w", productDeviceKind(kind), obj.GetName(), err)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// reportFinalizeProblems writes what keeps a deleted Subnet, or what it
// ignored, into its Compiled condition. Nothing is written without problems.
func (r *SubnetReconciler) reportFinalizeProblems(ctx context.Context, subnet *api.Subnet, problems []string) error {
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	status := subnet.Status.DeepCopy()
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type: api.IntentConditionCompiled, Status: metav1.ConditionFalse, ObservedGeneration: subnet.Generation, Reason: intentReasonConflict,
		Message: truncateMessage("The Subnet is being deleted: " + strings.Join(problems, "; ")),
	})
	if equality.Semantic.DeepEqual(status, &subnet.Status) {
		return nil
	}
	subnet.Status = *status
	if err := r.Status().Update(ctx, subnet); err != nil {
		return client.IgnoreNotFound(err)
	}
	return nil
}

// heldVLANName is the name of the placeholder SwitchVLAN that holds a deleted
// Subnet's VLAN and ports on a switch. It includes the Subnet's UID, so that
// a Subnet recreated under the same name never finds its predecessor's.
func heldVLANName(subnet *api.Subnet, sw string) string {
	return intentObjectName(productBaseSubnetHeld, subnet.Name, string(subnet.UID), sw)
}

// heldVLANNameFor is the name of the placeholder that holds the VLAN ID vlan
// of the Subnet on a switch: heldVLANName for the Subnet's own VLAN ID, and a
// name that includes the VLAN ID for another one (an object that claimed to
// be the Subnet's product under another VLAN ID).
func heldVLANNameFor(subnet *api.Subnet, sw string, vlan uint32) string {
	if vlan == subnet.Status.VLANID || subnet.Status.VLANID == 0 {
		return heldVLANName(subnet, sw)
	}
	return intentObjectName(productBaseSubnetHeld, subnet.Name, string(subnet.UID), sw, strconv.FormatUint(uint64(vlan), 10))
}

// heldVLANGenerateName is the generateName of the placeholder that is created
// when an object that is no hold already has the name heldVLANName.
func heldVLANGenerateName(subnet *api.Subnet, sw string) string {
	return productGenerateName(heldVLANName(subnet, sw))
}

// holdsVLAN reports whether v is a released SwitchVLAN of the Subnet that
// holds the VLAN and the members on the switch: released by the Subnet (name
// and UID), without controller, not being deleted, in Observe policy, on the
// switch with the VLAN ID and at least the members, and one of the Subnet's
// own products (by its status) or named as one of its placeholders.
func holdsVLAN(subnet *api.Subnet, sw string, vlan uint32, members []api.SwitchVLANMember, v *api.SwitchVLAN) bool {
	generated := heldVLANGenerateName(subnet, sw)
	named := provenBy(&subnet.Status.IntentStatus, v) || v.Name == heldVLANName(subnet, sw) || v.Name == heldVLANNameFor(subnet, sw, vlan) ||
		(strings.HasPrefix(v.Name, generated) && len(v.Name) == len(generated)+5)
	return named && metav1.GetControllerOf(v) == nil && v.DeletionTimestamp.IsZero() && v.Annotations[IntentReleasedByAnnotation] == releasedBy(intentKindSubnet, subnet) &&
		v.Spec.SwitchRef.Name == sw && v.Spec.VLANID == vlan && v.Spec.ManagementPolicy == api.VLANManagementPolicyObserve && containsMembers(v.Spec.Members, members)
}

// holdVLAN makes sure that a released SwitchVLAN holds the deleted Subnet's
// VLAN and members on the switch, and creates the placeholder heldVLANNameFor
// otherwise. When an object that does not hold them already has that name,
// it is left as it is, problem names it, and the placeholder is created under
// a generated name instead (heldVLANGenerateName), so that no object anybody
// creates can keep a Subnet from being deleted, and its VLAN ID and ports are
// held all the same. err is set when no hold could be made. A placeholder it
// creates is added to existing, so that the next hold sees it.
func (r *SubnetReconciler) holdVLAN(ctx context.Context, owner intentOwner, sw string, vlan uint32, members []api.SwitchVLANMember, existing *[]api.SwitchVLAN) (problem string, err error) {
	subnet := owner.obj.(*api.Subnet)
	if existing == nil {
		existing = &[]api.SwitchVLAN{}
	}
	for i := range *existing {
		if holdsVLAN(subnet, sw, vlan, members, &(*existing)[i]) {
			return "", nil
		}
	}
	if vlan == 0 {
		return "", fmt.Errorf("switch %s has recorded members %v, but the Subnet records no VLAN ID to hold them with", sw, members)
	}
	placeholder := &api.SwitchVLAN{
		ObjectMeta: metav1.ObjectMeta{Name: heldVLANNameFor(subnet, sw, vlan)},
		Spec: api.SwitchVLANSpec{
			SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: vlan, ManagementPolicy: api.VLANManagementPolicyObserve,
			ReconcilePolicy: api.VLANReconcilePolicyAdditive, DeletionPolicy: api.VLANDeletionPolicyOrphan, Members: members,
		},
	}
	placeholder.Annotations = releaseAnnotations(owner, placeholder, r.releaseGroup())
	err = r.Create(ctx, placeholder)
	if !apierrors.IsAlreadyExists(err) {
		if err != nil {
			return "", fmt.Errorf("create SwitchVLAN %s to hold VLAN %d with members %v on switch %s: %w", placeholder.Name, vlan, members, sw, err)
		}
		*existing = append(*existing, *placeholder)
		return "", nil
	}
	// Someone else's object has the name. It is reported, never taken over.
	problem = fmt.Sprintf("SwitchVLAN %s has the name of the placeholder that holds VLAN %d on switch %s, but is not one; it is left as it is, and the placeholder is created under a generated name %s<random>",
		placeholder.Name, vlan, sw, heldVLANGenerateName(subnet, sw))
	placeholder.Name, placeholder.GenerateName, placeholder.ResourceVersion = "", heldVLANGenerateName(subnet, sw), ""
	if err := r.Create(ctx, placeholder); err != nil {
		return problem, fmt.Errorf("create a SwitchVLAN named %s<random> to hold VLAN %d with members %v on switch %s: %w", placeholder.GenerateName, vlan, members, sw, err)
	}
	*existing = append(*existing, *placeholder)
	return problem, nil
}

// overlap names a Subnet of the same VPC whose prefix overlaps this one's
// and that keeps it (subnetPrecedes): both gateways would be in the same VRF.
func (r *SubnetReconciler) overlap(ctx context.Context, subnet *api.Subnet) (string, error) {
	subnets, err := r.allSubnets(ctx)
	if err != nil {
		return "", err
	}
	return subnetOverlap(subnets, subnet), nil
}

// subnetOverlap is overlap on a list of Subnets.
func subnetOverlap(subnets []api.Subnet, subnet *api.Subnet) string {
	prefix, err := netip.ParsePrefix(string(subnet.Spec.Prefix))
	if err != nil {
		return "" // reported as an invalid prefix
	}
	for i := range subnets {
		o := &subnets[i]
		if o.UID == subnet.UID || o.Spec.VPC != subnet.Spec.VPC || !o.DeletionTimestamp.IsZero() || !subnetPrecedes(o, subnet) {
			continue
		}
		if other, err := netip.ParsePrefix(string(o.Spec.Prefix)); err == nil && other.Overlaps(prefix) {
			return fmt.Sprintf("prefix %s overlaps prefix %s of Subnet %s in the same VPC, which keeps it (it has device objects and this Subnet has none, or it is older)", prefix, other, o.Name)
		}
	}
	return ""
}

// portUse is what else uses the ports of the switches.
type portUse struct {
	vlans []api.SwitchVLAN
	// vlansOn indexes vlans by switch.
	vlansOn map[string][]int
	pcs     []api.SwitchPortChannel
	l3s     []api.SwitchL3Interface
	// index attributes device objects to the intent objects whose statuses
	// record them; an object it does not attribute is outside the intent
	// layer, whatever its owner references say.
	index *intentIndex
	vpcOf map[types.UID]string // Subnet UID to VPC name
	// selects tells, per VPC, the switches it selects: an attachment on
	// another switch is never the Subnet's (subnetMembers leaves it out).
	selects map[string]map[string]bool
	// records are the members other Subnets' statuses record: they hold
	// their ports also while the SwitchVLAN does not exist.
	records []subnetRecord
	// subnets are all Subnets: an attachment another Subnet asks for, but
	// has not recorded yet, is that Subnet's claim when it precedes.
	subnets []api.Subnet
}

// subnetRecord is one switch's entry of a Subnet's member record.
type subnetRecord struct {
	subnet  types.UID
	name    string
	sw      string
	members []api.SwitchVLANMember
}

// portClaim is the object that asks for a port, and how.
type portClaim struct {
	// owner is the Subnet or External that asks for the port.
	owner client.Object
	// runs is whether the owner has recorded device objects (see precedes).
	runs bool
	// vpc is the owner's VPC.
	vpc string
	// untagged is whether the port would be an untagged VLAN member
	// (Subnet); routed whether it would become a routed port (External).
	untagged, routed bool
	// adopt is set when the port is already in the owner's own SwitchVLAN,
	// written by a version without member records, and an attachment of the
	// owner asks for it: recording it changes nothing on the switch, so only
	// a claim of another tenant (another VPC's Subnet, a routed port, or
	// another untagged VLAN of the VPC) refuses it, not a VLAN outside the
	// intent layer or a port channel that took the port as well.
	adopt bool
}

func (c *IntentCompiler) portUse(ctx context.Context) (*portUse, error) {
	u := &portUse{vpcOf: map[types.UID]string{}, selects: map[string]map[string]bool{}}
	vlans, err := c.allVLANs(ctx)
	if err != nil {
		return nil, err
	}
	pcs := &api.SwitchPortChannelList{}
	if err := c.reader().List(ctx, pcs); err != nil {
		return nil, err
	}
	l3s := &api.SwitchL3InterfaceList{}
	if err := c.reader().List(ctx, l3s); err != nil {
		return nil, err
	}
	subnets, err := c.allSubnets(ctx)
	if err != nil {
		return nil, err
	}
	index, err := c.intentIndex(ctx)
	if err != nil {
		return nil, err
	}
	vpcs := &api.VPCList{}
	if err := c.List(ctx, vpcs); err != nil {
		return nil, err
	}
	switches := &api.SwitchList{}
	if err := c.List(ctx, switches); err != nil {
		return nil, err
	}
	for i := range vpcs.Items {
		v := &vpcs.Items[i]
		sel, err := metav1.LabelSelectorAsSelector(&v.Spec.SwitchSelector)
		if err != nil || sel.Empty() || !v.DeletionTimestamp.IsZero() {
			continue
		}
		u.selects[v.Name] = map[string]bool{}
		for j := range switches.Items {
			if sw := &switches.Items[j]; sw.DeletionTimestamp.IsZero() && sel.Matches(labels.Set(sw.Labels)) {
				u.selects[v.Name][sw.Name] = true
			}
		}
	}
	u.vlans, u.pcs, u.l3s, u.subnets, u.index = vlans, pcs.Items, l3s.Items, subnets, index
	u.indexBySwitch()
	for i := range subnets {
		s := &subnets[i]
		u.vpcOf[s.UID] = s.Spec.VPC
		for _, e := range s.Status.VLANMembers {
			u.records = append(u.records, subnetRecord{subnet: s.UID, name: s.Name, sw: e.Switch, members: e.Members})
		}
	}
	return u, nil
}

// indexBySwitch indexes the SwitchVLANs by switch, so that a port check
// looks only at the switch's own.
func (u *portUse) indexBySwitch() {
	u.vlansOn = map[string][]int{}
	for i := range u.vlans {
		sw := u.vlans[i].Spec.SwitchRef.Name
		u.vlansOn[sw] = append(u.vlansOn[sw], i)
	}
}

// routes reports whether the External's status records a routed interface
// named port on the switch as its product (and the object still is one).
func (u *portUse) routes(ext *api.External, sw, port string) bool {
	for i := range u.l3s {
		l3 := &u.l3s[i]
		if provenBy(&ext.Status, l3) && l3.Spec.SwitchRef.Name == sw && l3.Spec.Name == port {
			return true
		}
	}
	return false
}

// conflict says why a port of a switch cannot be given to the claim's owner,
// or "". An object that the owner's status records as its product is
// ignored; every other object counts, whatever its owner references say. A
// SwitchVLAN is another Subnet's (and of that Subnet's VPC) only when that
// Subnet's status records it.
//
// Besides device objects and other Subnets' member records, an attachment
// that another Subnet asks for counts when that Subnet precedes the owner
// (precedes: one with device objects before one without, then the older, then
// the lower UID) and could get it at all (its VPC selects the switch), so
// that a port two tenants ask for at the same time goes to exactly one of
// them, whichever is reconciled first: the port is recorded by the Subnet
// that precedes, and its record then refuses it to every other. An
// attachment a Subnet can never get (its VPC does not select the switch)
// blocks nobody.
//
//nolint:gocyclo // One case per kind of use.
func (u *portUse) conflict(claim portClaim, sw, port string) string {
	owner := claim.owner.GetUID()
	for i := range u.l3s {
		l3 := &u.l3s[i]
		if u.index.owns(owner, l3) || l3.Spec.SwitchRef.Name != sw || l3.Spec.Name != port {
			continue
		}
		return fmt.Sprintf("%s is a routed interface (SwitchL3Interface %s)", port, l3.Name)
	}
	for i := range u.pcs {
		pc := &u.pcs[i]
		if !claim.adopt && pc.Spec.SwitchRef.Name == sw && slices.Contains(pc.Spec.Members, port) {
			return fmt.Sprintf("%s is a member of %s (SwitchPortChannel %s)", port, pc.Spec.Name, pc.Name)
		}
	}
	for _, i := range u.vlansOn[sw] {
		v := &u.vlans[i]
		if v.Spec.SwitchRef.Name != sw || u.index.owns(owner, v) {
			continue
		}
		o, intent := u.index.owner(v)
		for _, m := range v.Spec.Members {
			if m.InterfaceName != port {
				continue
			}
			switch {
			case claim.routed:
				return fmt.Sprintf("%s is a member of VLAN %d (SwitchVLAN %s)", port, v.Spec.VLANID, v.Name)
			case !intent || o.kind != intentKindSubnet:
				if !claim.adopt {
					return fmt.Sprintf("%s is a member of VLAN %d (SwitchVLAN %s), which the intent layer does not manage", port, v.Spec.VLANID, v.Name)
				}
			case o.vpc != claim.vpc:
				return fmt.Sprintf("%s is a member of VLAN %d (SwitchVLAN %s) of another VPC", port, v.Spec.VLANID, v.Name)
			case claim.untagged && m.TaggingMode == "untagged":
				return fmt.Sprintf("%s is already the untagged member of VLAN %d (SwitchVLAN %s)", port, v.Spec.VLANID, v.Name)
			}
		}
	}
	for _, rec := range u.records {
		if rec.subnet == owner || rec.sw != sw {
			continue
		}
		for _, m := range rec.members {
			if m.InterfaceName != port {
				continue
			}
			switch {
			case claim.routed:
				return fmt.Sprintf("%s is a member of the VLAN of Subnet %s on switch %s", port, rec.name, sw)
			case u.vpcOf[rec.subnet] != claim.vpc:
				return fmt.Sprintf("%s is a member of the VLAN of Subnet %s of another VPC on switch %s", port, rec.name, sw)
			case claim.untagged && m.TaggingMode == "untagged":
				return fmt.Sprintf("%s is already the untagged member of the VLAN of Subnet %s on switch %s", port, rec.name, sw)
			}
		}
	}
	for i := range u.subnets {
		o := &u.subnets[i]
		if o.UID == owner || !o.DeletionTimestamp.IsZero() || !precedes(o, claim.owner, runs(&o.Status.IntentStatus), claim.runs) {
			continue
		}
		for _, a := range o.Spec.Attachments {
			if a.Switch != sw || a.InterfaceName != port || !u.selects[o.Spec.VPC][sw] {
				continue
			}
			switch {
			case claim.routed:
				return fmt.Sprintf("Subnet %s, which precedes, asks for %s on switch %s", o.Name, port, sw)
			case o.Spec.VPC != claim.vpc:
				return fmt.Sprintf("Subnet %s of another VPC, which precedes, asks for %s on switch %s", o.Name, port, sw)
			case claim.untagged && !a.Tagged:
				return fmt.Sprintf("Subnet %s, which precedes, asks for %s on switch %s untagged", o.Name, port, sw)
			}
		}
	}
	return ""
}

// memberDecision is what checkMembers decided for the Subnet's SwitchVLANs.
type memberDecision struct {
	// members are the members of the Subnet's SwitchVLAN per switch of the
	// VPC.
	members map[string][]api.SwitchVLANMember
	// record are the members to record per switch before any SwitchVLAN
	// carries them (see SubnetStatus.VLANMembers).
	record map[string][]api.SwitchVLANMember
	// gone are the recorded ports per switch that are proven to be off the
	// switch (memberGone) and leave the record.
	gone map[string]map[string]bool
	// reclaim maps switches to the released SwitchVLAN to take back there,
	// in its verified resourceVersion.
	reclaim map[string]reclaimRef
	// keep are switches whose products stay exactly as they are, because
	// their SwitchVLAN has members that cannot be verified.
	keep map[string]bool
}

// Bounds of a Subnet's member record (SubnetStatus.VLANMembers), so that the
// status, which also holds the released VLANs, stays far below the size limit
// of an object: a record that the API server refused would stop the Subnet
// from ever recording a port again. A new attachment beyond them is left out
// and reported; recorded ports are never dropped.
var (
	maxRecordedMembersPerSwitch = 512  // the CRD's limit per entry
	maxRecordedMembers          = 4096 // about 250 KiB of status
)

// legacyRecord reports whether the Subnet's status was written by a version
// that did not record members: it lists device objects (status.deviceObjects,
// written only by the manager), and this version has not marked it
// (VLANMembersRecorded). This version marks the status at its first write
// when it lists no device objects yet, so a new Subnet never is one, also
// when its products on a switch are kept unchanged and its status lists
// objects that claim to be them; a Subnet that ran before the upgrade is one
// until its members are recorded on every switch. Only a switch that its
// member record does not list is treated as written by that version: the
// version just before this one recorded members as well.
func legacyRecord(subnet *api.Subnet) bool {
	return !subnet.Status.VLANMembersRecorded && len(subnet.Status.DeviceObjects) > 0
}

// listedVLANs are the SwitchVLANs the Subnet's status lists as its products.
func listedVLANs(subnet *api.Subnet) map[string]bool {
	listed := map[string]bool{}
	for _, d := range subnet.Status.DeviceObjects {
		if d.Kind == productDeviceKind(compileKindVLAN) {
			listed[d.Name] = true
		}
	}
	return listed
}

// checkMembers decides the members of the Subnet's SwitchVLANs.
//
// The members of the Subnet's SwitchVLAN on a switch are the members its
// status records (SubnetStatus.VLANMembers), which must stay held because
// the per-kind VLAN write path cannot remove a member or change its tagging
// mode, plus the attachments its spec asks for that pass the check of a new
// attachment. With DeliverThroughSwitchConfig a recorded member that no
// attachment asks for leaves the SwitchVLAN, and the record, which keeps the
// port from every other tenant, once it is proven to be off the switch
// (memberGone). A new tagging mode is added after that.
// Nothing is learned from a SwitchVLAN: a member of the Subnet's own
// SwitchVLAN (by its status) that the status does not record was not put
// there by the intent compiler; it stays only when an attachment asks for it
// and it passes the check, and is otherwise removed from the SwitchVLAN and
// reported. Objects that claim to be the Subnet's product but are not by its
// status never get here: their switch is frozen (frozenSwitches).
//
// The one exception is the upgrade path: for a status written by a version
// without member records (legacyRecord), the members of a SwitchVLAN that
// such a status lists, on a switch it does not record yet, are recorded when
// an attachment of the Subnet asks for each, unless another tenant claims the
// port (see portClaim.adopt). If one does, or a member is one no attachment
// asks for (for example an attachment removed before the upgrade, which the
// VLAN write path left on the switch), the switch's products are kept exactly
// as they are and reported, never guessed at. The evidence is the status that
// the earlier manager wrote, never the SwitchVLAN.
//
// A new attachment is left out when its port something else on the switch
// uses: another VPC's or a foreign VLAN, a port channel, a routed interface,
// the untagged VLAN of another Subnet, the record of another Subnet, or an
// attachment of another Subnet that precedes (see portUse.conflict).
//
// candidates are released SwitchVLANs, by switch, that the Subnet may take
// back as far as their identity goes (see reclaimCandidates). One is taken
// back only when no other object uses one of its ports in a way that would
// refuse that port as a new attachment; then its members (as its status
// recorded them at the release) are the Subnet's current members on that
// switch. The SwitchVLANs to take back are returned with their verified
// resourceVersion.
//
//nolint:gocyclo // Recorded members, legacy records, take-backs and new attachments per switch.
func (r *SubnetReconciler) checkMembers(ctx context.Context, subnet *api.Subnet, vpc *api.VPC, switches []string, desired map[string][]api.SwitchVLANMember,
	candidates map[string]*api.SwitchVLAN) (*memberDecision, []intentProblem, error) {
	use, err := r.portUse(ctx)
	if err != nil {
		return nil, nil, err
	}
	claim := func(untagged, adopt bool) portClaim {
		return portClaim{owner: subnet, runs: runs(&subnet.Status.IntentStatus), vpc: vpc.Name, untagged: untagged, adopt: adopt}
	}
	recorded := recordedVLANMembers(subnet)
	current := map[string]map[string]string{}
	for sw, members := range recorded {
		current[sw] = map[string]string{}
		for _, m := range members {
			current[sw][m.InterfaceName] = m.TaggingMode
		}
	}
	legacy, listed := legacyRecord(subnet), listedVLANs(subnet)
	// A recorded port that no attachment asks for (in its tagging mode)
	// leaves the record only once it is proven to be off the switch.
	gone := map[string]map[string]bool{}
	if r.DeliverThroughSwitchConfig {
		own := map[string]*api.SwitchVLAN{}
		for i := range use.vlans {
			if v := &use.vlans[i]; provenBy(&subnet.Status.IntentStatus, v) && v.Spec.VLANID == subnet.Status.VLANID {
				own[v.Spec.SwitchRef.Name] = v
			}
		}
		for sw, members := range current {
			for port, mode := range members {
				if slices.Contains(switches, sw) && !slices.Contains(desired[sw], api.SwitchVLANMember{InterfaceName: port, TaggingMode: mode}) && memberGone(own[sw], port) {
					if gone[sw] == nil {
						gone[sw] = map[string]bool{}
					}
					gone[sw][port] = true
					delete(members, port)
				}
			}
		}
	}
	keep := map[string]bool{}
	var problems []intentProblem
	freeze := func(sw, why string) {
		keep[sw] = true
		problems = append(problems, intentProblem{intentReasonConflict, why + fmt.Sprintf("; the Subnet's products on switch %s are kept unchanged", sw)})
	}
	adopt := func(sw string, members []api.SwitchVLANMember) {
		if current[sw] == nil {
			current[sw] = map[string]string{}
		}
		for _, m := range members {
			current[sw][m.InterfaceName] = m.TaggingMode
		}
	}
	for i := range use.vlans {
		v := &use.vlans[i]
		sw := v.Spec.SwitchRef.Name
		if !provenBy(&subnet.Status.IntentStatus, v) {
			continue
		}
		var unrecorded []api.SwitchVLANMember
		for _, m := range v.Spec.Members {
			if mode, ok := current[sw][m.InterfaceName]; !ok || mode != m.TaggingMode {
				unrecorded = append(unrecorded, m)
			}
		}
		if len(unrecorded) == 0 {
			continue
		}
		if _, swRecorded := recorded[sw]; legacy && listed[v.Name] && !swRecorded {
			var notAsked []string
			reason := ""
			for _, m := range unrecorded {
				if !slices.Contains(desired[sw], m) {
					notAsked = append(notAsked, fmt.Sprintf("%s (%s)", m.InterfaceName, m.TaggingMode))
				} else if reason == "" {
					reason = use.conflict(claim(m.TaggingMode == "untagged", true), sw, m.InterfaceName)
				}
			}
			if len(notAsked) > 0 || reason != "" {
				why := reason
				if len(notAsked) > 0 {
					why = fmt.Sprintf("no attachment of the Subnet asks for %s", strings.Join(notAsked, ", "))
					if reason != "" {
						why += ", and " + reason
					}
				}
				freeze(sw, fmt.Sprintf("SwitchVLAN %s was written by a version that did not record its members, and %s; add an attachment for each port that is the Subnet's, "+
					"or remove the ports that are not from the switch and from the SwitchVLAN", v.Name, why))
				continue
			}
			adopt(sw, unrecorded)
			continue
		}
		for _, m := range unrecorded {
			if !slices.Contains(desired[sw], m) {
				problems = append(problems, intentProblem{intentReasonConflict, fmt.Sprintf(
					"member %s (%s) of SwitchVLAN %s was not put there by the intent compiler and no attachment asks for it; it is removed (if it reached the switch, remove it there too)",
					m.InterfaceName, m.TaggingMode, v.Name)})
			}
		}
	}
	reclaim := map[string]reclaimRef{}
	for _, sw := range sortedStrings(slices.Collect(maps.Keys(candidates))) {
		v := candidates[sw]
		others := use.without(v.Name)
		reason := ""
		for _, m := range v.Spec.Members {
			if reason = others.conflict(claim(m.TaggingMode == "untagged", false), sw, m.InterfaceName); reason != "" {
				break
			}
		}
		if reason != "" {
			problems = append(problems, intentProblem{intentReasonConflict, fmt.Sprintf(
				"SwitchVLAN %s, which this Subnet released, is not taken back: %s; clean up the switch and have it deleted", v.Name, reason)})
			continue
		}
		reclaim[sw] = reclaimRef{name: v.Name, resourceVersion: v.ResourceVersion}
		use = others // the VLAN is the Subnet's again: its ports are not foreign
		if current[sw] == nil {
			current[sw] = map[string]string{}
		}
		// Its members are those the Subnet's status recorded at the release
		// (reclaimRefusal checked that they are unchanged).
		for _, m := range v.Spec.Members {
			if _, ok := current[sw][m.InterfaceName]; !ok {
				current[sw][m.InterfaceName] = m.TaggingMode
			}
		}
	}
	total := 0
	for sw := range current {
		total += len(current[sw])
	}
	out := map[string][]api.SwitchVLANMember{}
	for _, sw := range sortedStrings(slices.Collect(maps.Keys(desired))) {
		for _, m := range desired[sw] {
			if mode, ok := current[sw][m.InterfaceName]; ok {
				if mode != m.TaggingMode && r.DeliverThroughSwitchConfig {
					// Left out of the SwitchVLAN below, and added in the new
					// mode once the old membership is off the switch.
					continue
				}
				if mode != m.TaggingMode {
					problems = append(problems, intentProblem{intentReasonNotRepresentable, fmt.Sprintf(
						"attachment %s/%s: the per-kind VLAN write path cannot change a member's tagging mode; it stays %s", sw, m.InterfaceName, mode)})
					m.TaggingMode = mode
				}
				out[sw] = append(out[sw], m)
				continue
			}
			if keep[sw] {
				continue
			}
			if reason := use.conflict(claim(m.TaggingMode == "untagged", false), sw, m.InterfaceName); reason != "" {
				problems = append(problems, intentProblem{intentReasonConflict, fmt.Sprintf("attachment %s/%s is left out: %s", sw, m.InterfaceName, reason)})
				continue
			}
			if total >= maxRecordedMembers || len(current[sw])+len(out[sw])-countRecorded(current[sw], out[sw]) >= maxRecordedMembersPerSwitch {
				problems = append(problems, intentProblem{intentReasonNotRepresentable, fmt.Sprintf(
					"attachment %s/%s is left out: the Subnet already records %d ports (at most %d per switch and %d in all); delete ports the Subnet no longer uses from the switch, then recreate the Subnet",
					sw, m.InterfaceName, total, maxRecordedMembersPerSwitch, maxRecordedMembers)})
				continue
			}
			total++
			out[sw] = append(out[sw], m)
		}
	}
	record := map[string][]api.SwitchVLANMember{}
	leaving := map[string][]api.SwitchVLANMember{}
	for _, sw := range sortedStrings(slices.Collect(maps.Keys(current))) {
		var held []api.SwitchVLANMember
		for _, port := range sortedStrings(slices.Collect(maps.Keys(current[sw]))) {
			held = append(held, api.SwitchVLANMember{InterfaceName: port, TaggingMode: current[sw][port]})
		}
		if !slices.Contains(switches, sw) {
			// The switch left the VPC: its SwitchVLAN is released, and the
			// record holds its ports until then.
			record[sw] = held
			continue
		}
		inOut := map[string]bool{}
		for _, m := range out[sw] {
			inOut[m.InterfaceName] = true
		}
		for _, m := range held {
			if inOut[m.InterfaceName] {
				continue
			}
			if r.DeliverThroughSwitchConfig {
				leaving[sw] = append(leaving[sw], m)
				problems = append(problems, intentProblem{intentReasonPending, fmt.Sprintf(
					"port %s (%s) is being removed from VLAN %d on switch %s; it stays held by this Subnet until the switch confirms that it is gone. A membership that was on the switch before the operator managed the VLAN is not removed: remove it there",
					m.InterfaceName, m.TaggingMode, subnet.Status.VLANID, sw)})
				continue
			}
			out[sw] = append(out[sw], m)
			problems = append(problems, intentProblem{intentReasonNotRepresentable, fmt.Sprintf(
				"attachment %s/%s was removed, but the per-kind VLAN write path cannot remove a VLAN member: the port stays in VLAN %d on the switch and in its SwitchVLAN", sw, m.InterfaceName, subnet.Status.VLANID)})
		}
		sort.Slice(out[sw], func(i, j int) bool { return out[sw][i].InterfaceName < out[sw][j].InterfaceName })
	}
	for sw, members := range out {
		record[sw] = unionMembers(members, leaving[sw])
	}
	for sw, members := range leaving {
		record[sw] = unionMembers(out[sw], members)
	}
	for sw := range keep {
		delete(out, sw)
		delete(record, sw)
	}
	return &memberDecision{members: out, record: record, gone: gone, reclaim: reclaim, keep: keep}, problems, nil
}

// countRecorded counts the members of out that current records already.
func countRecorded(current map[string]string, out []api.SwitchVLANMember) int {
	n := 0
	for _, m := range out {
		if _, ok := current[m.InterfaceName]; ok {
			n++
		}
	}
	return n
}

// recordMembers records the decided members in the Subnet's status before
// any SwitchVLAN carries them (write-ahead), and an entry for every switch
// whose SwitchVLAN is about to be written, also without members: an entry
// tells that the intent compiler writes that switch's SwitchVLAN. A record
// loses only the ports that are proven to be off the switch
// (memberDecision.gone); pruneVLANMembers drops it once another object holds
// the ports.
func (r *SubnetReconciler) recordMembers(ctx context.Context, subnet *api.Subnet, owner *intentOwner, decision *memberDecision, desired []intentProduct, keepOn map[string]bool) error {
	record := map[string][]api.SwitchVLANMember{}
	for sw, members := range owner.recorded {
		record[sw] = slices.Clone(members)
		if !keepOn[sw] {
			record[sw] = slices.DeleteFunc(record[sw], func(m api.SwitchVLANMember) bool { return decision.gone[sw][m.InterfaceName] })
		}
	}
	for sw, members := range decision.record {
		if !keepOn[sw] {
			record[sw] = unionMembers(record[sw], members)
		}
	}
	for _, p := range desired {
		if v, ok := p.object.(*api.SwitchVLAN); ok {
			record[p.sw] = unionMembers(record[p.sw], v.Spec.Members)
		}
	}
	owner.recorded = record
	list := vlanMembersList(record)
	if equality.Semantic.DeepEqual(list, subnet.Status.VLANMembers) {
		return nil
	}
	subnet.Status.VLANMembers = list
	if !legacyRecord(subnet) {
		subnet.Status.VLANMembersRecorded = true
	}
	if err := r.Status().Update(ctx, subnet); err != nil {
		return fmt.Errorf("record the members of the Subnet's SwitchVLANs: %w", err)
	}
	return nil
}

// releaseDeletedVLANs lets the Subnet's SwitchVLANs (by its status) that are
// being deleted go, once recordMembers has recorded the members the Subnet
// keeps: the record holds them and the SwitchVLAN is written again from it
// while the switch is in the VPC. Members it did not record were not the
// Subnet's. A SwitchVLAN on a switch whose products are kept unchanged keeps
// its finalizer.
func (r *SubnetReconciler) releaseDeletedVLANs(ctx context.Context, owner intentOwner, keepOn map[string]bool) error {
	vlans, err := r.allVLANs(ctx)
	if err != nil {
		return err
	}
	for i := range vlans {
		v := &vlans[i]
		if !provenBy(owner.status, v) || v.DeletionTimestamp.IsZero() || keepOn[v.Spec.SwitchRef.Name] {
			continue
		}
		if err := r.dropVLANFinalizer(ctx, v); err != nil {
			return fmt.Errorf("remove the finalizer of SwitchVLAN %s: %w", v.Name, err)
		}
	}
	return nil
}

// pruneVLANMembers returns the member record without the switches whose
// ports something else holds now: a released SwitchVLAN that the Subnet's
// status records with at least the recorded members. A switch whose
// SwitchVLAN the Subnet has, or whose products are kept, keeps its entry; an
// entry without members and without SwitchVLAN is dropped.
func pruneVLANMembers(record map[string][]api.SwitchVLANMember, results []writeResult, released []api.SubnetReleasedVLAN, keepOn map[string]bool) map[string][]api.SwitchVLANMember {
	out := map[string][]api.SwitchVLANMember{}
	for sw, members := range record {
		has := keepOn[sw]
		for _, res := range results {
			has = has || (res.product.kind == compileKindVLAN && res.product.sw == sw && res.current != nil)
		}
		if has {
			out[sw] = members
			continue
		}
		covered := false
		for _, rel := range released {
			covered = covered || (rel.Switch == sw && containsMembers(rel.Members, members))
		}
		if !covered && len(members) > 0 {
			out[sw] = members
		}
	}
	return out
}

// without returns the port use without the SwitchVLAN of that name.
func (u *portUse) without(name string) *portUse {
	out := *u
	out.vlans = nil
	for i := range u.vlans {
		if u.vlans[i].Name != name {
			out.vlans = append(out.vlans, u.vlans[i])
		}
	}
	out.indexBySwitch()
	return &out
}

// withoutL3 returns the port use without the SwitchL3Interface with the UID.
func (u *portUse) withoutL3(uid types.UID) *portUse {
	out := *u
	out.l3s = nil
	for i := range u.l3s {
		if u.l3s[i].UID != uid {
			out.l3s = append(out.l3s, u.l3s[i])
		}
	}
	return &out
}

// reclaimCandidates returns, by switch, the released SwitchVLANs that the
// Subnet's status records as released (status.releasedVLANs, by name and UID)
// on the given switches and that reclaimRefusal accepts. A recorded one that
// is refused is reported.
func (r *SubnetReconciler) reclaimCandidates(ctx context.Context, subnet *api.Subnet, switches []string) (map[string]*api.SwitchVLAN, []intentProblem, error) {
	if len(subnet.Status.ReleasedVLANs) == 0 {
		return nil, nil, nil
	}
	list := &api.SwitchVLANList{}
	if err := r.reader().List(ctx, list); err != nil {
		return nil, nil, err
	}
	byName := map[string]*api.SwitchVLAN{}
	for i := range list.Items {
		byName[list.Items[i].Name] = &list.Items[i]
	}
	out := map[string]*api.SwitchVLAN{}
	var problems []intentProblem
	for _, rec := range subnet.Status.ReleasedVLANs {
		v := byName[rec.Name]
		if v == nil || metav1.GetControllerOf(v) != nil || !slices.Contains(switches, rec.Switch) || out[rec.Switch] != nil {
			// Gone, or not released (a release that was recorded but did
			// not happen).
			continue
		}
		if reason := reclaimRefusal(subnet, rec.Switch, v); reason != "" {
			if strings.HasPrefix(v.Annotations[IntentReleasedByAnnotation], intentKindSubnet+"/"+subnet.Name+"/") {
				problems = append(problems, intentProblem{intentReasonConflict, fmt.Sprintf("SwitchVLAN %s is not taken back: %s", v.Name, reason)})
			}
			continue
		}
		out[rec.Switch] = v
	}
	return out, problems, nil
}

// releasedRecords returns the Subnet's records of released SwitchVLANs
// (including those recorded during this reconcile, see releaseVLAN), keeping
// only records whose object still exists (same UID) and is released (no
// controller). A SwitchVLAN that was taken back or deleted, or whose release
// was recorded but did not happen, loses its record.
func (r *SubnetReconciler) releasedRecords(ctx context.Context, subnet *api.Subnet) ([]api.SubnetReleasedVLAN, error) {
	if len(subnet.Status.ReleasedVLANs) == 0 {
		return nil, nil
	}
	records := map[string]api.SubnetReleasedVLAN{}
	for _, rec := range subnet.Status.ReleasedVLANs {
		records[rec.Name] = rec
	}
	list := &api.SwitchVLANList{}
	if err := r.reader().List(ctx, list); err != nil {
		return nil, err
	}
	var out []api.SubnetReleasedVLAN
	for i := range list.Items {
		v := &list.Items[i]
		if rec, ok := records[v.Name]; ok && rec.UID == v.UID && metav1.GetControllerOf(v) == nil {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// tunnels returns the single managed VXLAN tunnel of each switch, and the
// number of managed tunnels of each switch.
func (c *IntentCompiler) tunnels(ctx context.Context) (map[string]*api.SwitchVXLANTunnel, map[string]int, error) {
	list := &api.SwitchVXLANTunnelList{}
	if err := c.List(ctx, list); err != nil {
		return nil, nil, err
	}
	count := map[string]int{}
	out := map[string]*api.SwitchVXLANTunnel{}
	for i := range list.Items {
		t := &list.Items[i]
		if t.Spec.ManagementPolicy != api.NetworkManagementPolicyManage || !t.DeletionTimestamp.IsZero() {
			continue
		}
		count[t.Spec.SwitchRef.Name]++
		out[t.Spec.SwitchRef.Name] = t
	}
	for sw, n := range count {
		if n != 1 {
			delete(out, sw)
		}
	}
	return out, count, nil
}

// allocate returns the Subnet's VLAN ID, VNI and route target for the
// values its status does not record yet: each the lowest free one, not
// recorded by another Subnet and not used by any device object (whoever
// created it), except the Subnet's own products by its status.
//
// A Subnet whose status was lost (for example restored from a backup without
// status) still has its device objects on the switches, but nothing proves
// that they are its products: their values are never re-learned. They count
// as used, so the Subnet gets new values, and the switches where objects
// claim to be its products are frozen for it (frozenSwitches) until they are
// gone. See "A lost status" in docs/usage/intent.md.
func (r *SubnetReconciler) allocate(ctx context.Context, subnet *api.Subnet) (vlan, vni uint32, rt api.RouteIdentifier, err error) {
	list := &api.SubnetList{}
	if err := r.reader().List(ctx, list); err != nil {
		return 0, 0, "", err
	}
	usedVLAN, usedVNI, usedRT := map[uint32]bool{}, map[uint32]bool{}, map[api.RouteIdentifier]bool{}
	for i := range list.Items {
		s := &list.Items[i]
		if s.UID != subnet.UID {
			usedVLAN[s.Status.VLANID], usedVNI[s.Status.VNI], usedRT[s.Status.RouteTarget] = true, true, true
		}
	}
	devices, err := r.deviceValues(ctx, &subnet.Status.IntentStatus)
	if err != nil {
		return 0, 0, "", err
	}
	vlan = subnet.Status.VLANID
	if vlan == 0 {
		for v := r.VLANMin; v <= r.VLANMax; v++ {
			if !usedVLAN[v] && !devices.vlans[v] {
				vlan = v
				break
			}
		}
	}
	vni, rt = subnet.Status.VNI, subnet.Status.RouteTarget
	if vni == 0 {
		for v := r.VNIMin; v <= r.VNIMax; v++ {
			candidate := api.RouteIdentifier(fmt.Sprintf("%d:%d", r.RouteTargetASN, v))
			if !usedVNI[v] && !devices.vnis[v] && !usedRT[candidate] && !devices.rts[candidate] {
				vni, rt = v, candidate
				break
			}
		}
	}
	if rt == "" && vni != 0 {
		rt = api.RouteIdentifier(fmt.Sprintf("%d:%d", r.RouteTargetASN, vni))
	}
	return vlan, vni, rt, nil
}

// duplicate reports a Subnet that records the same VLAN, VNI or route
// target and keeps it against this one (subnetPrecedes). Allocation never
// hands out a value another Subnet records, and a re-learned value is
// refused when one does, so this only happens when status was restored or
// edited.
func (r *SubnetReconciler) duplicate(ctx context.Context, subnet *api.Subnet) (string, error) {
	subnets, err := r.allSubnets(ctx)
	if err != nil {
		return "", err
	}
	return subnetDuplicate(subnets, subnet), nil
}

// subnetDuplicate is duplicate on a list of Subnets.
func subnetDuplicate(subnets []api.Subnet, subnet *api.Subnet) string {
	for i := range subnets {
		o := &subnets[i]
		if o.UID == subnet.UID || !subnetPrecedes(o, subnet) {
			continue
		}
		if sharesAllocation(o, subnet) {
			return fmt.Sprintf("VLAN %d, VNI %d or route target %s is also recorded by Subnet %s, which keeps it (it has device objects and this Subnet has none, or it is older)",
				subnet.Status.VLANID, subnet.Status.VNI, subnet.Status.RouteTarget, o.Name)
		}
	}
	return ""
}

// sharesAllocation reports whether two Subnets record a common value.
func sharesAllocation(a, b *api.Subnet) bool {
	return (a.Status.VLANID != 0 && a.Status.VLANID == b.Status.VLANID) || (a.Status.VNI != 0 && a.Status.VNI == b.Status.VNI) ||
		(a.Status.RouteTarget != "" && a.Status.RouteTarget == b.Status.RouteTarget)
}

// subnetPrecedes reports whether Subnet a keeps a contested value or prefix
// against b (see precedes): a Subnet with device objects is never refused in
// favour of one without, so an existing allocation that runs is never
// displaced by another Subnet that records the same values later.
func subnetPrecedes(a, b *api.Subnet) bool {
	return precedes(a, b, runs(&a.Status.IntentStatus), runs(&b.Status.IntentStatus))
}

// subnetsSharing returns the other Subnets whose decision may depend on
// subnet: those that record one of its values or, in the same VPC, have an
// overlapping prefix, in name order.
func subnetsSharing(subnets []api.Subnet, subnet *api.Subnet) []reconcile.Request {
	prefix, prefixErr := netip.ParsePrefix(string(subnet.Spec.Prefix))
	var reqs []reconcile.Request
	for i := range subnets {
		o := &subnets[i]
		if o.UID == subnet.UID {
			continue
		}
		overlaps := false
		if other, err := netip.ParsePrefix(string(o.Spec.Prefix)); err == nil && prefixErr == nil && o.Spec.VPC == subnet.Spec.VPC {
			overlaps = other.Overlaps(prefix)
		}
		if overlaps || sharesAllocation(o, subnet) {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKey{Name: o.Name}})
		}
	}
	sort.Slice(reqs, func(i, j int) bool { return reqs[i].Name < reqs[j].Name })
	return reqs
}

// subnetRefused reports whether the intent layer refuses the whole Subnet:
// it has no complete allocation (none free, or its lost status could not be
// re-learned), or another Subnet that keeps them (subnetPrecedes) records
// the same values or has an overlapping prefix in the same VPC. These depend
// only on what the Subnets' specs and statuses record (allocations, recorded
// device objects) and their ages, never on the live state of switches or
// device objects, so a Subnet that is not refused stays so while it is
// transiently not compiled, and a newcomer never makes a running Subnet
// refused.
func subnetRefused(subnets []api.Subnet, subnet *api.Subnet) bool {
	if subnet.Status.VLANID == 0 || subnet.Status.VNI == 0 || subnet.Status.RouteTarget == "" {
		return true
	}
	return subnetDuplicate(subnets, subnet) != "" || subnetOverlap(subnets, subnet) != ""
}

// ---------------------------------------------------------------------------
// External

// ExternalReconciler compiles Externals.
type ExternalReconciler struct{ *IntentCompiler }

var externalProductKinds = []string{"L3Interface", "BGP", "BGPPeer"}

//nolint:gocyclo // Dependencies, duplicates and one product set.
func (r *ExternalReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r.ports.Lock()
	defer r.ports.Unlock()
	ext := &api.External{}
	if err := r.Get(ctx, req.NamespacedName, ext); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !ext.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	owner := intentOwner{kind: intentKindExternal, obj: ext, status: ext.Status.DeepCopy(), recordCreation: r.creationRecorder(ext, &ext.Status)}
	ctx = withReconcileReads(ctx)
	var problems []intentProblem
	var desired []intentProduct
	sw := ext.Spec.Switch
	vpc := &api.VPC{}
	keep := false
	err := r.Get(ctx, client.ObjectKey{Name: ext.Spec.VPC}, vpc)
	switch {
	case apierrors.IsNotFound(err):
		problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf("VPC %s does not exist", ext.Spec.VPC)})
	case err != nil:
		return ctrl.Result{}, err
	case !vpc.DeletionTimestamp.IsZero():
		problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf("VPC %s is being deleted", ext.Spec.VPC)})
	case vpc.Status.VRF == "":
		problems = append(problems, intentProblem{intentReasonPending, fmt.Sprintf("VPC %s has no VRF yet", ext.Spec.VPC)})
		keep = true
	default:
		switches, err := r.selectedSwitches(ctx, vpc)
		if err != nil {
			problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf("VPC %s: %v", vpc.Name, err)})
			keep = true
			break
		}
		if !containsString(switches, sw) {
			problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf("switch %s is not selected by VPC %s", sw, vpc.Name)})
			break
		}
		if !vpcRecordsVRF(vpc, sw) {
			// The VRF the External's interface, BGP instance and peer are in
			// is not (yet) the VPC's on the switch: not created yet, or the
			// switch is frozen for the VPC (after a lost status the VPC has a
			// new VRF name, and the old VRF stays there). The External stays
			// as it is rather than being moved into a VRF that does not exist
			// on the switch.
			problems = append(problems, intentProblem{intentReasonPending, fmt.Sprintf(
				"VPC %s's status records no SwitchVRF on switch %s (not created yet, or the switch is frozen for the VPC); the External's device objects are kept unchanged", vpc.Name, sw)})
			keep = true
			break
		}
		if dup, err := r.duplicate(ctx, ext); err != nil {
			return ctrl.Result{}, err
		} else if dup != "" {
			problems = append(problems, intentProblem{intentReasonConflict, dup})
			break
		}
		use, err := r.portUse(ctx)
		if err != nil {
			return ctrl.Result{}, err
		}
		// Checked only before the routed port exists (the External's status
		// records it as its product): the first claim stays. A routed
		// interface that merely names the External as its controller is no
		// such evidence.
		if !use.routes(ext, sw, ext.Spec.InterfaceName) {
			claimUse := use
			if l3 := r.unrecordedRoute(owner, use, sw, ext.Spec.InterfaceName); l3 != nil {
				// The External's own routed interface on the port, which its
				// status does not record: it is taken below and does not
				// refuse the port; everything else still does.
				claimUse = use.withoutL3(l3.UID)
			}
			if reason := claimUse.conflict(portClaim{owner: ext, runs: runs(&ext.Status), vpc: vpc.Name, routed: true}, sw, ext.Spec.InterfaceName); reason != "" {
				problems = append(problems, intentProblem{intentReasonConflict, reason})
				break
			}
		}
		underlay, err := r.defaultBGP(ctx, sw, use.index)
		if err != nil {
			return ctrl.Result{}, err
		}
		if underlay == nil {
			problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf("switch %s has no single managed default-VRF SwitchBGP to take the ASN and router ID from", sw)})
			keep = true
			break
		}
		prefixes, err := r.vpcPrefixes(ctx, vpc.Name)
		if err != nil {
			return ctrl.Result{}, err
		}
		if len(prefixes) > 256 {
			problems = append(problems, intentProblem{intentReasonNotRepresentable, fmt.Sprintf("VPC %s has %d Subnet prefixes; a SwitchBGP advertises at most 256", vpc.Name, len(prefixes))})
			keep = true
			break
		}
		local, err := netip.ParsePrefix(string(ext.Spec.Address))
		if err != nil {
			problems = append(problems, intentProblem{intentReasonInvalid, fmt.Sprintf("address %q is not an interface address", ext.Spec.Address)})
			keep = true
			break
		}
		family := "ipv4Unicast"
		if local.Addr().Is6() {
			family = "ipv6Unicast"
		}
		vrf := api.NetworkVRFName(vpc.Status.VRF)
		name := externalProductName(ext.Name)
		l3 := r.newProduct(owner, "L3Interface", sw, name)
		l3.object.(*api.SwitchL3Interface).Spec = api.SwitchL3InterfaceSpec{
			NetworkResourceSpec: manageOn(sw), Name: ext.Spec.InterfaceName, VRF: vrf, Addresses: []api.NetworkInterfaceAddress{ext.Spec.Address},
		}
		bgp := r.newProduct(owner, "BGP", sw, name)
		bgp.object.(*api.SwitchBGP).Spec = api.SwitchBGPSpec{
			NetworkResourceSpec: manageOn(sw), Mode: "Unified", VRF: vrf, LocalASN: underlay.Spec.LocalASN, RouterID: underlay.Spec.RouterID, Prefixes: prefixes,
		}
		imports := sortedStrings(ext.Spec.ImportPrefixes)
		peer := r.newProduct(owner, "BGPPeer", sw, name)
		peer.object.(*api.SwitchBGPPeer).Spec = api.SwitchBGPPeerSpec{
			NetworkResourceSpec: manageOn(sw), VRF: vrf, Address: ext.Spec.Peer.Address, RemoteASN: ext.Spec.Peer.ASN,
			LocalAddress: api.NetworkIP(local.Addr().String()), AddressFamilies: []string{family}, AdminState: api.AdminStateUp,
			MaxPrefixes: 1000, ImportPrefixes: imports,
		}
		desired = append(desired, l3, bgp, peer)
	}
	var results []writeResult
	var switches []string
	creating := ext.Status.Creating
	if keep {
		results, err = r.currentProducts(ctx, owner, externalProductKinds)
		if err != nil {
			return ctrl.Result{}, err
		}
		switches = ext.Status.Switches
	} else {
		if len(desired) > 0 {
			switches = []string{sw}
		}
		var keepOn map[string]bool
		var frozenProblems, writeProblems []intentProblem
		desired, keepOn, frozenProblems, err = r.freeze(ctx, owner, externalProductKinds, desired)
		if err != nil {
			return ctrl.Result{}, err
		}
		problems = append(problems, frozenProblems...)
		results, creating, writeProblems, err = r.writeProducts(ctx, owner, externalProductKinds, desired, keepOn)
		if err != nil {
			return ctrl.Result{}, err
		}
		problems = append(problems, writeProblems...)
	}
	status := intentStatus(ext.Status, ext.Generation, switches, problems, results)
	status.Creating = slices.Clone(creating)
	r.withPolicyCondition(&status.Conditions, ext.Generation)
	if !equality.Semantic.DeepEqual(&status, &ext.Status) {
		ext.Status = status
		if err := r.Status().Update(ctx, ext); err != nil {
			return ctrl.Result{}, fmt.Errorf("update External status: %w", err)
		}
	}
	return retryAfter(problems), nil
}

// unrecordedRoute returns the External's own SwitchL3Interface on the port
// that its status does not record, or nil: one its write-ahead record
// announces (ownCreation: the status write after its create failed), or,
// with the policy in force, one policyCreated accepts (its record was
// dropped). It is taken by writeProducts and must not refuse the External its
// own port.
func (r *ExternalReconciler) unrecordedRoute(owner intentOwner, use *portUse, sw, port string) *api.SwitchL3Interface {
	for i := range use.l3s {
		l3 := &use.l3s[i]
		if _, other := use.index.owner(l3); other || l3.Spec.SwitchRef.Name != sw || l3.Spec.Name != port {
			continue
		}
		if ownCreation(owner, l3, nil) {
			return l3
		}
		// Its own spec, under the product name: policyCreated checks the
		// identity, and the target is the port.
		p := r.newProduct(owner, "L3Interface", sw, externalProductName(owner.obj.GetName()))
		p.object.(*api.SwitchL3Interface).Spec = *l3.Spec.DeepCopy()
		if r.policyCreated(owner, l3, p) {
			return l3
		}
	}
	return nil
}

// vpcRecordsVRF reports whether the VPC's status records a SwitchVRF on the
// switch as its product.
func vpcRecordsVRF(vpc *api.VPC, sw string) bool {
	return slices.ContainsFunc(vpc.Status.DeviceObjects, func(d api.IntentDeviceObject) bool {
		return d.Kind == productDeviceKind("VRF") && d.Switch == sw
	})
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// duplicate reports an External on the same switch for the same VPC (one
// BGP instance per VRF) or the same interface that keeps it against this one
// (precedes).
func (r *ExternalReconciler) duplicate(ctx context.Context, ext *api.External) (string, error) {
	list := &api.ExternalList{}
	if err := r.reader().List(ctx, list); err != nil {
		return "", err
	}
	return externalDuplicate(list.Items, ext), nil
}

// externalDuplicate is duplicate on a list of Externals. An External with
// device objects is never torn down for one without, whatever their names
// and ages.
func externalDuplicate(externals []api.External, ext *api.External) string {
	for i := range externals {
		o := &externals[i]
		if o.UID == ext.UID || o.Spec.Switch != ext.Spec.Switch || !o.DeletionTimestamp.IsZero() || !precedes(o, ext, runs(&o.Status), runs(&ext.Status)) {
			continue
		}
		if o.Spec.VPC == ext.Spec.VPC {
			return fmt.Sprintf("External %s already connects VPC %s on switch %s", o.Name, ext.Spec.VPC, ext.Spec.Switch)
		}
		if o.Spec.InterfaceName == ext.Spec.InterfaceName {
			return fmt.Sprintf("External %s already uses %s on switch %s", o.Name, ext.Spec.InterfaceName, ext.Spec.Switch)
		}
	}
	return ""
}

// defaultBGP returns the switch's single managed default-VRF SwitchBGP that
// no intent object's status records as its product.
func (r *ExternalReconciler) defaultBGP(ctx context.Context, sw string, index *intentIndex) (*api.SwitchBGP, error) {
	list := &api.SwitchBGPList{}
	if err := r.List(ctx, list); err != nil {
		return nil, err
	}
	var found *api.SwitchBGP
	for i := range list.Items {
		b := &list.Items[i]
		if b.Spec.SwitchRef.Name != sw || (b.Spec.VRF != "" && b.Spec.VRF != "default") || b.Spec.ManagementPolicy != api.NetworkManagementPolicyManage || !b.DeletionTimestamp.IsZero() {
			continue
		}
		if _, ok := index.owner(b); ok {
			continue
		}
		if found != nil {
			return nil, nil
		}
		found = b
	}
	return found, nil
}

// vpcPrefixes returns the canonical prefixes of the VPC's Subnets that the
// intent layer does not refuse (see subnetRefused). A refused Subnet has no
// VLAN on any switch, so its prefix is not advertised. Whether a Subnet is
// compiled at the moment does not matter: a working Subnet whose switch is
// transiently missing a dependency keeps its route.
func (r *ExternalReconciler) vpcPrefixes(ctx context.Context, vpc string) ([]api.NetworkPrefix, error) {
	list := &api.SubnetList{}
	if err := r.List(ctx, list); err != nil {
		return nil, err
	}
	seen := map[api.NetworkPrefix]bool{}
	var out []api.NetworkPrefix
	for i := range list.Items {
		s := &list.Items[i]
		if s.Spec.VPC != vpc || !s.DeletionTimestamp.IsZero() || seen[s.Spec.Prefix] || subnetRefused(list.Items, s) {
			continue
		}
		seen[s.Spec.Prefix] = true
		out = append(out, s.Spec.Prefix)
	}
	return sortedStrings(out), nil
}

// verifySubnetMapping reports whether a SwitchVLANVNI is the product of an
// existing Subnet for the switch: the Subnet named by its controller
// reference exists with that UID, its status records the mapping as its
// SwitchVLANVNI on the switch (by name and UID, see provenBy), the switch is
// one of the Subnet's switches as its status records them, and its VLAN,
// VNI and route targets are those recorded in the Subnet's status. Labels,
// names and owner references can be set by anyone who can create a
// SwitchVLANVNI; the Subnet's status cannot. Only a verified mapping can be
// selected by a mappingSelector.
func verifySubnetMapping(ctx context.Context, reader client.Reader, sw string, m *api.SwitchVLANVNI) (bool, error) {
	if m.Labels[api.IntentKindLabel] != intentKindSubnet || m.Spec.SwitchRef.Name != sw {
		return false, nil
	}
	ref := metav1.GetControllerOf(m)
	if ref == nil || ref.Kind != intentKindSubnet {
		return false, nil
	}
	if gv, err := schema.ParseGroupVersion(ref.APIVersion); err != nil || gv.Group != api.GroupVersion.Group {
		return false, nil
	}
	subnet := &api.Subnet{}
	if err := reader.Get(ctx, client.ObjectKey{Name: ref.Name}, subnet); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, err
	}
	recorded := false
	for _, d := range subnet.Status.DeviceObjects {
		recorded = recorded || (d.Kind == "SwitchVLANVNI" && d.Name == m.Name && d.Switch == sw && (d.UID == m.UID || d.UID == ""))
	}
	rt := []api.RouteIdentifier{subnet.Status.RouteTarget}
	return subnet.UID == ref.UID && recorded && slices.Contains(subnet.Status.Switches, sw) && subnet.Status.VLANID != 0 && subnet.Status.VLANID == m.Spec.VLANID && subnet.Status.VNI == m.Spec.VNI &&
		slices.Equal(m.Spec.ImportRouteTargets, rt) && slices.Equal(m.Spec.ExportRouteTargets, rt), nil
}

// ---------------------------------------------------------------------------
// VPCPeering

// VPCPeeringReconciler validates VPCPeerings. Route leaking between VRFs is
// not in SwitchConfig schema version 1, so it produces nothing.
type VPCPeeringReconciler struct{ *IntentCompiler }

func (r *VPCPeeringReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	peering := &api.VPCPeering{}
	if err := r.Get(ctx, req.NamespacedName, peering); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !peering.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	var problems []intentProblem
	for _, name := range peering.Spec.VPCs {
		vpc := &api.VPC{}
		if err := r.Get(ctx, client.ObjectKey{Name: name}, vpc); err != nil {
			if !apierrors.IsNotFound(err) {
				return ctrl.Result{}, err
			}
			problems = append(problems, intentProblem{intentReasonDependencyMissing, fmt.Sprintf("VPC %s does not exist", name)})
		}
	}
	problems = append(problems, intentProblem{intentReasonNotRepresentable,
		"route leaking between the VRFs of two VPCs (a static route with a next-hop VRF, or BGP VRF route import) is not in SwitchConfig schema version 1; no device objects are produced"})
	status := intentStatus(peering.Status, peering.Generation, nil, problems, nil)
	r.withPolicyCondition(&status.Conditions, peering.Generation)
	if !equality.Semantic.DeepEqual(&status, &peering.Status) {
		peering.Status = status
		if err := r.Status().Update(ctx, peering); err != nil {
			return ctrl.Result{}, fmt.Errorf("update VPCPeering status: %w", err)
		}
	}
	return ctrl.Result{}, nil
}

// ---------------------------------------------------------------------------
// Setup

// intentProductChanged passes the events of a produced device object that
// can change its intent object's decision or status: creation, deletion,
// and updates of the spec (generation), labels, annotations, owner
// references, deletion timestamp, or the Compiled and Applied conditions
// that aggregate reads (status, reason, message, observed generation).
// Other status updates, which the per-kind reconcilers and the delivery
// write often, are dropped.
var intentProductChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		o, n := e.ObjectOld, e.ObjectNew
		if o.GetGeneration() != n.GetGeneration() || !maps.Equal(o.GetLabels(), n.GetLabels()) || !maps.Equal(o.GetAnnotations(), n.GetAnnotations()) ||
			!equality.Semantic.DeepEqual(o.GetOwnerReferences(), n.GetOwnerReferences()) || !o.GetDeletionTimestamp().Equal(n.GetDeletionTimestamp()) {
			return true
		}
		before, after := compileSourceConditions(o), compileSourceConditions(n)
		for _, t := range []string{ConditionCompiled, ConditionApplied} {
			a, b := meta.FindStatusCondition(*before, t), meta.FindStatusCondition(*after, t)
			if (a == nil) != (b == nil) {
				return true
			}
			if a != nil && (a.Status != b.Status || a.Reason != b.Reason || a.Message != b.Message || a.ObservedGeneration != b.ObservedGeneration) {
				return true
			}
		}
		return false
	},
}

// NotifyPolicyChanged re-runs every intent object (see IntentPolicyMonitor).
func (c *IntentCompiler) NotifyPolicyChanged(context.Context) {
	for _, ch := range c.policyNotify {
		select {
		case ch <- event.GenericEvent{Object: &api.VPC{}}:
		default: // one is pending already
		}
	}
}

// SetupWithManager registers the VPC, Subnet, External and VPCPeering
// controllers. Each runs one worker, so allocations of one kind are
// serialized; allocation reads go to the API server, not the cache.
func (c *IntentCompiler) SetupWithManager(mgr ctrl.Manager) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if c.APIReader == nil {
		c.APIReader = mgr.GetAPIReader()
	}
	all := func(list client.ObjectList) handler.EventHandler {
		return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
			if err := c.List(ctx, list); err != nil {
				return nil
			}
			var reqs []reconcile.Request
			_ = meta.EachListItem(list, func(item runtime.Object) error {
				reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKey{Name: item.(client.Object).GetName()}})
				return nil
			})
			return reqs
		})
	}
	byVPC := func(list client.ObjectList, vpcOf func(runtime.Object) string) handler.EventHandler {
		return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			name := obj.GetName()
			if s, ok := obj.(*api.Subnet); ok {
				name = s.Spec.VPC
			}
			if err := c.List(ctx, list); err != nil {
				return nil
			}
			var reqs []reconcile.Request
			_ = meta.EachListItem(list, func(item runtime.Object) error {
				if vpcOf(item) == name {
					reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKey{Name: item.(client.Object).GetName()}})
				}
				return nil
			})
			return reqs
		})
	}
	switchMembership := builder.WithPredicates(predicate.Or(predicate.LabelChangedPredicate{}, predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			return !e.ObjectOld.GetDeletionTimestamp().Equal(e.ObjectNew.GetDeletionTimestamp())
		},
	}))
	// A Subnet with a finalizer must be seen when its deletion starts.
	deletionStarted := predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			return !e.ObjectOld.GetDeletionTimestamp().Equal(e.ObjectNew.GetDeletionTimestamp())
		},
	}
	// An External advertises only Subnets with an allocation, which is
	// recorded in status (no new generation).
	allocationChanged := predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ok1 := e.ObjectOld.(*api.Subnet)
			n, ok2 := e.ObjectNew.(*api.Subnet)
			return ok1 && ok2 && (o.Status.VLANID != n.Status.VLANID || o.Status.VNI != n.Status.VNI || o.Status.RouteTarget != n.Status.RouteTarget)
		},
	}
	// Whether a Subnet keeps a value or prefix depends on the Subnets that
	// record the same value or have an overlapping prefix (subnetDuplicate,
	// subnetOverlap): when one of them records values, gets or loses device
	// objects, or comes or goes, they are reconciled too.
	contestChanged := predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ok1 := e.ObjectOld.(*api.Subnet)
			n, ok2 := e.ObjectNew.(*api.Subnet)
			return !ok1 || !ok2 || o.Status.VLANID != n.Status.VLANID || o.Status.VNI != n.Status.VNI || o.Status.RouteTarget != n.Status.RouteTarget ||
				runs(&o.Status.IntentStatus) != runs(&n.Status.IntentStatus) || o.Spec.Prefix != n.Spec.Prefix || o.Spec.VPC != n.Spec.VPC ||
				!o.DeletionTimestamp.Equal(n.DeletionTimestamp)
		},
	}
	sharing := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		s, ok := obj.(*api.Subnet)
		list := &api.SubnetList{}
		if !ok || c.List(ctx, list) != nil {
			return nil
		}
		return subnetsSharing(list.Items, s)
	})
	// Status-only updates of a product that do not change what the intent
	// object reads do not re-run it (each run lists several kinds cluster-wide
	// from the API server).
	products := builder.WithPredicates(intentProductChanged)
	one := crcontroller.Options{MaxConcurrentReconciles: 1}
	// A change of the policy check (IntentPolicyMonitor) re-runs every
	// intent object, which writes the ProductPolicy condition.
	policyChanged := func(list client.ObjectList) source.TypedSource[reconcile.Request] {
		ch := make(chan event.GenericEvent, 1)
		c.policyNotify = append(c.policyNotify, ch)
		return source.Channel(ch, all(list))
	}
	if err := ctrl.NewControllerManagedBy(mgr).Named("intent-vpc").WithOptions(one).
		For(&api.VPC{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WatchesRawSource(policyChanged(&api.VPCList{})).
		Owns(&api.SwitchVRF{}, products).
		Watches(&api.Switch{}, all(&api.VPCList{}), switchMembership).
		Complete(&VPCReconciler{c}); err != nil {
		return err
	}
	subnetOfVPC := func(o runtime.Object) string { return o.(*api.Subnet).Spec.VPC }
	if err := ctrl.NewControllerManagedBy(mgr).Named("intent-subnet").WithOptions(one).
		For(&api.Subnet{}, builder.WithPredicates(predicate.Or[client.Object](predicate.GenerationChangedPredicate{}, deletionStarted))).
		Owns(&api.SwitchVLAN{}, products).Owns(&api.SwitchVLANVNI{}, products).Owns(&api.SwitchL3Interface{}, products).
		WatchesRawSource(policyChanged(&api.SubnetList{})).
		Watches(&api.VPC{}, byVPC(&api.SubnetList{}, subnetOfVPC)).
		Watches(&api.Subnet{}, sharing, builder.WithPredicates(contestChanged)).
		Watches(&api.Switch{}, all(&api.SubnetList{}), switchMembership).
		Watches(&api.SwitchVXLANTunnel{}, all(&api.SubnetList{}), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(&SubnetReconciler{c}); err != nil {
		return err
	}
	externalOfVPC := func(o runtime.Object) string { return o.(*api.External).Spec.VPC }
	if err := ctrl.NewControllerManagedBy(mgr).Named("intent-external").WithOptions(one).
		For(&api.External{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&api.SwitchL3Interface{}, products).Owns(&api.SwitchBGP{}, products).Owns(&api.SwitchBGPPeer{}, products).
		WatchesRawSource(policyChanged(&api.ExternalList{})).
		Watches(&api.VPC{}, byVPC(&api.ExternalList{}, externalOfVPC)).
		Watches(&api.Subnet{}, byVPC(&api.ExternalList{}, externalOfVPC), builder.WithPredicates(predicate.Or[client.Object](predicate.GenerationChangedPredicate{}, allocationChanged))).
		Watches(&api.Switch{}, all(&api.ExternalList{}), switchMembership).
		Watches(&api.SwitchBGP{}, all(&api.ExternalList{}), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(&ExternalReconciler{c}); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).Named("intent-vpcpeering").WithOptions(one).
		For(&api.VPCPeering{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WatchesRawSource(policyChanged(&api.VPCPeeringList{})).
		Watches(&api.VPC{}, all(&api.VPCPeeringList{})).
		Complete(&VPCPeeringReconciler{c})
}
