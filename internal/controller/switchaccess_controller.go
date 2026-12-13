// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

// Labels on the per-switch Role, RoleBinding and Lease. Together with the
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

	// switchAccessResync repairs drift of the Role and RoleBinding, which
	// are not watched, for enrolled switches, and removes for switches that
	// are not enrolled any Role or RoleBinding a writer racing with
	// revocation left behind.
	switchAccessResync = 10 * time.Minute
)

// SwitchAccessReconciler writes the per-switch RBAC in sonic-switches: one
// Role and one RoleBinding per enrolled switch, both named after the switch
// and bound to the user switch:<name>:<tag>:<provisioningGeneration>, where
// tag comes from the Switch's UID. Every rule is
// restricted by resourceNames to the switch's own objects. It also creates
// the switch's Lease, because create cannot be restricted by resourceNames
// and the switch therefore can never create it itself.
//
// A switch is enrolled while status.enrolledProvisioningGeneration equals
// spec.provisioningGeneration. Bumping the generation or deleting the Switch
// deletes the RoleBinding, which denies every new request of the old identity
// at once. Watches the switch opened earlier keep running until they end
// (docs/design/spikes/k8s-mechanics.md, Q4).
type SwitchAccessReconciler struct {
	client.Client
	// APIReader reads Roles, RoleBindings and Leases uncached, so the
	// manager needs no cluster-wide list or watch on them.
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
}

// ReasonAccessRevocationIncomplete is the reason of the event, and of the
// condition api.SwitchConditionAccessRevocationIncomplete, when revoking a
// switch's access left a per-switch object behind.
const ReasonAccessRevocationIncomplete = "AccessRevocationIncomplete"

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
		accessErr = r.Revoke(ctx, sw.Name, string(sw.UID))
	}
	if err := r.reportRevocation(ctx, sw, accessErr); err != nil {
		return ctrl.Result{}, errors.Join(accessErr, err)
	}
	if accessErr != nil {
		return ctrl.Result{}, accessErr
	}
	return ctrl.Result{RequeueAfter: switchAccessResync}, nil
}

