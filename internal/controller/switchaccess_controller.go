// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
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
// change or delete; it never touches an object without them.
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
			return ctrl.Result{}, r.Revoke(ctx, req.Name, "")
		}
		return ctrl.Result{}, err
	}
	if !switchEnrolled(sw) {
		revokeErr := r.Revoke(ctx, sw.Name, string(sw.UID))
		if err := r.reportRevocation(ctx, sw, revokeErr); err != nil {
			return ctrl.Result{}, errors.Join(revokeErr, err)
		}
		if revokeErr != nil {
			return ctrl.Result{}, revokeErr
		}
		return ctrl.Result{RequeueAfter: switchAccessResync}, nil
	}
	if err := r.Grant(ctx, sw); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.reportRevocation(ctx, sw, nil); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: switchAccessResync}, nil
}

// reportRevocation sets the condition AccessRevocationIncomplete on the
// Switch while revoking an earlier identity's access left objects behind
// (revokeErr), with an event, and removes it once nothing is left.
func (r *SwitchAccessReconciler) reportRevocation(ctx context.Context, sw *api.Switch, revokeErr error) error {
	if revokeErr != nil && r.Recorder != nil {
		r.Recorder.Eventf(sw, nil, corev1.EventTypeWarning, ReasonAccessRevocationIncomplete, "RevokeSwitchAccess",
			"Revoking the access of earlier identities of the switch left objects behind: %v", revokeErr)
	}
	if revokeErr == nil && meta.FindStatusCondition(sw.Status.Conditions, api.SwitchConditionAccessRevocationIncomplete) == nil {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &api.Switch{}
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(sw), current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.UID != sw.UID {
			return nil
		}
		original := current.DeepCopy()
		changed := false
		if revokeErr != nil {
			changed = meta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{
				Type: api.SwitchConditionAccessRevocationIncomplete, Status: metav1.ConditionTrue,
				Reason: ReasonAccessRevocationIncomplete, ObservedGeneration: current.Generation,
				Message: "Per-switch RBAC objects could not be removed; the switch's earlier identities may keep access through them until they are: " +
					revokeErr.Error(),
			})
		} else {
			changed = meta.RemoveStatusCondition(&current.Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)
		}
		if !changed {
			return nil
		}
		return r.Status().Patch(ctx, current, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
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

// Grant writes the Lease, the Role and then the RoleBinding of an enrolled
// switch. The switch's other objects (SwitchConfig, Secret) are written by
// the compiler; a RoleBinding that names objects that do not exist yet grants
// nothing until they do.
func (r *SwitchAccessReconciler) Grant(ctx context.Context, sw *api.Switch) error {
	if !switchEnrolled(sw) {
		return fmt.Errorf("switch %q is not enrolled at provisioning generation %d", sw.Name, sw.Spec.ProvisioningGeneration)
	}
	if err := r.ensureLease(ctx, sw); err != nil {
		return err
	}
	if err := retryAlreadyExists(func() error { return r.ensureRole(ctx, sw) }); err != nil {
		return err
	}
	if err := retryAlreadyExists(func() error { return r.ensureRoleBinding(ctx, sw) }); err != nil {
		return err
	}
	if err := retryAlreadyExists(func() error { return r.ensureClusterRole(ctx, sw) }); err != nil {
		return err
	}
	return retryAlreadyExists(func() error { return r.ensureClusterRoleBinding(ctx, sw) })
}

func (r *SwitchAccessReconciler) ensureClusterRole(ctx context.Context, sw *api.Switch) error {
	desired := &rbacv1.ClusterRole{ObjectMeta: r.clusterObjectMeta(sw), Rules: renewalRules(sw.Name)}
	current := &rbacv1.ClusterRole{}
	err := r.reader().Get(ctx, client.ObjectKeyFromObject(desired), current)
	switch {
	case apierrors.IsNotFound(err):
		return r.Create(ctx, desired)
	case err != nil:
		return err
	case !ownedBy(current, sw.Name, ""):
		return fmt.Errorf("clusterrole %s exists and is not controlled by Switch %s; refusing to take it over", current.Name, sw.Name)
	case !ownedBy(current, sw.Name, string(sw.UID)) || !current.DeletionTimestamp.IsZero():
		// Left over from an earlier Switch of the same name, or held by a
		// finalizer after a deletion; an update would only remove it.
		if err := r.deleteExact(ctx, current, desired.OwnerReferences[0]); err != nil {
			return err
		}
		return r.Create(ctx, desired)
	case equality.Semantic.DeepEqual(current.Rules, desired.Rules) && current.AggregationRule == nil && conforms(current, desired.ObjectMeta):
		return nil
	}
	current.Rules, current.AggregationRule = desired.Rules, nil
	conform(current, desired.ObjectMeta)
	return r.Update(ctx, current)
}

func (r *SwitchAccessReconciler) ensureClusterRoleBinding(ctx context.Context, sw *api.Switch) error {
	desired := &rbacv1.ClusterRoleBinding{
		ObjectMeta: r.clusterObjectMeta(sw),
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: switchRenewalRBACName(sw.Name)},
		Subjects: []rbacv1.Subject{{
			Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName,
			Name: api.SwitchIdentityUsername(sw.Name, sw.UID, sw.Spec.ProvisioningGeneration),
		}},
	}
	current := &rbacv1.ClusterRoleBinding{}
	err := r.reader().Get(ctx, client.ObjectKeyFromObject(desired), current)
	switch {
	case apierrors.IsNotFound(err):
		return r.Create(ctx, desired)
	case err != nil:
		return err
	case !ownedBy(current, sw.Name, string(sw.UID)) && !ownedBy(current, sw.Name, ""):
		return fmt.Errorf("clusterrolebinding %s exists and is not controlled by Switch %s; refusing to take it over", current.Name, sw.Name)
	case !ownedBy(current, sw.Name, string(sw.UID)) || current.RoleRef != desired.RoleRef || !current.DeletionTimestamp.IsZero():
		if err := r.deleteExact(ctx, current, desired.OwnerReferences[0]); err != nil {
			return err
		}
		return r.Create(ctx, desired)
	case equality.Semantic.DeepEqual(current.Subjects, desired.Subjects) && conforms(current, desired.ObjectMeta):
		return nil
	}
	current.Subjects = desired.Subjects
	conform(current, desired.ObjectMeta)
	return r.Update(ctx, current)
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

func (r *SwitchAccessReconciler) ensureRole(ctx context.Context, sw *api.Switch) error {
	desired := &rbacv1.Role{ObjectMeta: r.objectMeta(sw), Rules: switchRules(sw.Name)}
	current := &rbacv1.Role{}
	err := r.reader().Get(ctx, client.ObjectKeyFromObject(desired), current)
	switch {
	case apierrors.IsNotFound(err):
		return r.Create(ctx, desired)
	case err != nil:
		return err
	case !ownedBy(current, sw.Name, ""):
		return fmt.Errorf("role %s/%s exists and is not controlled by Switch %s; refusing to take it over", current.Namespace, current.Name, sw.Name)
	case !ownedBy(current, sw.Name, string(sw.UID)) || !current.DeletionTimestamp.IsZero():
		// Left over from an earlier Switch of the same name, or held by a
		// finalizer after a deletion; an update would only remove it.
		if err := r.deleteExact(ctx, current, desired.OwnerReferences[0]); err != nil {
			return err
		}
		return r.Create(ctx, desired)
	case equality.Semantic.DeepEqual(current.Rules, desired.Rules) && conforms(current, desired.ObjectMeta):
		return nil
	}
	current.Rules = desired.Rules
	conform(current, desired.ObjectMeta)
	return r.Update(ctx, current)
}

func (r *SwitchAccessReconciler) ensureRoleBinding(ctx context.Context, sw *api.Switch) error {
	desired := &rbacv1.RoleBinding{
		ObjectMeta: r.objectMeta(sw),
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: sw.Name},
		Subjects: []rbacv1.Subject{{
			Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName,
			Name: api.SwitchIdentityUsername(sw.Name, sw.UID, sw.Spec.ProvisioningGeneration),
		}},
	}
	current := &rbacv1.RoleBinding{}
	err := r.reader().Get(ctx, client.ObjectKeyFromObject(desired), current)
	switch {
	case apierrors.IsNotFound(err):
		return r.Create(ctx, desired)
	case err != nil:
		return err
	case !ownedBy(current, sw.Name, string(sw.UID)) && !ownedBy(current, sw.Name, ""):
		return fmt.Errorf("rolebinding %s/%s exists and is not controlled by Switch %s; refusing to take it over", current.Namespace, current.Name, sw.Name)
	case !ownedBy(current, sw.Name, string(sw.UID)) || current.RoleRef != desired.RoleRef || !current.DeletionTimestamp.IsZero():
		// Left over from an earlier Switch of the same name, a different
		// roleRef, which is immutable, or held by a finalizer after a
		// deletion.
		if err := r.deleteExact(ctx, current, desired.OwnerReferences[0]); err != nil {
			return err
		}
		return r.Create(ctx, desired)
	case equality.Semantic.DeepEqual(current.Subjects, desired.Subjects) && conforms(current, desired.ObjectMeta):
		return nil
	}
	current.Subjects = desired.Subjects
	conform(current, desired.ObjectMeta)
	return r.Update(ctx, current)
}

// Revoke takes the access of every identity of the switch away: it deletes
// the switch's RoleBinding and ClusterRoleBinding and then its Role and
// ClusterRole. Each step is tried whatever happened in the others, so that
// the access is ineffective as soon as either half of a grant is gone: a
// binding that a finalizer keeps, for example, grants nothing once its Role
// is deleted. The errors of all steps are returned together, and an object
// that could not be removed is reported by an event on it. uid, when set,
// is the UID of the current Switch; it is empty when the Switch is already
// gone. The Lease stays; the next enrolled identity of the same switch uses
// it.
func (r *SwitchAccessReconciler) Revoke(ctx context.Context, name string, uid string) error {
	ns := r.namespace()
	return errors.Join(
		r.revokeObject(ctx, &rbacv1.RoleBinding{}, client.ObjectKey{Namespace: ns, Name: name}, name, uid),
		r.revokeObject(ctx, &rbacv1.ClusterRoleBinding{}, client.ObjectKey{Name: switchRenewalRBACName(name)}, name, uid),
		r.revokeObject(ctx, &rbacv1.Role{}, client.ObjectKey{Namespace: ns, Name: name}, name, uid),
		r.revokeObject(ctx, &rbacv1.ClusterRole{}, client.ObjectKey{Name: switchRenewalRBACName(name)}, name, uid),
	)
}

// revokeObject deletes one per-switch object of switch name, of the current
// Switch or of an earlier one with the same name. An object without the
// per-switch labels is not the controller's and is left alone.
func (r *SwitchAccessReconciler) revokeObject(ctx context.Context, obj client.Object, key client.ObjectKey, name, uid string) error {
	kind := strings.TrimPrefix(fmt.Sprintf("%T", obj), "*v1.")
	if err := r.reader().Get(ctx, key, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("reading %s %s of switch %q: %w", kind, key, name, err)
	}
	if !ownedBy(obj, name, "") {
		logf.FromContext(ctx).Info(kind+" named after the switch is not controlled by it; leaving it alone", "switch", name, "object", key)
		return nil
	}
	var subjects []rbacv1.Subject
	switch b := obj.(type) {
	case *rbacv1.RoleBinding:
		subjects = b.Subjects
	case *rbacv1.ClusterRoleBinding:
		subjects = b.Subjects
	}
	if err := r.deleteExact(ctx, obj, revokedOwner(obj, name, uid)); err != nil {
		if r.Recorder != nil {
			r.Recorder.Eventf(obj, nil, corev1.EventTypeWarning, ReasonAccessRevocationIncomplete, "RevokeSwitchAccess",
				"Could not remove this %s of switch %s while revoking the switch's access: %v", kind, name, err)
		}
		return fmt.Errorf("revoking %s %s of switch %q: %w", kind, key, name, err)
	}
	if subjects != nil {
		logf.FromContext(ctx).Info("Revoked switch API access", "switch", name, "object", key, "user", subjectNames(subjects))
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

// neutralise sets what a per-switch object grants to the harmless content
// approver_rbac_policy.yaml admits: the per-switch rules of its own name for
// a Role or ClusterRole, which grant nothing without a binding, and
// revokedSubject for a binding. roleRef is immutable and stays.
func neutralise(obj client.Object, name string) {
	switch o := obj.(type) {
	case *rbacv1.Role:
		o.Rules = switchRules(name)
	case *rbacv1.ClusterRole:
		o.Rules, o.AggregationRule = renewalRules(name), nil
	case *rbacv1.RoleBinding:
		o.Subjects = []rbacv1.Subject{revokedSubject(name)}
	case *rbacv1.ClusterRoleBinding:
		o.Subjects = []rbacv1.Subject{revokedSubject(name)}
	}
}

// deleteExact deletes exactly the object that was read, a per-switch object
// (ownedBy). The delete needs only the per-switch labels
// (approver_rbac_policy.yaml), so it is sent first, whatever else changed on
// the object. A finalizer someone else put on it keeps it after the delete,
// and with a binding the access it grants, so the finalizer is then removed
// in an update that writes the whole object in the one shape the policy
// admits: the per-switch labels, owner, no annotations, no finalizers, and
// the neutral content (neutralise). An update of anything less, keeping an
// added subject, rule or owner, would be refused. The object is being
// deleted, so it is gone as soon as the update removes its last finalizer.
func (r *SwitchAccessReconciler) deleteExact(ctx context.Context, obj client.Object, owner metav1.OwnerReference) error {
	uid, rv := obj.GetUID(), obj.GetResourceVersion()
	if err := r.Delete(ctx, obj, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil {
		return client.IgnoreNotFound(err)
	}
	if len(obj.GetFinalizers()) == 0 {
		return nil
	}
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		return client.IgnoreNotFound(err)
	}
	name := obj.GetLabels()[switchAccessLabelSwitch]
	switch {
	case obj.GetUID() != uid, len(obj.GetFinalizers()) == 0:
		return nil
	case !ownedBy(obj, name, ""):
		return fmt.Errorf("finalizers %v keep it after its deletion, and its per-switch labels were removed", obj.GetFinalizers())
	}
	neutralise(obj, name)
	conform(obj, metav1.ObjectMeta{Labels: switchAccessLabels(name), OwnerReferences: []metav1.OwnerReference{owner}})
	if err := r.Update(ctx, obj); err != nil {
		// NotFound can also name the Role a binding refers to (RBAC checks
		// it on every write of the binding); only the object being gone
		// counts as success.
		if apierrors.IsNotFound(err) && apierrors.IsNotFound(r.reader().Get(ctx, client.ObjectKeyFromObject(obj), obj.DeepCopyObject().(client.Object))) {
			return nil
		}
		return fmt.Errorf("deleted, but removing the finalizers that keep it failed: %w", err)
	}
	return nil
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
