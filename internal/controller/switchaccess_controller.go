// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

// Labels on the per-switch Roles, RoleBindings and Lease. Together with the
// owner reference to the Switch they mark the objects this controller may
// change or delete. It never updates an object without them; it deletes one
// only while revoking or granting the switch's access, and only if it is
// still the switch's (owned by the Switch, or a binding of only the switch's
// identities), as approver_rbac_policy.yaml admits.
const (
	switchAccessLabelSwitch    = "sonic.k8c.io/switch"
	switchAccessLabelComponent = "app.kubernetes.io/component"
	switchAccessComponent      = "switch-access"
	labelManagedBy             = "app.kubernetes.io/managed-by"
	managedBySonicOperator     = "sonic-operator"

	// switchAccessResync is the interval of the resync pass (orphanSweep):
	// it repairs drift of the Role and RoleBinding, which are not watched,
	// for enrolled switches, removes for switches that are not enrolled any
	// Role or RoleBinding a writer racing with revocation left behind, and
	// revokes the access of switches whose Switch is gone.
	switchAccessResync = 10 * time.Minute

	// switchAccessTimeout bounds a Grant or Revoke, which hold the switch's
	// lock across their API calls: a hanging call must not keep the other
	// controller from the switch for good.
	switchAccessTimeout = 2 * time.Minute
)

// SwitchAccessReconciler writes the per-switch RBAC: in sonic-switches a
// Role and a RoleBinding, and cluster-wide a ClusterRole and a
// ClusterRoleBinding, each named after the identity they grant
// (SwitchRoleName, SwitchRenewalRoleName), the user
// switch:<name>:<tag>:<provisioningGeneration>, where tag comes from the
// Switch's UID. Every rule is restricted by resourceNames to the switch's
// own objects. It also creates the switch's Lease, because create cannot be
// restricted by resourceNames and the switch therefore can never create it
// itself.
//
// The names are unique per identity, so a role is never written again once
// its identity is revoked: a binding someone else made, of whatever name,
// that refers to the role of a revoked identity grants nothing for good.
//
// A switch is enrolled while status.enrolledProvisioningGeneration equals
// spec.provisioningGeneration. Bumping the generation or deleting the Switch
// deletes the bindings and roles of every identity of the switch, which
// denies every new request of the old identity at once. Watches the switch
// opened earlier keep running until they end
// (docs/design/spikes/k8s-mechanics.md, Q4).
type SwitchAccessReconciler struct {
	client.Client
	// APIReader reads Switches, Roles, RoleBindings and Leases uncached, so
	// the manager needs no cluster-wide watch on them.
	APIReader client.Reader
	// Namespace holds the per-switch objects. Defaults to sonic-switches.
	Namespace string
	// Recorder emits events on Switches and on per-switch objects that
	// revocation could not remove. Optional.
	Recorder events.EventRecorder

	// reported holds, per switch, the objects an event was emitted on and
	// why, so that a retry in the same state emits none.
	reportedMu sync.Mutex
	reported   map[string]map[string]string

	// locks serialises Grant and Revoke per switch: the switch access
	// controller (keyed by Switch) and the CSR approver (keyed by request)
	// both call them on the same reconciler.
	locksMu sync.Mutex
	locks   map[string]*switchLock
}

type switchLock struct {
	sync.Mutex
	users int
}

// lock takes the per-switch lock of name and returns its release.
func (r *SwitchAccessReconciler) lock(name string) func() {
	r.locksMu.Lock()
	if r.locks == nil {
		r.locks = map[string]*switchLock{}
	}
	l := r.locks[name]
	if l == nil {
		l = &switchLock{}
		r.locks[name] = l
	}
	l.users++
	r.locksMu.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		r.locksMu.Lock()
		if l.users--; l.users == 0 {
			delete(r.locks, name)
		}
		r.locksMu.Unlock()
	}
}

// ReasonAccessRevocationIncomplete is the reason of the event, and of the
// condition api.SwitchConditionAccessRevocationIncomplete, when revoking the
// access of an identity of a switch left a per-switch object behind.
const ReasonAccessRevocationIncomplete = "AccessRevocationIncomplete"

// ReasonAccessGrantBlocked is the reason of the event, and of the same
// condition, when an object that is not the switch's occupies a name of the
// current identity's access, so that its access is not written.
const ReasonAccessGrantBlocked = "AccessGrantBlocked"

// Roles, RoleBindings and Leases are written in sonic-switches only, by the
// Role in config/switch-access; it also holds every permission the per-switch
// Role grants, because RBAC lets the manager grant only what it holds. None
// of this is generated from markers, which would make it cluster-wide.
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches/status,verbs=get;update;patch

func (r *SwitchAccessReconciler) namespace() string {
	if r.Namespace == "" {
		return api.SwitchConfigNamespace
	}
	return r.Namespace
}

func (r *SwitchAccessReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// switchEnrolled reports whether the switch's current identity may have access.
func switchEnrolled(sw *api.Switch) bool {
	return sw.DeletionTimestamp.IsZero() && sw.Spec.ProvisioningGeneration > 0 &&
		sw.Status.EnrolledProvisioningGeneration == sw.Spec.ProvisioningGeneration
}

func (r *SwitchAccessReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	sw := &api.Switch{}
	if err := r.Get(ctx, client.ObjectKey{Name: req.Name}, sw); err != nil {
		if apierrors.IsNotFound(err) {
			// Garbage collection would remove the objects too, but later.
			revokeErr := r.Revoke(ctx, req.Name, "")
			r.reportObjects(req.Name, revokeErr)
			return ctrl.Result{}, revokeErr
		}
		return ctrl.Result{}, err
	}
	var accessErr error
	if switchEnrolled(sw) {
		accessErr = r.Grant(ctx, sw)
	} else {
		accessErr = r.revokeSwitch(ctx, sw)
	}
	if err := r.reportRevocation(ctx, sw, accessErr); err != nil {
		return ctrl.Result{}, errors.Join(accessErr, err)
	}
	if accessErr != nil {
		return ctrl.Result{}, accessErr
	}
	// The periodic resync is a pass over all switches (orphanSweep), which
	// lists the RBAC objects once for the pass and reconciles only the
	// switches whose access is not in place.
	return ctrl.Result{}, nil
}

// reportRevocation sets the condition AccessRevocationIncomplete on the
// Switch while a per-switch object that needs an operator is left (accessErr
// holds a RevocationIncompleteError), and removes it once Revoke or Grant
// succeeded. Its reason is AccessGrantBlocked if one of the objects blocks
// the grant of the current identity, AccessRevocationIncomplete otherwise. A
// transient error (a conflict, a timeout) changes nothing: the reconcile is
// retried. The decision is taken on the Switch as read from kube-apiserver,
// not from the cache, so that a cache that lags behind the condition's write
// does not keep it True after the objects are gone. Events are emitted when
// the condition is set or its message changes, not on every retry.
func (r *SwitchAccessReconciler) reportRevocation(ctx context.Context, sw *api.Switch, accessErr error) error {
	var incomplete *RevocationIncompleteError
	isIncomplete := errors.As(accessErr, &incomplete)
	if accessErr != nil && !isIncomplete {
		return nil
	}
	r.reportObjects(sw.Name, accessErr)
	transition := false
	reason, message, eventMessage := ReasonAccessRevocationIncomplete, "", ""
	if isIncomplete {
		message = "Per-switch RBAC objects could not be removed or made safe; the switch's earlier identities, or others, may keep access through them until they are: " +
			incomplete.Error()
		eventMessage = "Revoking the access of earlier identities of the switch left objects behind: %v"
		if incomplete.blocksGrant() {
			reason = ReasonAccessGrantBlocked
			message = "The access of the switch's current identity is not written while objects that are not the switch's, or that the approver may not remove, are in its way: " +
				incomplete.Error()
			eventMessage = "Granting the switch's current identity its access is blocked: %v"
		}
	}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		transition = false
		current := &api.Switch{}
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(sw), current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.UID != sw.UID {
			return nil
		}
		original := current.DeepCopy()
		changed := false
		if isIncomplete {
			changed = meta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{
				Type: api.SwitchConditionAccessRevocationIncomplete, Status: metav1.ConditionTrue,
				Reason: reason, ObservedGeneration: current.Generation, Message: message,
			})
		} else {
			changed = meta.RemoveStatusCondition(&current.Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)
		}
		if !changed {
			return nil
		}
		if err := r.Status().Patch(ctx, current, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		transition = isIncomplete
		return nil
	})
	if err == nil && transition && r.Recorder != nil {
		r.Recorder.Eventf(sw, nil, corev1.EventTypeWarning, reason, "SwitchAccess", eventMessage, incomplete)
	}
	return err
}

// reportObjects emits an event on every object a RevocationIncompleteError
// in err names, once for each reason: not again on a retry that finds it in
// the same state. A successful Revoke or Grant (err nil) forgets the switch's
// objects; a transient error changes nothing.
func (r *SwitchAccessReconciler) reportObjects(name string, err error) {
	var incomplete *RevocationIncompleteError
	if err != nil && !errors.As(err, &incomplete) {
		return
	}
	r.reportedMu.Lock()
	defer r.reportedMu.Unlock()
	if r.reported == nil {
		r.reported = map[string]map[string]string{}
	}
	if incomplete == nil {
		delete(r.reported, name)
		return
	}
	previous := r.reported[name]
	now := map[string]string{}
	for _, o := range incomplete.Objects {
		id := o.Kind + " " + client.ObjectKeyFromObject(o.Object).String() + " " + string(o.Object.GetUID())
		now[id] = o.Reason
		if previous[id] != o.Reason && r.Recorder != nil {
			reason := ReasonAccessRevocationIncomplete
			if o.BlocksGrant {
				reason = ReasonAccessGrantBlocked
			}
			r.Recorder.Eventf(o.Object, nil, corev1.EventTypeWarning, reason, "SwitchAccess",
				"This %s of switch %s still needs an operator: %s", o.Kind, name, o.Reason)
		}
	}
	r.reported[name] = now
}