// reportRevocation sets the condition AccessRevocationIncomplete on the
// Switch while a per-switch object that needs an operator is left (accessErr
// holds a RevocationIncompleteError), and removes it once Revoke or Grant
// succeeded. A transient error (a conflict, a timeout) changes nothing: the
// reconcile is retried. The decision is taken on the Switch as read from
// kube-apiserver, not from the cache, so that a cache that lags behind the
// condition's write does not keep it True after the objects are gone. Events
// are emitted when the condition is set or its message changes, not on every
// retry.
func (r *SwitchAccessReconciler) reportRevocation(ctx context.Context, sw *api.Switch, accessErr error) error {
	var incomplete *RevocationIncompleteError
	isIncomplete := errors.As(accessErr, &incomplete)
	if accessErr != nil && !isIncomplete {
		return nil
	}
	r.reportObjects(sw.Name, accessErr)
	transition := false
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
				Reason: ReasonAccessRevocationIncomplete, ObservedGeneration: current.Generation,
				Message: "Per-switch RBAC objects could not be removed or made safe; the switch's earlier identities, or others, may keep access through them until they are: " +
					incomplete.Error(),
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
		r.Recorder.Eventf(sw, nil, corev1.EventTypeWarning, ReasonAccessRevocationIncomplete, "RevokeSwitchAccess",
			"Revoking the access of earlier identities of the switch left objects behind: %v", incomplete)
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
			r.Recorder.Eventf(o.Object, nil, corev1.EventTypeWarning, ReasonAccessRevocationIncomplete, "RevokeSwitchAccess",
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

// switchRenewalRBACName names the per-switch ClusterRole and
// ClusterRoleBinding that let a switch read its renewal request.
func switchRenewalRBACName(name string) string {
	return enrollment.RenewalCSRName(name)
}

// renewalRules let a switch read back and delete its own renewal request,
// under its fixed name, and no other request
// (docs/design/target-architecture-revised.md, "The switchlet";
// docs/design/spikes/k8s-mechanics.md, Q3). CSRs are cluster-scoped, so this
// is a ClusterRole per switch.
func renewalRules(name string) []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{{
		APIGroups: []string{certificatesv1.GroupName}, Resources: []string{"certificatesigningrequests"},
		ResourceNames: []string{enrollment.RenewalCSRName(name)}, Verbs: []string{"get", "list", "watch", "delete"},
	}}
}

func (r *SwitchAccessReconciler) clusterObjectMeta(sw *api.Switch) metav1.ObjectMeta {
	m := r.objectMeta(sw)
	m.Name, m.Namespace = switchRenewalRBACName(sw.Name), ""
	return m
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
// writes. Every update the controller makes goes through it: an annotation,
// a label or a finalizer that someone else added (kubectl annotate, kubectl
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
// another writer (the approver and this controller both grant), so that the
// object the other writer created is checked like any existing one instead
// of failing the reconcile.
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

// accessPair is one half of a switch's access: a binding and the role of
// the same name that it binds. The RoleBinding and Role grant the switch its
// own objects in sonic-switches, the ClusterRoleBinding and ClusterRole its
// renewal request.
type accessPair struct {
	key         client.ObjectKey
	bindingKind string
	roleKind    string
	rules       []rbacv1.PolicyRule
}

func (r *SwitchAccessReconciler) accessPairs(name string) []accessPair {
	return []accessPair{
		{key: client.ObjectKey{Namespace: r.namespace(), Name: name}, bindingKind: "RoleBinding", roleKind: "Role", rules: switchRules(name)},
		{key: client.ObjectKey{Name: switchRenewalRBACName(name)}, bindingKind: "ClusterRoleBinding", roleKind: "ClusterRole", rules: renewalRules(name)},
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
	if p.roleKind == "Role" {
		return r.objectMeta(sw)
	}
	return r.clusterObjectMeta(sw)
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

// coversRules reports whether every rule of want is among have, so that
// writing want over have only takes permissions away. It is conservative: a
// rule of want that a broader rule of have covers counts as missing.
func coversRules(have, want []rbacv1.PolicyRule) bool {
	for _, w := range want {
		if !slices.ContainsFunc(have, func(h rbacv1.PolicyRule) bool { return equality.Semantic.DeepEqual(h, w) }) {
			return false
		}
	}
	return true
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

// leftObject is an object of a switch's access, or one named like it, that
// revocation or a grant could neither remove nor make safe, and that needs
// an operator: someone else's finalizer keeps it and the approver may not
// rewrite it, it lacks the per-switch labels, or it binds the switch's Role
// to someone other than the switch's current identity.
type leftObject struct {
	Kind   string
	Object client.Object
	Reason string
}

func (o *leftObject) Error() string {
	return fmt.Sprintf("%s %s: %s", o.Kind, objectRef(o.Object), o.Reason)
}

func leftBehind(kind string, obj client.Object, format string, args ...any) *leftObject {
	return &leftObject{Kind: kind, Object: obj.DeepCopyObject().(client.Object), Reason: fmt.Sprintf(format, args...)}
}

// RevocationIncompleteError names the objects of a switch's access that are
// left and need an operator. Retrying does not help until the operator
// acted. It does not unwrap to the API errors behind it: kube-apiserver
// reports a missing Role that a binding refers to as NotFound, and
// client.IgnoreNotFound must not take a stuck revocation for a finished one.
type RevocationIncompleteError struct {
	Switch  string
	Objects []*leftObject
}

func (e *RevocationIncompleteError) Error() string {
	parts := make([]string, 0, len(e.Objects))
	for _, o := range e.Objects {
		parts = append(parts, o.Error())
	}
	return fmt.Sprintf("access of switch %q left in place: %s", e.Switch, strings.Join(parts, "; "))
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

// Grant writes the access of an enrolled switch: its Lease, its Role and
// RoleBinding, and its ClusterRole and ClusterRoleBinding. A Role is created
// or changed only while every binding of its name is absent or binds it to the
// switch's current identity alone: a binding left from an earlier identity (one that someone
// else's finalizer keeps after revocation, or that someone changed) would
// otherwise grant that identity, or whoever else it binds, what the Role is
// written to grant. Such bindings are removed first, as Revoke removes them;
// if one cannot be, Grant writes nothing and returns a
// RevocationIncompleteError that names it. The switch's other objects
// (SwitchConfig, Secret) are written by the compiler; a RoleBinding that
// names objects that do not exist yet grants nothing until they do.
func (r *SwitchAccessReconciler) Grant(ctx context.Context, sw *api.Switch) error {
	if !switchEnrolled(sw) {
		return fmt.Errorf("switch %q is not enrolled at provisioning generation %d", sw.Name, sw.Spec.ProvisioningGeneration)
	}
	errs := &accessErrors{name: sw.Name}
	pairs := r.accessPairs(sw.Name)
	for _, p := range pairs {
		errs.add(r.secureBinding(ctx, sw, p))
	}
	if err := errs.err(); err != nil {
		return err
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
	return nil
}

// secureBinding brings the binding of p into a state in which writing the
// role of p grants no one but the switch's current identity: absent, or
// binding the role to that identity alone. A binding of the current Switch that
// ensureBinding updates in place, over a role that is already exactly the
// per-switch one, is left to it. Any other binding is removed as Revoke
// removes it.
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
	return r.removeBinding(ctx, b, sw.Name, string(sw.UID), p, true)
}

// bindingSafe is checked right before a role is written: the binding of its
// name must be absent or bind it to the switch's current identity alone.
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
	return leftBehind(p.bindingKind, b, "it binds %v, not only the switch's current identity; %s %s is not written while it exists",
		subjectNames(subjects), p.roleKind, p.key.Name)
}

func (r *SwitchAccessReconciler) ensureRole(ctx context.Context, sw *api.Switch, p accessPair) error {
	desired := r.desiredRole(sw, p)
	current := p.newRole()
	err := r.reader().Get(ctx, p.key, current)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return err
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
			return fmt.Errorf("%s %s exists and is not controlled by Switch %s; refusing to take it over", p.roleKind, objectRef(current), sw.Name)
		}
		// Owned by the Switch, but someone removed its labels.
		if err := r.deleteUnlabelled(ctx, p.roleKind, current); err != nil {
			return err
		}
		return r.Create(ctx, desired)
	case !ownedBy(current, sw.Name, string(sw.UID)) || !current.GetDeletionTimestamp().IsZero():
		// Left over from an earlier Switch of the same name, or held by a
		// finalizer after a deletion; an update would only remove it.
		if err := r.removeObject(ctx, p.roleKind, current, sw.Name, desired.GetOwnerReferences()[0]); err != nil {
			return err
		}
		return r.Create(ctx, desired)
	}
	neutralise(current, sw.Name)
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
		return err
	}
	if bindingIsDesired(current, desired) {
		return nil
	}
	if ref, _ := bindingOf(current); !ownedBy(current, sw.Name, string(sw.UID)) || ref != p.roleRef() || !current.GetDeletionTimestamp().IsZero() {
		// Left over from an earlier Switch of the same name, not the
		// switch's, a different roleRef, which is immutable, or held by a
		// finalizer after a deletion.
		if err := r.removeBinding(ctx, current, sw.Name, string(sw.UID), p, true); err != nil {
			return err
		}
		return r.Create(ctx, desired)
	}
	_, subjects := bindingOf(desired)
	setSubjects(current, subjects)
	conform(current, metaOf(desired))
	return r.Update(ctx, current)
}

// Revoke takes the access of every identity of the switch away. For the
// RoleBinding and then the ClusterRoleBinding it reduces the role a binding
// refers to to the per-switch rules if a finalizer holds the binding (only
// if that takes permissions away; see reduceRole), and removes the binding;
// then it removes the Role and the ClusterRole. Each step is tried whatever
// happened in the others, so that the access is ineffective as soon as
// either half of a grant is gone: a binding that cannot be removed grants
// nothing once its role is. uid, when set, is the UID of the current
// Switch; it is empty when the Switch is already gone. The Lease stays; the
// next enrolled identity of the same switch uses it.
//
// An object that is left and needs an operator is returned in a
// RevocationIncompleteError: a per-switch object that someone else's
// finalizer keeps and that the approver may not rewrite, and an object
// without the per-switch labels that binds an identity of the switch, or
// that such a binding left behind refers to, and that the approver may not
// delete. Other errors are transient.
func (r *SwitchAccessReconciler) Revoke(ctx context.Context, name string, uid string) error {
	errs := &accessErrors{name: name}
	pairs := r.accessPairs(name)
	for _, p := range pairs {
		errs.add(r.revokeBinding(ctx, name, uid, p))
	}
	for _, p := range pairs {
		errs.add(r.revokeRole(ctx, name, uid, p))
	}
	return errs.err()
}

func (r *SwitchAccessReconciler) revokeBinding(ctx context.Context, name, uid string, p accessPair) error {
	b := p.newBinding()
	if err := r.reader().Get(ctx, p.key, b); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return transient(err, "reading %s %s of switch %q", p.bindingKind, p.key.Name, name)
	}
	_, subjects := bindingOf(b)
	if err := r.removeBinding(ctx, b, name, uid, p, false); err != nil {
		return err
	}
	if bindsSwitch(subjects, name) {
		logf.FromContext(ctx).Info("Revoked switch API access", "switch", name, "object", p.key, "user", subjectNames(subjects))
	}
	return nil
}

func (r *SwitchAccessReconciler) revokeRole(ctx context.Context, name, uid string, p accessPair) error {
	role := p.newRole()
	if err := r.reader().Get(ctx, p.key, role); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return transient(err, "reading %s %s of switch %q", p.roleKind, p.key.Name, name)
	}
	switch {
	case ownedBy(role, name, ""):
		return r.removeObject(ctx, p.roleKind, role, name, revokedOwner(role, name, uid))
	case hasSwitchOwner(role, name):
		// The switch's, but someone removed its labels.
		return r.deleteUnlabelled(ctx, p.roleKind, role)
	}
	// Not the switch's. It grants the switch's identities nothing unless
	// a binding of its name that revocation left binds it to them.
	b := p.newBinding()
	err := r.reader().Get(ctx, p.key, b)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return transient(err, "reading %s %s of switch %q", p.bindingKind, p.key.Name, name)
	default:
		if ref, subjects := bindingOf(b); ref == p.roleRef() && bindsSwitch(subjects, name) {
			return leftBehind(p.roleKind, role, "it has neither the per-switch labels nor an owner reference to the Switch, so the approver may not delete it, and %s %s binds it to %v",
				p.bindingKind, objectRef(b), subjectNames(subjects))
		}
	}
	logf.FromContext(ctx).Info(p.roleKind+" named after the switch is not controlled by it, and nothing binds it to the switch; leaving it alone", "switch", name, "object", p.key)
	return nil
}

