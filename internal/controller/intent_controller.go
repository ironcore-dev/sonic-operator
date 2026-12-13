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

// SwitchVLAN members are still written by the per-kind VLAN reconciler,
// which only adds members (reconcile policy Additive) and never deletes a
// VLAN (deletion policy Orphan). A member the intent layer wrote therefore
// stays on the switch until someone removes it there. The intent layer keeps
// such a VLAN visible instead of losing track of it:
//
//   - a member the intent compiler put into a produced SwitchVLAN is never
//     taken out, so that the port cannot be attached to another tenant's
//     Subnet while it is still in this one on the switch. Which members it
//     put there is recorded in the Subnet's status before the SwitchVLAN
//     carries them (SubnetStatus.VLANMembers); a member it did not put there
//     is never kept on trust (see checkMembers). A recorded port is held also
//     while the SwitchVLAN does not exist, and a produced SwitchVLAN carries
//     the finalizer intentVLANFinalizer, so that it cannot disappear before
//     its members are recorded or held by a released SwitchVLAN;
//   - a produced SwitchVLAN with members that is no longer needed (Subnet
//     deleted, switch left the VPC) is released instead of deleted: it loses
//     its owner reference and intent labels, is set to Observe and is
//     annotated. As a device object outside the intent layer it keeps its
//     VLAN ID from being allocated again and its ports from being attached to
//     another Subnet, until an administrator has cleaned up the switch and
//     deletes it.
//   - a released SwitchVLAN is never adopted. The one exception is the
//     Subnet that released it, while it still exists: when the switch is in
//     its VPC again, it takes the SwitchVLAN back, but only when the Subnet's
//     own status (which only the intent compiler writes) records the release
//     of exactly that object (UID), the released-by annotation names the
//     Subnet (name and UID), the VLAN ID, switch, members and Observe policy
//     are unchanged since the release, and no other object has claimed one
//     of its ports in the meantime (see reclaimRefusal and checkMembers).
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
// garbage collector removes them with it. The compiler never changes or
// deletes a device object it did not create, and does not create one whose
// switch target a device object it did not create already claims.
//
// VLAN IDs, VNIs, route targets and VRF names are allocated once, written to
// the intent object's status before any device object refers to them, and
// never changed afterwards: they are stable across manager restarts. Each is
// the lowest free value of its range that no other intent object records,
// no product of another intent object uses, and no device object outside
// the intent layer uses on any switch. A lost status is re-learned from the
// object's own products only when that evidence holds (see relearn and
// relearnVRF).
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

	// ports serializes the Subnet and External reconcilers. Each checks
	// which ports other objects use (read from the API server) and then
	// writes its own products; without a common lock, a Subnet attachment
	// and an External on the same port, reconciled at the same time by
	// their own workers, could both pass the check and the port would end
	// up in two VPCs. The manager runs with leader election, so one process
	// writes at a time.
	ports sync.Mutex

	// ProductPolicyProblem, when set, says why the admission policy that
	// reserves the intent layer's device objects for the manager
	// (config/intent-products) was not found in force at startup (see
	// CheckIntentProductPolicy). Every intent object then reports it in its
	// condition ProductPolicy=False.
	ProductPolicyProblem string
}