// switchRules are the per-switch Role's rules
// (docs/design/target-architecture-revised.md, "The switchlet"). The switch
// reads its own SwitchCommand and writes only its status: issuing a request
// (the spec) is for users with write access to SwitchCommand, which is what
// decides who may run commands on the switch.
func switchRules(name string) []rbacv1.PolicyRule {
	names := []string{name}
	return []rbacv1.PolicyRule{
		{APIGroups: []string{api.GroupVersion.Group}, Resources: []string{"switchconfigs"}, ResourceNames: names, Verbs: []string{"get", "list", "watch"}},
		{APIGroups: []string{api.GroupVersion.Group}, Resources: []string{"switchconfigs/status"}, ResourceNames: names, Verbs: []string{"get", "update", "patch"}},
		{APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: names, Verbs: []string{"get", "list", "watch"}},
		{APIGroups: []string{api.GroupVersion.Group}, Resources: []string{"switchcommands"}, ResourceNames: names, Verbs: []string{"get", "list", "watch"}},
		{APIGroups: []string{api.GroupVersion.Group}, Resources: []string{"switchcommands/status"}, ResourceNames: names, Verbs: []string{"get", "update", "patch"}},
		// client-go renews leases with update; patch is not needed.
		{APIGroups: []string{coordinationv1.GroupName}, Resources: []string{"leases"}, ResourceNames: names, Verbs: []string{"get", "update"}},
	}
}

// Names of the per-switch RBAC objects. Each identity
// switch:<name>:<tag>:<generation> has its own:
//   - Role and RoleBinding sonic-switch:<name>:<tag>:<generation> in
//     sonic-switches (SwitchRoleName);
//   - ClusterRole and ClusterRoleBinding
//     sonic-switch-renewal:<name>:<tag>:<generation> (SwitchRenewalRoleName).
//
// Switch names cannot contain a colon, so a name parses back to exactly one
// switch (parseAccessName). Earlier releases named them after the switch
// alone: <name> and sonic-switch-renewal-<name> (legacy names); those are
// only removed, never written.
const (
	switchRolePrefix        = "sonic-switch:"
	switchRenewalRolePrefix = "sonic-switch-renewal:"
	legacyRenewalRolePrefix = "sonic-switch-renewal-"
)

// SwitchRoleName names the Role and RoleBinding of a switch identity.
func SwitchRoleName(identity string) string {
	return "sonic-" + identity
}

// SwitchRenewalRoleName names the ClusterRole and ClusterRoleBinding of a
// switch identity.
func SwitchRenewalRoleName(identity string) string {
	return switchRenewalRolePrefix + strings.TrimPrefix(identity, "switch:")
}

// legacyAccessName is the name an earlier release gave a switch's Role and
// RoleBinding (namespaced) or ClusterRole and ClusterRoleBinding.
func legacyAccessName(name string, namespaced bool) string {
	if namespaced {
		return name
	}
	return legacyRenewalRolePrefix + name
}

// parseAccessName returns the switch an RBAC object of a per-switch name,
// per-identity or legacy, belongs to; "" if it is no per-switch name.
// approver_rbac_policy.yaml parses names the same way.
func parseAccessName(objName string, namespaced bool) string {
	prefix := switchRenewalRolePrefix
	if namespaced {
		prefix = switchRolePrefix
	}
	if rest, ok := strings.CutPrefix(objName, prefix); ok {
		parts := strings.Split(rest, ":")
		if len(parts) != 3 || parts[0] == "" || len(parts[1]) != api.SwitchIdentityTagLength ||
			strings.Trim(parts[1], "0123456789abcdef") != "" {
			return ""
		}
		if gen, err := strconv.ParseInt(parts[2], 10, 64); err != nil || gen <= 0 || strconv.FormatInt(gen, 10) != parts[2] {
			return ""
		}
		return parts[0]
	}
	if strings.Contains(objName, ":") {
		return ""
	}
	if namespaced {
		return objName
	}
	if rest, ok := strings.CutPrefix(objName, legacyRenewalRolePrefix); ok && rest != "" {
		return rest
	}
	return ""
}

// accessNameOf reports whether objName is a name of switch name's access:
// one that starts with the per-identity prefix of the switch, whatever
// follows it, or the legacy name. Revocation finds objects by this, not by
// parseAccessName, so that a name the strict parse rejects (a generation
// beyond int64, a malformed tag) is still revoked with the switch: a switch
// name has no colon, so the prefix belongs to this switch alone.
func accessNameOf(objName string, namespaced bool, name string) bool {
	if name == "" {
		return false
	}
	prefix := switchRenewalRolePrefix
	if namespaced {
		prefix = switchRolePrefix
	}
	return strings.HasPrefix(objName, prefix+name+":") || objName == legacyAccessName(name, namespaced)
}

// refersToSwitch reports whether a binding's roleRef names a role of switch
// name's access, of any identity or the legacy name.
func refersToSwitch(ref rbacv1.RoleRef, name string) bool {
	if ref.APIGroup != rbacv1.GroupName {
		return false
	}
	switch ref.Kind {
	case "Role":
		return accessNameOf(ref.Name, true, name)
	case "ClusterRole":
		return accessNameOf(ref.Name, false, name)
	}
	return false
}

// refersToLegacy reports whether a binding's roleRef names the role an
// earlier release gave switch name (legacyAccessName).
func refersToLegacy(ref rbacv1.RoleRef, name string) bool {
	if ref.APIGroup != rbacv1.GroupName {
		return false
	}
	switch ref.Kind {
	case "Role":
		return ref.Name == legacyAccessName(name, true)
	case "ClusterRole":
		return ref.Name == legacyAccessName(name, false)
	}
	return false
}

// switchLegacyRole reports whether ref names a role under a legacy name of
// switch name that is the switch's: it carries the per-switch labels or an
// owner reference to a Switch of that name. A legacy name of the switch's
// Role and RoleBinding is the switch's name itself, which anything in
// sonic-switches may have; only such evidence makes an object under it, or a
// binding of it, part of the switch's access. stripped reports a role that
// exists under the legacy name without either: the switch's legacy role
// whose labels and owner reference someone removed, or a role of someone
// else's that happens to have that name; the two cannot be told apart.
func (r *SwitchAccessReconciler) switchLegacyRole(ctx context.Context, ref rbacv1.RoleRef, name string) (owned, stripped bool, err error) {
	if !refersToLegacy(ref, name) {
		return false, false, nil
	}
	var role client.Object = &rbacv1.ClusterRole{}
	key := client.ObjectKey{Name: ref.Name}
	if ref.Kind == "Role" {
		role, key.Namespace = &rbacv1.Role{}, r.namespace()
	}
	if err := r.reader().Get(ctx, key, role); err != nil {
		if apierrors.IsNotFound(err) {
			return false, false, nil
		}
		return false, false, transient(err, "reading %s %s of switch %q", ref.Kind, ref.Name, name)
	}
	owned = ownedBy(role, name, "") || hasSwitchOwner(role, name)
	return owned, !owned, nil
}

// renewalRules let a switch read back and delete its own renewal request,
// under its fixed name, and no other request
// (docs/design/target-architecture-revised.md, "The switchlet";
// docs/design/spikes/k8s-mechanics.md, Q3). CSRs are cluster-scoped, so this
// is a ClusterRole per switch identity.
func renewalRules(name string) []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{{
		APIGroups: []string{certificatesv1.GroupName}, Resources: []string{"certificatesigningrequests"},
		ResourceNames: []string{enrollment.RenewalCSRName(name)}, Verbs: []string{"get", "list", "watch", "delete"},
	}}
}

func switchAccessLabels(name string) map[string]string {
	return map[string]string{
		switchAccessLabelSwitch: name, switchAccessLabelComponent: switchAccessComponent, labelManagedBy: managedBySonicOperator,
	}
}

func (r *SwitchAccessReconciler) objectMeta(sw *api.Switch) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name: sw.Name, Namespace: r.namespace(),
		Labels: switchAccessLabels(sw.Name),
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: sw.Name, UID: sw.UID,
			Controller: ptrTo(true),
		}},
	}
}

// ownedBy reports whether an object carries this controller's labels for the
// switch and, when uid is set, is controlled by that Switch.
func ownedBy(obj client.Object, name string, uid string) bool {
	l := obj.GetLabels()
	if l[switchAccessLabelSwitch] != name || l[switchAccessLabelComponent] != switchAccessComponent || l[labelManagedBy] != managedBySonicOperator {
		return false
	}
	if uid == "" {
		return true
	}
	ref := metav1.GetControllerOf(obj)
	return ref != nil && ref.Kind == "Switch" && ref.APIVersion == api.GroupVersion.String() && string(ref.UID) == uid
}

// conforms reports whether an object's metadata is exactly what this
// controller writes: the labels and owner of want, no annotations and no
// finalizers. approver_rbac_policy.yaml admits the approver's writes only in
// that shape.
func conforms(obj client.Object, want metav1.ObjectMeta) bool {
	return len(obj.GetAnnotations()) == 0 && len(obj.GetFinalizers()) == 0 &&
		maps.Equal(obj.GetLabels(), want.Labels) &&
		equality.Semantic.DeepEqual(obj.GetOwnerReferences(), want.OwnerReferences)
}

