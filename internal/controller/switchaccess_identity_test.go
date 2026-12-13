// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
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
			listed, _ := k.list(ctx, k8sClient, client.MatchingLabels{switchAccessLabelSwitch: name})
			objs = append(objs, listed...)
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

	// A binding someone made, of another name than the switch's, to the
	// role of an identity that is revoked later: the role is never written
	// again under that name, so the binding grants nothing for good.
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
		Expect(revokeErr).NotTo(HaveOccurred())
		Expect(accessOf(old, name)).To(BeEmpty(), "right after revocation")

		sw = enrollAt(name)
		Expect(access.Grant(ctx, sw)).To(Succeed())
		Expect(accessOf(identity(sw), name)).To(HaveLen(5), "the new generation is granted")
		Expect(accessOf(old, name)).To(BeEmpty(), "the revoked generation-1 identity must not regain access after the next grant")
		Expect(access.Grant(ctx, sw)).To(Succeed())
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
		Expect(access.Revoke(ctx, name, string(sw.UID))).To(Succeed())
		Expect(accessOf(old, name)).To(BeEmpty(), "right after revocation")
		sw = enrollAt(name)
		Expect(access.Grant(ctx, sw)).To(Succeed())
		Expect(accessOf(identity(sw), name)).To(HaveLen(5))
		Expect(accessOf(old, name)).To(BeEmpty(), "the revoked identity must not regain get/delete on the renewal request")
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
	It("reports on the Switch an operator-made Role that blocks the grant", func() {
		const name = "zzr-foreign-role"
		sw := enrolledSwitch(name, "AA:BB:CC:00:7A:04")
		role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: SwitchRoleName(identity(sw))},
			Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{name}, Verbs: []string{"get"}}}}
		legacyRole := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: name},
			Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{name}, Verbs: []string{"get"}}}}
		DeferCleanup(cleanup, name, role, legacyRole)
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		_, err := access.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		stuck, blocks := incomplete(err)
		Expect(stuck).To(BeTrue(), "%v", err)
		Expect(blocks).To(BeTrue(), "%v", err)
		Expect(err).To(MatchError(ContainSubstring("Role " + api.SwitchConfigNamespace + "/" + role.Name)))
		cond := meta.FindStatusCondition(getSwitch(name).Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)
		Expect(cond).NotTo(BeNil(), "a Role that blocks enrollment until an operator removes it must be reported on the Switch (err: %v)", err)
		Expect(cond.Reason).To(Equal(ReasonAccessGrantBlocked))
		Expect(recorder.has(name, ReasonAccessGrantBlocked)).To(BeTrue())
		Expect(recorder.has(role.Name, ReasonAccessGrantBlocked)).To(BeTrue())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(role), role)).To(Succeed())
		Expect(role.Labels).To(BeEmpty(), "the approver does not take it over")

		Expect(k8sClient.Delete(ctx, role)).To(Succeed())
		Expect(k8sClient.Create(ctx, legacyRole)).To(Succeed())
		_, err = access.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(meta.FindStatusCondition(getSwitch(name).Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)).To(BeNil())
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

		Expect(access.Grant(ctx, sw)).To(Succeed())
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
		Expect(access.Revoke(ctx, name, string(sw.UID))).To(Succeed())
		sw = enrollAt(name)
		Expect(access.Grant(ctx, sw)).To(Succeed())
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
