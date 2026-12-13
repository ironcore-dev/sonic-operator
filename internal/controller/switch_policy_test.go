// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	certificatesv1 "k8s.io/api/certificates/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

// The admission policies on what a switch identity may write
// (config/switch-access/switch_policy.yaml), applied as shipped together
// with the switch group's RBAC. They are cluster-wide, so this container
// removes them again when it is done: the other containers test the
// approver's own checks, which must hold without them.
var _ = Describe("Switch identity admission policies", Ordered, func() {
	const suffix = "-policy-test"
	var (
		cleanup  []client.Object
		policies []client.Object
		uidA     = types.UID("00000000-0000-0000-0000-0000000000a1")
		uidB     = types.UID("00000000-0000-0000-0000-0000000000b1")
		userA    = api.SwitchIdentityUsername("policy-a", uidA, 1)
		userB    = api.SwitchIdentityUsername("policy-b", uidB, 1)
		clientA  client.Client
		clientB  client.Client
	)

	newClient := func(user string, groups ...string) client.Client {
		GinkgoHelper()
		u, err := testEnv.AddUser(envtest.User{Name: user, Groups: groups}, cfg)
		Expect(err).NotTo(HaveOccurred())
		c, err := client.New(u.Config(), client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		return c
	}
	create := func(obj client.Object) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		cleanup = append(cleanup, obj)
	}
	csr := func(name, cn, signer string) *certificatesv1.CertificateSigningRequest {
		GinkgoHelper()
		der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
			Subject: pkix.Name{CommonName: cn, Organization: []string{api.SwitchIdentityGroup}}}, newSwitchKey())
		Expect(err).NotTo(HaveOccurred())
		return &certificatesv1.CertificateSigningRequest{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: certificatesv1.CertificateSigningRequestSpec{
				Request:           pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}),
				SignerName:        signer,
				ExpirationSeconds: ptr.To(int32(enrollment.CertificateLifetime.Seconds())),
				Usages:            []certificatesv1.KeyUsage{certificatesv1.UsageClientAuth},
			},
		}
	}
	deleteCSR := func(name string) {
		GinkgoHelper()
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &certificatesv1.CertificateSigningRequest{ObjectMeta: metav1.ObjectMeta{Name: name}}))).To(Succeed())
	}
	refusedBy := func(policy string) func(error) bool {
		return func(err error) bool { return err != nil && strings.Contains(err.Error(), policy) }
	}
	// squat is what a compromised switch A does to switch B's renewal.
	squat := func() error {
		return clientA.Create(ctx, csr(enrollment.RenewalCSRName("policy-b"), userA, certificatesv1.KubeAPIServerClientSignerName))
	}
	// leaseOf builds the Lease the approver writes for a switch.
	leaseOf := func(name string, uid types.UID) *coordinationv1.Lease {
		return &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: api.SwitchConfigNamespace, Labels: switchAccessLabels(name),
			OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: name, UID: uid, Controller: ptr.To(true)}},
		}}
	}
	// renew writes exactly what the switchlet's RenewLease writes
	// (internal/switchlet/switchlet.go): holder, acquire and renew time,
	// duration and the certificate's expiry annotation.
	renew := func(c client.Client, user string, lease *coordinationv1.Lease, mutate func(*coordinationv1.Lease)) error {
		GinkgoHelper()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(lease), lease)).To(Succeed())
		now := metav1.NewMicroTime(time.Now())
		seconds := int32(40)
		if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != user || lease.Spec.AcquireTime == nil {
			lease.Spec.AcquireTime = &now
		}
		lease.Spec.HolderIdentity, lease.Spec.LeaseDurationSeconds, lease.Spec.RenewTime = &user, &seconds, &now
		if lease.Annotations == nil {
			lease.Annotations = map[string]string{}
		}
		lease.Annotations[api.LeaseAnnotationClientCertificateNotAfter] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		if mutate != nil {
			mutate(lease)
		}
		return c.Update(ctx, lease)
	}

	BeforeAll(func() {
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: api.SwitchConfigNamespace}}))).To(Succeed())
		// The switch group's CSR create as shipped (under another name, so
		// that it does not collide with the other containers' copy).
		role := &rbacv1.ClusterRole{}
		loadManifest(filepath.Join("..", "..", "config", "switch-access", "switch_role.yaml"), role)
		role.Name += suffix
		create(role)
		binding := &rbacv1.ClusterRoleBinding{}
		loadManifest(filepath.Join("..", "..", "config", "switch-access", "switch_role_binding.yaml"), binding)
		binding.Name += suffix
		binding.RoleRef.Name = role.Name
		create(binding)
		// The per-switch Role and RoleBinding as the controller writes them.
		for _, sw := range []struct {
			name, user string
		}{{"policy-a", userA}, {"policy-b", userB}} {
			create(&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: SwitchRoleName(sw.user), Namespace: api.SwitchConfigNamespace}, Rules: switchRules(sw.name)})
			create(&rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: SwitchRoleName(sw.user), Namespace: api.SwitchConfigNamespace},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: SwitchRoleName(sw.user)},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: sw.user}},
			})
		}
		clientA = newClient(userA, api.SwitchIdentityGroup)
		clientB = newClient(userB, api.SwitchIdentityGroup)
	})

	AfterAll(func() {
		for _, p := range policies {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, p))).To(Succeed())
		}
		// Wait until the policies are out of force, so that no other
		// container sees them.
		if len(policies) > 0 {
			Eventually(func() error {
				err := squat()
				deleteCSR(enrollment.RenewalCSRName("policy-b"))
				return err
			}, 30*time.Second).Should(Succeed())
		}
		for _, obj := range cleanup {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
		}
	})

	It("needs the policy: RBAC alone lets a switch take another switch's renewal name", func() {
		Expect(squat()).To(Succeed())
		err := clientB.Create(ctx, csr(enrollment.RenewalCSRName("policy-b"), userB, certificatesv1.KubeAPIServerClientSignerName))
		Expect(apierrors.IsAlreadyExists(err)).To(BeTrue(), "switch B's renewal while A holds its name: %v", err)
		deleteCSR(enrollment.RenewalCSRName("policy-b"))
	})

	It("applies as shipped and fails closed", func() {
		data, err := os.ReadFile(filepath.Join("..", "..", "config", "switch-access", "switch_policy.yaml"))
		Expect(err).NotTo(HaveOccurred())
		names := map[string]bool{}
		for _, part := range strings.Split(string(data), "\n---") {
			kind := &metav1.TypeMeta{}
			Expect(yaml.Unmarshal([]byte(part), kind)).To(Succeed())
			switch kind.Kind {
			case "ValidatingAdmissionPolicy":
				p := &admissionregistrationv1.ValidatingAdmissionPolicy{}
				Expect(yaml.UnmarshalStrict([]byte(part), p)).To(Succeed())
				Expect(p.Spec.FailurePolicy).To(HaveValue(Equal(admissionregistrationv1.Fail)))
				Expect(k8sClient.Create(ctx, p)).To(Succeed())
				policies = append(policies, p)
				names[p.Name] = true
			case "ValidatingAdmissionPolicyBinding":
				b := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
				Expect(yaml.UnmarshalStrict([]byte(part), b)).To(Succeed())
				Expect(b.Spec.ValidationActions).To(ConsistOf(admissionregistrationv1.Deny))
				Expect(b.Spec.MatchResources).To(BeNil(), "the binding applies cluster-wide")
				Expect(k8sClient.Create(ctx, b)).To(Succeed())
				policies = append(policies, b)
			default:
				Fail("unexpected object in switch_policy.yaml: " + kind.Kind)
			}
		}
		Expect(names).To(HaveKey("sonic-operator-switch-lease"))
		Expect(names).To(HaveKey("sonic-operator-switch-csr"))
		kustomization, err := os.ReadFile(filepath.Join("..", "..", "config", "switch-access", "kustomization.yaml"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(kustomization)).To(ContainSubstring("\n- switch_policy.yaml\n"))

		// A policy that does not compile refuses everything it matches
		// (failurePolicy Fail); the writes below that must pass show that
		// both compile. envtest runs no controller that reports type
		// checking in status.
		Eventually(func() error {
			err := squat()
			if err == nil {
				deleteCSR(enrollment.RenewalCSRName("policy-b"))
				return fmt.Errorf("the switch CSR policy is not in force yet")
			}
			if !refusedBy("sonic-operator-switch-csr")(err) {
				return err
			}
			return nil
		}, 30*time.Second).Should(Succeed())
	})

	It("lets a switch create only its own renewal request, for the kube-apiserver-client signer", func() {
		own := enrollment.RenewalCSRName("policy-a")
		Expect(clientA.Create(ctx, csr(own, userA, certificatesv1.KubeAPIServerClientSignerName))).To(Succeed())
		deleteCSR(own)
		Expect(clientB.Create(ctx, csr(enrollment.RenewalCSRName("policy-b"), userB, certificatesv1.KubeAPIServerClientSignerName))).To(Succeed())
		deleteCSR(enrollment.RenewalCSRName("policy-b"))

		refused := refusedBy("sonic-operator-switch-csr")
		for _, tc := range []struct{ name, signer string }{
			{enrollment.RenewalCSRName("policy-b"), certificatesv1.KubeAPIServerClientSignerName},
			{enrollment.RenewalCSRName("policy"), certificatesv1.KubeAPIServerClientSignerName},
			{enrollment.RenewalCSRName("policy-a-x"), certificatesv1.KubeAPIServerClientSignerName},
			{"policy-a", certificatesv1.KubeAPIServerClientSignerName},
			{"sonic-enrollment-policy-a-g1-0123456789ab", certificatesv1.KubeAPIServerClientSignerName},
			{own, "kubernetes.io/kubelet-serving"},
			{own, "example.com/squat"},
		} {
			c := csr(tc.name, userA, tc.signer)
			if tc.signer != certificatesv1.KubeAPIServerClientSignerName {
				c.Spec.Usages = []certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature, certificatesv1.UsageServerAuth}
			}
			err := clientA.Create(ctx, c)
			Expect(err).To(Satisfy(refused), "%s for %s", tc.name, tc.signer)
			deleteCSR(tc.name)
		}
		// generateName does not get around it.
		c := csr("", userA, certificatesv1.KubeAPIServerClientSignerName)
		c.GenerateName = enrollment.RenewalCSRName("policy-a")
		Expect(clientA.Create(ctx, c)).To(Satisfy(refused))

		// A member of the switch group whose user name is not a switch
		// identity creates nothing.
		for _, user := range []string{"switch:policy-a:1", "switch:policy-a:" + api.SwitchIdentityTag(uidA) + ":1:wirelet", "alice"} {
			odd := newClient(user, api.SwitchIdentityGroup)
			Expect(odd.Create(ctx, csr(own, user, certificatesv1.KubeAPIServerClientSignerName))).To(Satisfy(refused), user)
			deleteCSR(own)
		}
		// Anyone outside the switch group is not affected.
		Expect(k8sClient.Create(ctx, csr(enrollment.RenewalCSRName("policy-b"), "alice", "example.com/other"))).To(Succeed())
		deleteCSR(enrollment.RenewalCSRName("policy-b"))
	})

	It("lets a switch write only what the switchlet writes to its Lease", func() {
		leaseA := leaseOf("policy-a", uidA)
		create(leaseA)
		leaseB := leaseOf("policy-b", uidB)
		create(leaseB)

		// The switchlet's renewals pass, the first and every later one.
		Expect(renew(clientA, userA, leaseA, nil)).To(Succeed())
		Expect(renew(clientA, userA, leaseA, nil)).To(Succeed())
		Expect(leaseA.Spec.HolderIdentity).To(HaveValue(Equal(userA)))
		// It may also drop its annotation, and keeps someone else's.
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(leaseA), leaseA)).To(Succeed())
		leaseA.Annotations["example.com/note"] = "admin"
		Expect(k8sClient.Update(ctx, leaseA)).To(Succeed())
		Expect(renew(clientA, userA, leaseA, func(l *coordinationv1.Lease) {
			delete(l.Annotations, api.LeaseAnnotationClientCertificateNotAfter)
		})).To(Succeed())
		Expect(renew(clientA, userA, leaseA, nil)).To(Succeed())

		refused := refusedBy("sonic-operator-switch-lease")
		for desc, mutate := range map[string]func(*coordinationv1.Lease){
			"finalizer":     func(l *coordinationv1.Lease) { l.Finalizers = []string{"example.com/hold"} },
			"extra label":   func(l *coordinationv1.Lease) { l.Labels["example.com/extra"] = "x" },
			"label removed": func(l *coordinationv1.Lease) { delete(l.Labels, switchAccessLabelComponent) },
			"label changed": func(l *coordinationv1.Lease) { l.Labels[labelManagedBy] = "helm" },
			"no labels":     func(l *coordinationv1.Lease) { l.Labels = nil },
			"owner removed": func(l *coordinationv1.Lease) { l.OwnerReferences = nil },
			"owner blocks":  func(l *coordinationv1.Lease) { l.OwnerReferences[0].BlockOwnerDeletion = ptr.To(true) },
			"second owner": func(l *coordinationv1.Lease) {
				l.OwnerReferences = append(l.OwnerReferences, metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "x", UID: "u"})
			},
			"other annotation":   func(l *coordinationv1.Lease) { l.Annotations["example.com/x"] = "y" },
			"annotation changed": func(l *coordinationv1.Lease) { l.Annotations["example.com/note"] = "switch" },
			"annotation removed": func(l *coordinationv1.Lease) { delete(l.Annotations, "example.com/note") },
			"other holder":       func(l *coordinationv1.Lease) { l.Spec.HolderIdentity = ptr.To(userB) },
			"lease transitions":  func(l *coordinationv1.Lease) { l.Spec.LeaseTransitions = ptr.To(int32(7)) },
		} {
			Expect(renew(clientA, userA, leaseA, mutate)).To(Satisfy(refused), desc)
		}
		// spec.strategy and spec.preferredHolder exist only with the
		// CoordinatedLeaderElection feature; without it kube-apiserver drops
		// them before admission.
		probe := leaseOf("policy-probe", uidA)
		probe.Spec.PreferredHolder = ptr.To(userA)
		create(probe)
		if probe.Spec.PreferredHolder != nil {
			for desc, mutate := range map[string]func(*coordinationv1.Lease){
				"preferred holder":     func(l *coordinationv1.Lease) { l.Spec.PreferredHolder = ptr.To(userA) },
				"leader election kind": func(l *coordinationv1.Lease) { l.Spec.Strategy = ptr.To(coordinationv1.OldestEmulationVersion) },
			} {
				Expect(renew(clientA, userA, leaseA, mutate)).To(Satisfy(refused), desc)
			}
		}
		// RBAC keeps it to its own Lease.
		Expect(clientA.Get(ctx, client.ObjectKeyFromObject(leaseB), &coordinationv1.Lease{})).To(Satisfy(apierrors.IsForbidden))
		Expect(renew(clientB, userB, leaseB, nil)).To(Succeed())

		// The approver is not a switch; its writes are not affected.
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(leaseA), leaseA)).To(Succeed())
		leaseA.Annotations = nil
		Expect(k8sClient.Update(ctx, leaseA)).To(Succeed())
	})
})