// conform resets an object's metadata to exactly what this controller
// writes. Every update the controller makes, except the release of an
// object being deleted (removeObject), goes through it: an annotation, a
// label or a finalizer that someone else added (kubectl annotate, kubectl
// apply's last-applied-configuration, or a switch on its own Lease) would
// otherwise be kept in the write, approver_rbac_policy.yaml would refuse it,
// and drift repair or the hand-over of a Lease would fail for good.
func conform(obj client.Object, want metav1.ObjectMeta) {
	obj.SetLabels(maps.Clone(want.Labels))
	obj.SetAnnotations(nil)
	obj.SetFinalizers(nil)
	obj.SetOwnerReferences(slices.Clone(want.OwnerReferences))
}

// retryAlreadyExists runs ensure once more when its create lost a race with
// another writer, so that the object the other writer created is checked
// like any existing one instead of failing the reconcile.
func retryAlreadyExists(ensure func() error) error {
	err := ensure()
	if apierrors.IsAlreadyExists(err) {
		err = ensure()
	}
	return err
}

func (r *SwitchAccessReconciler) ensureLease(ctx context.Context, sw *api.Switch) error {
	desired := &coordinationv1.Lease{ObjectMeta: r.objectMeta(sw)}
	lease := &coordinationv1.Lease{}
	// keep is the switchlet's certificate annotation, kept on a Lease the
	// current Switch owns; at the hand-over it goes with the earlier holder.
	keep := ""
	err := r.reader().Get(ctx, client.ObjectKeyFromObject(desired), lease)
	switch {
	case apierrors.IsNotFound(err):
		return client.IgnoreAlreadyExists(r.Create(ctx, desired))
	case err != nil:
		return err
	case ownedBy(lease, sw.Name, string(sw.UID)):
		// The switch writes spec and the annotation
		// sonic.k8c.io/client-certificate-not-after; anything else in the
		// metadata is not the controller's or the switchlet's, and a
		// finalizer would keep the Lease past the Switch. config/switch-access
		// confines what a switch may write (switch_policy.yaml); a Lease
		// written before that, or by someone else, is reset. The switchlet's
		// annotation is kept as it is: approver_rbac_policy.yaml admits it
		// in an update of a Lease only unchanged.
		keep = lease.Annotations[api.LeaseAnnotationClientCertificateNotAfter]
		if len(lease.Finalizers) == 0 && maps.Equal(lease.Labels, desired.Labels) &&
			equality.Semantic.DeepEqual(lease.OwnerReferences, desired.OwnerReferences) &&
			maps.Equal(lease.Annotations, leaseAnnotations(keep)) {
			return nil
		}
		logf.FromContext(ctx).Info("Lease of the switch carries metadata the controller did not write; resetting it",
			"lease", client.ObjectKeyFromObject(lease), "finalizers", lease.Finalizers, "annotations", slices.Sorted(maps.Keys(lease.Annotations)))
	case ownedBy(lease, sw.Name, ""):
		// Left over from an earlier Switch of the same name. Garbage
		// collection would delete it once it sees that owner is gone, and
		// leave this switch without a Lease until the next resync. The
		// Lease is handed to the current Switch instead, which garbage
		// collection checks before it deletes, and the earlier holder's
		// record is cleared: its spec, the annotations its switchlet wrote
		// (sonic.k8c.io/client-certificate-not-after), which describe the
		// earlier holder, and any finalizer or label someone added, which
		// approver_rbac_policy.yaml would refuse in the write. Nothing the
		// earlier switch could write to its Lease survives the hand-over.
		lease.Spec = coordinationv1.LeaseSpec{}
	default:
		// The switch is granted update on it either way; the manager does
		// not take over a Lease it did not create.
		logf.FromContext(ctx).Info("Lease of the switch exists and is not controlled by the Switch; leaving it alone",
			"lease", client.ObjectKeyFromObject(lease))
		return nil
	}
	deleting := !lease.DeletionTimestamp.IsZero()
	conform(lease, desired.ObjectMeta)
	if !deleting {
		lease.Annotations = leaseAnnotations(keep)
	}
	// Conditional on the version read.
	if err := r.Update(ctx, lease); err != nil {
		return err
	}
	if deleting {
		// The Lease had been deleted (garbage collection after the earlier
		// Switch went away, for example) and a finalizer kept it; without
		// finalizers it is gone now. The switch gets a new one.
		return client.IgnoreAlreadyExists(r.Create(ctx, desired))
	}
	return nil
}

// leaseAnnotations are the annotations of a Lease the controller writes:
// none, or the switchlet's certificate annotation with the value it has.
func leaseAnnotations(notAfter string) map[string]string {
	if notAfter == "" {
		return nil
	}
	return map[string]string{api.LeaseAnnotationClientCertificateNotAfter: notAfter}
}

// accessKind is one of the four kinds of per-switch RBAC objects.
type accessKind struct {
	kind       string
	namespaced bool
	binding    bool
}

var (
	kindRoleBinding        = accessKind{kind: "RoleBinding", namespaced: true, binding: true}
	kindClusterRoleBinding = accessKind{kind: "ClusterRoleBinding", binding: true}
	kindRole               = accessKind{kind: "Role", namespaced: true}
	kindClusterRole        = accessKind{kind: "ClusterRole"}
)

func (k accessKind) newObject() client.Object {
	switch k {
	case kindRoleBinding:
		return &rbacv1.RoleBinding{}
	case kindClusterRoleBinding:
		return &rbacv1.ClusterRoleBinding{}
	case kindRole:
		return &rbacv1.Role{}
	}
	return &rbacv1.ClusterRole{}
}

// counterpart is the role kind a binding kind refers to, and the reverse.
func (k accessKind) counterpart() accessKind {
	switch k {
	case kindRoleBinding:
		return kindRole
	case kindClusterRoleBinding:
		return kindClusterRole
	case kindRole:
		return kindRoleBinding
	}
	return kindClusterRoleBinding
}

func (k accessKind) list(ctx context.Context, c client.Reader, opts ...client.ListOption) ([]client.Object, error) {
	var out []client.Object
	switch k {
	case kindRoleBinding:
		l := &rbacv1.RoleBindingList{}
		if err := c.List(ctx, l, opts...); err != nil {
			return nil, err
		}
		for i := range l.Items {
			out = append(out, &l.Items[i])
		}
	case kindClusterRoleBinding:
		l := &rbacv1.ClusterRoleBindingList{}
		if err := c.List(ctx, l, opts...); err != nil {
			return nil, err
		}
		for i := range l.Items {
			out = append(out, &l.Items[i])
		}
	case kindRole:
		l := &rbacv1.RoleList{}
		if err := c.List(ctx, l, opts...); err != nil {
			return nil, err
		}
		for i := range l.Items {
			out = append(out, &l.Items[i])
		}
	default:
		l := &rbacv1.ClusterRoleList{}
		if err := c.List(ctx, l, opts...); err != nil {
			return nil, err
		}
		for i := range l.Items {
			out = append(out, &l.Items[i])
		}
	}
	return out, nil
}

// accessPair is one half of the access of a switch identity: a binding and
// the role of the same name that it binds. The RoleBinding and Role grant the
// switch its own objects in sonic-switches, the ClusterRoleBinding and
// ClusterRole its renewal request.
type accessPair struct {
	key         client.ObjectKey
	bindingKind string
	roleKind    string
	rules       []rbacv1.PolicyRule
}

// accessPairs are the halves of the access of the switch's current identity.
func (r *SwitchAccessReconciler) accessPairs(sw *api.Switch) []accessPair {
	identity := api.SwitchIdentityUsername(sw.Name, sw.UID, sw.Spec.ProvisioningGeneration)
	return []accessPair{
		{key: client.ObjectKey{Namespace: r.namespace(), Name: SwitchRoleName(identity)}, bindingKind: "RoleBinding", roleKind: "Role", rules: switchRules(sw.Name)},
		{key: client.ObjectKey{Name: SwitchRenewalRoleName(identity)}, bindingKind: "ClusterRoleBinding", roleKind: "ClusterRole", rules: renewalRules(sw.Name)},
	}
}

func (p accessPair) newBinding() client.Object {
	if p.bindingKind == "RoleBinding" {
		return &rbacv1.RoleBinding{}
	}
	return &rbacv1.ClusterRoleBinding{}
}

func (p accessPair) newRole() client.Object {
	if p.roleKind == "Role" {
		return &rbacv1.Role{}
	}
	return &rbacv1.ClusterRole{}
}

func (p accessPair) roleRef() rbacv1.RoleRef {
	return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: p.roleKind, Name: p.key.Name}
}

func (r *SwitchAccessReconciler) pairMeta(sw *api.Switch, p accessPair) metav1.ObjectMeta {
	m := r.objectMeta(sw)
	m.Name, m.Namespace = p.key.Name, p.key.Namespace
	return m
}

func (r *SwitchAccessReconciler) desiredRole(sw *api.Switch, p accessPair) client.Object {
	m := r.pairMeta(sw, p)
	if p.roleKind == "Role" {
		return &rbacv1.Role{ObjectMeta: m, Rules: p.rules}
	}
	return &rbacv1.ClusterRole{ObjectMeta: m, Rules: p.rules}
}

func (r *SwitchAccessReconciler) desiredBinding(sw *api.Switch, p accessPair) client.Object {
	m := r.pairMeta(sw, p)
	subjects := []rbacv1.Subject{{
		Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName,
		Name: api.SwitchIdentityUsername(sw.Name, sw.UID, sw.Spec.ProvisioningGeneration),
	}}
	if p.bindingKind == "RoleBinding" {
		return &rbacv1.RoleBinding{ObjectMeta: m, RoleRef: p.roleRef(), Subjects: subjects}
	}
	return &rbacv1.ClusterRoleBinding{ObjectMeta: m, RoleRef: p.roleRef(), Subjects: subjects}
}

