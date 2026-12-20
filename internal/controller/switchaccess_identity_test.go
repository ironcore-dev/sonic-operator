// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	certificatesv1 "k8s.io/api/certificates/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

// The approver identity with the shipped RBAC and admission policy, acting
// on the per-switch objects of revoked identities and on objects someone
// else made. Access is checked by SubjectAccessReview: kube-apiserver's own
// decision, whatever RBAC objects are left.
var _ = Describe("Switch access of revoked identities and objects of others", Ordered, ContinueOnFailure, func() {
	const approverUser = "system:serviceaccount:sonic-operator-system:sonic-operator-csr-approver"
	var (
		approverClient client.WithWatch
		access         *SwitchAccessReconciler
		recorder       *recordedEvents
	)
	repoPath := func(p ...string) string { return filepath.Join(append([]string{"..", ".."}, p...)...) }
	loadRoles := func(path string) []*rbacv1.Role {
		data, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		var out []*rbacv1.Role
		for _, part := range strings.Split(string(data), "\n---") {
			r := &rbacv1.Role{}
			Expect(yaml.Unmarshal([]byte(part), r)).To(Succeed())
			if r.Kind == "Role" {
				out = append(out, r)
			}
		}
		return out
	}
	create := func(o client.Object) {
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, o))).To(Succeed())
	}
	bindTo := func(user string, obj client.Object) {
		switch o := obj.(type) {
		case *rbacv1.ClusterRole:
			o.Name = "zzr-" + o.Name
			create(o)
			create(&rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: o.Name},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: o.Name},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}},
			})
		case *rbacv1.Role:
			o.Name = "zzr-" + o.Name
			create(o)
			create(&rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: o.Name, Namespace: o.Namespace},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: o.Name},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}},
			})
		}
	}

	BeforeAll(func() {
		for _, ns := range []string{enrollment.DefaultNamespace, api.SwitchConfigNamespace, "zzr-other"} {
			create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}
		approverRole := &rbacv1.ClusterRole{}
		loadManifest(repoPath("config", "switch-access", "approver_role.yaml"), approverRole)
		bindTo(approverUser, approverRole)
		for _, p := range [][]string{
			{"config", "switch-access", "access_role.yaml"},
			{"config", "switch-access", "approver_enrollment_role.yaml"},
		} {
			for _, role := range loadRoles(repoPath(p...)) {
				bindTo(approverUser, role)
			}
		}
		data, err := os.ReadFile(repoPath("config", "switch-access", "approver_rbac_policy.yaml"))
		Expect(err).NotTo(HaveOccurred())
		for _, part := range strings.Split(string(data), "\n---") {
			kind := &metav1.TypeMeta{}
			Expect(yaml.Unmarshal([]byte(part), kind)).To(Succeed())
			switch kind.Kind {
			case "ValidatingAdmissionPolicy":
				p := &admissionregistrationv1.ValidatingAdmissionPolicy{}
				Expect(yaml.UnmarshalStrict([]byte(part), p)).To(Succeed())
				create(p)
			case "ValidatingAdmissionPolicyBinding":
				b := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
				Expect(yaml.UnmarshalStrict([]byte(part), b)).To(Succeed())
				create(b)
			}
		}
		id, err := testEnv.AddUser(envtest.User{Name: approverUser}, cfg)
		Expect(err).NotTo(HaveOccurred())
		approverClient, err = client.NewWithWatch(id.Config(), client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() error {
			probe := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "zzr-approver-policy-probe"}}
			err := approverClient.Create(ctx, probe)
			if err == nil {
				Expect(k8sClient.Delete(ctx, probe)).To(Succeed())
				return errors.New("policy not in force yet")
			}
			if !strings.Contains(err.Error(), "sonic-operator-csr-approver-rbac") {
				return err
			}
			return nil
		}).Should(Succeed())
		recorder = &recordedEvents{}
		access = &SwitchAccessReconciler{Client: approverClient, APIReader: approverClient, Recorder: recorder}
	})

	enrolledSwitch := func(name, mac string) *api.Switch {
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{
			MacAddress: mac, SerialNumber: "SN-" + name, ProvisioningGeneration: 1}}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		sw.Status.EnrolledProvisioningGeneration = 1
		Expect(k8sClient.Status().Update(ctx, sw)).To(Succeed())
		return sw
	}
	getSwitch := func(name string) *api.Switch {
		sw := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, sw)).To(Succeed())
		return sw
	}
	bumpSwitch := func(name string) *api.Switch {
		sw := getSwitch(name)
		sw.Spec.ProvisioningGeneration++
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		return sw
	}
	enrollAt := func(name string) *api.Switch {
		sw := getSwitch(name)
		sw.Status.EnrolledProvisioningGeneration = sw.Spec.ProvisioningGeneration
		Expect(k8sClient.Status().Update(ctx, sw)).To(Succeed())
		return sw
	}
	identity := func(sw *api.Switch) string {
		return api.SwitchIdentityUsername(sw.Name, sw.UID, sw.Spec.ProvisioningGeneration)
	}
	// accessOf: kube-apiserver's own decision on what user may do to the
	// switch's objects.
	accessOf := func(user, name string) []string {
		var out []string
		for _, a := range []authorizationv1.ResourceAttributes{
			{Namespace: api.SwitchConfigNamespace, Verb: "get", Group: api.GroupVersion.Group, Resource: "switchconfigs", Name: name},
			{Namespace: api.SwitchConfigNamespace, Verb: "get", Resource: "secrets", Name: name},
			{Namespace: api.SwitchConfigNamespace, Verb: "update", Group: coordinationv1.GroupName, Resource: "leases", Name: name},
			{Verb: "get", Group: certificatesv1.GroupName, Resource: "certificatesigningrequests", Name: enrollment.RenewalCSRName(name)},
			{Verb: "delete", Group: certificatesv1.GroupName, Resource: "certificatesigningrequests", Name: enrollment.RenewalCSRName(name)},
		} {
			sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
				User: user, Groups: []string{api.SwitchIdentityGroup}, ResourceAttributes: &a}}
			Expect(k8sClient.Create(ctx, sar)).To(Succeed())
			if sar.Status.Allowed {
				out = append(out, a.Verb+" "+a.Resource)
			}
		}
		return out
	}
	user := func(n string) rbacv1.Subject {
		return rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: n}
	}
	alice := user("alice")
	const finalizer = "example.com/audit"
	release := func(obj client.Object) {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj); err == nil && len(obj.GetFinalizers()) > 0 {
			obj.SetFinalizers(nil)
			_ = k8sClient.Update(ctx, obj)
		}
	}
	cleanup := func(name string, extra ...client.Object) {
		ns := api.SwitchConfigNamespace
		objs := []client.Object{
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: legacyAccessName(name, true)}},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: legacyAccessName(name, false)}},
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: legacyAccessName(name, true)}},
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: legacyAccessName(name, false)}},
			&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}},
			&api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}},
		}
		for _, k := range []accessKind{kindRoleBinding, kindClusterRoleBinding, kindRole, kindClusterRole} {
			listed, _ := k.list(ctx, k8sClient)
			for _, o := range listed {
				if accessNameOf(o.GetName(), k.namespaced, name) {
					objs = append(objs, o)
				}
			}
		}
		for _, o := range append(objs, extra...) {
			release(o)
			_ = k8sClient.Delete(ctx, o)
		}
	}
	// incomplete reports whether err names objects that need an operator,
	// and whether one of them blocks the grant.
	incomplete := func(err error) (bool, bool) {
		var e *RevocationIncompleteError
		if errors.As(err, &e) {
			return true, e.blocksGrant()
		}
		return false, false
	}
	// grantedLeaving reports whether Grant wrote the access and reported
	// objects left that cannot reach it.
	grantedLeaving := func(err error) bool {
		var e *RevocationIncompleteError
		return errors.As(err, &e) && e.Granted && !e.blocksGrant()
	}
	reconcile := func(name string) error {
		_, err := access.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		return err
	}
	condition := func(name string) *metav1.Condition {
		return meta.FindStatusCondition(getSwitch(name).Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)
	}
	// unlabel removes the per-switch labels from an object, as a GitOps tool
	// that re-labels what it adopts would; the owner reference stays.
	unlabel := func(o client.Object) {
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(o), o)).To(Succeed())
		o.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "gitops"})
		Expect(k8sClient.Update(ctx, o)).To(Succeed())
	}
	gone := func(o client.Object) {
		ExpectWithOffset(1, k8sClient.Get(ctx, client.ObjectKeyFromObject(o), o)).To(Satisfy(apierrors.IsNotFound), "%T %s", o, o.GetName())
	}

	// A binding someone made, of another name than the switch's, to the
	// role of an identity that is revoked later: the role is never written
	// again under that name, so the binding grants nothing for good. The
	// approver may not delete it (the policy admits deletes only under the
	// switch's names), so it is reported; it does not hold up the grant of
	// the next identity, whose roles it does not refer to.
	It("never gives the old identity access back through a RoleBinding of another name to its Role", func() {
		const name = "zzr-sidebind"
		sw := enrolledSwitch(name, "AA:BB:CC:00:7A:01")
		old := identity(sw)
		side := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: name + "-debug"},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: SwitchRoleName(old)},
			Subjects: []rbacv1.Subject{user(old)}}
		DeferCleanup(cleanup, name, side)
		Expect(access.Grant(ctx, sw)).To(Succeed())
		Expect(k8sClient.Create(ctx, side)).To(Succeed())

		bumpSwitch(name)
		revokeErr := access.Revoke(ctx, name, string(sw.UID))
		stuck, blocks := incomplete(revokeErr)
		Expect(stuck).To(BeTrue(), "the side binding is reported: %v", revokeErr)
		Expect(blocks).To(BeFalse(), "%v", revokeErr)
		Expect(revokeErr).To(MatchError(ContainSubstring("RoleBinding " + api.SwitchConfigNamespace + "/" + side.Name)))
		Expect(accessOf(old, name)).To(BeEmpty(), "right after revocation")

		sw = enrollAt(name)
		Expect(access.Grant(ctx, sw)).To(Satisfy(grantedLeaving))
		Expect(accessOf(identity(sw), name)).To(HaveLen(5), "the new generation is granted")
		Expect(accessOf(old, name)).To(BeEmpty(), "the revoked generation-1 identity must not regain access after the next grant")
		Expect(access.Grant(ctx, sw)).To(Satisfy(grantedLeaving))
		Expect(accessOf(old, name)).To(BeEmpty(), "nor after drift repair")
	})

	It("never gives the old identity access back through a ClusterRoleBinding of another name to its ClusterRole", func() {
		const name = "zzr-sidecrb"
		sw := enrolledSwitch(name, "AA:BB:CC:00:7A:02")
		old := identity(sw)
		side := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name + "-debug"},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: SwitchRenewalRoleName(old)},
			Subjects: []rbacv1.Subject{user(old)}}
		DeferCleanup(cleanup, name, side)
		Expect(access.Grant(ctx, sw)).To(Succeed())
		Expect(k8sClient.Create(ctx, side)).To(Succeed())

		bumpSwitch(name)
		revokeErr := access.Revoke(ctx, name, string(sw.UID))
		Expect(revokeErr).To(MatchError(ContainSubstring("ClusterRoleBinding " + side.Name)))
		Expect(accessOf(old, name)).To(BeEmpty(), "right after revocation")
		sw = enrollAt(name)
		Expect(access.Grant(ctx, sw)).To(Satisfy(grantedLeaving))
		Expect(accessOf(identity(sw), name)).To(HaveLen(5))
		Expect(accessOf(old, name)).To(BeEmpty(), "the revoked identity must not regain get/delete on the renewal request")
	})

	// Per-identity objects that lost their labels (a GitOps tool re-labels
	// what it adopts; the owner reference stays) are found by their names
	// and deleted, under the policy's unlabelled-delete rule.
	It("revokes an identity whose per-identity objects lost their labels", func() {
		const name = "zzr-unlabelled"
		sw := enrolledSwitch(name, "AA:BB:CC:00:7A:11")
		old := identity(sw)
		DeferCleanup(cleanup, name)
		Expect(reconcile(name)).To(Succeed())
		Expect(accessOf(old, name)).To(HaveLen(5))
		objs := []client.Object{
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: SwitchRoleName(old)}},
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: SwitchRoleName(old)}},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: SwitchRenewalRoleName(old)}},
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: SwitchRenewalRoleName(old)}},
		}
		for _, o := range objs {
			unlabel(o)
		}
		bumpSwitch(name)
		Expect(reconcile(name)).To(Succeed())
		for _, o := range objs {
			gone(o)
		}
		Expect(accessOf(old, name)).To(BeEmpty())
		enrollAt(name)
		Expect(reconcile(name)).To(Succeed())
		Expect(accessOf(identity(getSwitch(name)), name)).To(HaveLen(5), "gen 2 granted")
		Expect(accessOf(old, name)).To(BeEmpty())
		Expect(condition(name)).To(BeNil())
	})

	// A side binding to a Role that lost its labels: the Role is found by
	// its name and deleted; the binding, which the approver may not delete,
	// is reported until it is gone, and grants nothing.
	It("revokes a Role that lost its labels under a side binding, and reports the binding until it is gone", func() {
		const name = "zzr-sidebind2"
		sw := enrolledSwitch(name, "AA:BB:CC:00:7A:12")
		old := identity(sw)
		side := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: name + "-debug"},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: SwitchRoleName(old)},
			Subjects: []rbacv1.Subject{user(old)}}
		DeferCleanup(cleanup, name, side)
		Expect(reconcile(name)).To(Succeed())
		Expect(k8sClient.Create(ctx, side)).To(Succeed())
		role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: SwitchRoleName(old)}}
		unlabel(role)
		bumpSwitch(name)
		Expect(reconcile(name)).To(MatchError(ContainSubstring(side.Name)))
		gone(role)
		Expect(accessOf(old, name)).To(BeEmpty())
		cond := condition(name)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(ReasonAccessRevocationIncomplete))
		Expect(cond.Message).To(ContainSubstring(side.Name))

		enrollAt(name)
		Expect(reconcile(name)).To(Satisfy(grantedLeaving), "the side binding refers to no role of gen 2")
		Expect(accessOf(identity(getSwitch(name)), name)).To(HaveLen(5), "gen 2 granted")
		Expect(accessOf(old, name)).To(BeEmpty())
		Expect(condition(name)).NotTo(BeNil(), "still reported while the side binding exists")

		Expect(k8sClient.Delete(ctx, side)).To(Succeed())
		Expect(reconcile(name)).To(Succeed())
		Expect(condition(name)).To(BeNil(), "gone with its cause")
	})

	// A binding of any name to a role of the current identity, made by
	// someone else, blocks writing that role: after a revocation without a
	// generation bump, re-enrolling would otherwise give the binding's
	// subject the role again. Subjects of another switch included.
	It("does not re-create a revoked role of the same identity while a binding of another name refers to it", func() {
		const name = "zzr-regrant"
		sw := enrolledSwitch(name, "AA:BB:CC:00:7A:13")
		id := identity(sw)
		other := "switch:zzr-other-switch:000000000000:1"
		side := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "zzr-debug-regrant"},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: SwitchRoleName(id)},
			Subjects: []rbacv1.Subject{user(other)}}
		DeferCleanup(cleanup, name, side)
		Expect(reconcile(name)).To(Succeed())
		Expect(k8sClient.Create(ctx, side)).To(Succeed())

		// Revoked without a bump: the enrollment is taken back.
		sw = getSwitch(name)
		sw.Status.EnrolledProvisioningGeneration = 0
		Expect(k8sClient.Status().Update(ctx, sw)).To(Succeed())
		err := reconcile(name)
		_, blocks := incomplete(err)
		Expect(blocks).To(BeTrue(), "%v", err)
		Expect(accessOf(other, name)).To(BeEmpty())
		Expect(condition(name).Reason).To(Equal(ReasonAccessGrantBlocked))

		// Re-enrolled at the same generation.
		enrollAt(name)
		err = reconcile(name)
		_, blocks = incomplete(err)
		Expect(blocks).To(BeTrue(), "%v", err)
		Expect(err).To(MatchError(ContainSubstring(side.Name)))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: SwitchRoleName(id)}, &rbacv1.Role{})).To(Satisfy(apierrors.IsNotFound))
		Expect(accessOf(other, name)).To(BeEmpty(), "another switch's identity must not reach this switch's objects")
		Expect(accessOf(id, name)).To(BeEmpty())
		Expect(condition(name).Reason).To(Equal(ReasonAccessGrantBlocked))

		Expect(k8sClient.Delete(ctx, side)).To(Succeed())
		Expect(reconcile(name)).To(Succeed())
		Expect(accessOf(id, name)).To(HaveLen(5))
		Expect(condition(name)).To(BeNil())
	})

	// kubermatic-labs/sonic-operator#124: a Switch named like a RoleBinding
	// (and its Role) in sonic-switches, or a ClusterRoleBinding named
	// sonic-switch-renewal-<name>, that is not the switch's (no per-switch
	// labels, no owner reference to the Switch, binds no identity of the
	// switch): such objects are not the switch's legacy access. The switch is
	// granted and they are left alone.
	//
	// kubermatic-labs/sonic-operator#155: they may also be the switch's
	// legacy access whose labels and owner reference someone removed, which
	// still grants alice what the old role grants, so they are reported
	// (AccessRevocationIncomplete), without blocking the grant; so is a
	// binding of another name to such a role. Before, nothing was reported.
	It("grants a switch whose name a binding and role that are not the switch's have under the legacy names, and reports them", func() {
		const name = "zzr-legacy-foreign"
		ns := api.SwitchConfigNamespace
		renewal := legacyAccessName(name, false)
		rules := []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get"}}}
		other := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name + "-audit"},
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}, Subjects: []rbacv1.Subject{alice}}
		foreign := []client.Object{
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Rules: rules},
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
				RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}, Subjects: []rbacv1.Subject{alice}},
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: renewal}, Rules: rules},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: renewal},
				RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: renewal}, Subjects: []rbacv1.Subject{alice}},
			other,
		}
		DeferCleanup(cleanup, name, other)
		for _, o := range foreign {
			Expect(k8sClient.Create(ctx, o)).To(Succeed(), "%T", o)
		}
		reported := func(err error) []string {
			GinkgoHelper()
			var incomplete *RevocationIncompleteError
			Expect(errors.As(err, &incomplete)).To(BeTrue(), "%v", err)
			Expect(incomplete.blocksGrant()).To(BeFalse())
			var out []string
			for _, o := range incomplete.Objects {
				out = append(out, o.Kind+" "+o.Object.GetName())
			}
			return out
		}
		want := []string{"RoleBinding " + name, "RoleBinding " + name + "-audit", "ClusterRoleBinding " + renewal}
		sw := enrolledSwitch(name, "AA:BB:CC:00:7A:F1")
		err := access.Grant(ctx, sw)
		Expect(reported(err)).To(ConsistOf(want))
		var incomplete *RevocationIncompleteError
		Expect(errors.As(err, &incomplete) && incomplete.Granted).To(BeTrue(), "the access is written all the same")
		Expect(accessOf(identity(sw), name)).To(HaveLen(5))
		Expect(reconcile(name)).NotTo(Succeed())
		Expect(accessOf(identity(sw), name)).To(HaveLen(5))
		Expect(condition(name)).NotTo(BeNil())
		Expect(condition(name).Reason).To(Equal(ReasonAccessRevocationIncomplete))
		Expect(condition(name).Message).To(ContainSubstring(name + "-audit"))

		By("revoking the switch leaves them alone and reports them")
		bumpSwitch(name)
		err = access.Revoke(ctx, name, string(sw.UID))
		Expect(reported(err)).To(ConsistOf(want))
		Expect(accessOf(identity(sw), name)).To(BeEmpty())
		for _, o := range foreign {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(o), o)).To(Succeed(), "%T", o)
			Expect(o.GetDeletionTimestamp()).To(BeNil(), "%T", o)
		}

		By("once the role is gone, the bindings grant nothing and are not reported")
		Expect(k8sClient.Delete(ctx, foreign[0])).To(Succeed())
		Expect(k8sClient.Delete(ctx, foreign[2])).To(Succeed())
		Expect(access.Revoke(ctx, name, string(sw.UID))).To(Succeed())
		Expect(reconcile(name)).To(Succeed())
		Expect(condition(name)).To(BeNil())
	})

	// kubermatic-labs/sonic-operator#127: the periodic resync lists the four
	// RBAC kinds and the Switches once per pass, whatever the number of
	// switches, and reconciles only the switches whose access is not in
	// place. Before, every switch's resync listed the four kinds itself.
	It("resyncs all switches from one listing per pass and reconciles only those whose access drifted", func() {
		const a, b, c = "zzr-resync-a", "zzr-resync-b", "zzr-resync-c"
		DeferCleanup(cleanup, a)
		DeferCleanup(cleanup, b)
		DeferCleanup(cleanup, c)
		swa, swb := enrolledSwitch(a, "AA:BB:CC:00:7A:E1"), enrolledSwitch(b, "AA:BB:CC:00:7A:E2")
		Expect(reconcile(a)).To(Succeed())
		Expect(reconcile(b)).To(Succeed())
		swc := enrolledSwitch(c, "AA:BB:CC:00:7A:E3")
		Expect(reconcile(c)).To(Succeed())

		var lists atomic.Int32
		counting := &SwitchAccessReconciler{Client: approverClient, APIReader: interceptor.NewClient(approverClient, interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				lists.Add(1)
				return cl.List(ctx, list, opts...)
			},
		})}
		names, err := counting.resyncCandidates(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(lists.Load()).To(BeEquivalentTo(5), "four RBAC kinds and the Switches, once for the pass")
		Expect(names).NotTo(ContainElements(a, b, c), "the access of all three is in place")

		By("a drifted Role, an extra binding and a revoked switch with access left are reconciled")
		role := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: SwitchRoleName(identity(swa))}, role)).To(Succeed())
		role.Rules = append(role.Rules, rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get"}})
		Expect(k8sClient.Update(ctx, role)).To(Succeed())
		extra := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: b + "-debug"},
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "view"}, Subjects: []rbacv1.Subject{user(identity(swb))}}
		Expect(k8sClient.Create(ctx, extra)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, extra) })
		cur := getSwitch(c)
		cur.Status.EnrolledProvisioningGeneration = 0
		Expect(k8sClient.Status().Update(ctx, cur)).To(Succeed())
		lists.Store(0)
		names, err = counting.resyncCandidates(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(lists.Load()).To(BeEquivalentTo(5))
		Expect(names).To(ContainElements(a, b, c))

		for _, n := range []string{a, b, c} {
			_ = reconcile(n)
		}
		Expect(accessOf(identity(swc), c)).To(BeEmpty())
		names, err = counting.resyncCandidates(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(names).NotTo(ContainElements(a, b, c), "the drift is repaired, the extra binding removed, and the revoked switch has nothing left")
	})

	// kubermatic-labs/sonic-operator#126: the Switch is deleted while the
	// approver is down, and someone had removed the per-switch labels and the
	// owner reference from its access objects, so the garbage collector does
	// not remove them either. No event of the Switch reaches the approver
	// after its restart; the sweep finds the switch by the names and subjects
	// of the objects and revokes its access.
	It("sweeps the access of a switch deleted while the approver was down, also objects stripped of labels and owner", func() {
		const name = "zzr-orphan-sweep"
		sw := enrolledSwitch(name, "AA:BB:CC:00:7A:F2")
		id := identity(sw)
		DeferCleanup(cleanup, name)
		Expect(access.Grant(ctx, sw)).To(Succeed())
		for _, o := range []client.Object{
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: SwitchRoleName(id)}},
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: SwitchRoleName(id)}},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: SwitchRenewalRoleName(id)}},
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: SwitchRenewalRoleName(id)}},
		} {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(o), o)).To(Succeed(), "%T", o)
			o.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "gitops"})
			o.SetOwnerReferences(nil)
			Expect(k8sClient.Update(ctx, o)).To(Succeed(), "%T", o)
		}
		Expect(k8sClient.Delete(ctx, sw)).To(Succeed())
		Eventually(func() error { return k8sClient.Get(ctx, client.ObjectKey{Name: name}, &api.Switch{}) }).Should(Satisfy(apierrors.IsNotFound))
		Expect(accessOf(id, name)).NotTo(BeEmpty(), "the stripped objects outlive the Switch")

		orphans, err := access.orphanedSwitches(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(orphans).To(ContainElement(name))
		for _, n := range orphans {
			if n == name {
				Expect(reconcile(n)).To(Succeed())
			}
		}
		Expect(accessOf(id, name)).To(BeEmpty(), "the identity of the deleted Switch keeps access")
	})

	// The legacy names are found by name too, whatever their labels: an
	// unlabelled legacy Role and RoleBinding the Switch owns are deleted.
	It("revokes unlabelled objects under the legacy names", func() {
		const name = "zzr-legacy-unlabelled"
		sw := enrolledSwitch(name, "AA:BB:CC:00:7A:14")
		id := identity(sw)
		ns := api.SwitchConfigNamespace
		owner := []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: name, UID: sw.UID, Controller: ptrTo(true)}}
		legacyRenewal := legacyAccessName(name, false)
		legacy := []client.Object{
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, OwnerReferences: owner},
				RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}, Subjects: []rbacv1.Subject{user(id)}},
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, OwnerReferences: owner}, Rules: switchRules(name)},
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: legacyRenewal, OwnerReferences: owner}, Rules: renewalRules(name)},
		}
		DeferCleanup(cleanup, name)
		for _, o := range legacy {
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
		}
		bumpSwitch(name)
		Expect(access.Revoke(ctx, name, string(sw.UID))).To(Succeed())
		for _, o := range legacy {
			gone(o)
		}
	})

	// The fallback to the legacy RoleBinding in a renewal checks its owner's
	// UID: one of an earlier Switch of the same name does not approve.
	It("does not approve a renewal on a legacy RoleBinding of another Switch object", func() {
		const name = "zzr-legacy-uid"
		sw := enrolledSwitch(name, "AA:BB:CC:00:7A:15")
		id := identity(sw)
		rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: name, Labels: switchAccessLabels(name),
			OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: name,
				UID: types.UID("00000000-0000-0000-0000-0000000000aa"), Controller: ptrTo(true)}}},
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}, Subjects: []rbacv1.Subject{user(id)}}
		DeferCleanup(cleanup, name, rb)
		Expect(k8sClient.Create(ctx, rb)).To(Succeed())
		approver := &CSRApproverReconciler{Client: approverClient, APIReader: approverClient, Access: access}
		parsed, ok := enrollment.ParseSwitchUsername(id)
		Expect(ok).To(BeTrue())
		reason, err := approver.checkRenewalAccess(ctx, getSwitch(name), parsed)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason).To(ContainSubstring("revoked"))
	})

	// The policy bounds the generation in a name to int64, so the approver
	// cannot write a name the controller cannot parse; a labelled object of
	// the switch under such a name, written by someone else, is revoked by
	// its prefix.
	It("bounds the generation the approver may write, and revokes a labelled object under an out-of-range generation", func() {
		const name = "zzr-biggen"
		sw := enrolledSwitch(name, "AA:BB:CC:00:7A:16")
		tag := api.SwitchIdentityTag(sw.UID)
		om := func(objName string) metav1.ObjectMeta {
			return metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: objName, Labels: switchAccessLabels(name),
				OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: name, UID: sw.UID, Controller: ptrTo(true)}}}
		}
		pair := func(id string) (*rbacv1.Role, *rbacv1.RoleBinding) {
			n := SwitchRoleName(id)
			return &rbacv1.Role{ObjectMeta: om(n), Rules: switchRules(name)},
				&rbacv1.RoleBinding{ObjectMeta: om(n), RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: n}, Subjects: []rbacv1.Subject{user(id)}}
		}
		maxRole, maxRB := pair("switch:" + name + ":" + tag + ":9223372036854775807")
		bigRole, bigRB := pair("switch:" + name + ":" + tag + ":9999999999999999999")
		overRole, _ := pair("switch:" + name + ":" + tag + ":9223372036854775808")
		DeferCleanup(cleanup, name, maxRole, maxRB, bigRole, bigRB)
		Expect(approverClient.Create(ctx, bigRole.DeepCopy())).To(MatchError(ContainSubstring("sonic-operator-csr-approver-rbac")))
		Expect(approverClient.Create(ctx, overRole.DeepCopy())).To(MatchError(ContainSubstring("sonic-operator-csr-approver-rbac")))
		Expect(approverClient.Create(ctx, maxRole)).To(Succeed(), "the largest int64 is admitted")
		Expect(approverClient.Create(ctx, maxRB)).To(Succeed())
		Expect(k8sClient.Create(ctx, bigRole)).To(Succeed())
		Expect(k8sClient.Create(ctx, bigRB)).To(Succeed())
		Expect(accessOf("switch:"+name+":"+tag+":9999999999999999999", name)).NotTo(BeEmpty())

		bumpSwitch(name)
		Expect(reconcile(name)).To(Succeed())
		for _, o := range []client.Object{maxRole, maxRB, bigRole, bigRB} {
			gone(o)
		}
	})

	// One transient conflict on the release of a held binding with a second
	// subject: the release changes only the finalizers, so it never depends
	// on the role, and the retry converges although the role is gone.
	It("converges after one transient conflict on the release of a held binding with a second subject", func() {
		const name = "zzr-conflict"
		sw := enrolledSwitch(name, "AA:BB:CC:00:7A:03")
		DeferCleanup(cleanup, name)
		Expect(access.Grant(ctx, sw)).To(Succeed())
		rb := &rbacv1.RoleBinding{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: SwitchRoleName(identity(sw))}, rb)).To(Succeed())
		rb.Finalizers = append(rb.Finalizers, finalizer)
		rb.Subjects = append(rb.Subjects, alice)
		Expect(k8sClient.Update(ctx, rb)).To(Succeed())
		DeferCleanup(release, rb)
		bumpSwitch(name)

		conflicted := false
		c := interceptor.NewClient(approverClient, interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, ok := obj.(*rbacv1.RoleBinding); ok && !conflicted {
					conflicted = true
					return apierrors.NewConflict(schema.GroupResource{Group: rbacv1.GroupName, Resource: "rolebindings"}, obj.GetName(), errors.New("the object has been modified"))
				}
				return c.Update(ctx, obj, opts...)
			},
		})
		flaky := &SwitchAccessReconciler{Client: c, APIReader: approverClient}
		err := flaky.Revoke(ctx, name, string(sw.UID))
		Expect(conflicted).To(BeTrue())
		Expect(err).To(HaveOccurred())
		stuck, _ := incomplete(err)
		Expect(stuck).To(BeFalse(), "the first pass only met a transient conflict: %v", err)
		Expect(accessOf(alice.Name, name)).To(BeEmpty())

		Expect(access.Revoke(ctx, name, string(sw.UID))).To(Succeed(), "the retry after a transient conflict must converge")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rb), &rbacv1.RoleBinding{})).To(Satisfy(apierrors.IsNotFound))
		sw = enrollAt(name)
		Expect(access.Grant(ctx, sw)).To(Succeed(), "the next generation enrolls")
	})

	// An operator-made Role at the name of the current identity's Role
	// blocks the grant; that is reported on the Switch, not retried
	// silently. One at the switch's name of an earlier release grants
	// nothing and blocks nothing.
	// On the real path: the CSR approver records the generation, the grant
	// fails, the approver takes the generation back, and the switch access
	// controller then sees a switch that is not enrolled.
	It("reports on the Switch an operator-made Role that blocks the grant", func() {
		const name = "zzr-foreign-role"
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{
			MacAddress: "AA:BB:CC:00:7A:04", SerialNumber: "SN-" + name, ProvisioningGeneration: 1}}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: SwitchRoleName(identity(sw))},
			Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{name}, Verbs: []string{"get"}}}}
		legacyRole := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: name},
			Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{name}, Verbs: []string{"get"}}}}
		DeferCleanup(cleanup, name, role, legacyRole)
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		approver := &CSRApproverReconciler{Client: approverClient, APIReader: approverClient, Access: access, Recorder: recorder}

		err := approver.grant(ctx, getSwitch(name), &certificatesv1.CertificateSigningRequest{}, true)
		stuck, blocks := incomplete(err)
		Expect(stuck).To(BeTrue(), "%v", err)
		Expect(blocks).To(BeTrue(), "%v", err)
		Expect(err).To(MatchError(ContainSubstring("Role " + api.SwitchConfigNamespace + "/" + role.Name)))
		Expect(getSwitch(name).Status.EnrolledProvisioningGeneration).To(BeZero(), "ungrant took the generation back")
		cond := condition(name)
		Expect(cond).NotTo(BeNil(), "the approver's refused grant is reported on the Switch")
		Expect(cond.Reason).To(Equal(ReasonAccessGrantBlocked))
		Expect(recorder.has(name, ReasonAccessGrantBlocked)).To(BeTrue())
		Expect(recorder.has(role.Name, ReasonAccessGrantBlocked)).To(BeTrue())

		err = reconcile(name)
		_, blocks = incomplete(err)
		Expect(blocks).To(BeTrue(), "%v", err)
		cond = condition(name)
		Expect(cond).NotTo(BeNil(), "the switch access controller keeps it while the Role exists (err: %v)", err)
		Expect(cond.Reason).To(Equal(ReasonAccessGrantBlocked))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(role), role)).To(Succeed())
		Expect(role.Labels).To(BeEmpty(), "the approver does not take it over")

		Expect(k8sClient.Delete(ctx, role)).To(Succeed())
		Expect(k8sClient.Create(ctx, legacyRole)).To(Succeed())
		Expect(reconcile(name)).To(Succeed())
		Expect(condition(name)).To(BeNil(), "gone with its cause")
		Expect(approver.grant(ctx, getSwitch(name), &certificatesv1.CertificateSigningRequest{}, true)).To(Succeed())
		Expect(reconcile(name)).To(Succeed())
		Expect(condition(name)).To(BeNil())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(legacyRole), legacyRole)).To(Succeed(), "left alone")
		Expect(accessOf(identity(sw), name)).To(HaveLen(5))
	})

	// The binding of the current identity's name is checked again right
	// before its role is written: one created after Grant looked, which
	// binds someone else, would otherwise get the role's permissions.
	It("does not write a role over a binding of its name that someone created while the grant ran", func() {
		const name = "zzr-late-binding"
		sw := enrolledSwitch(name, "AA:BB:CC:00:7A:05")
		key := client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: SwitchRoleName(identity(sw))}
		late := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: key.Name}, Subjects: []rbacv1.Subject{alice}}
		DeferCleanup(cleanup, name, late)
		created := false
		reader := interceptor.NewClient(approverClient, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*rbacv1.Role); ok && k == key && !created {
					created = true
					Expect(k8sClient.Create(ctx, late.DeepCopy())).To(Succeed())
				}
				return c.Get(ctx, k, obj, opts...)
			},
		})
		racing := &SwitchAccessReconciler{Client: approverClient, APIReader: reader}
		err := racing.Grant(ctx, sw)
		Expect(created).To(BeTrue())
		stuck, blocks := incomplete(err)
		Expect(stuck).To(BeTrue(), "%v", err)
		Expect(blocks).To(BeTrue(), "%v", err)
		Expect(accessOf(alice.Name, name)).To(BeEmpty())
		Expect(k8sClient.Get(ctx, key, &rbacv1.Role{})).To(Satisfy(apierrors.IsNotFound))
	})

	// The switch access controller and the CSR approver call Grant and
	// Revoke on the same reconciler, keyed by Switch and by request.
	It("refuses a grant for an identity that was revoked while the grant waited", func() {
		const name = "zzr-stale-grant"
		sw := enrolledSwitch(name, "AA:BB:CC:00:7A:06")
		DeferCleanup(cleanup, name)
		stale := sw.DeepCopy()
		Expect(access.Grant(ctx, sw)).To(Succeed())
		old := identity(sw)
		bumpSwitch(name)
		Expect(access.Revoke(ctx, name, string(sw.UID))).To(Succeed())

		err := access.Grant(ctx, stale)
		Expect(err).To(MatchError(ContainSubstring("changed before the access of " + old + " was written")))
		Expect(accessOf(old, name)).To(BeEmpty())
		for _, k := range []client.Object{
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: SwitchRoleName(old)}},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: SwitchRenewalRoleName(old)}},
		} {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(k), k)).To(Satisfy(apierrors.IsNotFound))
		}
	})

	It("lets a Revoke of a switch wait for a Grant of it that is under way, and then removes what it wrote", func() {
		const name = "zzr-serial"
		sw := enrolledSwitch(name, "AA:BB:CC:00:7A:07")
		DeferCleanup(cleanup, name)
		old := identity(sw)
		entered, proceed := make(chan struct{}), make(chan struct{})
		held := false
		c := interceptor.NewClient(approverClient, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*rbacv1.Role); ok && !held {
					held = true
					close(entered)
					<-proceed
				}
				return c.Create(ctx, obj, opts...)
			},
		})
		shared := &SwitchAccessReconciler{Client: c, APIReader: approverClient}
		granted := make(chan error, 1)
		go func() {
			defer GinkgoRecover()
			granted <- shared.Grant(ctx, sw)
		}()
		Eventually(entered).Should(BeClosed())
		bumpSwitch(name)
		revoked := make(chan error, 1)
		go func() {
			defer GinkgoRecover()
			revoked <- shared.Revoke(ctx, name, string(sw.UID))
		}()
		Consistently(revoked, 500*time.Millisecond).ShouldNot(Receive(), "Revoke waits for the Grant of the same switch")
		close(proceed)
		Eventually(granted).Should(Receive(Not(HaveOccurred())))
		Eventually(revoked).Should(Receive(Not(HaveOccurred())))
		Expect(accessOf(old, name)).To(BeEmpty())
	})

	// What a release before per-identity names wrote: the Role, RoleBinding,
	// ClusterRole and ClusterRoleBinding named after the switch.
	It("moves a switch enrolled by an earlier release to per-identity names, and never writes the old names again", func() {
		const name = "zzr-upgrade"
		sw := enrolledSwitch(name, "AA:BB:CC:00:7A:08")
		id := identity(sw)
		ns := api.SwitchConfigNamespace
		m := func(objName, namespace string) metav1.ObjectMeta {
			return metav1.ObjectMeta{Name: objName, Namespace: namespace, Labels: switchAccessLabels(name),
				OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: name, UID: sw.UID, Controller: ptrTo(true)}}}
		}
		legacyRenewal := legacyAccessName(name, false)
		legacy := []client.Object{
			&rbacv1.RoleBinding{ObjectMeta: m(name, ns), RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}, Subjects: []rbacv1.Subject{user(id)}},
			&rbacv1.ClusterRoleBinding{ObjectMeta: m(legacyRenewal, ""), RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: legacyRenewal}, Subjects: []rbacv1.Subject{user(id)}},
			&rbacv1.Role{ObjectMeta: m(name, ns), Rules: switchRules(name)},
			&rbacv1.ClusterRole{ObjectMeta: m(legacyRenewal, ""), Rules: renewalRules(name)},
		}
		// Someone bound the old Role to the identity under another name, and
		// held the old RoleBinding with a finalizer.
		side := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name + "-debug"},
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}, Subjects: []rbacv1.Subject{user(id), alice}}
		legacy[0].SetFinalizers([]string{finalizer})
		DeferCleanup(cleanup, name, side)
		for _, o := range append(legacy, side) {
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
		}
		Expect(accessOf(id, name)).To(HaveLen(5))
		Expect(accessOf(alice.Name, name)).NotTo(BeEmpty())

		// A renewal is approved on the old RoleBinding until the switch has
		// moved.
		approver := &CSRApproverReconciler{Client: approverClient, APIReader: approverClient, Access: access}
		parsed, ok := enrollment.ParseSwitchUsername(id)
		Expect(ok).To(BeTrue())
		reason, err := approver.checkRenewalAccess(ctx, getSwitch(name), parsed)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason).To(BeEmpty())

		// The side binding is reported (the approver may not delete it); it
		// refers to no role of the current identity, so the access is written.
		Expect(access.Grant(ctx, sw)).To(Satisfy(grantedLeaving))
		for _, o := range legacy {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(o), o)).To(Satisfy(apierrors.IsNotFound), "%T %s", o, o.GetName())
		}
		Expect(accessOf(id, name)).To(HaveLen(5))
		Expect(accessOf(alice.Name, name)).To(BeEmpty())
		reason, err = approver.checkRenewalAccess(ctx, getSwitch(name), parsed)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason).To(BeEmpty())

		// The old names are never written again, whatever binds them.
		bumpSwitch(name)
		stuck, blocks := incomplete(access.Revoke(ctx, name, string(sw.UID)))
		Expect(stuck).To(BeTrue())
		Expect(blocks).To(BeFalse())
		sw = enrollAt(name)
		Expect(access.Grant(ctx, sw)).To(Satisfy(grantedLeaving))
		Expect(accessOf(id, name)).To(BeEmpty())
		Expect(accessOf(alice.Name, name)).To(BeEmpty())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &rbacv1.Role{})).To(Satisfy(apierrors.IsNotFound))
		reason, err = approver.checkRenewalAccess(ctx, getSwitch(name), parsed)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason).NotTo(BeEmpty())
	})

	// Policy probes: the approver's unlabelled deletes and its releases of
	// objects being deleted in further shapes.
	It("refuses the approver's unlabelled deletes in further shapes", func() {
		refused := func(err error) bool {
			return err != nil && (strings.Contains(err.Error(), "sonic-operator-csr-approver-rbac") || apierrors.IsForbidden(err))
		}
		ns := api.SwitchConfigNamespace
		owner := func(apiVersion, n string) []metav1.OwnerReference {
			return []metav1.OwnerReference{{APIVersion: apiVersion, Kind: "Switch", Name: n, UID: types.UID("00000000-0000-0000-0000-0000000000f1")}}
		}
		ref := func(kind, n string) rbacv1.RoleRef {
			return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kind, Name: n}
		}
		const tag = "000000000000"
		objs := []client.Object{
			// owner reference of kind Switch in another group or version
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "zzr-p1", OwnerReferences: owner("evil.example.com/v1alpha1", "zzr-p1")}},
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "zzr-p2", OwnerReferences: owner("sonic.k8c.io/v1beta1", "zzr-p2")}},
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "sonic-switch:zzr-p1:" + tag + ":1", OwnerReferences: owner("evil.example.com/v1alpha1", "zzr-p1")}},
			// the switch's name as a prefix of a longer subject name without the colon
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "zzr-p3"}, RoleRef: ref("Role", "zzr-p3"),
				Subjects: []rbacv1.Subject{user("switch:zzr-p3x:a:1")}},
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "sonic-switch:zzr-p3:" + tag + ":1"}, RoleRef: ref("Role", "sonic-switch:zzr-p3:"+tag+":1"),
				Subjects: []rbacv1.Subject{user("switch:zzr-p3x:" + tag + ":1")}},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "sonic-switch-renewal:zzr-p3:" + tag + ":1"}, RoleRef: ref("ClusterRole", "x"),
				Subjects: []rbacv1.Subject{user("switch:zzr-p3x:" + tag + ":1")}},
			// a binding named after a switch in another namespace (RBAC)
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: "zzr-other", Name: "zzr-p4"}, RoleRef: ref("Role", "zzr-p4"),
				Subjects: []rbacv1.Subject{user("switch:zzr-p4:a:1")}},
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: "zzr-other", Name: "sonic-switch:zzr-p4:" + tag + ":1"}, RoleRef: ref("Role", "zzr-p4"),
				Subjects: []rbacv1.Subject{user("switch:zzr-p4:" + tag + ":1")}},
			// cluster-wide: a ClusterRoleBinding named exactly a prefix
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "sonic-switch-renewal-"}, RoleRef: ref("ClusterRole", "x"),
				Subjects: []rbacv1.Subject{user("switch::a:1")}},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "sonic-switch-renewal:"}, RoleRef: ref("ClusterRole", "x"),
				Subjects: []rbacv1.Subject{user("switch::a:1")}},
			// malformed per-identity names that a Switch of that name owns
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "sonic-switch-renewal:zzr-p5:" + tag + ":1:x", OwnerReferences: owner(api.GroupVersion.String(), "zzr-p5")}},
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "sonic-switch-renewal:zzr-p5:abc:1", OwnerReferences: owner(api.GroupVersion.String(), "zzr-p5")}},
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "zzr-p5:x", OwnerReferences: owner(api.GroupVersion.String(), "zzr-p5:x")}},
			// a namespaced name in the cluster-wide scheme and the reverse
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "sonic-switch-renewal:zzr-p6:" + tag + ":1", OwnerReferences: owner(api.GroupVersion.String(), "zzr-p6")}},
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "sonic-switch:zzr-p6:" + tag + ":1", OwnerReferences: owner(api.GroupVersion.String(), "zzr-p6")}},
			// a generation beyond int64: the unlabelled delete needs a valid
			// per-identity name, the prefix alone admits only labelled deletes
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "sonic-switch:zzr-p8:" + tag + ":9223372036854775808", OwnerReferences: owner(api.GroupVersion.String(), "zzr-p8")}},
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "sonic-switch:zzr-p8:" + tag + ":99999999999999999999"}, RoleRef: ref("Role", "x"),
				Subjects: []rbacv1.Subject{user("switch:zzr-p8:" + tag + ":1")}},
			// a binding of another name, of only the switch's identities, to
			// a role of the switch: reported, never deleted
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "zzr-p9-debug"}, RoleRef: ref("Role", "sonic-switch:zzr-p9:"+tag+":1"),
				Subjects: []rbacv1.Subject{user("switch:zzr-p9:" + tag + ":1")}},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "zzr-p9-debug"}, RoleRef: ref("ClusterRole", "sonic-switch-renewal:zzr-p9:"+tag+":1"),
				Subjects: []rbacv1.Subject{user("switch:zzr-p9:" + tag + ":1")}},
		}
		for _, o := range objs {
			Expect(k8sClient.Create(ctx, o)).To(Succeed(), "%T %s", o, o.GetName())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, o) })
		}
		for _, o := range objs {
			Expect(approverClient.Delete(ctx, o)).To(Satisfy(refused), "%T %s/%s", o, o.GetNamespace(), o.GetName())
		}
		// deletecollection is not in the approver's RBAC.
		Expect(approverClient.DeleteAllOf(ctx, &rbacv1.RoleBinding{}, client.InNamespace(ns), client.MatchingLabels{"x": "y"})).To(Satisfy(apierrors.IsForbidden))

		// Releases: an update that leaves an object being deleted without
		// finalizers is admitted only for one that carries the per-switch
		// labels, and only if it leaves no finalizer.
		id := "switch:zzr-p7:" + tag + ":1"
		roleName := SwitchRoleName(id)
		labelled := metav1.ObjectMeta{Namespace: ns, Name: roleName, Labels: switchAccessLabels("zzr-p7"), Finalizers: []string{finalizer, "example.com/other"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: "zzr-p7", UID: "u", Controller: ptrTo(true)}}}
		role := &rbacv1.Role{ObjectMeta: *labelled.DeepCopy(), Rules: switchRules("zzr-p7")}
		rb := &rbacv1.RoleBinding{ObjectMeta: *labelled.DeepCopy(), RoleRef: ref("Role", roleName), Subjects: []rbacv1.Subject{user(id)}}
		for _, o := range []client.Object{role, rb} {
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
			DeferCleanup(release, o)
		}
		update := func(o client.Object, change func(client.Object)) error {
			Expect(approverClient.Get(ctx, client.ObjectKeyFromObject(o), o)).To(Succeed())
			change(o)
			return approverClient.Update(ctx, o)
		}
		addAlice := func(o client.Object) {
			o.(*rbacv1.RoleBinding).Subjects = append(o.(*rbacv1.RoleBinding).Subjects, alice)
		}
		// Not being deleted: no release, so the per-switch shape applies.
		Expect(update(rb, func(o client.Object) { o.SetFinalizers(nil); addAlice(o) })).To(Satisfy(refused), "adding a subject while removing a finalizer")
		Expect(approverClient.Delete(ctx, rb)).To(Succeed())
		Expect(approverClient.Delete(ctx, role)).To(Succeed())
		// Being deleted, but a finalizer stays.
		Expect(update(rb, func(o client.Object) { o.SetFinalizers([]string{finalizer}); addAlice(o) })).To(Satisfy(refused), "keeping a finalizer")
		Expect(update(role, func(o client.Object) {
			o.SetFinalizers([]string{"example.com/other"})
			o.(*rbacv1.Role).Rules[0].ResourceNames = nil
		})).To(Satisfy(refused), "keeping a finalizer while widening a rule")
		// Without the per-switch labels.
		Expect(update(role, func(o client.Object) { o.SetLabels(nil) })).To(Satisfy(refused), "an administrator's write is not needed: the approver may not remove labels")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(role), role)).To(Succeed())
		role.Labels = nil
		Expect(k8sClient.Update(ctx, role)).To(Succeed())
		Expect(update(role, func(o client.Object) { o.SetFinalizers(nil) })).To(Satisfy(refused), "releasing an object without the per-switch labels")
		// The release itself: the object is gone with it, whatever else the
		// write carried.
		Expect(update(rb, func(o client.Object) { o.SetFinalizers(nil) })).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rb), rb)).To(Satisfy(apierrors.IsNotFound))
	})
})