// removeBinding removes a binding of switch name's access, as Revoke and, for
// a binding that is not exactly the switch's own, Grant do:
//   - a per-switch binding (ownedBy) is deleted and, if a finalizer holds
//     it, rewritten without finalizers (removeObject). For that rewrite the
//     role it refers to is first reduced to the per-switch rules, if that only
//     takes permissions away (reduceRole): RBAC refuses the approver a write
//     of a binding to a role with permissions it does not hold itself;
//   - a binding without the per-switch labels that binds an identity of the
//     switch or is owned by the Switch is deleted; the approver's admission
//     policy admits that delete and no other write of it;
//   - any other binding is not the switch's. Revoke leaves it alone; Grant
//     refuses to write the switch's access while it exists (granting).
func (r *SwitchAccessReconciler) removeBinding(ctx context.Context, b client.Object, name, uid string, p accessPair, granting bool) error {
	ref, subjects := bindingOf(b)
	switch {
	case ownedBy(b, name, ""):
		if len(b.GetFinalizers()) > 0 {
			r.reduceRole(ctx, name, uid, p)
		}
		return r.removeObject(ctx, p.bindingKind, b, name, revokedOwner(b, name, uid))
	case bindsSwitch(subjects, name) || hasSwitchOwner(b, name):
		return r.deleteUnlabelled(ctx, p.bindingKind, b)
	case granting:
		return leftBehind(p.bindingKind, b, "it is not the switch's (it lacks the per-switch labels) and binds %s %s to %v; the switch's access is not written while it exists",
			ref.Kind, ref.Name, subjectNames(subjects))
	}
	logf.FromContext(ctx).Info(p.bindingKind+" named after the switch is not controlled by it and binds none of its identities; leaving it alone",
		"switch", name, "object", p.key)
	return nil
}