func bindingOf(obj client.Object) (rbacv1.RoleRef, []rbacv1.Subject) {
	switch b := obj.(type) {
	case *rbacv1.RoleBinding:
		return b.RoleRef, b.Subjects
	case *rbacv1.ClusterRoleBinding:
		return b.RoleRef, b.Subjects
	}
	return rbacv1.RoleRef{}, nil
}

func setSubjects(obj client.Object, subjects []rbacv1.Subject) {
	switch b := obj.(type) {
	case *rbacv1.RoleBinding:
		b.Subjects = subjects
	case *rbacv1.ClusterRoleBinding:
		b.Subjects = subjects
	}
}

// rulesOf returns a role's rules and whether it is an aggregated
// ClusterRole.
func rulesOf(obj client.Object) ([]rbacv1.PolicyRule, bool) {
	switch o := obj.(type) {
	case *rbacv1.Role:
		return o.Rules, false
	case *rbacv1.ClusterRole:
		return o.Rules, o.AggregationRule != nil
	}
	return nil, false
}

// setRules writes the rules of a role and drops an aggregation rule.
func setRules(obj client.Object, rules []rbacv1.PolicyRule) {
	switch o := obj.(type) {
	case *rbacv1.Role:
		o.Rules = rules
	case *rbacv1.ClusterRole:
		o.Rules, o.AggregationRule = rules, nil
	}
}

// roleIsDesired reports whether a role is exactly what Grant writes.
func roleIsDesired(current, desired client.Object) bool {
	rules, aggregated := rulesOf(current)
	want, _ := rulesOf(desired)
	return current.GetDeletionTimestamp().IsZero() && !aggregated && equality.Semantic.DeepEqual(rules, want) &&
		conforms(current, metaOf(desired))
}

// bindingIsDesired reports whether a binding is exactly what Grant writes:
// the switch's current identity is its only subject.
func bindingIsDesired(current, desired client.Object) bool {
	ref, subjects := bindingOf(current)
	wantRef, want := bindingOf(desired)
	return current.GetDeletionTimestamp().IsZero() && ref == wantRef && equality.Semantic.DeepEqual(subjects, want) &&
		conforms(current, metaOf(desired))
}

// bindingGrantsOnly reports whether a binding binds the role of its name to
// exactly the subjects of desired, the switch's current identity, whatever
// else about it drifted: writing that role then grants no one else.
func bindingGrantsOnly(current, desired client.Object) bool {
	ref, subjects := bindingOf(current)
	wantRef, want := bindingOf(desired)
	return ref == wantRef && equality.Semantic.DeepEqual(subjects, want)
}

func metaOf(obj client.Object) metav1.ObjectMeta {
	return metav1.ObjectMeta{Labels: obj.GetLabels(), OwnerReferences: obj.GetOwnerReferences()}
}

// bindsSwitch reports whether a subject is a user of the switch's name, an
// identity of the switch of any Switch object and generation.
func bindsSwitch(subjects []rbacv1.Subject, name string) bool {
	return slices.ContainsFunc(subjects, func(s rbacv1.Subject) bool {
		return s.Kind == rbacv1.UserKind && strings.HasPrefix(s.Name, "switch:"+name+":")
	})
}

// hasSwitchOwner reports whether an object has an owner reference to a
// Switch of the given name, whatever its UID.
func hasSwitchOwner(obj client.Object, name string) bool {
	return slices.ContainsFunc(obj.GetOwnerReferences(), func(ref metav1.OwnerReference) bool {
		return ref.APIVersion == api.GroupVersion.String() && ref.Kind == "Switch" && ref.Name == name
	})
}

func objectRef(obj client.Object) string {
	if obj.GetNamespace() == "" {
		return obj.GetName()
	}
	return obj.GetNamespace() + "/" + obj.GetName()
}

// leftObject is an object of a switch's access, or one at a name of it, that
// revocation or a grant could neither remove nor make safe, and that needs
// an operator: someone else's finalizer keeps it and its per-switch labels
// were removed, it lacks the per-switch labels and binds someone else too,
// or it is not the switch's and occupies a name of the current identity's
// access (BlocksGrant).
type leftObject struct {
	Kind   string
	Object client.Object
	Reason string
	// BlocksGrant marks an object at a name of the current identity's
	// access: the grant is not written while it exists.
	BlocksGrant bool
}

func (o *leftObject) Error() string {
	return fmt.Sprintf("%s %s: %s", o.Kind, objectRef(o.Object), o.Reason)
}

func leftBehind(kind string, obj client.Object, format string, args ...any) *leftObject {
	return &leftObject{Kind: kind, Object: obj.DeepCopyObject().(client.Object), Reason: fmt.Sprintf(format, args...)}
}

// blocking marks a leftObject in err as blocking the grant.
func blocking(err error) error {
	var l *leftObject
	if errors.As(err, &l) {
		l.BlocksGrant = true
	}
	return err
}

// RevocationIncompleteError names the objects of a switch's access that are
// left and need an operator. Retrying does not help until the operator
// acted. It does not unwrap to the API errors behind it, so that
// client.IgnoreNotFound never takes a stuck revocation for a finished one.
type RevocationIncompleteError struct {
	Switch  string
	Objects []*leftObject
	// Granted is set by Grant when it wrote the current identity's access
	// all the same: every object left is a binding under a name that is not
	// one of the switch's and that refers to none of the current identity's
	// roles, so writing them adds nothing to what that binding grants.
	Granted bool
}

func (e *RevocationIncompleteError) Error() string {
	parts := make([]string, 0, len(e.Objects))
	for _, o := range e.Objects {
		parts = append(parts, o.Error())
	}
	return fmt.Sprintf("access of switch %q left in place: %s", e.Switch, strings.Join(parts, "; "))
}

func (e *RevocationIncompleteError) blocksGrant() bool {
	return slices.ContainsFunc(e.Objects, func(o *leftObject) bool { return o.BlocksGrant })
}

// accessErrors collects the errors of the steps of Revoke and Grant.
type accessErrors struct {
	name  string
	left  []*leftObject
	other []error
}

func (a *accessErrors) add(err error) {
	if err == nil {
		return
	}
	var l *leftObject
	if errors.As(err, &l) {
		a.left = append(a.left, l)
		return
	}
	a.other = append(a.other, err)
}

func (a *accessErrors) err() error {
	errs := slices.Clone(a.other)
	if len(a.left) > 0 {
		errs = append(errs, &RevocationIncompleteError{Switch: a.name, Objects: a.left})
	}
	return errors.Join(errs...)
}

// transient wraps an error that a retry may resolve, such as a conflict. An
// API NotFound is kept as text only (see RevocationIncompleteError).
func transient(err error, format string, args ...any) error {
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("%s: %v", fmt.Sprintf(format, args...), err)
	}
	return fmt.Errorf("%s: %w", fmt.Sprintf(format, args...), err)
}

// writeFailed classifies a failed delete or update of an object being
// removed: gone, refused (by RBAC or the approver's admission policy, which
// a retry does not change), or transient.
func writeFailed(kind string, obj client.Object, what string, err error) error {
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case apierrors.IsForbidden(err), apierrors.IsInvalid(err):
		return leftBehind(kind, obj, "%s was refused: %v", what, err)
	}
	return transient(err, "%s %s: %s", kind, objectRef(obj), what)
}

// Grant writes the access of an enrolled switch: its Lease, and the Role,
// RoleBinding, ClusterRole and ClusterRoleBinding of its current identity.
// It first takes the switch's lock and reads the Switch again from
// kube-apiserver: a grant for a Switch that was deleted, re-created or moved
// to another generation since sw was read is refused, so that it cannot
// write after a Revoke of that identity finished. Then it revokes every other
// identity of the switch, as Revoke does, and the objects of earlier
// releases (legacy names); if one of them is left and needs an operator,
// Grant writes nothing and returns a RevocationIncompleteError that names it
// as blocking the grant. The one exception is a binding under a name that is
// not one of the switch's (found by its roleRef or subject) that the
// approver may not delete and that refers to none of the current identity's
// roles: writing the access adds nothing to what it grants, so Grant writes
// the access and returns the error with Granted set, which reports it. A
// binding of any name that refers to a role of the current identity, and
// that is not the switch's own, blocks the grant: writing that role would
// give it the role's permissions. A role is created or changed only while
// the binding of its name is absent or binds it to the switch's current
// identity alone; an object that is not the switch's at one of the current
// identity's names is not taken over, and is returned the same way. The
// switch's other objects (SwitchConfig, Secret) are written by the compiler;
// a RoleBinding that names objects that do not exist yet grants nothing
// until they do.
func (r *SwitchAccessReconciler) Grant(ctx context.Context, sw *api.Switch) error {
	if !switchEnrolled(sw) {
		return fmt.Errorf("switch %q is not enrolled at provisioning generation %d", sw.Name, sw.Spec.ProvisioningGeneration)
	}
	ctx, cancel := context.WithTimeout(ctx, switchAccessTimeout)
	defer cancel()
	unlock := r.lock(sw.Name)
	defer unlock()
	identity := api.SwitchIdentityUsername(sw.Name, sw.UID, sw.Spec.ProvisioningGeneration)
	current := &api.Switch{}
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(sw), current); err != nil {
		return transient(err, "reading switch %q before granting %s", sw.Name, identity)
	}
	if current.UID != sw.UID || !switchEnrolled(current) || current.Spec.ProvisioningGeneration != sw.Spec.ProvisioningGeneration {
		return fmt.Errorf("switch %q changed before the access of %s was written; it is not granted", sw.Name, identity)
	}

	pairs := r.accessPairs(sw)
	errs := r.revoke(ctx, sw.Name, currentNames(pairs), true)
	if len(errs.other) > 0 || slices.ContainsFunc(errs.left, func(o *leftObject) bool { return o.BlocksGrant }) {
		return errs.err()
	}
	// Only bindings that cannot reach the current identity's roles are left
	// (errs.left); they are reported when the access is written.
	unreachable := errs.left
	errs = &accessErrors{name: sw.Name, left: slices.Clone(unreachable)}
	for _, p := range pairs {
		errs.add(r.secureBinding(ctx, sw, p))
	}
	if len(errs.left) > len(unreachable) || len(errs.other) > 0 {
		return errs.err()
	}
	if err := r.ensureLease(ctx, sw); err != nil {
		return err
	}
	for _, p := range pairs {
		if err := retryAlreadyExists(func() error { return r.ensureRole(ctx, sw, p) }); err != nil {
			errs.add(err)
			return errs.err()
		}
		if err := retryAlreadyExists(func() error { return r.ensureBinding(ctx, sw, p) }); err != nil {
			errs.add(err)
			return errs.err()
		}
	}
	if len(unreachable) > 0 {
		return &RevocationIncompleteError{Switch: sw.Name, Objects: unreachable, Granted: true}
	}
	return nil
}

