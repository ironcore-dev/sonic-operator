// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	certificatesv1 "k8s.io/api/certificates/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

// Revoking the access of one switch must not take away another switch's
// access: not through switch names that share a prefix, and not by deleting
// another switch's own binding that someone also bound to an identity of the
// revoked switch. The specs run as the CSR approver, under its admission
// policy.
var _ = Describe("SwitchAccess revocation and other switches' access", Ordered, ContinueOnFailure, func() {
	const approverUser = "system:serviceaccount:sonic-operator-system:sonic-operator-csr-approver"
	var (
		approverClient client.WithWatch
		access         *SwitchAccessReconciler
		recorder       *events.FakeRecorder
	)
	repoPath := func(p ...string) string { return filepath.Join(append([]string{"..", ".."}, p...)...) }
	create := func(o client.Object) {
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, o))).To(Succeed())
	}
	bindTo := func(user string, obj client.Object) {
		switch o := obj.(type) {
		case *rbacv1.ClusterRole:
			o.Name = "osb-" + o.Name
			create(o)
			create(&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: o.Name},
				RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: o.Name},
				Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}}})
		case *rbacv1.Role:
			o.Name = "osb-" + o.Name
			create(o)
			create(&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: o.Name, Namespace: o.Namespace},
				RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: o.Name},
				Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}}})
		}
	}
	BeforeAll(func() {
		for _, ns := range []string{enrollment.DefaultNamespace, api.SwitchConfigNamespace} {
			create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}
		approverRole := &rbacv1.ClusterRole{}
		loadManifest(repoPath("config", "switch-access", "approver_role.yaml"), approverRole)
		bindTo(approverUser, approverRole)
		for _, p := range [][]string{{"config", "switch-access", "access_role.yaml"}, {"config", "switch-access", "approver_enrollment_role.yaml"}} {
			data, err := os.ReadFile(repoPath(p...))
			Expect(err).NotTo(HaveOccurred())
			for _, part := range strings.Split(string(data), "\n---") {
				r := &rbacv1.Role{}
				Expect(yaml.Unmarshal([]byte(part), r)).To(Succeed())
				if r.Kind == "Role" {
					bindTo(approverUser, r)
				}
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
			probe := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "osb-approver-policy-probe"}}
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
		recorder = events.NewFakeRecorder(100)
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
	bumpSwitch := func(name string) {
		sw := getSwitch(name)
		sw.Spec.ProvisioningGeneration++
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
	}
	identity := func(sw *api.Switch) string {
		return api.SwitchIdentityUsername(sw.Name, sw.UID, sw.Spec.ProvisioningGeneration)
	}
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
	reconcile := func(name string) error {
		_, err := access.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		return err
	}
	cleanup := func(names ...string) {
		for _, name := range names {
			for _, k := range []accessKind{kindRoleBinding, kindClusterRoleBinding, kindRole, kindClusterRole} {
				listed, _ := k.list(ctx, k8sClient)
				for _, o := range listed {
					if accessNameOf(o.GetName(), k.namespaced, name) {
						_ = k8sClient.Delete(ctx, o)
					}
				}
			}
			_ = k8sClient.Delete(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: name}})
			_ = k8sClient.Delete(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}})
		}
	}

	// Prefix confusion between leaf1, leaf10 and leaf1.x: revoking (bump and
	// deletion) leaf1 leaves the others' access untouched.
	It("revoking leaf1 leaves leaf10 and leaf1.x alone", func() {
		a, b, c := "osb-leaf1", "osb-leaf10", "osb-leaf1.x"
		DeferCleanup(cleanup, a, b, c)
		swA := enrolledSwitch(a, "AA:BB:CC:00:7B:01")
		swB := enrolledSwitch(b, "AA:BB:CC:00:7B:02")
		swC := enrolledSwitch(c, "AA:BB:CC:00:7B:03")
		for _, n := range []string{a, b, c} {
			Expect(reconcile(n)).To(Succeed())
		}
		Expect(accessOf(identity(swA), a)).To(HaveLen(5))
		bumpSwitch(a)
		Expect(reconcile(a)).To(Succeed())
		Expect(accessOf(identity(swA), a)).To(BeEmpty())
		Expect(accessOf(identity(swB), b)).To(HaveLen(5))
		Expect(accessOf(identity(swC), c)).To(HaveLen(5))
		Expect(k8sClient.Delete(ctx, getSwitch(a))).To(Succeed())
		Eventually(func() error { return k8sClient.Get(ctx, client.ObjectKey{Name: a}, &api.Switch{}) }).ShouldNot(Succeed())
		Expect(reconcile(a)).To(Succeed())
		Expect(accessOf(identity(swB), b)).To(HaveLen(5))
		Expect(accessOf(identity(swC), c)).To(HaveLen(5))
	})

	// leaf10's own (labelled, owned) RoleBinding that someone also bound to
	// an identity of leaf1: revoking leaf1 takes that identity out of it,
	// leaf10 keeps its access, and the change is reported.
	It("revoking leaf1 does not delete leaf10's own binding that also names leaf1", func() {
		a, b := "osb-x-leaf1", "osb-x-leaf10"
		DeferCleanup(cleanup, a, b)
		swA := enrolledSwitch(a, "AA:BB:CC:00:7B:11")
		swB := enrolledSwitch(b, "AA:BB:CC:00:7B:12")
		Expect(reconcile(a)).To(Succeed())
		Expect(reconcile(b)).To(Succeed())
		rb := &rbacv1.RoleBinding{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: SwitchRoleName(identity(swB))}, rb)).To(Succeed())
		rb.Subjects = append(rb.Subjects, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: identity(swA)})
		Expect(k8sClient.Update(ctx, rb)).To(Succeed())
		Expect(accessOf(identity(swB), b)).To(HaveLen(5))

		for len(recorder.Events) > 0 {
			<-recorder.Events
		}
		bumpSwitch(a)
		revokeErr := reconcile(a)
		Expect(revokeErr).NotTo(HaveOccurred())
		Expect(accessOf(identity(swA), a)).To(BeEmpty())
		Expect(accessOf(identity(swA), b)).To(BeEmpty(), "%s's revoked identity keeps access through %s's binding", a, b)
		Expect(accessOf(identity(swB), b)).To(HaveLen(5),
			"revoking %s removed %s's access (revoke returned %v)", a, b, revokeErr)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rb), rb)).To(Succeed())
		Expect(rb.Subjects).To(HaveLen(1))
		Expect(rb.Subjects[0].Name).To(Equal(identity(swB)))
		Expect(recorder.Events).To(Receive(And(ContainSubstring(ReasonAccessRevocationIncomplete), ContainSubstring(rb.Name), ContainSubstring(identity(swA)))))
	})
	// The same, but someone also annotated leaf10's binding: the approver's
	// admission policy refuses the update, so the binding is deleted. leaf1's
	// identity loses its access all the same, the change is reported, and
	// leaf10's next grant writes its binding again.
	It("revoking leaf1 deletes leaf10's changed binding that also names leaf1, and reports it", func() {
		a, b := "osb-y-leaf1", "osb-y-leaf10"
		DeferCleanup(cleanup, a, b)
		swA := enrolledSwitch(a, "AA:BB:CC:00:7B:21")
		swB := enrolledSwitch(b, "AA:BB:CC:00:7B:22")
		Expect(reconcile(a)).To(Succeed())
		Expect(reconcile(b)).To(Succeed())
		rb := &rbacv1.RoleBinding{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: SwitchRoleName(identity(swB))}, rb)).To(Succeed())
		rb.Subjects = append(rb.Subjects, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: identity(swA)})
		rb.Annotations = map[string]string{"example.com/note": "added by hand"}
		Expect(k8sClient.Update(ctx, rb)).To(Succeed())
		for len(recorder.Events) > 0 {
			<-recorder.Events
		}

		bumpSwitch(a)
		Expect(reconcile(a)).To(Succeed())
		Expect(accessOf(identity(swA), a)).To(BeEmpty())
		Expect(accessOf(identity(swA), b)).To(BeEmpty(), "%s's revoked identity keeps access through %s's binding", a, b)
		Expect(recorder.Events).To(Receive(And(ContainSubstring(ReasonAccessRevocationIncomplete), ContainSubstring(rb.Name), ContainSubstring("deleted it"))))
		Expect(reconcile(b)).To(Succeed())
		Expect(accessOf(identity(swB), b)).To(HaveLen(5))
	})
})