// reduceRole rewrites the per-switch role of p to exactly the per-switch
// rules, if it has other rules and the per-switch rules are all among them:
// that only takes permissions away from whoever it is bound to. Rules the
// approver does not hold (an administrator added them) would otherwise make
// RBAC refuse every rewrite of the binding to it, and with that the removal
// of a finalizer that holds the binding. A role that lacks some of the
// per-switch rules is left as it is: writing them would add permissions for
// the subjects the binding still names. Failures are left to the removal of
// the binding to report.
func (r *SwitchAccessReconciler) reduceRole(ctx context.Context, name, uid string, p accessPair) {
	role := p.newRole()
	if err := r.reader().Get(ctx, p.key, role); err != nil {
		return
	}
	if !ownedBy(role, name, "") || !role.GetDeletionTimestamp().IsZero() {
		return
	}
	rules, aggregated := rulesOf(role)
	if !aggregated && equality.Semantic.DeepEqual(rules, p.rules) || !coversRules(rules, p.rules) {
		return
	}
	neutralise(role, name)
	conform(role, metav1.ObjectMeta{Labels: switchAccessLabels(name), OwnerReferences: []metav1.OwnerReference{revokedOwner(role, name, uid)}})
	if err := r.Update(ctx, role); err != nil {
		logf.FromContext(ctx).Info("Could not reduce the switch's "+p.roleKind+" to the per-switch rules", "switch", name, "object", p.key, "error", err.Error())
	}
}