// currentNames are the kind/name keys of the roles and bindings of the
// access pairs of the current identity.
func currentNames(pairs []accessPair) map[string]bool {
	out := map[string]bool{}
	for _, p := range pairs {
		out[p.bindingKind+"/"+p.key.Name] = true
		out[p.roleKind+"/"+p.key.Name] = true
	}
	return out
}

// secureBinding brings the binding of p into a state in which writing the
// role of p grants no one but the switch's current identity: absent, or
// binding the role to that identity alone. A binding of the current Switch
// that ensureBinding updates in place, over a role that is already exactly
// the per-switch one, is left to it. A binding of the switch that grants
// more is removed as Revoke removes it; one that is not the switch's blocks
// the grant.
func (r *SwitchAccessReconciler) secureBinding(ctx context.Context, sw *api.Switch, p accessPair) error {
	b := p.newBinding()
	if err := r.reader().Get(ctx, p.key, b); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return transient(err, "reading %s %s of switch %q", p.bindingKind, p.key.Name, sw.Name)
	}
	if bindingGrantsOnly(b, r.desiredBinding(sw, p)) {
		return nil
	}
	if ref, _ := bindingOf(b); ownedBy(b, sw.Name, string(sw.UID)) && b.GetDeletionTimestamp().IsZero() && ref == p.roleRef() {
		role := p.newRole()
		err := r.reader().Get(ctx, p.key, role)
		switch {
		case err == nil && roleIsDesired(role, r.desiredRole(sw, p)):
			return nil
		case err != nil && !apierrors.IsNotFound(err):
			return transient(err, "reading %s %s of switch %q", p.roleKind, p.key.Name, sw.Name)
		}
	}
	return r.removeBinding(ctx, p.bindingKind, b, sw.Name, true)
}

// bindingSafe is checked right before a role is written: the binding of its
// name must be absent or bind it to the switch's current identity alone. It
// catches a binding created at that name after secureBinding looked.
func (r *SwitchAccessReconciler) bindingSafe(ctx context.Context, sw *api.Switch, p accessPair) error {
	b := p.newBinding()
	if err := r.reader().Get(ctx, p.key, b); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return transient(err, "reading %s %s of switch %q", p.bindingKind, p.key.Name, sw.Name)
	}
	if bindingGrantsOnly(b, r.desiredBinding(sw, p)) {
		return nil
	}
	_, subjects := bindingOf(b)
	return blocking(leftBehind(p.bindingKind, b, "it binds %v, not only the switch's current identity; %s %s is not written while it exists",
		subjectNames(subjects), p.roleKind, p.key.Name))
}

func (r *SwitchAccessReconciler) ensureRole(ctx context.Context, sw *api.Switch, p accessPair) error {
	desired := r.desiredRole(sw, p)
	current := p.newRole()
	err := r.reader().Get(ctx, p.key, current)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return transient(err, "reading %s %s of switch %q", p.roleKind, p.key.Name, sw.Name)
	case roleIsDesired(current, desired):
		return nil
	}
	if err := r.bindingSafe(ctx, sw, p); err != nil {
		return err
	}
	switch {
	case apierrors.IsNotFound(err):
		return r.Create(ctx, desired)
	case !ownedBy(current, sw.Name, ""):
		if !hasSwitchOwner(current, sw.Name) {
			return blocking(leftBehind(p.roleKind, current,
				"it is not the switch's (it has neither the per-switch labels nor an owner reference to Switch %s); the approver does not take it over, and the switch's access is not written while it exists",
				sw.Name))
		}
		// Owned by the Switch, but someone removed its labels.
		if err := r.deleteUnlabelled(ctx, p.roleKind, current); err != nil {
			return blocking(err)
		}
		return r.Create(ctx, desired)
	case !ownedBy(current, sw.Name, string(sw.UID)) || !current.GetDeletionTimestamp().IsZero():
		// Of another Switch of the same name (its UID would have to have the
		// same tag), or held by a finalizer after a deletion; an update
		// would only remove it.
		if err := r.removeObject(ctx, p.roleKind, current, sw.Name); err != nil {
			return blocking(err)
		}
		return r.Create(ctx, desired)
	}
	rules, _ := rulesOf(desired)
	setRules(current, rules)
	conform(current, metaOf(desired))
	return r.Update(ctx, current)
}

func (r *SwitchAccessReconciler) ensureBinding(ctx context.Context, sw *api.Switch, p accessPair) error {
	desired := r.desiredBinding(sw, p)
	current := p.newBinding()
	if err := r.reader().Get(ctx, p.key, current); err != nil {
		if apierrors.IsNotFound(err) {
			return r.Create(ctx, desired)
		}
		return transient(err, "reading %s %s of switch %q", p.bindingKind, p.key.Name, sw.Name)
	}
	if bindingIsDesired(current, desired) {
		return nil
	}
	if ref, _ := bindingOf(current); !ownedBy(current, sw.Name, string(sw.UID)) || ref != p.roleRef() || !current.GetDeletionTimestamp().IsZero() {
		// Of another Switch of the same name, not the switch's, a different
		// roleRef, which is immutable, or held by a finalizer after a
		// deletion.
		if err := r.removeBinding(ctx, p.bindingKind, current, sw.Name, true); err != nil {
			return err
		}
		return r.Create(ctx, desired)
	}
	_, subjects := bindingOf(desired)
	setSubjects(current, subjects)
	conform(current, metaOf(desired))
	return r.Update(ctx, current)
}

// Revoke takes the access of every identity of the switch away. It finds
// the switch's bindings and roles of every identity by their names, whatever
// their labels (accessObjects), removes the RoleBindings and
// ClusterRoleBindings, then the Roles and ClusterRoles. Each step is tried
// whatever happened in the others, so that the access is ineffective as soon
// as either half of a grant is gone: a binding that cannot be removed grants
// nothing once its role is, and a role, once removed, is never written again
// under that identity's name. The second argument, the UID of the current
// Switch (empty when it is gone), is not needed: the objects of every Switch
// of that name are removed. The Lease stays; the next enrolled identity of
// the same switch uses it.
//
// An object that is left and needs an operator is returned in a
// RevocationIncompleteError: a per-switch object that someone else's
// finalizer keeps and whose per-switch labels were removed; an object
// without the per-switch labels that binds an identity of the switch, or
// that such a binding left behind refers to, and that the approver may not
// delete; and a binding of any name that refers to a role of the switch and
// that the approver may not delete. Other errors are transient.
func (r *SwitchAccessReconciler) Revoke(ctx context.Context, name string, _ string) error {
	ctx, cancel := context.WithTimeout(ctx, switchAccessTimeout)
	defer cancel()
	unlock := r.lock(name)
	defer unlock()
	return r.revoke(ctx, name, nil, false).err()
}

// revokeSwitch is Revoke for a Switch that exists and is not enrolled. It
// also reports, as blocking the grant, what is left at the names of the
// switch's current identity, or refers to its roles, that is not the
// switch's: the next enrollment would be refused for it
// (api.SwitchConditionAccessRevocationIncomplete with ReasonAccessGrantBlocked),
// so that the condition the CSR approver set on a refused grant stays while
// its cause does and goes with it.
func (r *SwitchAccessReconciler) revokeSwitch(ctx context.Context, sw *api.Switch) error {
	ctx, cancel := context.WithTimeout(ctx, switchAccessTimeout)
	defer cancel()
	unlock := r.lock(sw.Name)
	defer unlock()
	var cur map[string]bool
	if sw.DeletionTimestamp.IsZero() && sw.Spec.ProvisioningGeneration > 0 {
		cur = currentNames(r.accessPairs(sw))
	}
	return r.revoke(ctx, sw.Name, cur, false).err()
}