// productPolicyCondition is the ProductPolicy condition intent objects
// report, or nil when the policy is in place.
func (c *IntentCompiler) productPolicyCondition(generation int64) *metav1.Condition {
	if c.ProductPolicyProblem == "" {
		return nil
	}
	return &metav1.Condition{
		Type: api.IntentConditionProductPolicy, Status: metav1.ConditionFalse, ObservedGeneration: generation, Reason: "PolicyMissing",
		Message: truncateMessage(c.ProductPolicyProblem + ": whoever may write SwitchVLANs and the other device objects may change which ports are in a tenant's Subnet; install config/intent-products"),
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
	// reclaim maps released SwitchVLANs that the owner may take back (see
	// reclaimRefusal and checkMembers) to the resourceVersion that was
	// verified; only a Subnet sets it. The object is taken back only in that
	// version, and the update is refused if it changed since.
	reclaim map[string]string
	// recordRelease, when set, records a release in the owner's status
	// before the SwitchVLAN is released (write-ahead), so that a release is
	// never done without its record; only a Subnet sets it.
	recordRelease func(context.Context, api.SubnetReleasedVLAN) error
	// recorded are the members the Subnet's status records per switch (see
	// SubnetStatus.VLANMembers); only a Subnet sets it. A released SwitchVLAN
	// keeps them, also those its spec lost.
	recorded map[string][]api.SwitchVLANMember
	// proven, when set, reports whether the owner's status proves that the
	// intent compiler wrote obj, an object that claims to be the owner's
	// product on switch sw. Only such an object is listed in
	// status.deviceObjects while it is kept unchanged (keepOn, or the whole
	// owner kept): a forged product must never make the owner look like it
	// runs (precedes) or has a legacy status (legacyRecord). Only a Subnet
	// sets it.
	proven func(sw string, obj client.Object) bool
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
}

// writeProducts creates or updates the owner's device objects and deletes
// those it no longer needs. It never touches an object the owner does not
// control, and leaves out a product whose target a foreign device object
// claims on the same switch. The owner's existing objects on a switch in
// keepOn are left exactly as they are, neither updated nor deleted nor
// released: the caller could not build that switch's products because of a
// transient problem, and desired holds none for it.
//
//nolint:gocyclo // One pass over desired, existing and foreign objects.
func (c *IntentCompiler) writeProducts(ctx context.Context, owner intentOwner, kinds []string, desired []intentProduct, keepOn map[string]bool) ([]writeResult, []intentProblem, error) {
	var problems []intentProblem
	existing := map[string][]client.Object{}
	for _, kind := range kinds {
		_, list := compileObjects(kind)
		if err := c.List(ctx, list); err != nil {
			return nil, nil, fmt.Errorf("list %s: %w", kind, err)
		}
		if err := meta.EachListItem(list, func(item runtime.Object) error {
			existing[kind] = append(existing[kind], item.(client.Object))
			return nil
		}); err != nil {
			return nil, nil, err
		}
	}
	want := map[string]bool{}
	var results []writeResult
	for _, p := range desired {
		want[p.kind+"/"+p.object.GetName()] = true
		target, ok := productTarget(p.kind, p.object)
		if !ok {
			problems = append(problems, intentProblem{intentReasonInvalid, fmt.Sprintf("%s %s is not a valid device object", productDeviceKind(p.kind), p.object.GetName())})
			continue
		}
		var mine client.Object
		blocked, blockedByIntent := "", ""
		reclaimed := false
		for _, obj := range existing[p.kind] {
			if obj.GetName() == p.object.GetName() {
				switch _, uid := intentControllerOf(obj); {
				case uid == owner.obj.GetUID():
					mine = obj
				case p.kind == compileKindVLAN && owner.reclaim[obj.GetName()] != "" && owner.reclaim[obj.GetName()] == obj.GetResourceVersion() && metav1.GetControllerOf(obj) == nil:
					// Released by this owner and verified by the caller.
					mine, reclaimed = obj, true
				default:
					blocked = fmt.Sprintf("%s %s exists and was not created by %s %s; it is never adopted", productDeviceKind(p.kind), obj.GetName(), owner.kind, owner.obj.GetName())
				}
				continue
			}
			if compileSourceSwitch(obj) != p.sw {
				continue
			}
			kind, uid := intentControllerOf(obj)
			if uid == owner.obj.GetUID() {
				continue
			}
			if t, ok := productTarget(p.kind, obj); ok && t == target {
				if kind != "" {
					// Allocation and the per-kind duplicate checks keep intent
					// objects from sharing a target; only an edited or
					// restored status gets here. The other object's product
					// runs and is never displaced, and ours is not changed to
					// its target (a SwitchVLANVNI would map its VLAN, with its
					// ports, into our VNI).
					blockedByIntent = fmt.Sprintf("%s %s of another intent object already claims %s on switch %s; this %s's %s is kept unchanged",
						productDeviceKind(p.kind), obj.GetName(), target, p.sw, owner.kind, productDeviceKind(p.kind))
					continue
				}
				blocked = fmt.Sprintf("%s %s already claims %s on switch %s; the intent layer does not override it", productDeviceKind(p.kind), obj.GetName(), target, p.sw)
			}
		}
		if blocked == "" && blockedByIntent != "" {
			problems = append(problems, intentProblem{intentReasonConflict, blockedByIntent})
			if mine != nil && mine.GetDeletionTimestamp().IsZero() && !reclaimed {
				results = append(results, writeResult{product: p, current: mine})
			} else {
				results = append(results, writeResult{product: p})
			}
			continue
		}
		if blocked != "" {
			problems = append(problems, intentProblem{intentReasonConflict, blocked})
			// The owner's own object, if any, is kept as it is: deleting it
			// could take a running tenant's VLAN or route off the switch.
			// The SwitchConfig compiler refuses both conflicting claims
			// until one of them goes.
			if mine != nil && !reclaimed {
				results = append(results, writeResult{product: p, current: mine})
			} else {
				results = append(results, writeResult{product: p})
			}
			continue
		}
		if mine == nil {
			if err := c.Create(ctx, p.object); err != nil {
				return nil, nil, fmt.Errorf("create %s %s: %w", p.kind, p.object.GetName(), err)
			}
			results = append(results, writeResult{product: p, current: p.object})
			continue
		}
		if !mine.GetDeletionTimestamp().IsZero() {
			// Recreated once the old object is gone.
			problems = append(problems, intentProblem{intentReasonPending, fmt.Sprintf("%s %s is being deleted", productDeviceKind(p.kind), mine.GetName())})
			results = append(results, writeResult{product: p})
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
		if reclaimed {
			updated.SetOwnerReferences(append(slices.Clone(updated.GetOwnerReferences()), owner.ref()))
			annotations := maps.Clone(updated.GetAnnotations())
			delete(annotations, IntentReleasedAnnotation)
			delete(annotations, IntentReleasedByAnnotation)
			updated.SetAnnotations(annotations)
		}
		if equality.Semantic.DeepEqual(updated, mine) {
			results = append(results, writeResult{product: p, current: mine})
			continue
		}
		if err := c.Update(ctx, updated); err != nil {
			return nil, nil, fmt.Errorf("update %s %s: %w", p.kind, mine.GetName(), err)
		}
		results = append(results, writeResult{product: p, current: updated})
	}
	for _, kind := range kinds {
		for _, obj := range existing[kind] {
			if _, uid := intentControllerOf(obj); uid != owner.obj.GetUID() || want[kind+"/"+obj.GetName()] || !obj.GetDeletionTimestamp().IsZero() {
				continue
			}
			if sw := compileSourceSwitch(obj); keepOn[sw] {
				// Kept as it is; listed as a product only when the owner's
				// status proves that it wrote it (see intentOwner.proven).
				if owner.proven == nil || owner.proven(sw, obj) {
					results = append(results, writeResult{product: intentProduct{kind: kind, sw: sw, object: obj}, current: obj})
				}
				continue
			}
			if err := c.removeProduct(ctx, owner, obj); err != nil {
				return nil, nil, fmt.Errorf("remove %s %s: %w", kind, obj.GetName(), err)
			}
		}
	}
	return results, problems, nil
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
	released.Annotations = releaseAnnotations(owner, released)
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
func releaseAnnotations(owner intentOwner, v *api.SwitchVLAN) map[string]string {
	annotations := maps.Clone(v.Annotations)
	if annotations == nil {
		annotations = map[string]string{}
	}
	members := make([]string, 0, len(v.Spec.Members))
	for _, m := range v.Spec.Members {
		members = append(members, m.InterfaceName)
	}
	annotations[IntentReleasedAnnotation] = fmt.Sprintf("released by %s %s (UID %s): VLAN %d with members %s stays on switch %s, because the per-kind VLAN reconciler never removes members or VLANs. "+
		"Remove the VLAN from the switch, then delete this object; until then its VLAN ID is not allocated again and its ports cannot be attached to another Subnet. "+
		"While the %s exists and this object is unchanged, it takes the object back when the switch is in its VPC again",
		owner.kind, owner.obj.GetName(), owner.obj.GetUID(), v.Spec.VLANID, strings.Join(members, ","), v.Spec.SwitchRef.Name, owner.kind)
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
	status := api.IntentStatus{ObservedGeneration: generation, Conditions: append([]metav1.Condition(nil), current.Conditions...)}
	status.Switches = append([]string(nil), switches...)
	sort.Strings(status.Switches)
	for _, r := range results {
		if r.current != nil {
			status.DeviceObjects = append(status.DeviceObjects, api.IntentDeviceObject{Kind: productDeviceKind(r.product.kind), Name: r.current.GetName(), Switch: r.product.sw})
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

// foreignValues collects values that device objects outside the intent
// layer use on any switch.
type foreignValues struct {
	vlans, vnis map[uint32]bool
	rts         map[api.RouteIdentifier]bool
	vrfs        map[string]bool
}

func (c *IntentCompiler) foreignValues(ctx context.Context) (*foreignValues, error) {
	f := &foreignValues{vlans: map[uint32]bool{}, vnis: map[uint32]bool{}, rts: map[api.RouteIdentifier]bool{}, vrfs: map[string]bool{}}
	vlans := &api.SwitchVLANList{}
	if err := c.reader().List(ctx, vlans); err != nil {
		return nil, err
	}
	for i := range vlans.Items {
		if kind, _ := intentControllerOf(&vlans.Items[i]); kind == "" {
			f.vlans[vlans.Items[i].Spec.VLANID] = true
		}
	}
	vnis := &api.SwitchVLANVNIList{}
	if err := c.reader().List(ctx, vnis); err != nil {
		return nil, err
	}
	for i := range vnis.Items {
		m := &vnis.Items[i]
		if kind, _ := intentControllerOf(m); kind != "" {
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
		if kind, _ := intentControllerOf(&vrfs.Items[i]); kind == "" {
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
	owner := intentOwner{kind: intentKindVPC, obj: vpc}
	var problems []intentProblem
	keep := false
	if vpc.Status.VRF == "" {
		vrf, refusal, err := r.allocateVRF(ctx, vpc)
		switch {
		case err != nil:
			return ctrl.Result{}, err
		case refusal != "":
			// The status was lost and the VPC's own SwitchVRFs do not prove
			// a VRF: never guess, never allocate anew (their name is
			// immutable), and leave them as they are.
			problems = append(problems, intentProblem{intentReasonConflict, refusal})
			keep = true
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
	if keep {
		if results, err = r.currentProducts(ctx, owner, vpcProductKinds); err != nil {
			return ctrl.Result{}, err
		}
		switches = vpc.Status.Switches
	} else {
		var writeProblems []intentProblem
		if results, writeProblems, err = r.writeProducts(ctx, owner, vpcProductKinds, desired, nil); err != nil {
			return ctrl.Result{}, err
		}
		problems = append(problems, writeProblems...)
	}
	status := vpc.Status.DeepCopy()
	status.IntentStatus = intentStatus(vpc.Status.IntentStatus, vpc.Generation, switches, problems, results)
	r.withPolicyCondition(&status.Conditions, vpc.Generation)
	if !equality.Semantic.DeepEqual(status, &vpc.Status) {
		vpc.Status = *status
		if err := r.Status().Update(ctx, vpc); err != nil {
			return ctrl.Result{}, fmt.Errorf("update VPC status: %w", err)
		}
	}
	return retryAfter(problems), nil
}

// allocateVRF returns the VPC's VRF name, for a VPC whose status records
// none.
//
// A VPC whose status was lost still has its SwitchVRFs, and their name cannot
// be changed. When something claims to be the VPC's product (a SwitchVRF
// whose controller reference names the VPC's UID), the VRF is re-learned
// from it (relearnVRF) or, when that is refused, refusal says why and
// nothing is allocated. Otherwise the VRF is the lowest free name: not
// recorded by another VPC, not used by a product of another intent object
// (whose status may be lost too), and not used by a device object outside the
// intent layer.
func (r *VPCReconciler) allocateVRF(ctx context.Context, vpc *api.VPC) (vrf, refusal string, err error) {
	list := &api.VPCList{}
	if err := r.reader().List(ctx, list); err != nil {
		return "", "", err
	}
	used := map[string]bool{}
	for i := range list.Items {
		if list.Items[i].UID != vpc.UID && list.Items[i].Status.VRF != "" {
			used[list.Items[i].Status.VRF] = true
		}
	}
	vrfs := &api.SwitchVRFList{}
	if err := r.reader().List(ctx, vrfs); err != nil {
		return "", "", err
	}
	var claimed []*api.SwitchVRF
	for i := range vrfs.Items {
		switch kind, uid := intentControllerOf(&vrfs.Items[i]); {
		case kind == "":
		case uid == vpc.UID:
			claimed = append(claimed, &vrfs.Items[i])
		default:
			used[vrfs.Items[i].Spec.Name] = true
		}
	}
	foreign, err := r.foreignValues(ctx)
	if err != nil {
		return "", "", err
	}
	if len(claimed) > 0 {
		vrf, refusal := r.relearnVRF(ctx, vpc, claimed, used, foreign)
		if refusal != "" {
			refusal = "the VPC records no VRF, and the SwitchVRFs that claim to be its products do not prove one: " + refusal +
				"; nothing is allocated until they do (delete the SwitchVRFs that are not the VPC's)"
		}
		return vrf, refusal, nil
	}
	for i := 1; i <= intentVRFMax; i++ {
		name := "VrfVpc" + strconv.Itoa(i)
		if !used[name] && !foreign.vrfs[name] {
			return name, "", nil
		}
	}
	return "", "", nil
}

// relearnVRF returns the VRF name that the VPC's own SwitchVRFs tell. A
// re-learned value is evidence, never authority: owner references and labels
// can be set by anyone who can create a SwitchVRF. It is accepted only when
// every SwitchVRF that claims to be the VPC's product is exactly what the
// intent compiler writes for it on a switch the VPC selects, they all name
// the same VRF, the name is one the allocator hands out, and no other VPC
// records it, no product of another intent object uses it and no device
// object outside the intent layer uses it. Otherwise refusal says why.
func (r *VPCReconciler) relearnVRF(ctx context.Context, vpc *api.VPC, claimed []*api.SwitchVRF, used map[string]bool, foreign *foreignValues) (string, string) {
	switches, err := r.selectedSwitches(ctx, vpc)
	if err != nil {
		return "", fmt.Sprintf("the VPC's switches cannot be determined (%v)", err)
	}
	names := map[string]bool{}
	for _, v := range claimed {
		names[v.Spec.Name] = true
	}
	if len(names) != 1 {
		return "", fmt.Sprintf("they disagree on it (%v)", sortedSet(names))
	}
	for _, v := range claimed {
		sw := v.Spec.SwitchRef.Name
		switch {
		case !ownProductMeta(v, intentKindVPC, vpc.Name, vpcProductName(vpc.Name, sw)):
			return "", fmt.Sprintf("SwitchVRF %s does not have the name, labels and owner reference the intent compiler writes for the VPC", v.Name)
		case !slices.Contains(switches, sw):
			return "", fmt.Sprintf("SwitchVRF %s is on switch %s, which the VPC does not select", v.Name, sw)
		case v.Spec.NetworkResourceSpec != manageOn(sw):
			return "", fmt.Sprintf("SwitchVRF %s is not in Manage policy", v.Name)
		}
	}
	vrf := claimed[0].Spec.Name
	switch {
	case !allocatableVRF(vrf):
		return "", fmt.Sprintf("VRF %s is not a name the allocator hands out", vrf)
	case used[vrf]:
		return "", fmt.Sprintf("VRF %s is recorded by another VPC or used by another intent object's device objects", vrf)
	case foreign.vrfs[vrf]:
		return "", fmt.Sprintf("VRF %s is used by a device object outside the intent layer", vrf)
	}
	return vrf, ""
}

// allocatableVRF reports whether allocateVRF can hand out the name.
func allocatableVRF(name string) bool {
	digits, ok := strings.CutPrefix(name, "VrfVpc")
	n, err := strconv.Atoi(digits)
	return ok && err == nil && n >= 1 && n <= intentVRFMax && strconv.Itoa(n) == digits
}

// ownProductMeta reports whether obj has the metadata the intent compiler
// writes on a product of the intent object kind/name: its deterministic name,
// both intent labels and a controller reference that names the object (the
// caller has checked the UID).
func ownProductMeta(obj client.Object, kind, name, productName string) bool {
	ref := metav1.GetControllerOf(obj)
	l := obj.GetLabels()
	return ref != nil && ref.Kind == kind && ref.Name == name && obj.GetName() == productName &&
		l[api.IntentKindLabel] == kind && l[api.IntentNameLabel] == intentLabelValue(name)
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
		if apierrors.IsNotFound(err) {
			// The Subnet is gone. If it went without its finalizer, its
			// SwitchVLANs are released here (sweepOrphanedVLANs).
			return ctrl.Result{}, r.sweepOrphanedVLANs(ctx, req.Name, "")
		}
		return ctrl.Result{}, err
	}
	if err := r.sweepOrphanedVLANs(ctx, subnet.Name, subnet.UID); err != nil {
		return ctrl.Result{}, err
	}
	owner := intentOwner{kind: intentKindSubnet, obj: subnet, recordRelease: r.recordRelease(subnet), recorded: recordedVLANMembers(subnet)}
	if !subnet.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.finalizeSubnet(ctx, owner, subnet)
	}
	// A status written by a version without member records (legacyRecord)
	// stays so until the members are recorded on every switch; any other is
	// marked at the first status write.
	legacy := legacyRecord(subnet)
	recordedAtStart, listedAtStart := recordedVLANMembers(subnet), map[string]bool{}
	for _, d := range subnet.Status.DeviceObjects {
		listedAtStart[d.Kind+"/"+d.Name] = true
	}
	owner.proven = func(sw string, obj client.Object) bool {
		_, ok := recordedAtStart[sw]
		return ok || (legacy && listedAtStart[deviceKindOf(obj)+"/"+obj.GetName()])
	}
	mode := memberNormal
	if legacy {
		mode = memberLegacy
	}
	// A Subnet that carries the finalizer has run before: its products, and
	// the ports in them, may be on the switches.
	ranBefore := controllerutil.ContainsFinalizer(subnet, intentSubnetFinalizer)
	if !ranBefore {
		// Set before the first SwitchVLAN exists, so that a deleted Subnet's
		// VLAN members are released, not lost.
		controllerutil.AddFinalizer(subnet, intentSubnetFinalizer)
		if err := r.Update(ctx, subnet); err != nil {
			return ctrl.Result{}, fmt.Errorf("add Subnet finalizer: %w", err)
		}
	}
	var problems []intentProblem
	keep := false // keep the current products unchanged
	if subnet.Status.VLANID == 0 || subnet.Status.VNI == 0 || subnet.Status.RouteTarget == "" {
		vlan, vni, rt, relearned, refusal, err := r.allocate(ctx, subnet)
		if err != nil {
			return ctrl.Result{}, err
		}
		if refusal != "" {
			// The status was lost and the device objects that claim to be
			// the Subnet's do not prove one allocation: never guess, never
			// allocate anew (their VLAN ID is immutable), and leave them as
			// they are.
			problems = append(problems, intentProblem{intentReasonConflict, refusal})
			keep = true
		} else if vlan == 0 || vni == 0 {
			problems = append(problems, intentProblem{intentReasonAllocationExhausted, fmt.Sprintf("no free VLAN ID in %d-%d or VNI in %d-%d", r.VLANMin, r.VLANMax, r.VNIMin, r.VNIMax)})
		} else {
			subnet.Status.VLANID, subnet.Status.VNI, subnet.Status.RouteTarget = vlan, vni, rt
			if relearned && ranBefore && !legacy {
				// The status of a Subnet that ran was lost, and its
				// allocation was re-learned from its own products: its
				// members are re-learned in this reconcile too (memberRestore).
				// The allocation is written together with the member record
				// (recordMembers), so that a crash before never leaves an
				// allocation without the evidence to re-learn the members.
				mode = memberRestore
			} else {
				// Recorded before any device object refers to them.
				subnet.Status.VLANMembersRecorded = subnet.Status.VLANMembersRecorded || !legacy
				if err := r.Status().Update(ctx, subnet); err != nil {
					return ctrl.Result{}, fmt.Errorf("record Subnet allocation: %w", err)
				}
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
		decision, attachProblems, err = r.checkMembers(ctx, subnet, vpc, switches, asked, candidates, mode)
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
				ManagementPolicy: api.VLANManagementPolicyManage, ReconcilePolicy: api.VLANReconcilePolicyAdditive,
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
	if keep {
		// A transient or invalid input leaves the running Subnet as it is.
		var err error
		results, err = r.currentProducts(ctx, owner, subnetProductKinds)
		if err != nil {
			return ctrl.Result{}, err
		}
		switches = subnet.Status.Switches
	} else {
		if decision != nil {
			if err := r.recordMembers(ctx, subnet, &owner, decision, desired, keepOn, mode == memberRestore); err != nil {
				return ctrl.Result{}, err
			}
			if err := r.releaseDeletedVLANs(ctx, subnet, keepOn); err != nil {
				return ctrl.Result{}, err
			}
		}
		var writeProblems []intentProblem
		var err error
		results, writeProblems, err = r.writeProducts(ctx, owner, subnetProductKinds, desired, keepOn)
		if err != nil {
			return ctrl.Result{}, err
		}
		problems = append(problems, writeProblems...)
	}
	status := subnet.Status.DeepCopy()
	status.IntentStatus = intentStatus(subnet.Status.IntentStatus, subnet.Generation, switches, problems, results)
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

// currentProducts returns the owner's existing device objects unchanged.
func (c *IntentCompiler) currentProducts(ctx context.Context, owner intentOwner, kinds []string) ([]writeResult, error) {
	var results []writeResult
	for _, kind := range kinds {
		_, list := compileObjects(kind)
		if err := c.List(ctx, list); err != nil {
			return nil, err
		}
		if err := meta.EachListItem(list, func(item runtime.Object) error {
			obj := item.(client.Object)
			if _, uid := intentControllerOf(obj); uid == owner.obj.GetUID() && (owner.proven == nil || owner.proven(compileSourceSwitch(obj), obj)) {
				results = append(results, writeResult{product: intentProduct{kind: kind, sw: compileSourceSwitch(obj), object: obj}, current: obj})
			}
			return nil
		}); err != nil {
			return nil, err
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
// of its VLANs on a switch is held by an object that outlives it:
//
//  1. Its SwitchVLANs that are not being deleted and have members, or whose
//     switch has recorded members, are released (releaseVLAN), with the
//     recorded members added.
//  2. For a switch whose SwitchVLAN is being deleted (for example by the
//     garbage collector of a foreground deletion, which deletes the
//     dependents first) or gone, while recorded members may still be on the
//     switch, a released placeholder SwitchVLAN in Observe policy is created
//     (holdVLAN) that holds the Subnet's VLAN ID and the recorded ports.
//  3. Only then the finalizer intentVLANFinalizer of its SwitchVLANs that are
//     being deleted, and last the Subnet's own finalizer, are removed.
//
// What is held comes only from the Subnet's status, which only the intent
// compiler writes: its VLAN ID (status.vlanID) and the recorded members. A
// SwitchVLAN is the Subnet's product only with the product name of its switch
// and the Subnet's VLAN ID; any other object whose controller reference names
// the Subnet (anyone who can create a SwitchVLAN can set one) is ignored for
// the hold, reported in the Subnet's status, and loses a forged
// intentVLANFinalizer. Only for a legacy status (legacyRecord) the members of
// the products its status lists are held as well, because that version did
// not record them, and when the status was lost (it records no VLAN ID), the
// VLAN ID and members of the product of each switch.
//
// Each step is repeated from the start after a failure or crash at any point
// and finds the previous steps' work done: a released SwitchVLAN or a
// placeholder that holds the ports is recognised (holdsVLAN), and the record
// in the Subnet's status stays until the Subnet is gone. The garbage
// collector deletes the rest.
//
//nolint:gocyclo // One pass over the Subnet's SwitchVLANs, then the holds.
func (r *SubnetReconciler) finalizeSubnet(ctx context.Context, owner intentOwner, subnet *api.Subnet) error {
	if !controllerutil.ContainsFinalizer(subnet, intentSubnetFinalizer) {
		return nil
	}
	vlans := &api.SwitchVLANList{}
	if err := r.reader().List(ctx, vlans); err != nil {
		return err
	}
	hold := map[string][]api.SwitchVLANMember{}
	holdID := map[string]uint32{}
	for sw, members := range owner.recorded {
		if len(members) > 0 {
			hold[sw], holdID[sw] = members, subnet.Status.VLANID
		}
	}
	legacy, listed := legacyRecord(subnet), listedVLANs(subnet)
	lost := subnet.Status.VLANID == 0
	var problems []string
	var deleting []*api.SwitchVLAN
	for i := range vlans.Items {
		v := &vlans.Items[i]
		sw := v.Spec.SwitchRef.Name
		if _, uid := intentControllerOf(v); uid != subnet.UID {
			continue
		}
		if v.Name != subnetProductName(subnet.Name, sw) || (!lost && v.Spec.VLANID != subnet.Status.VLANID) {
			problems = append(problems, fmt.Sprintf("SwitchVLAN %s (VLAN %d on switch %s) names the Subnet as its controller, but is not its product; it is not held and keeps nothing",
				v.Name, v.Spec.VLANID, sw))
			if err := r.dropVLANFinalizer(ctx, v); err != nil {
				return fmt.Errorf("remove the finalizer of SwitchVLAN %s: %w", v.Name, err)
			}
			continue
		}
		if (legacy && listed[v.Name] && len(owner.recorded[sw]) == 0 || lost) && len(v.Spec.Members) > 0 {
			// Its version did not record members, or its status was lost
			// (and with it the VLAN ID): the product tells what to hold.
			hold[sw], holdID[sw] = unionMembers(hold[sw], v.Spec.Members), v.Spec.VLANID
		}
		if !v.DeletionTimestamp.IsZero() {
			deleting = append(deleting, v)
			continue
		}
		if len(v.Spec.Members) == 0 && len(hold[sw]) == 0 {
			// Nothing to hold; the garbage collector deletes it.
			if err := r.dropVLANFinalizer(ctx, v); err != nil {
				return fmt.Errorf("remove the finalizer of SwitchVLAN %s: %w", v.Name, err)
			}
			continue
		}
		owner.recorded[sw] = hold[sw]
		if err := r.releaseVLAN(ctx, owner, v); err != nil {
			return fmt.Errorf("release SwitchVLAN %s: %w", v.Name, err)
		}
		delete(hold, sw) // the released SwitchVLAN holds the ports
	}
	for _, sw := range sortedStrings(slices.Collect(maps.Keys(hold))) {
		problem, err := r.holdVLAN(ctx, owner, sw, holdID[sw], hold[sw], vlans.Items)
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
	if err := r.reportFinalizeProblems(ctx, subnet, problems); err != nil {
		return err
	}
	for _, v := range deleting {
		if err := r.dropVLANFinalizer(ctx, v); err != nil {
			return fmt.Errorf("remove the finalizer of SwitchVLAN %s: %w", v.Name, err)
		}
	}
	controllerutil.RemoveFinalizer(subnet, intentSubnetFinalizer)
	if err := r.Update(ctx, subnet); err != nil {
		return client.IgnoreNotFound(err)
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

// heldVLANGenerateName is the generateName of the placeholder that is created
// when an object that is no hold already has the name heldVLANName: the API
// server appends five random characters, so nobody can take the name before.
// The API server shortens a generateName to 58 characters, so the readable
// part is shortened here and the hash of heldVLANName is kept.
func heldVLANGenerateName(subnet *api.Subnet, sw string) string {
	const maxGenerateName = 58
	full := heldVLANName(subnet, sw)
	hash := full[len(full)-10:]
	head := strings.TrimRight(full[:len(full)-11], "-.")
	if limit := maxGenerateName - len(hash) - 2; len(head) > limit {
		head = strings.TrimRight(head[:limit], "-.")
	}
	return head + "-" + hash + "-"
}

// holdsVLAN reports whether v is a released SwitchVLAN of the Subnet that
// holds the VLAN and the members on the switch: released by the Subnet (name
// and UID), without controller, not being deleted, in Observe policy, on the
// switch with the VLAN ID and at least the members, and named as the Subnet's
// product on the switch or as its placeholder.
func holdsVLAN(subnet *api.Subnet, sw string, vlan uint32, members []api.SwitchVLANMember, v *api.SwitchVLAN) bool {
	generated := heldVLANGenerateName(subnet, sw)
	named := v.Name == subnetProductName(subnet.Name, sw) || v.Name == heldVLANName(subnet, sw) ||
		(strings.HasPrefix(v.Name, generated) && len(v.Name) == len(generated)+5)
	return named && metav1.GetControllerOf(v) == nil && v.DeletionTimestamp.IsZero() && v.Annotations[IntentReleasedByAnnotation] == releasedBy(intentKindSubnet, subnet) &&
		v.Spec.SwitchRef.Name == sw && v.Spec.VLANID == vlan && v.Spec.ManagementPolicy == api.VLANManagementPolicyObserve && containsMembers(v.Spec.Members, members)
}

// holdVLAN makes sure that a released SwitchVLAN holds the deleted Subnet's
// VLAN and members on the switch, and creates the placeholder heldVLANName
// otherwise. When an object that does not hold them already has that name,
// it is left as it is, problem names it, and the placeholder is created under
// a generated name instead (heldVLANGenerateName), so that no object anybody
// creates can keep a Subnet from being deleted, and its VLAN ID and ports are
// held all the same. err is set when no hold could be made.
func (r *SubnetReconciler) holdVLAN(ctx context.Context, owner intentOwner, sw string, vlan uint32, members []api.SwitchVLANMember, existing []api.SwitchVLAN) (problem string, err error) {
	subnet := owner.obj.(*api.Subnet)
	for i := range existing {
		if holdsVLAN(subnet, sw, vlan, members, &existing[i]) {
			return "", nil
		}
	}
	if vlan == 0 {
		return "", fmt.Errorf("switch %s has recorded members %v, but the Subnet records no VLAN ID to hold them with", sw, members)
	}
	placeholder := &api.SwitchVLAN{
		ObjectMeta: metav1.ObjectMeta{Name: heldVLANName(subnet, sw)},
		Spec: api.SwitchVLANSpec{
			SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: vlan, ManagementPolicy: api.VLANManagementPolicyObserve,
			ReconcilePolicy: api.VLANReconcilePolicyAdditive, DeletionPolicy: api.VLANDeletionPolicyOrphan, Members: members,
		},
	}
	placeholder.Annotations = releaseAnnotations(owner, placeholder)
	err = r.Create(ctx, placeholder)
	if !apierrors.IsAlreadyExists(err) {
		if err != nil {
			return "", fmt.Errorf("create SwitchVLAN %s to hold VLAN %d with members %v on switch %s: %w", placeholder.Name, vlan, members, sw, err)
		}
		return "", nil
	}
	// Someone else's object has the name. It is reported, never taken over.
	problem = fmt.Sprintf("SwitchVLAN %s has the name of the placeholder that holds VLAN %d on switch %s, but is not one; it is left as it is, and the placeholder is created under a generated name %s<random>",
		placeholder.Name, vlan, sw, heldVLANGenerateName(subnet, sw))
	placeholder.Name, placeholder.GenerateName, placeholder.ResourceVersion = "", heldVLANGenerateName(subnet, sw), ""
	if err := r.Create(ctx, placeholder); err != nil {
		return problem, fmt.Errorf("create a SwitchVLAN named %s<random> to hold VLAN %d with members %v on switch %s: %w", placeholder.GenerateName, vlan, members, sw, err)
	}
	return problem, nil
}

// sweepOrphanedVLANs releases the SwitchVLANs that carry intentVLANFinalizer
// and name a Subnet called name as their controller, but not the Subnet that
// exists now (live, "" when none does): their Subnet went without its
// finalizer (finalizeSubnet), for example because someone removed it, or the
// SwitchVLAN belongs to a Subnet that was recreated under the same name.
// Without this, a produced SwitchVLAN that the garbage collector deletes
// would stay Terminating forever on intentVLANFinalizer, and one that is not
// deleted would keep a dead Subnet's labels.
//
// Nothing records the dead Subnet's members any more, so the SwitchVLAN
// itself tells what to hold, and only when it has the product name of its
// switch (a SwitchVLAN that does not was never the Subnet's product and just
// loses the forged finalizer): one that is not being deleted is released in
// place (releaseVLAN: no owner, no intent labels, Observe policy, annotated);
// for one that is being deleted, a placeholder that holds its VLAN ID and
// members is created first (holdVLAN), and only then its finalizer is
// removed. Holding a port that was not the Subnet's keeps it from being
// attached elsewhere until an administrator cleans up the switch and deletes
// the hold; it never puts a port anywhere. Each step is repeated after a
// crash and finds the previous ones done.
func (r *SubnetReconciler) sweepOrphanedVLANs(ctx context.Context, name string, live types.UID) error {
	vlans := &api.SwitchVLANList{}
	if err := r.reader().List(ctx, vlans); err != nil {
		return err
	}
	for i := range vlans.Items {
		v := &vlans.Items[i]
		if !controllerutil.ContainsFinalizer(v, intentVLANFinalizer) {
			continue
		}
		ref := metav1.GetControllerOf(v)
		if kind, uid := intentControllerOf(v); kind != intentKindSubnet || ref.Name != name || uid == live {
			continue
		}
		sw := v.Spec.SwitchRef.Name
		dead := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: ref.Name, UID: ref.UID}}
		owner := intentOwner{kind: intentKindSubnet, obj: dead}
		switch {
		case v.Name != subnetProductName(ref.Name, sw) || len(v.Spec.Members) == 0:
			if err := r.dropVLANFinalizer(ctx, v); err != nil {
				return fmt.Errorf("remove the finalizer of SwitchVLAN %s: %w", v.Name, err)
			}
		case v.DeletionTimestamp.IsZero():
			if err := r.releaseVLAN(ctx, owner, v); err != nil {
				return fmt.Errorf("release SwitchVLAN %s of the deleted Subnet %s: %w", v.Name, ref.Name, err)
			}
		default:
			if _, err := r.holdVLAN(ctx, owner, sw, v.Spec.VLANID, v.Spec.Members, vlans.Items); err != nil {
				return err
			}
			if err := r.dropVLANFinalizer(ctx, v); err != nil {
				return fmt.Errorf("remove the finalizer of SwitchVLAN %s: %w", v.Name, err)
			}
		}
	}
	return nil
}

// overlap names a Subnet of the same VPC whose prefix overlaps this one's
// and that keeps it (subnetPrecedes): both gateways would be in the same VRF.
func (r *SubnetReconciler) overlap(ctx context.Context, subnet *api.Subnet) (string, error) {
	list := &api.SubnetList{}
	if err := r.reader().List(ctx, list); err != nil {
		return "", err
	}
	return subnetOverlap(list.Items, subnet), nil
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
	pcs   []api.SwitchPortChannel
	l3s   []api.SwitchL3Interface
	vpcOf map[types.UID]string // Subnet UID to VPC name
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
	// anyAsk counts every other Subnet's attachment of the port, whether or
	// not that Subnet precedes.
	anyAsk bool
}

func (c *IntentCompiler) portUse(ctx context.Context) (*portUse, error) {
	u := &portUse{vpcOf: map[types.UID]string{}}
	vlans := &api.SwitchVLANList{}
	if err := c.reader().List(ctx, vlans); err != nil {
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
	subnets := &api.SubnetList{}
	if err := c.reader().List(ctx, subnets); err != nil {
		return nil, err
	}
	u.vlans, u.pcs, u.l3s, u.subnets = vlans.Items, pcs.Items, l3s.Items, subnets.Items
	for i := range subnets.Items {
		s := &subnets.Items[i]
		u.vpcOf[s.UID] = s.Spec.VPC
		for _, e := range s.Status.VLANMembers {
			u.records = append(u.records, subnetRecord{subnet: s.UID, name: s.Name, sw: e.Switch, members: e.Members})
		}
	}
	return u, nil
}

// routes reports whether the owner already has a routed interface named
// port on the switch.
func (u *portUse) routes(owner types.UID, sw, port string) bool {
	for i := range u.l3s {
		l3 := &u.l3s[i]
		if _, uid := intentControllerOf(l3); uid == owner && l3.Spec.SwitchRef.Name == sw && l3.Spec.Name == port {
			return true
		}
	}
	return false
}

// conflict says why a port of a switch cannot be given to the claim's owner,
// or "". An object of the owner itself is ignored.
//
// Besides device objects and other Subnets' member records, an attachment
// that another Subnet asks for counts when that Subnet precedes the owner
// (precedes: one with device objects before one without, then the older, then
// the lower UID), so that a port two tenants ask for at the same time goes to
// exactly one of them, whichever is reconciled first, and never to a
// forged product of the other: the port is recorded by the Subnet that
// precedes, and its record then refuses it to every other.
//
//nolint:gocyclo // One case per kind of use.
func (u *portUse) conflict(claim portClaim, sw, port string) string {
	owner := claim.owner.GetUID()
	for i := range u.l3s {
		l3 := &u.l3s[i]
		if _, uid := intentControllerOf(l3); uid == owner || l3.Spec.SwitchRef.Name != sw || l3.Spec.Name != port {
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
	for i := range u.vlans {
		v := &u.vlans[i]
		kind, uid := intentControllerOf(v)
		if uid == owner || v.Spec.SwitchRef.Name != sw {
			continue
		}
		for _, m := range v.Spec.Members {
			if m.InterfaceName != port {
				continue
			}
			otherVPC, known := u.vpcOf[uid]
			switch {
			case claim.routed:
				return fmt.Sprintf("%s is a member of VLAN %d (SwitchVLAN %s)", port, v.Spec.VLANID, v.Name)
			case kind != intentKindSubnet:
				if !claim.adopt {
					return fmt.Sprintf("%s is a member of VLAN %d (SwitchVLAN %s), which the intent layer does not manage", port, v.Spec.VLANID, v.Name)
				}
			case !known || otherVPC != claim.vpc:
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
		if o.UID == owner || !o.DeletionTimestamp.IsZero() || (!claim.anyAsk && !precedes(o, claim.owner, runs(&o.Status.IntentStatus), claim.runs)) {
			continue
		}
		for _, a := range o.Spec.Attachments {
			if a.Switch != sw || a.InterfaceName != port {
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
	// reclaim maps released SwitchVLANs to take back to their verified
	// resourceVersion.
	reclaim map[string]string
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

// memberMode is how checkMembers treats members of the Subnet's own
// SwitchVLANs that its status does not record.
type memberMode int

const (
	// memberNormal: the status is this version's. An unrecorded member was
	// not written by the intent compiler.
	memberNormal memberMode = iota
	// memberLegacy: the status was written by a version without member
	// records (legacyRecord).
	memberLegacy
	// memberRestore: the status of a Subnet that ran (it carries its
	// finalizer) was lost, and the allocation was re-learned from its own
	// products in this reconcile.
	memberRestore
)

// checkMembers decides the members of the Subnet's SwitchVLANs.
//
// Only members that the Subnet's status records (SubnetStatus.VLANMembers)
// are the Subnet's current members: the intent compiler records a port before
// any SwitchVLAN carries it, and the VLAN write path cannot remove a member
// or change its tagging mode, so they are kept. A controller reference is
// not evidence of who wrote an object: anyone who can create a SwitchVLAN can
// set one. A member of the Subnet's own SwitchVLAN (its product name) that
// the status does not record is therefore never kept on trust, and, unless
// there is positive evidence that the intent compiler wrote it, never
// recorded unless an attachment asks for it and it passes the check of a new
// attachment:
//
//   - memberNormal, when the status records members of some switch:
//     an unrecorded member was not written by the intent compiler. One that
//     an attachment asks for is checked like a new attachment; any other is
//     removed from the SwitchVLAN and reported.
//   - memberNormal, when the status records no member yet (a new
//     Subnet, or one whose VPC has no usable switch yet): as above, but when
//     an unrecorded member's port is used or asked for by anything else, the
//     switch's products are kept exactly as they are (no SwitchVLANVNI is
//     created that would map a VLAN that may carry another tenant's port on
//     the switch) and reported.
//   - memberLegacy, for a switch the record does not list and a SwitchVLAN
//     the status lists: the members were written by the version before the
//     upgrade. Those an attachment of the Subnet asks for are recorded,
//     unless another tenant claims the port (see portClaim.adopt). If one
//     does, or a member is one no attachment asks for (for example an
//     attachment removed before the upgrade, which the VLAN write path left on
//     the switch), the switch's products are kept exactly as they are and
//     reported, never guessed at.
//   - memberRestore: the Subnet's lost status was re-learned from its own
//     products in this reconcile, and the Subnet carries its finalizer, so
//     it ran before. The members of its SwitchVLAN are re-learned (a removed
//     attachment's port stays on the switch) only when every one passes the
//     check of a new attachment; otherwise the switch's products are kept
//     exactly as they are and reported.
//
// A new attachment is left out when its port something else on the switch
// uses: another VPC's or a foreign VLAN, a port channel, a routed interface,
// the untagged VLAN of another Subnet, the record of another Subnet, or an
// attachment of another Subnet that precedes (see portUse.conflict).
//
// candidates are released SwitchVLANs, by switch, that the Subnet may take
// back as far as their identity goes (see reclaimCandidates). One is taken
// back only when no other object uses one of its ports in a way that would
// refuse that port as a new attachment; then its members are the Subnet's
// current members on that switch. The SwitchVLANs to take back are returned
// with their verified resourceVersion.
//
//nolint:gocyclo // Recorded members, legacy records, take-backs and new attachments per switch.
func (r *SubnetReconciler) checkMembers(ctx context.Context, subnet *api.Subnet, vpc *api.VPC, switches []string, desired map[string][]api.SwitchVLANMember,
	candidates map[string]*api.SwitchVLAN, mode memberMode) (*memberDecision, []intentProblem, error) {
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
	listed := listedVLANs(subnet)
	// Only the member record: status.deviceObjects lists what was written,
	// and a legacy status is handled above.
	recordsSomething := len(subnet.Status.VLANMembers) > 0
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
		if _, uid := intentControllerOf(v); uid != subnet.UID || v.Name != subnetProductName(subnet.Name, sw) {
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
		_, swRecorded := recorded[sw]
		switch {
		case mode == memberLegacy && listed[v.Name] && !swRecorded:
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
		case mode == memberRestore && !swRecorded:
			reason := ""
			for _, m := range unrecorded {
				if reason = use.conflict(claim(m.TaggingMode == "untagged", false), sw, m.InterfaceName); reason != "" {
					break
				}
			}
			if reason != "" {
				freeze(sw, fmt.Sprintf("SwitchVLAN %s has members that the Subnet's status does not record (its status was lost), and %s; "+
					"remove the members that are not the Subnet's from the switch and from the SwitchVLAN", v.Name, reason))
				continue
			}
			adopt(sw, unrecorded)
		default:
			reason := ""
			if !recordsSomething {
				for _, m := range unrecorded {
					c := claim(m.TaggingMode == "untagged", false)
					c.anyAsk = true
					if reason = use.conflict(c, sw, m.InterfaceName); reason != "" {
						break
					}
				}
			}
			if reason != "" {
				freeze(sw, fmt.Sprintf("SwitchVLAN %s has members that the Subnet's status does not record (the intent compiler did not write them), and %s; "+
					"remove them from the switch and from the SwitchVLAN", v.Name, reason))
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
	}
	reclaim := map[string]string{}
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
				"SwitchVLAN %s, which this Subnet released, is not taken back: %s; clean up the switch and delete it", v.Name, reason)})
			continue
		}
		reclaim[v.Name] = v.ResourceVersion
		use = others // the VLAN is the Subnet's again: its ports are not foreign
		if current[sw] == nil {
			current[sw] = map[string]string{}
		}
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
			out[sw] = append(out[sw], m)
			problems = append(problems, intentProblem{intentReasonNotRepresentable, fmt.Sprintf(
				"attachment %s/%s was removed, but the per-kind VLAN write path cannot remove a VLAN member: the port stays in VLAN %d on the switch and in its SwitchVLAN", sw, m.InterfaceName, subnet.Status.VLANID)})
		}
		sort.Slice(out[sw], func(i, j int) bool { return out[sw][i].InterfaceName < out[sw][j].InterfaceName })
	}
	for sw, members := range out {
		record[sw] = members
	}
	for sw := range keep {
		delete(out, sw)
		delete(record, sw)
	}
	return &memberDecision{members: out, record: record, reclaim: reclaim, keep: keep}, problems, nil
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
// tells that the intent compiler writes that switch's SwitchVLAN. A record is
// only ever extended here; pruneVLANMembers drops it once another object
// holds the ports.
func (r *SubnetReconciler) recordMembers(ctx context.Context, subnet *api.Subnet, owner *intentOwner, decision *memberDecision, desired []intentProduct, keepOn map[string]bool, force bool) error {
	record := map[string][]api.SwitchVLANMember{}
	for sw, members := range owner.recorded {
		record[sw] = slices.Clone(members)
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
	if !force && equality.Semantic.DeepEqual(list, subnet.Status.VLANMembers) {
		return nil
	}
	subnet.Status.VLANMembers = list
	if !legacyRecord(subnet) {
		// Also in memberRestore: the record holds what was re-learned.
		subnet.Status.VLANMembersRecorded = true
	}
	if err := r.Status().Update(ctx, subnet); err != nil {
		return fmt.Errorf("record the members of the Subnet's SwitchVLANs: %w", err)
	}
	return nil
}

// releaseDeletedVLANs lets the Subnet's SwitchVLANs that are being deleted
// go, once recordMembers has recorded the members the Subnet keeps: the
// record holds them and the SwitchVLAN is written again from it while the
// switch is in the VPC. Members it did not record were not the Subnet's.
// A SwitchVLAN on a switch whose products are kept unchanged keeps its
// finalizer.
func (r *SubnetReconciler) releaseDeletedVLANs(ctx context.Context, subnet *api.Subnet, keepOn map[string]bool) error {
	vlans := &api.SwitchVLANList{}
	if err := r.reader().List(ctx, vlans); err != nil {
		return err
	}
	for i := range vlans.Items {
		v := &vlans.Items[i]
		if _, uid := intentControllerOf(v); uid != subnet.UID || v.DeletionTimestamp.IsZero() || keepOn[v.Spec.SwitchRef.Name] {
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
	return &out
}

// reclaimCandidates returns, by switch, the released SwitchVLANs with the
// Subnet's product name on the given switches that reclaimRefusal accepts.
// A released SwitchVLAN that names this Subnet but is refused is reported.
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
	for _, sw := range switches {
		v := byName[subnetProductName(subnet.Name, sw)]
		if v == nil || metav1.GetControllerOf(v) != nil || v.Annotations[IntentReleasedByAnnotation] == "" {
			continue
		}
		if reason := reclaimRefusal(subnet, sw, v); reason != "" {
			if strings.HasPrefix(v.Annotations[IntentReleasedByAnnotation], intentKindSubnet+"/"+subnet.Name+"/") {
				problems = append(problems, intentProblem{intentReasonConflict, fmt.Sprintf("SwitchVLAN %s is not taken back: %s", v.Name, reason)})
			}
			continue
		}
		out[sw] = v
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
// values its status does not record yet. relearned is set when they were
// re-learned from the Subnet's own products.
//
// A Subnet whose status was lost (for example restored from a backup without
// status) still has its device objects on the switches, and a SwitchVLAN's
// VLAN ID cannot be changed. When something claims to be the Subnet's
// product (a SwitchVLAN or SwitchVLANVNI whose controller reference names the
// Subnet's UID), the values are re-learned from it (relearn) or, when that is
// refused, refusal says why and nothing is returned. Otherwise each value is
// the lowest free one: not recorded by another Subnet, not used by a product
// of another intent object (whose status may be lost too), and not used by a
// device object outside the intent layer.
func (r *SubnetReconciler) allocate(ctx context.Context, subnet *api.Subnet) (vlan, vni uint32, rt api.RouteIdentifier, relearned bool, refusal string, err error) {
	used, err := r.intentValues(ctx, subnet)
	if err != nil {
		return 0, 0, "", false, "", err
	}
	usedVLAN, usedVNI, usedRT := used.vlans, used.vnis, used.rts
	foreign, err := r.foreignValues(ctx)
	if err != nil {
		return 0, 0, "", false, "", err
	}
	if own, claimed, refusal, err := r.relearn(ctx, subnet, used, foreign); err != nil || claimed {
		if refusal != "" {
			refusal = "the Subnet records no complete allocation, and the device objects that claim to be its products do not prove one: " + refusal +
				"; nothing is allocated until they do. If they are the Subnet's own products (for example after --intent-vlan-range, --intent-vni-range or --intent-route-target-asn changed), " +
				"restore the previous flags, or delete the Subnet: its SwitchVLANs with members are then released and keep their VLAN ID and ports. " +
				"Never delete the Subnet's own SwitchVLANs to get out of this: their ports stay in the VLAN on the switch. Delete only objects that are not the Subnet's"
		}
		return own.vlan, own.vni, own.rt, err == nil && refusal == "", refusal, err
	}
	vlan = subnet.Status.VLANID
	if vlan == 0 {
		for v := r.VLANMin; v <= r.VLANMax; v++ {
			if !usedVLAN[v] && !foreign.vlans[v] {
				vlan = v
				break
			}
		}
	}
	vni, rt = subnet.Status.VNI, subnet.Status.RouteTarget
	if vni == 0 {
		for v := r.VNIMin; v <= r.VNIMax; v++ {
			candidate := api.RouteIdentifier(fmt.Sprintf("%d:%d", r.RouteTargetASN, v))
			if !usedVNI[v] && !foreign.vnis[v] && !usedRT[candidate] && !foreign.rts[candidate] {
				vni, rt = v, candidate
				break
			}
		}
	}
	if rt == "" && vni != 0 {
		rt = api.RouteIdentifier(fmt.Sprintf("%d:%d", r.RouteTargetASN, vni))
	}
	return vlan, vni, rt, false, "", nil
}

// subnetAllocation is the VLAN ID, VNI and route target of a Subnet.
type subnetAllocation struct {
	vlan, vni uint32
	rt        api.RouteIdentifier
}

// relearn returns the allocation that the Subnet's own products tell, and
// whether anything claims to be its product at all (a SwitchVLAN or
// SwitchVLANVNI whose controller reference names the Subnet's UID). Owner
// references and labels can be set by anyone who can create a device object,
// so a re-learned value is evidence, never authority. It is accepted only
// when:
//
//   - every object that claims to be the Subnet's product is exactly what
//     the intent compiler writes for it (name, labels, owner reference,
//     policies, a single route target that is both import and export, and a
//     route distinguisher that ends in the VLAN ID), on a switch of the
//     Subnet's VPC;
//   - they all agree on one VLAN ID, VNI and route target, and at least one
//     switch has both the SwitchVLAN and the SwitchVLANVNI;
//   - the values are inside the configured ranges, and the route target is
//     <asn>:<vni> with the configured ASN;
//   - no other Subnet records one of the values, no product of another intent
//     object uses one, and no device object outside the intent layer uses
//     one;
//   - the values agree with the part of an allocation the status may still
//     record.
//
// Otherwise refusal says why.
//
//nolint:gocyclo // One check per condition above.
func (r *SubnetReconciler) relearn(ctx context.Context, subnet *api.Subnet, used *intentUse, foreign *foreignValues) (own subnetAllocation, claimed bool, refusal string, err error) {
	var vlans []*api.SwitchVLAN
	var mappings []*api.SwitchVLANVNI
	for i := range used.subnetVLANs {
		if _, uid := intentControllerOf(&used.subnetVLANs[i]); uid == subnet.UID {
			vlans = append(vlans, &used.subnetVLANs[i])
		}
	}
	for i := range used.subnetMappings {
		if _, uid := intentControllerOf(&used.subnetMappings[i]); uid == subnet.UID {
			mappings = append(mappings, &used.subnetMappings[i])
		}
	}
	if len(vlans) == 0 && len(mappings) == 0 {
		return subnetAllocation{}, false, "", nil
	}
	vlanIDs, vniIDs, rts := map[uint32]bool{}, map[uint32]bool{}, map[api.RouteIdentifier]bool{}
	hasVLAN, hasMapping := map[string]bool{}, map[string]bool{}
	for _, v := range vlans {
		vlanIDs[v.Spec.VLANID] = true
		hasVLAN[v.Spec.SwitchRef.Name] = true
	}
	for _, m := range mappings {
		vlanIDs[m.Spec.VLANID], vniIDs[m.Spec.VNI] = true, true
		for _, t := range append(slices.Clone(m.Spec.ImportRouteTargets), m.Spec.ExportRouteTargets...) {
			rts[t] = true
		}
		hasMapping[m.Spec.SwitchRef.Name] = true
	}
	if len(vlanIDs) != 1 || len(vniIDs) > 1 || len(rts) > 1 || len(vniIDs) != len(rts) {
		return subnetAllocation{}, true, fmt.Sprintf("its own SwitchVLANs and SwitchVLANVNIs disagree on it (VLAN IDs %v, VNIs %v, route targets %v)",
			sortedSet(vlanIDs), sortedSet(vniIDs), sortedSet(rts)), nil
	}
	paired := false
	for sw := range hasVLAN {
		paired = paired || hasMapping[sw]
	}
	if !paired {
		return subnetAllocation{}, true, "no switch has both its SwitchVLAN and its SwitchVLANVNI", nil
	}
	vpc := &api.VPC{}
	if err := r.Get(ctx, client.ObjectKey{Name: subnet.Spec.VPC}, vpc); err != nil {
		if !apierrors.IsNotFound(err) {
			return subnetAllocation{}, true, "", err
		}
		return subnetAllocation{}, true, fmt.Sprintf("VPC %s does not exist", subnet.Spec.VPC), nil
	}
	switches, err := r.selectedSwitches(ctx, vpc)
	if err != nil || !vpc.DeletionTimestamp.IsZero() {
		return subnetAllocation{}, true, fmt.Sprintf("the switches of VPC %s cannot be determined", vpc.Name), nil
	}
	shape := func(obj client.Object, sw string) string {
		switch {
		case !ownProductMeta(obj, intentKindSubnet, subnet.Name, subnetProductName(subnet.Name, sw)):
			return "does not have the name, labels and owner reference the intent compiler writes for the Subnet"
		case !slices.Contains(switches, sw):
			return fmt.Sprintf("is on switch %s, which VPC %s does not select", sw, vpc.Name)
		}
		return ""
	}
	for _, v := range vlans {
		reason := shape(v, v.Spec.SwitchRef.Name)
		if reason == "" && (v.Spec.ManagementPolicy != api.VLANManagementPolicyManage || v.Spec.ReconcilePolicy != api.VLANReconcilePolicyAdditive || v.Spec.DeletionPolicy != api.VLANDeletionPolicyOrphan) {
			reason = "does not have the policies the intent compiler writes"
		}
		if reason != "" {
			return subnetAllocation{}, true, fmt.Sprintf("SwitchVLAN %s %s", v.Name, reason), nil
		}
	}
	for _, m := range mappings {
		reason := shape(m, m.Spec.SwitchRef.Name)
		if reason == "" && (m.Spec.NetworkResourceSpec != manageOn(m.Spec.SwitchRef.Name) || len(m.Spec.ImportRouteTargets) != 1 || len(m.Spec.ExportRouteTargets) != 1 ||
			!strings.HasSuffix(string(m.Spec.RouteDistinguisher), fmt.Sprintf(":%d", m.Spec.VLANID))) {
			reason = "does not have the policy, route targets and route distinguisher the intent compiler writes"
		}
		if reason != "" {
			return subnetAllocation{}, true, fmt.Sprintf("SwitchVLANVNI %s %s", m.Name, reason), nil
		}
	}
	own = subnetAllocation{vlan: sortedSet(vlanIDs)[0], vni: sortedSet(vniIDs)[0], rt: sortedSet(rts)[0]}
	switch {
	case own.vlan < r.VLANMin || own.vlan > r.VLANMax || own.vni < r.VNIMin || own.vni > r.VNIMax:
		return subnetAllocation{}, true, fmt.Sprintf("VLAN %d or VNI %d is outside the configured ranges", own.vlan, own.vni), nil
	case own.rt != api.RouteIdentifier(fmt.Sprintf("%d:%d", r.RouteTargetASN, own.vni)):
		return subnetAllocation{}, true, fmt.Sprintf("route target %s is not %d:%d", own.rt, r.RouteTargetASN, own.vni), nil
	case used.vlans[own.vlan] || used.vnis[own.vni] || used.rts[own.rt]:
		return subnetAllocation{}, true, fmt.Sprintf("VLAN %d, VNI %d or route target %s is recorded by another Subnet or used by another intent object's device objects", own.vlan, own.vni, own.rt), nil
	case foreign.vlans[own.vlan] || foreign.vnis[own.vni] || foreign.rts[own.rt]:
		return subnetAllocation{}, true, fmt.Sprintf("VLAN %d, VNI %d or route target %s is used by a device object outside the intent layer", own.vlan, own.vni, own.rt), nil
	case (subnet.Status.VLANID != 0 && subnet.Status.VLANID != own.vlan) || (subnet.Status.VNI != 0 && subnet.Status.VNI != own.vni) ||
		(subnet.Status.RouteTarget != "" && subnet.Status.RouteTarget != own.rt):
		return subnetAllocation{}, true, "they contradict the part of the allocation the status records", nil
	}
	return own, true, "", nil
}

// intentUse is what other intent objects use: values their status records
// and values their products use. subnetVLANs and subnetMappings are every
// SwitchVLAN and SwitchVLANVNI, for relearn.
type intentUse struct {
	vlans, vnis    map[uint32]bool
	rts            map[api.RouteIdentifier]bool
	subnetVLANs    []api.SwitchVLAN
	subnetMappings []api.SwitchVLANVNI
}

// intentValues collects the values that intent objects other than subnet
// use, read from the API server.
func (r *SubnetReconciler) intentValues(ctx context.Context, subnet *api.Subnet) (*intentUse, error) {
	u := &intentUse{vlans: map[uint32]bool{}, vnis: map[uint32]bool{}, rts: map[api.RouteIdentifier]bool{}}
	list := &api.SubnetList{}
	if err := r.reader().List(ctx, list); err != nil {
		return nil, err
	}
	for i := range list.Items {
		s := &list.Items[i]
		if s.UID != subnet.UID {
			u.vlans[s.Status.VLANID], u.vnis[s.Status.VNI], u.rts[s.Status.RouteTarget] = true, true, true
		}
	}
	vlans := &api.SwitchVLANList{}
	if err := r.reader().List(ctx, vlans); err != nil {
		return nil, err
	}
	mappings := &api.SwitchVLANVNIList{}
	if err := r.reader().List(ctx, mappings); err != nil {
		return nil, err
	}
	u.subnetVLANs, u.subnetMappings = vlans.Items, mappings.Items
	// A product of another intent object holds its values even when that
	// object's status was lost.
	for i := range vlans.Items {
		if kind, uid := intentControllerOf(&vlans.Items[i]); kind != "" && uid != subnet.UID {
			u.vlans[vlans.Items[i].Spec.VLANID] = true
		}
	}
	for i := range mappings.Items {
		m := &mappings.Items[i]
		if kind, uid := intentControllerOf(m); kind != "" && uid != subnet.UID {
			u.vlans[m.Spec.VLANID], u.vnis[m.Spec.VNI] = true, true
			for _, t := range append(slices.Clone(m.Spec.ImportRouteTargets), m.Spec.ExportRouteTargets...) {
				u.rts[t] = true
			}
		}
	}
	return u, nil
}

// sortedSet returns the members of a set in order.
func sortedSet[K ~string | ~uint32](m map[K]bool) []K {
	keys := slices.Collect(maps.Keys(m))
	slices.Sort(keys)
	return keys
}

// duplicate reports a Subnet that records the same VLAN, VNI or route
// target and keeps it against this one (subnetPrecedes). Allocation never
// hands out a value another Subnet records, and a re-learned value is
// refused when one does, so this only happens when status was restored or
// edited.
func (r *SubnetReconciler) duplicate(ctx context.Context, subnet *api.Subnet) (string, error) {
	list := &api.SubnetList{}
	if err := r.reader().List(ctx, list); err != nil {
		return "", err
	}
	return subnetDuplicate(list.Items, subnet), nil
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
	owner := intentOwner{kind: intentKindExternal, obj: ext}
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
		// Checked only before the routed port exists: the first claim stays.
		if !use.routes(ext.UID, sw, ext.Spec.InterfaceName) {
			if reason := use.conflict(portClaim{owner: ext, runs: runs(&ext.Status), vpc: vpc.Name, routed: true}, sw, ext.Spec.InterfaceName); reason != "" {
				problems = append(problems, intentProblem{intentReasonConflict, reason})
				break
			}
		}
		underlay, err := r.defaultBGP(ctx, sw)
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
	if keep {
		results, err = r.currentProducts(ctx, owner, externalProductKinds)
		if err != nil {
			return ctrl.Result{}, err
		}
		switches = ext.Status.Switches
	} else {
		var writeProblems []intentProblem
		results, writeProblems, err = r.writeProducts(ctx, owner, externalProductKinds, desired, nil)
		if err != nil {
			return ctrl.Result{}, err
		}
		problems = append(problems, writeProblems...)
		if len(desired) > 0 {
			switches = []string{sw}
		}
	}
	status := intentStatus(ext.Status, ext.Generation, switches, problems, results)
	r.withPolicyCondition(&status.Conditions, ext.Generation)
	if !equality.Semantic.DeepEqual(&status, &ext.Status) {
		ext.Status = status
		if err := r.Status().Update(ctx, ext); err != nil {
			return ctrl.Result{}, fmt.Errorf("update External status: %w", err)
		}
	}
	return retryAfter(problems), nil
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
// the intent layer did not create.
func (r *ExternalReconciler) defaultBGP(ctx context.Context, sw string) (*api.SwitchBGP, error) {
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
		if kind, _ := intentControllerOf(b); kind != "" {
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
// existing Subnet for the switch, as the intent compiler writes it: the
// Subnet is its controller (name and UID), it has the Subnet's deterministic
// product name and intent labels, and its VLAN, VNI and route targets are
// those recorded in the Subnet's status, and it is on the switch, which is
// one of the Subnet's switches as its status records them. Labels and owner
// references can be set by anyone who can create a SwitchVLANVNI; the
// Subnet's status cannot. Only a verified mapping can be selected by a
// mappingSelector.
func verifySubnetMapping(ctx context.Context, reader client.Reader, sw string, m *api.SwitchVLANVNI) (bool, error) {
	if m.Labels[api.IntentKindLabel] != intentKindSubnet {
		return false, nil
	}
	ref := metav1.GetControllerOf(m)
	if ref == nil || ref.Kind != intentKindSubnet {
		return false, nil
	}
	if gv, err := schema.ParseGroupVersion(ref.APIVersion); err != nil || gv.Group != api.GroupVersion.Group {
		return false, nil
	}
	if m.Labels[api.IntentNameLabel] != intentLabelValue(ref.Name) || m.Name != subnetProductName(ref.Name, sw) || m.Spec.SwitchRef.Name != sw {
		return false, nil
	}
	subnet := &api.Subnet{}
	if err := reader.Get(ctx, client.ObjectKey{Name: ref.Name}, subnet); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, err
	}
	rt := []api.RouteIdentifier{subnet.Status.RouteTarget}
	return subnet.UID == ref.UID && slices.Contains(subnet.Status.Switches, sw) && subnet.Status.VLANID != 0 && subnet.Status.VLANID == m.Spec.VLANID && subnet.Status.VNI == m.Spec.VNI &&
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
	if err := ctrl.NewControllerManagedBy(mgr).Named("intent-vpc").WithOptions(one).
		For(&api.VPC{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&api.SwitchVRF{}, products).
		Watches(&api.Switch{}, all(&api.VPCList{}), switchMembership).
		Complete(&VPCReconciler{c}); err != nil {
		return err
	}
	subnetOfVPC := func(o runtime.Object) string { return o.(*api.Subnet).Spec.VPC }
	if err := ctrl.NewControllerManagedBy(mgr).Named("intent-subnet").WithOptions(one).
		For(&api.Subnet{}, builder.WithPredicates(predicate.Or[client.Object](predicate.GenerationChangedPredicate{}, deletionStarted))).
		Owns(&api.SwitchVLAN{}, products).Owns(&api.SwitchVLANVNI{}, products).Owns(&api.SwitchL3Interface{}, products).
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
		Watches(&api.VPC{}, byVPC(&api.ExternalList{}, externalOfVPC)).
		Watches(&api.Subnet{}, byVPC(&api.ExternalList{}, externalOfVPC), builder.WithPredicates(predicate.Or[client.Object](predicate.GenerationChangedPredicate{}, allocationChanged))).
		Watches(&api.Switch{}, all(&api.ExternalList{}), switchMembership).
		Watches(&api.SwitchBGP{}, all(&api.ExternalList{}), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(&ExternalReconciler{c}); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).Named("intent-vpcpeering").WithOptions(one).
		For(&api.VPCPeering{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&api.VPC{}, all(&api.VPCPeeringList{})).
		Complete(&VPCPeeringReconciler{c})
}