// removeObject deletes exactly the per-switch object that was read
// (ownedBy). The delete needs only the per-switch labels
// (approver_rbac_policy.yaml), so it is sent first, whatever else changed on
// the object. A finalizer someone else put on it keeps it after the delete,
// and with a binding the access it grants, so the finalizer is then removed
// in an update that writes the whole object in the one shape the policy
// admits: the per-switch labels, owner, no annotations, no finalizers, and
// the neutral content (neutralise). An update of anything less, keeping an
// added subject, rule or owner, would be refused. The object is being
// deleted, so it is gone as soon as the update removes its last finalizer.
//
// A binding that has only the finalizers and owner references to lose (its
// subject is a single identity of the switch) is written with just those
// changed; RBAC does not check such a write against the role it refers to,
// so it succeeds even if that role is gone or grants what the approver does
// not hold.
func (r *SwitchAccessReconciler) removeObject(ctx context.Context, kind string, obj client.Object, name string, owner metav1.OwnerReference) error {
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
	neutralise(obj, name)
	conform(obj, metav1.ObjectMeta{Labels: switchAccessLabels(name), OwnerReferences: []metav1.OwnerReference{owner}})
	what := fmt.Sprintf("removing the finalizers %v that keep it after its deletion", finalizers)
	if err := r.Update(ctx, obj); err != nil {
		if !apierrors.IsNotFound(err) {
			return writeFailed(kind, obj, what, err)
		}
		if apierrors.IsNotFound(r.reader().Get(ctx, client.ObjectKeyFromObject(obj), obj.DeepCopyObject().(client.Object))) {
			return nil
		}
		// RBAC checks the role a binding refers to on every write that
		// changes more than finalizers and owner references.
		ref, _ := bindingOf(obj)
		return leftBehind(kind, obj, "%s needs a write that kube-apiserver checks against %s %s, which does not exist: %v", what, ref.Kind, ref.Name, err)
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

// goneSwitchUID is the owner UID written into a per-switch object while it
// is removed when neither the object nor the caller names the Switch's UID
// (the Switch is gone and the object lost its owner reference).
// approver_rbac_policy.yaml does not check the UID; no Switch has this one,
// so garbage collection, too, would delete an object that kept it.
const goneSwitchUID = types.UID("00000000-0000-0000-0000-000000000000")

// revokedOwner is the owner reference of a per-switch object of switch name
// in the shape approver_rbac_policy.yaml admits: the object's own reference
// to that Switch if it has one, otherwise one to the Switch with UID uid.
func revokedOwner(obj client.Object, name, uid string) metav1.OwnerReference {
	if ref := metav1.GetControllerOf(obj); ref != nil && ref.APIVersion == api.GroupVersion.String() && ref.Kind == "Switch" && ref.Name == name {
		ref.BlockOwnerDeletion = nil
		return *ref
	}
	owner := types.UID(uid)
	if owner == "" {
		owner = goneSwitchUID
	}
	return metav1.OwnerReference{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: name, UID: owner, Controller: ptrTo(true)}
}

func subjectNames(subjects []rbacv1.Subject) []string {
	out := make([]string, 0, len(subjects))
	for _, s := range subjects {
		out = append(out, s.Name)
	}
	return out
}

// revokedSubject is the subject a per-switch binding carries while it is
// removed: a user of the switch's name that no switch certificate has, as
// switch identities have four colon-separated parts
// (api.SwitchIdentityUsername) and switch_policy.yaml admits no other.
func revokedSubject(name string) rbacv1.Subject {
	return rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "switch:" + name + ":revoked"}
}

// switchSubject reports whether subjects are the one subject the policy
// admits in a per-switch binding: a single user of the switch's name.
func switchSubject(subjects []rbacv1.Subject, name string) bool {
	return len(subjects) == 1 && subjects[0].Kind == rbacv1.UserKind && subjects[0].APIGroup == rbacv1.GroupName &&
		subjects[0].Namespace == "" && strings.HasPrefix(subjects[0].Name, "switch:"+name+":")
}

// neutralise sets what a per-switch object grants to the harmless content
// approver_rbac_policy.yaml admits: the per-switch rules of its own name for
// a Role or ClusterRole, which grant nothing without a binding, and for a
// binding revokedSubject, unless its subject is already a single identity
// of the switch. That subject is kept: the binding is being deleted and is
// gone with the same write, and a write that changes nothing but finalizers
// and owner references is not checked by RBAC against the role it refers
// to. roleRef is immutable and stays.
func neutralise(obj client.Object, name string) {
	switch o := obj.(type) {
	case *rbacv1.Role:
		o.Rules = switchRules(name)
	case *rbacv1.ClusterRole:
		o.Rules, o.AggregationRule = renewalRules(name), nil
	case *rbacv1.RoleBinding, *rbacv1.ClusterRoleBinding:
		if _, subjects := bindingOf(o); !switchSubject(subjects, name) {
			setSubjects(o, []rbacv1.Subject{revokedSubject(name)})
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
	return ctrl.NewControllerManagedBy(mgr).
		For(&api.Switch{}, builder.WithPredicates(accessChanged)).
		Named("switchaccess").
		Complete(r)
}