// revoke is Revoke without the lock. cur names (by kind/name) the roles and
// bindings of the switch's current identity, if any. Grant (granting) spares
// them, and every object left blocks its grant except a binding under a name
// that is not the switch's that refers to none of them. Otherwise they are
// revoked like the others, and what is left at them, or of another kind
// refers to them, and is not the switch's is reported as blocking the next
// grant.
func (r *SwitchAccessReconciler) revoke(ctx context.Context, name string, cur map[string]bool, granting bool) *accessErrors {
	errs := &accessErrors{name: name}
	for _, k := range []accessKind{kindRoleBinding, kindClusterRoleBinding, kindRole, kindClusterRole} {
		objs, strays, err := r.accessObjects(ctx, name, k)
		if err != nil {
			errs.add(err)
			continue
		}
		for _, o := range strays {
			// Reported, never changed, and never blocking the grant: it
			// binds no identity of the switch and refers to none of the
			// current identity's roles (kubermatic-labs/sonic-operator#155).
			ref, subjects := bindingOf(o)
			errs.add(leftBehind(k.kind, o,
				"it binds %s %s, the name an earlier release gave the switch's role, to %v, and neither carries the per-switch labels or an owner reference to Switch %s: it may be the switch's old access whose labels someone removed, which still grants what that role grants, or objects of the same name that are not the switch's. The approver changes neither; check them, and delete them if they are left over",
				ref.Kind, ref.Name, subjectNames(subjects), name))
		}
		for _, o := range objs {
			key := k.kind + "/" + o.GetName()
			if granting && cur[key] {
				continue
			}
			ref, _ := bindingOf(o)
			refersToCurrent := k.binding && cur[ref.Kind+"/"+ref.Name]
			var err error
			if k.binding {
				err = r.revokeBinding(ctx, name, k, o, cur[key] || refersToCurrent)
			} else {
				err = r.revokeRole(ctx, name, k, o, cur[key])
			}
			var l *leftObject
			if errors.As(err, &l) && (cur[key] || refersToCurrent || (granting && accessNameOf(o.GetName(), k.namespaced, name))) {
				l.BlocksGrant = true
			}
			errs.add(err)
		}
	}
	return errs
}

// accessObjects returns the objects of kind k that belong to switch name's
// access, whatever their labels:
//   - every role and binding at a name of the switch (accessNameOf): the
//     names of every identity, any generation, any earlier Switch of the
//     same name, and the legacy name;
//   - every binding, of any name, whose roleRef names such a role or that
//     binds a user switch:<name>:... (bindsSwitch).
//
// A binding found only by a legacy name (its own or its roleRef's) and that
// binds no identity of the switch is the switch's only if it, or the legacy
// role it binds, carries the per-switch labels or an owner reference to a
// Switch of that name: the legacy name of a RoleBinding is the switch's name
// itself, and a binding of someone else's under it (such as
// sonic-operator-switch-access) would otherwise block the switch's grant
// for good.
//
// Roles and RoleBindings are listed in the switch namespace, ClusterRoles and
// ClusterRoleBindings cluster-wide, without a label selector: an object
// whose labels someone removed is found all the same. The lists are read
// from kube-apiserver, not from a cache: the approver holds no watch on RBAC
// objects, and revocation must not miss an object written just before it.
// Roles are listed as metadata only, their names are all that is needed,
// and only those of the switch are read in full.
//
// strays are the bindings found by a legacy name alone whose legacy role
// exists without the per-switch labels and an owner reference (see
// switchLegacyRole): they are not the switch's by any evidence, so they are
// neither changed nor in the way of a grant, but they are reported
// (kubermatic-labs/sonic-operator#155).
func (r *SwitchAccessReconciler) accessObjects(ctx context.Context, name string, k accessKind) (out, strays []client.Object, err error) {
	var opts []client.ListOption
	if k.namespaced {
		opts = append(opts, client.InNamespace(r.namespace()))
	}
	if k.binding {
		listed, err := k.list(ctx, r.reader(), opts...)
		if err != nil {
			return nil, nil, transient(err, "listing the %ss of switch %q", k.kind, name)
		}
		for _, o := range listed {
			of, stray, err := classifyBinding(o, k, name, func(ref rbacv1.RoleRef) (bool, bool, error) {
				return r.switchLegacyRole(ctx, ref, name)
			})
			if err != nil {
				return nil, nil, err
			}
			if stray {
				strays = append(strays, o)
			}
			if of {
				out = append(out, o)
			}
		}
	} else {
		listed := &metav1.PartialObjectMetadataList{}
		listed.SetGroupVersionKind(rbacv1.SchemeGroupVersion.WithKind(k.kind + "List"))
		if err := r.reader().List(ctx, listed, opts...); err != nil {
			return nil, nil, transient(err, "listing the %ss of switch %q", k.kind, name)
		}
		for _, m := range listed.Items {
			if !accessNameOf(m.Name, k.namespaced, name) {
				continue
			}
			o := k.newObject()
			if err := r.reader().Get(ctx, client.ObjectKey{Namespace: m.Namespace, Name: m.Name}, o); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return nil, nil, transient(err, "reading %s %s of switch %q", k.kind, m.Name, name)
			}
			out = append(out, o)
		}
	}
	byName := func(a, b client.Object) int { return strings.Compare(a.GetName(), b.GetName()) }
	slices.SortFunc(out, byName)
	slices.SortFunc(strays, byName)
	return out, strays, nil
}

// classifyBinding tells whether binding o of kind k is of switch name's
// access (of), or a stray (see accessObjects). legacyRole judges the role a
// binding found by a legacy name alone refers to (see switchLegacyRole).
func classifyBinding(o client.Object, k accessKind, name string, legacyRole func(rbacv1.RoleRef) (owned, stripped bool, err error)) (of, stray bool, err error) {
	ref, subjects := bindingOf(o)
	byName, byRef := accessNameOf(o.GetName(), k.namespaced, name), refersToSwitch(ref, name)
	legacyName, legacyRef := o.GetName() == legacyAccessName(name, k.namespaced), refersToLegacy(ref, name)
	switch {
	case bindsSwitch(subjects, name), byName && !legacyName, byRef && !legacyRef:
		return true, false, nil
	case !byName && !byRef:
		return false, false, nil
	case ownedBy(o, name, "") || hasSwitchOwner(o, name):
		return true, false, nil
	}
	// Found by a legacy name alone, which is any name in sonic-switches: it
	// is the switch's only if the role it binds is
	// (kubermatic-labs/sonic-operator#124).
	owned, stripped, err := legacyRole(ref)
	return owned, stripped, err
}

// revokeBinding removes a binding of switch name's access (removeBinding).
// current marks one at a name of the switch's current identity, or that
// refers to one of its roles: if it is not the switch's, it is reported as
// blocking the next grant.
func (r *SwitchAccessReconciler) revokeBinding(ctx context.Context, name string, k accessKind, b client.Object, current bool) error {
	_, subjects := bindingOf(b)
	if err := r.removeBinding(ctx, k.kind, b, name, current); err != nil {
		return err
	}
	if bindsSwitch(subjects, name) {
		logf.FromContext(ctx).Info("Revoked switch API access", "switch", name, "object", objectRef(b), "user", subjectNames(subjects))
	}
	return nil
}

// revokeRole removes a role of switch name's access. One that is not the
// switch's (neither labels nor an owner reference) is left alone unless the
// binding of its name binds it to an identity of the switch: the approver
// may not delete it, and it is reported. One at a name of the switch's
// current identity (current) is reported as blocking the next grant.
func (r *SwitchAccessReconciler) revokeRole(ctx context.Context, name string, k accessKind, role client.Object, current bool) error {
	switch {
	case ownedBy(role, name, ""):
		return r.removeObject(ctx, k.kind, role, name)
	case hasSwitchOwner(role, name):
		// The switch's, but someone removed its labels.
		return r.deleteUnlabelled(ctx, k.kind, role)
	case current:
		return blocking(leftBehind(k.kind, role,
			"it is not the switch's (it has neither the per-switch labels nor an owner reference to Switch %s); the approver does not take it over, and the switch's access is not written while it exists",
			name))
	}
	bk := k.counterpart()
	b := bk.newObject()
	err := r.reader().Get(ctx, client.ObjectKeyFromObject(role), b)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return transient(err, "reading %s %s of switch %q", bk.kind, objectRef(role), name)
	default:
		if ref, subjects := bindingOf(b); ref.Kind == k.kind && ref.Name == role.GetName() && bindsSwitch(subjects, name) {
			return leftBehind(k.kind, role, "it has neither the per-switch labels nor an owner reference to the Switch, so the approver may not delete it, and %s %s binds it to %v",
				bk.kind, objectRef(b), subjectNames(subjects))
		}
	}
	logf.FromContext(ctx).Info(k.kind+" at a name of the switch's access is not the switch's, and nothing binds it to the switch; leaving it alone",
		"switch", name, "object", objectRef(role))
	return nil
}

// removeBinding removes a binding of switch name's access, as Revoke and, for
// a binding that is not exactly the switch's own, Grant do:
//   - a per-switch binding (ownedBy) is deleted and, if a finalizer holds
//     it, released (removeObject);
//   - the per-switch binding of another switch (see otherSwitchOf) that
//     someone also bound to an identity of the switch loses those subjects,
//     and keeps the other switch's (removeSubjects);
//   - a binding without the per-switch labels that binds an identity of the
//     switch or is owned by the Switch is deleted; the approver's admission
//     policy admits that delete and no other write of it;
//   - any other binding is not the switch's. Grant refuses to write the
//     switch's access while it occupies one of its names or refers to one
//     of its roles (granting); Revoke reports one that refers to a role of
//     the switch, which the approver may not delete, and leaves any other
//     alone.
func (r *SwitchAccessReconciler) removeBinding(ctx context.Context, kind string, b client.Object, name string, granting bool) error {
	ref, subjects := bindingOf(b)
	var err error
	switch {
	case ownedBy(b, name, ""):
		err = r.removeObject(ctx, kind, b, name)
	case bindsSwitch(subjects, name) && otherSwitchOf(kind, b, name) != "":
		err = r.removeSubjects(ctx, kind, b, name, otherSwitchOf(kind, b, name))
	case bindsSwitch(subjects, name) || hasSwitchOwner(b, name):
		err = r.deleteUnlabelled(ctx, kind, b)
	case granting:
		return blocking(leftBehind(kind, b, "it is not the switch's (it lacks the per-switch labels) and binds %s %s to %v; the switch's access is not written while it exists",
			ref.Kind, ref.Name, subjectNames(subjects)))
	case refersToSwitch(ref, name):
		return leftBehind(kind, b, "it is not the switch's (it lacks the per-switch labels) and binds %s %s, a role of the switch's access, to %v; the approver may not delete it",
			ref.Kind, ref.Name, subjectNames(subjects))
	default:
		logf.FromContext(ctx).Info(kind+" at a name of the switch's access is not the switch's and binds none of its identities; leaving it alone",
			"switch", name, "object", objectRef(b))
		return nil
	}
	if granting {
		return blocking(err)
	}
	return err
}

// otherSwitchOf returns the switch, other than name, whose own per-switch
// binding b is: b carries that switch's per-switch labels, is at a name of
// its access and binds the role of its own name. It returns "" for any other
// binding.
func otherSwitchOf(kind string, b client.Object, name string) string {
	other := parseAccessName(b.GetName(), kind == kindRoleBinding.kind)
	if ref, _ := bindingOf(b); other == "" || other == name || !ownedBy(b, other, "") || ref.Name != b.GetName() {
		return ""
	}
	return other
}

// identityOfAccessName returns the switch identity a per-identity name
// stands for, or "" for any other name (a legacy one, for example).
func identityOfAccessName(objName string, namespaced bool) string {
	prefix := switchRenewalRolePrefix
	if namespaced {
		prefix = switchRolePrefix
	}
	if rest, ok := strings.CutPrefix(objName, prefix); ok && parseAccessName(objName, namespaced) != "" {
		return "switch:" + rest
	}
	return ""
}

// removeSubjects takes the identities of switch name away from b, the
// per-switch binding of the switch other (see otherSwitchOf) that someone
// also bound to them. Deleting b, as a binding of name's access is deleted,
// would take other's access away, silently, until other's next grant. The
// approver's admission policy admits an update of b that leaves exactly one
// subject, the identity its name stands for, so b is rewritten to that
// subject if it binds it: other keeps its access, and anyone else someone
// added loses it too, as other's next grant would make it. If b does not bind
// that identity, or the update is refused (someone also changed b's
// metadata, for example), b is deleted as other's own revocation would, and
// other gets its access back with its next grant. Either way name's
// identities lose the access b gave them, and the change is reported with a
// warning event (see reportSubjectsRemoved).
func (r *SwitchAccessReconciler) removeSubjects(ctx context.Context, kind string, b client.Object, name, other string) error {
	_, subjects := bindingOf(b)
	own := identityOfAccessName(b.GetName(), kind == kindRoleBinding.kind)
	i := slices.IndexFunc(subjects, func(s rbacv1.Subject) bool { return own != "" && s.Kind == rbacv1.UserKind && s.Name == own })
	if i >= 0 && b.GetDeletionTimestamp().IsZero() {
		updated := b.DeepCopyObject().(client.Object)
		setSubjects(updated, []rbacv1.Subject{subjects[i]})
		err := r.Update(ctx, updated)
		switch {
		case err == nil:
			r.reportSubjectsRemoved(ctx, kind, b, name, other, fmt.Sprintf("removed every subject but %s from it, so switch %s keeps its access", own, other))
			return nil
		case apierrors.IsNotFound(err):
			return nil
		case !apierrors.IsForbidden(err) && !apierrors.IsInvalid(err):
			return transient(err, "%s %s: removing the identities of switch %q from switch %q's binding", kind, objectRef(b), name, other)
		}
		logf.FromContext(ctx).Info("Removing the identities of a switch from another switch's binding was refused; deleting the binding",
			"switch", name, "object", objectRef(b), "error", err.Error())
	}
	if err := r.removeObject(ctx, kind, b, other); err != nil {
		return err
	}
	r.reportSubjectsRemoved(ctx, kind, b, name, other, fmt.Sprintf("deleted it; switch %s gets its access back with its next grant", other))
	return nil
}

// reportSubjectsRemoved emits a warning event, reason
// AccessRevocationIncomplete, about b, the binding of switch other that also
// bound identities of switch name, which revoking them changed (what says
// how). The event is on Switch name if it exists, else on Switch other, else
// on b; b is its related object. Someone bound a switch's identity to
// another switch's access, which an operator should look into.
func (r *SwitchAccessReconciler) reportSubjectsRemoved(ctx context.Context, kind string, b client.Object, name, other, what string) {
	_, subjects := bindingOf(b)
	revoked := subjectNames(slices.DeleteFunc(slices.Clone(subjects), func(s rbacv1.Subject) bool { return !bindsSwitch([]rbacv1.Subject{s}, name) }))
	logf.FromContext(ctx).Info("Revoked switch API access granted by another switch's binding", "switch", name, "object", objectRef(b), "user", revoked, "bindingOf", other)
	if r.Recorder == nil {
		return
	}
	regarding := b
	for _, n := range []string{name, other} {
		sw := &api.Switch{}
		if err := r.reader().Get(ctx, client.ObjectKey{Name: n}, sw); err == nil {
			regarding = sw
			break
		}
	}
	related := runtime.Object(b)
	if regarding == b {
		related = nil
	}
	r.Recorder.Eventf(regarding, related, corev1.EventTypeWarning, ReasonAccessRevocationIncomplete, "SwitchAccess",
		"%s %s of switch %s also bound %v, identities of switch %s, whose access is revoked; the approver %s. Check who bound them",
		kind, objectRef(b), other, revoked, name, what)
}

// removeObject deletes exactly the per-switch object that was read
// (ownedBy). The delete needs only the per-switch labels
// (approver_rbac_policy.yaml), so it is sent first, whatever else changed on
// the object. A finalizer someone else put on it keeps it after the delete,
// and with a binding the access it grants, so the object is then released:
// an update that removes its finalizers and changes nothing else. The object
// is being deleted, so that update removes it; the policy admits it for any
// object that still carries the per-switch labels, whatever else someone
// added to it (a second subject, other rules, annotations, another owner).
// RBAC does not check a write that changes nothing but finalizers and owner
// references against the role a binding refers to, so it succeeds even if
// that role is gone or grants what the approver does not hold.
func (r *SwitchAccessReconciler) removeObject(ctx context.Context, kind string, obj client.Object, name string) error {
	uid := obj.GetUID()
	if obj.GetDeletionTimestamp().IsZero() {
		rv := obj.GetResourceVersion()
		if err := r.Delete(ctx, obj, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil {
			return writeFailed(kind, obj, "deleting it", err)
		}
		if len(obj.GetFinalizers()) == 0 {
			return nil
		}
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return transient(err, "reading %s %s after deleting it", kind, objectRef(obj))
		}
		if obj.GetUID() != uid {
			return nil
		}
	}
	finalizers := obj.GetFinalizers()
	switch {
	case len(finalizers) == 0:
		return nil
	case !ownedBy(obj, name, ""):
		return leftBehind(kind, obj, "finalizers %v keep it after its deletion, and its per-switch labels were removed, so the approver may not remove them", finalizers)
	}
	obj.SetFinalizers(nil)
	if err := r.Update(ctx, obj); err != nil {
		return writeFailed(kind, obj, fmt.Sprintf("removing the finalizers %v that keep it after its deletion", finalizers), err)
	}
	return nil
}

// deleteUnlabelled deletes an object of switch name's access that lacks the
// per-switch labels (someone removed them) and either binds only identities
// of the switch or is owned by the Switch. The approver's admission policy
// admits the delete and no update of it, so a finalizer that holds it cannot
// be removed.
func (r *SwitchAccessReconciler) deleteUnlabelled(ctx context.Context, kind string, obj client.Object) error {
	if obj.GetDeletionTimestamp().IsZero() {
		uid, rv := obj.GetUID(), obj.GetResourceVersion()
		if err := r.Delete(ctx, obj, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil {
			return writeFailed(kind, obj, "deleting it (it lacks the per-switch labels)", err)
		}
	}
	if f := obj.GetFinalizers(); len(f) > 0 {
		return leftBehind(kind, obj, "it lacks the per-switch labels, and finalizers %v keep it after its deletion; the approver may not remove them", f)
	}
	return nil
}

func subjectNames(subjects []rbacv1.Subject) []string {
	out := make([]string, 0, len(subjects))
	for _, s := range subjects {
		out = append(out, s.Name)
	}
	return out
}

// accessSnapshot is one listing of the four RBAC kinds, as accessObjects
// lists them (bindings in full, roles as metadata), read from kube-apiserver
// once for a whole resync pass (kubermatic-labs/sonic-operator#127).
type accessSnapshot struct {
	bindings map[accessKind][]client.Object
	roles    map[accessKind][]metav1.PartialObjectMetadata
}

var accessKinds = []accessKind{kindRoleBinding, kindClusterRoleBinding, kindRole, kindClusterRole}

// snapshot lists the four kinds once.
func (r *SwitchAccessReconciler) snapshot(ctx context.Context) (*accessSnapshot, error) {
	snap := &accessSnapshot{bindings: map[accessKind][]client.Object{}, roles: map[accessKind][]metav1.PartialObjectMetadata{}}
	for _, k := range accessKinds {
		var opts []client.ListOption
		if k.namespaced {
			opts = append(opts, client.InNamespace(r.namespace()))
		}
		if k.binding {
			listed, err := k.list(ctx, r.reader(), opts...)
			if err != nil {
				return nil, fmt.Errorf("listing %ss: %w", k.kind, err)
			}
			snap.bindings[k] = listed
			continue
		}
		listed := &metav1.PartialObjectMetadataList{}
		listed.SetGroupVersionKind(rbacv1.SchemeGroupVersion.WithKind(k.kind + "List"))
		if err := r.reader().List(ctx, listed, opts...); err != nil {
			return nil, fmt.Errorf("listing %ss: %w", k.kind, err)
		}
		snap.roles[k] = listed.Items
	}
	return snap, nil
}

// legacyRole is switchLegacyRole on the snapshot's role metadata.
func (s *accessSnapshot) legacyRole(ref rbacv1.RoleRef, name string) (owned, stripped bool, err error) {
	if !refersToLegacy(ref, name) {
		return false, false, nil
	}
	k := kindClusterRole
	if ref.Kind == "Role" {
		k = kindRole
	}
	for i := range s.roles[k] {
		if m := &s.roles[k][i]; m.Name == ref.Name {
			owned = ownedBy(m, name, "") || hasSwitchOwner(m, name)
			return owned, !owned, nil
		}
	}
	return false, false, nil
}

// orphans returns, sorted, the switches that have no Switch in switches but
// a role or binding under a per-identity name (sonic-switch:<name>:...,
// sonic-switch-renewal:<name>:...) or a binding of one of their identities
// (a user switch:<name>:...), whatever the objects' labels and owner
// references. A Switch deleted while the approver was down sends it no
// event after its restart, and the garbage collector does not remove an
// object whose owner reference someone removed
// (kubermatic-labs/sonic-operator#126). Legacy names are not looked at: the
// legacy name of a RoleBinding is any name in sonic-switches.
func (s *accessSnapshot) orphans(switches []api.Switch) []string {
	candidates := map[string]bool{}
	nameOf := func(objName string, namespaced bool) {
		prefix := switchRenewalRolePrefix
		if namespaced {
			prefix = switchRolePrefix
		}
		if rest, ok := strings.CutPrefix(objName, prefix); ok {
			if sw, _, ok := strings.Cut(rest, ":"); ok && sw != "" {
				candidates[sw] = true
			}
		}
	}
	for _, k := range accessKinds {
		for _, m := range s.roles[k] {
			nameOf(m.Name, k.namespaced)
		}
		for _, o := range s.bindings[k] {
			nameOf(o.GetName(), k.namespaced)
			_, subjects := bindingOf(o)
			for _, sub := range subjects {
				if rest, ok := strings.CutPrefix(sub.Name, "switch:"); ok && sub.Kind == rbacv1.UserKind {
					if sw, _, ok := strings.Cut(rest, ":"); ok && sw != "" {
						candidates[sw] = true
					}
				}
			}
		}
	}
	for i := range switches {
		delete(candidates, switches[i].Name)
	}
	return slices.Sorted(maps.Keys(candidates))
}

// orphanedSwitches returns the switches whose access objects are left
// after their Switch is gone (see accessSnapshot.orphans).
func (r *SwitchAccessReconciler) orphanedSwitches(ctx context.Context) ([]string, error) {
	snap, err := r.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	switches := &api.SwitchList{}
	if err := r.reader().List(ctx, switches); err != nil {
		return nil, fmt.Errorf("listing Switches: %w", err)
	}
	return snap.orphans(switches.Items), nil
}

// resyncCandidates returns, for one resync pass, the switches whose access
// is to be reconciled: those orphanedSwitches finds, and every Switch whose
// access the snapshot does not show exactly as reconciling would leave it
// (see inPlace). It lists the four kinds and the Switches once for the
// pass, instead of four lists per switch (kubermatic-labs/sonic-operator#127).
func (r *SwitchAccessReconciler) resyncCandidates(ctx context.Context) ([]string, error) {
	snap, err := r.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	switches := &api.SwitchList{}
	if err := r.reader().List(ctx, switches); err != nil {
		return nil, fmt.Errorf("listing Switches: %w", err)
	}
	out := snap.orphans(switches.Items)
	for i := range switches.Items {
		sw := &switches.Items[i]
		if !r.inPlace(ctx, sw, snap) {
			out = append(out, sw.Name)
		}
	}
	return out, nil
}

// inPlace reports whether a reconcile of sw would change and report nothing,
// judged on snap and on reads of the current identity's roles and the
// Lease: no condition AccessRevocationIncomplete; for an enrolled switch,
// exactly the bindings and roles of its current identity, each as Grant
// writes it, and its Lease as ensureLease leaves it; for any other, no
// object of its access at all. Anything else, or an error, is false: the
// switch is then reconciled in full, from fresh lists, as on any change of
// the Switch. inPlace never writes, so a snapshot that is out of date only
// makes a switch reconciled when it need not be, or not until the next pass,
// as a drift right after a reconcile was found only at the next resync
// before.
func (r *SwitchAccessReconciler) inPlace(ctx context.Context, sw *api.Switch, snap *accessSnapshot) bool {
	if meta.FindStatusCondition(sw.Status.Conditions, api.SwitchConditionAccessRevocationIncomplete) != nil || !sw.DeletionTimestamp.IsZero() {
		return false
	}
	enrolled := switchEnrolled(sw)
	pairs := map[string]accessPair{}
	if enrolled {
		for _, p := range r.accessPairs(sw) {
			pairs[p.bindingKind+"/"+p.key.Name] = p
			pairs[p.roleKind+"/"+p.key.Name] = p
		}
	}
	found := 0
	for _, k := range accessKinds {
		for _, o := range snap.bindings[k] {
			of, stray, err := classifyBinding(o, k, sw.Name, func(ref rbacv1.RoleRef) (bool, bool, error) { return snap.legacyRole(ref, sw.Name) })
			if err != nil || stray {
				return false
			}
			if !of {
				continue
			}
			p, ok := pairs[k.kind+"/"+o.GetName()]
			if !ok || o.GetNamespace() != p.key.Namespace || !bindingIsDesired(o, r.desiredBinding(sw, p)) {
				return false
			}
			found++
		}
		for i := range snap.roles[k] {
			m := &snap.roles[k][i]
			if !accessNameOf(m.Name, k.namespaced, sw.Name) {
				continue
			}
			p, ok := pairs[k.kind+"/"+m.Name]
			if !ok || m.Namespace != p.key.Namespace {
				return false
			}
			role := p.newRole()
			if err := r.reader().Get(ctx, p.key, role); err != nil || !roleIsDesired(role, r.desiredRole(sw, p)) {
				return false
			}
			found++
		}
	}
	if found != len(pairs) {
		return false
	}
	if !enrolled {
		return true
	}
	lease := &coordinationv1.Lease{}
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: r.namespace(), Name: sw.Name}, lease); err != nil {
		return false
	}
	return leaseInPlace(lease, r.objectMeta(sw))
}

// leaseInPlace reports whether ensureLease leaves lease as it is: controlled
// by the current Switch, with exactly the controller's labels and owner, no
// finalizers, and no annotation but the switchlet's certificate annotation.
func leaseInPlace(lease *coordinationv1.Lease, want metav1.ObjectMeta) bool {
	if len(want.OwnerReferences) != 1 {
		return false
	}
	return lease.DeletionTimestamp.IsZero() && ownedBy(lease, want.Labels[switchAccessLabelSwitch], string(want.OwnerReferences[0].UID)) &&
		len(lease.Finalizers) == 0 && maps.Equal(lease.Labels, want.Labels) && equality.Semantic.DeepEqual(lease.OwnerReferences, want.OwnerReferences) &&
		maps.Equal(lease.Annotations, leaseAnnotations(lease.Annotations[api.LeaseAnnotationClientCertificateNotAfter]))
}

// orphanSweep runs a resync pass at start and every switchAccessResync: it
// enqueues the switches resyncCandidates finds. The reconcile of an orphan
// revokes its access (Reconcile with the Switch not found).
type orphanSweep struct {
	r      *SwitchAccessReconciler
	events chan event.GenericEvent
}

func (s *orphanSweep) Start(ctx context.Context) error {
	ticker := time.NewTicker(switchAccessResync)
	defer ticker.Stop()
	for {
		names, err := s.r.resyncCandidates(ctx)
		if err != nil {
			logf.FromContext(ctx).Error(err, "listing the access objects of the switches for a resync")
		}
		for _, n := range names {
			select {
			case s.events <- event.GenericEvent{Object: &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: n}}}:
			case <-ctx.Done():
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *SwitchAccessReconciler) SetupWithManager(mgr ctrl.Manager) error {
	accessChanged := predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ok1 := e.ObjectOld.(*api.Switch)
			n, ok2 := e.ObjectNew.(*api.Switch)
			if !ok1 || !ok2 {
				return true
			}
			return o.Spec.ProvisioningGeneration != n.Spec.ProvisioningGeneration ||
				o.Status.EnrolledProvisioningGeneration != n.Status.EnrolledProvisioningGeneration ||
				!o.DeletionTimestamp.Equal(n.DeletionTimestamp) || o.UID != n.UID
		},
	}
	sweep := &orphanSweep{r: r, events: make(chan event.GenericEvent)}
	if err := mgr.Add(sweep); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&api.Switch{}, builder.WithPredicates(accessChanged)).
		WatchesRawSource(source.Channel(sweep.events, &handler.EnqueueRequestForObject{})).
		Named("switchaccess").
		Complete(r)
}
