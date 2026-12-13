// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"net/http"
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
	flowcontrolv1 "k8s.io/api/flowcontrol/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
	"github.com/kubermatic-labs/sonic-operator/internal/ztp"
)

var _ = Describe("Switch API access", Ordered, func() {
	const (
		managerUser = "switch-access-test-manager"
		// The approver's ServiceAccount user name, which the shipped
		// admission policy on its RBAC writes matches.
		approverUser = "system:serviceaccount:sonic-operator-system:sonic-operator-csr-approver"
	)
	var (
		managerClient  client.WithWatch
		approverClient client.WithWatch
		approverConfig *rest.Config
		recorder       *recordedEvents
		now            time.Time
		clock          = func() time.Time { return now }
		handler        http.Handler
		windows        *EnrollmentReconciler
		access         *SwitchAccessReconciler
		approver       *CSRApproverReconciler
	)

	repoPath := func(p ...string) string { return filepath.Join(append([]string{"..", ".."}, p...)...) }

	// bindTo binds a role from a manifest to a test user.
	bindTo := func(user string, obj client.Object) {
		GinkgoHelper()
		switch o := obj.(type) {
		case *rbacv1.ClusterRole:
			o.Name = user + "-" + o.Name
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
			Expect(k8sClient.Create(ctx, &rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: o.Name},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: o.Name},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}},
			})).To(Succeed())
		case *rbacv1.Role:
			o.Name = user + "-" + o.Name
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
			Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: o.Name, Namespace: o.Namespace},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: o.Name},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}},
			})).To(Succeed())
		}
	}
	// loadRoles reads every Role from a multi-document manifest.
	loadRoles := func(path string) []*rbacv1.Role {
		GinkgoHelper()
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

	BeforeAll(func() {
		for _, ns := range []string{enrollment.DefaultNamespace, api.SwitchConfigNamespace} {
			Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))).To(Succeed())
		}

		// Two identities with exactly the shipped RBAC. The manager (the
		// provisioning server and the enrollment controller) gets the
		// generated ClusterRole and the enrollment and compiler Roles. The
		// approver, which also runs the per-switch RBAC controller, gets
		// what config/switch-access binds to its ServiceAccount. Creating the
		// per-switch Role and RoleBinding as the approver proves it holds
		// what it grants.
		generated := &rbacv1.ClusterRole{}
		loadManifest(repoPath("config", "rbac", "role.yaml"), generated)
		bindTo(managerUser, generated)
		for _, p := range [][]string{
			{"config", "enrollment", "role.yaml"},
			{"config", "switchconfig", "role.yaml"},
		} {
			role := &rbacv1.Role{}
			loadManifest(repoPath(p...), role)
			bindTo(managerUser, role)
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

		// The switch group's renewal grant, the flow schema and the
		// priority level are applied as shipped.
		switchRole := &rbacv1.ClusterRole{}
		loadManifest(repoPath("config", "switch-access", "switch_role.yaml"), switchRole)
		Expect(k8sClient.Create(ctx, switchRole)).To(Succeed())
		switchBinding := &rbacv1.ClusterRoleBinding{}
		loadManifest(repoPath("config", "switch-access", "switch_role_binding.yaml"), switchBinding)
		Expect(switchBinding.Subjects).To(ConsistOf(rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: api.SwitchIdentityGroup}))
		Expect(k8sClient.Create(ctx, switchBinding)).To(Succeed())
		pl := &flowcontrolv1.PriorityLevelConfiguration{}
		loadManifest(repoPath("config", "switch-access", "prioritylevel.yaml"), pl)
		Expect(k8sClient.Create(ctx, pl)).To(Succeed())
		fs := &flowcontrolv1.FlowSchema{}
		loadManifest(repoPath("config", "switch-access", "flowschema.yaml"), fs)
		Expect(k8sClient.Create(ctx, fs)).To(Succeed())

		// The admission policy on the approver's RBAC and Lease writes, as
		// shipped.
		data, err := os.ReadFile(repoPath("config", "switch-access", "approver_rbac_policy.yaml"))
		Expect(err).NotTo(HaveOccurred())
		policies, bindings := 0, 0
		for _, part := range strings.Split(string(data), "\n---") {
			kind := &metav1.TypeMeta{}
			Expect(yaml.Unmarshal([]byte(part), kind)).To(Succeed())
			switch kind.Kind {
			case "ValidatingAdmissionPolicy":
				policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
				Expect(yaml.UnmarshalStrict([]byte(part), policy)).To(Succeed())
				Expect(k8sClient.Create(ctx, policy)).To(Succeed())
				policies++
			case "ValidatingAdmissionPolicyBinding":
				policyBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
				Expect(yaml.UnmarshalStrict([]byte(part), policyBinding)).To(Succeed())
				Expect(k8sClient.Create(ctx, policyBinding)).To(Succeed())
				bindings++
			default:
				Fail("unexpected object in approver_rbac_policy.yaml: " + kind.Kind)
			}
		}
		Expect(policies).To(BeNumerically(">", 0))
		Expect(bindings).To(Equal(policies))

		user, err := testEnv.AddUser(envtest.User{Name: managerUser}, cfg)
		Expect(err).NotTo(HaveOccurred())
		managerClient, err = client.NewWithWatch(user.Config(), client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		approverIdentity, err := testEnv.AddUser(envtest.User{Name: approverUser}, cfg)
		Expect(err).NotTo(HaveOccurred())
		approverConfig = approverIdentity.Config()
		approverClient, err = client.NewWithWatch(approverConfig, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		// Wait until the policy is in force: a ClusterRole outside the
		// per-switch names is refused.
		Eventually(func() error {
			probe := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "approver-policy-probe"}}
			err := approverClient.Create(ctx, probe)
			if err == nil {
				Expect(k8sClient.Delete(ctx, probe)).To(Succeed())
				return fmt.Errorf("the approver's RBAC policy is not in force yet")
			}
			if !strings.Contains(err.Error(), "sonic-operator-csr-approver-rbac") {
				return err
			}
			return nil
		}).Should(Succeed())

		// The approver compares the request's creation time, set by
		// kube-apiserver, with the window, so the clock starts at real time.
		now = time.Now().Truncate(time.Second)
		recorder = &recordedEvents{}
		windows = &EnrollmentReconciler{Client: managerClient, APIReader: managerClient, Recorder: recorder, Now: clock}
		server := enrollment.NewServer(managerClient, managerClient, enrollment.Options{Recorder: recorder, Requester: managerUser, Now: clock})
		mux := http.NewServeMux()
		ztp.RegisterGenerated(mux, managerClient, ztp.GeneratedOptions{Enrollment: &ztp.EnrollmentOptions{
			Issuer: server, APIServer: "https://api.fabric.example:6443", APIServerCABundle: cfg.CAData,
		}})
		server.Register(mux)
		handler = mux
		access = &SwitchAccessReconciler{Client: approverClient, APIReader: approverClient, Recorder: recorder}
		approver = &CSRApproverReconciler{
			Client: approverClient, APIReader: approverClient, EnrollmentRequester: managerUser,
			Access: access, Recorder: recorder,
		}
	})

	reconcileAccess := func(name string) {
		GinkgoHelper()
		_, err := access.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).NotTo(HaveOccurred())
	}
	reconcileCSR := func(name string) {
		GinkgoHelper()
		_, err := approver.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).NotTo(HaveOccurred())
	}
	getSwitch := func(name string) *api.Switch {
		GinkgoHelper()
		sw := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, sw)).To(Succeed())
		return sw
	}
	getCSR := func(name string) *certificatesv1.CertificateSigningRequest {
		GinkgoHelper()
		csr := &certificatesv1.CertificateSigningRequest{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, csr)).To(Succeed())
		return csr
	}
	csrGone := func(name string) bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &certificatesv1.CertificateSigningRequest{}))
	}
	conditionTypes := func(csr *certificatesv1.CertificateSigningRequest) []certificatesv1.RequestConditionType {
		var out []certificatesv1.RequestConditionType
		for _, c := range csr.Status.Conditions {
			out = append(out, c.Type)
		}
		return out
	}
	binding := func(name string) (*rbacv1.RoleBinding, error) {
		rb := &rbacv1.RoleBinding{}
		return rb, k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, rb)
	}

	// newSwitch creates an enrolling Switch together with the objects the
	// compiler would write for it.
	newSwitch := func(name, addr string, approval api.EnrollmentApproval) *fakeSwitch {
		GinkgoHelper()
		sw := &api.Switch{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: api.SwitchSpec{
				MacAddress: "AA:BB:CC:00:01:" + addr[len(addr)-2:], SerialNumber: "SN-" + name,
				ZTP: &api.ZTP{SourceAddress: addr}, ProvisioningGeneration: 1,
			},
		}
		if approval != "" {
			sw.Spec.Enrollment = &api.SwitchEnrollment{Approval: approval}
		}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchConfig{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: api.SwitchConfigNamespace},
			Spec:       api.SwitchConfigSpec{SchemaVersion: 1},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: api.SwitchConfigNamespace},
			Data:       map[string][]byte{"bgp-password": []byte("secret-of-" + name)},
		})).To(Succeed())
		return &fakeSwitch{handler: handler, name: name, remote: addr, serial: "SN-" + name, mac: sw.Spec.MacAddress}
	}

	// enroll opens the window, redeems the join token and returns the
	// enrollment request's name.
	enroll := func(s *fakeSwitch) string {
		GinkgoHelper()
		_, err := windows.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: s.name}})
		Expect(err).NotTo(HaveOccurred())
		_, b := s.fetchBootstrap()
		rec := s.enroll(b, b.JoinToken, newSwitchKey())
		Expect(rec.Code).To(Equal(http.StatusCreated), rec.Body.String())
		return enrolledCSRName(rec)
	}

	// switchClient authenticates with a client certificate for a switch
	// identity. envtest has no signer, so the test environment issues it.
	switchClient := func(name string, uid types.UID, gen int64) (client.WithWatch, *rest.Config) {
		GinkgoHelper()
		username := api.SwitchIdentityUsername(name, uid, gen)
		user, err := testEnv.AddUser(envtest.User{Name: username, Groups: []string{api.SwitchIdentityGroup}}, cfg)
		Expect(err).NotTo(HaveOccurred())
		c, err := client.NewWithWatch(user.Config(), client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		return c, user.Config()
	}

	// createRenewal submits a CSR as a switch.
	createRenewal := func(c client.Client, name, cn string, orgs ...string) string {
		GinkgoHelper()
		key := newSwitchKey()
		der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: cn, Organization: orgs}}, key)
		Expect(err).NotTo(HaveOccurred())
		csr := &certificatesv1.CertificateSigningRequest{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: certificatesv1.CertificateSigningRequestSpec{
				Request:           pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}),
				SignerName:        certificatesv1.KubeAPIServerClientSignerName,
				ExpirationSeconds: ptr.To(int32(enrollment.CertificateLifetime.Seconds())),
				Usages:            []certificatesv1.KeyUsage{certificatesv1.UsageClientAuth},
			},
		}
		Expect(c.Create(ctx, csr)).To(Succeed())
		return name
	}

	forbidden := func(err error) bool { return apierrors.IsForbidden(err) }

	It("grants an enrolled switch access to its own objects and denies it every other switch's", func() {
		a := newSwitch("access-a", "192.0.2.31", "")
		b := newSwitch("access-b", "192.0.2.32", "")

		// Not enrolled yet: no RBAC.
		reconcileAccess(a.name)
		_, err := binding(a.name)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		for _, s := range []*fakeSwitch{a, b} {
			name := enroll(s)
			reconcileCSR(name)
			Expect(conditionTypes(getCSR(name))).To(ConsistOf(certificatesv1.CertificateApproved))
			Expect(getSwitch(s.name).Status.EnrolledProvisioningGeneration).To(BeEquivalentTo(1))
			rb, err := binding(s.name)
			Expect(err).NotTo(HaveOccurred())
			Expect(rb.Subjects).To(ConsistOf(rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: api.SwitchIdentityUsername(s.name, getSwitch(s.name).UID, 1)}))
			Expect(recorder.has(s.name, "EnrollmentApproved")).To(BeTrue())
		}
		// Every rule is restricted to the switch's own objects.
		role := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: a.name}, role)).To(Succeed())
		Expect(role.Rules).NotTo(BeEmpty())
		for _, r := range role.Rules {
			Expect(r.ResourceNames).To(Equal([]string{a.name}), "rule %v", r)
			Expect(r.Verbs).NotTo(ContainElements("create", "delete", "deletecollection", "*"))
		}
		// The manager created the Lease: the switch cannot.
		lease := &coordinationv1.Lease{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: a.name}, lease)).To(Succeed())

		ca, _ := switchClient(a.name, getSwitch(a.name).UID, 1)
		ns := client.InNamespace(api.SwitchConfigNamespace)
		own := client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: a.name}
		other := client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: b.name}

		// Its own objects: read SwitchConfig, list and watch it by name,
		// report status, read its Secret, renew its Lease.
		sc := &api.SwitchConfig{}
		Expect(ca.Get(ctx, own, sc)).To(Succeed())
		list := &api.SwitchConfigList{}
		Expect(ca.List(ctx, list, ns, client.MatchingFields{"metadata.name": a.name})).To(Succeed())
		Expect(list.Items).To(HaveLen(1))
		w, err := ca.Watch(ctx, &api.SwitchConfigList{}, ns, client.MatchingFields{"metadata.name": a.name})
		Expect(err).NotTo(HaveOccurred())
		Eventually(w.ResultChan()).Should(Receive())
		w.Stop()
		patched := sc.DeepCopy()
		patched.Status.AppliedGeneration = sc.Generation
		Expect(ca.Status().Patch(ctx, patched, client.MergeFrom(sc))).To(Succeed())
		secret := &corev1.Secret{}
		Expect(ca.Get(ctx, own, secret)).To(Succeed())
		Expect(ca.List(ctx, &corev1.SecretList{}, ns, client.MatchingFields{"metadata.name": a.name})).To(Succeed())
		Expect(ca.Get(ctx, own, lease)).To(Succeed())
		lease.Spec.HolderIdentity = ptr.To("switch:access-a:1")
		lease.Spec.RenewTime, lease.Spec.LeaseDurationSeconds = ptr.To(metav1.NewMicroTime(time.Now())), ptr.To(int32(40))
		Expect(ca.Update(ctx, lease)).To(Succeed())
		// The manager reads the Lease with its shipped RBAC for the
		// SwitchletConnected condition, and cannot write it.
		// The first read starts the manager's record, the read after the
		// next renewal shows the switchlet connected.
		leases := &switchletLeases{}
		connected, _ := leases.condition(ctx, managerClient, api.SwitchConfigNamespace, a.name, time.Now())
		Expect(connected.Reason).To(Equal(switchletReasonObserving), connected.Message)
		Expect(ca.Get(ctx, own, lease)).To(Succeed())
		lease.Spec.RenewTime = ptr.To(metav1.NewMicroTime(time.Now()))
		Expect(ca.Update(ctx, lease)).To(Succeed())
		connected, _ = leases.condition(ctx, managerClient, api.SwitchConfigNamespace, a.name, time.Now())
		Expect(connected.Reason).To(Equal(switchletReasonRenewing), connected.Message)
		Expect(managerClient.Update(ctx, lease)).To(Satisfy(forbidden))

		// Its SwitchCommand: read it, list and watch it by name, and write
		// the result to status. Issuing a request (the spec) and creating a
		// SwitchCommand are not the switch's, and another switch's
		// SwitchCommand is out of reach.
		for _, n := range []string{a.name, b.name} {
			Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: n}}))).To(Succeed())
		}
		cmd := &api.SwitchCommand{}
		Expect(ca.Get(ctx, own, cmd)).To(Succeed())
		Expect(ca.List(ctx, &api.SwitchCommandList{}, ns, client.MatchingFields{"metadata.name": a.name})).To(Succeed())
		w, err = ca.Watch(ctx, &api.SwitchCommandList{}, ns, client.MatchingFields{"metadata.name": a.name})
		Expect(err).NotTo(HaveOccurred())
		Eventually(w.ResultChan()).Should(Receive())
		w.Stop()
		cmdStatus := cmd.DeepCopy()
		cmdStatus.Status = api.SwitchCommandStatus{RequestID: "r1", Command: api.SwitchCommandShowVersion, Phase: api.SwitchCommandSucceeded}
		Expect(ca.Status().Update(ctx, cmdStatus)).To(Succeed())
		Expect(ca.Get(ctx, own, cmd)).To(Succeed())
		issued := cmd.DeepCopy()
		issued.Spec.Request = &api.SwitchCommandRequest{ID: "self", Command: api.SwitchCommandReboot}
		Expect(ca.Update(ctx, issued)).To(Satisfy(forbidden))
		Expect(ca.Patch(ctx, issued, client.MergeFrom(cmd))).To(Satisfy(forbidden))
		Expect(ca.Create(ctx, &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "extra"}})).To(Satisfy(forbidden))
		Expect(ca.Delete(ctx, cmd)).To(Satisfy(forbidden))
		Expect(ca.Get(ctx, other, &api.SwitchCommand{})).To(Satisfy(forbidden))
		Expect(ca.List(ctx, &api.SwitchCommandList{}, ns)).To(Satisfy(forbidden))
		otherCmd := &api.SwitchCommand{}
		Expect(k8sClient.Get(ctx, other, otherCmd)).To(Succeed())
		otherCmd.Status.Phase = api.SwitchCommandSucceeded
		Expect(ca.Status().Update(ctx, otherCmd)).To(Satisfy(forbidden))

		// Everything else is denied.
		Expect(ca.Get(ctx, other, &api.SwitchConfig{})).To(Satisfy(forbidden))
		Expect(ca.Get(ctx, other, &corev1.Secret{})).To(Satisfy(forbidden))
		Expect(ca.Get(ctx, other, &coordinationv1.Lease{})).To(Satisfy(forbidden))
		Expect(ca.List(ctx, &api.SwitchConfigList{}, ns)).To(Satisfy(forbidden))
		Expect(ca.List(ctx, &api.SwitchConfigList{}, ns, client.MatchingFields{"metadata.name": b.name})).To(Satisfy(forbidden))
		Expect(ca.List(ctx, &corev1.SecretList{}, ns)).To(Satisfy(forbidden))
		_, err = ca.Watch(ctx, &api.SwitchConfigList{}, ns)
		Expect(err).To(Satisfy(forbidden))
		otherSC := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, other, otherSC)).To(Succeed())
		otherPatched := otherSC.DeepCopy()
		otherPatched.Status.AppliedGeneration = 99
		Expect(ca.Status().Patch(ctx, otherPatched, client.MergeFrom(otherSC))).To(Satisfy(forbidden))
		// Its own spec, its own Secret's content and its own Lease's
		// deletion are not the switch's to change.
		specPatched := sc.DeepCopy()
		specPatched.Spec.SchemaVersion = 2
		Expect(ca.Patch(ctx, specPatched, client.MergeFrom(sc))).To(Satisfy(forbidden))
		Expect(ca.Update(ctx, secret)).To(Satisfy(forbidden))
		Expect(ca.Delete(ctx, lease)).To(Satisfy(forbidden))
		Expect(ca.Create(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: "extra", Namespace: api.SwitchConfigNamespace}})).To(Satisfy(forbidden))
		Expect(ca.Get(ctx, client.ObjectKey{Name: a.name}, &api.Switch{})).To(Satisfy(forbidden))
		Expect(ca.List(ctx, &certificatesv1.CertificateSigningRequestList{})).To(Satisfy(forbidden))

		// The approver can write RBAC in sonic-switches only; the manager
		// cannot write RBAC at all.
		err = approverClient.Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "escape", Namespace: "default"}})
		Expect(err).To(Satisfy(forbidden))
		err = managerClient.Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "escape", Namespace: api.SwitchConfigNamespace}})
		Expect(err).To(Satisfy(forbidden))
		// And the approver cannot grant what it does not hold, even there.
		err = approverClient.Create(ctx, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "escalate", Namespace: api.SwitchConfigNamespace},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"delete"}}},
		})
		Expect(err).To(Satisfy(forbidden))
	})

	It("admits the approver's ClusterRole and ClusterRoleBinding writes only as per-switch renewal grants", func() {
		uidA := getSwitch("access-a").UID
		a1 := api.SwitchIdentityUsername("access-a", uidA, 1)
		refusedByPolicy := func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "sonic-operator-csr-approver-rbac")
		}
		// The approver's own ClusterRole approves for the
		// kube-apiserver-client signer. Bound to the switch group or to the
		// manager, which can create CSRs, an identity could both create and
		// approve.
		approverRole := approverUser + "-sonic-operator-csr-approver"
		for _, subject := range []rbacv1.Subject{
			{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: api.SwitchIdentityGroup},
			{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: managerUser},
			{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: a1},
		} {
			for _, name := range []string{"approver-escape", enrollment.RenewalCSRName("access-a")} {
				err := approverClient.Create(ctx, &rbacv1.ClusterRoleBinding{
					ObjectMeta: metav1.ObjectMeta{Name: name},
					RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: approverRole},
					Subjects:   []rbacv1.Subject{subject},
				})
				Expect(err).To(Satisfy(refusedByPolicy), "binding %s to %v as %s", approverRole, subject, name)
			}
		}
		// A per-switch name with broader rules or an aggregation label. An
		// aggregation rule already needs cluster-admin.
		renewalRule := rbacv1.PolicyRule{
			APIGroups: []string{certificatesv1.GroupName}, Resources: []string{"certificatesigningrequests"},
			ResourceNames: []string{enrollment.RenewalCSRName("access-x")}, Verbs: []string{"get"},
		}
		for _, cr := range []*rbacv1.ClusterRole{
			{ObjectMeta: metav1.ObjectMeta{Name: "approver-escape"}, Rules: []rbacv1.PolicyRule{renewalRule}},
			{ObjectMeta: metav1.ObjectMeta{Name: enrollment.RenewalCSRName("access-x")}, Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{certificatesv1.GroupName}, Resources: []string{"signers"},
				ResourceNames: []string{certificatesv1.KubeAPIServerClientSignerName}, Verbs: []string{"approve"},
			}}},
			{ObjectMeta: metav1.ObjectMeta{Name: enrollment.RenewalCSRName("access-x")}, Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{certificatesv1.GroupName}, Resources: []string{"certificatesigningrequests"}, Verbs: []string{"get"},
			}}},
			{ObjectMeta: metav1.ObjectMeta{Name: enrollment.RenewalCSRName("access-x"),
				Labels: map[string]string{"rbac.authorization.k8s.io/aggregate-to-admin": "true"}}, Rules: []rbacv1.PolicyRule{renewalRule}},
		} {
			Expect(approverClient.Create(ctx, cr)).To(Satisfy(refusedByPolicy), "%s %+v", cr.Name, cr)
		}
		// It cannot delete or rewrite ClusterRoles and ClusterRoleBindings
		// it did not write.
		unrelated := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "unrelated-role"}}
		Expect(k8sClient.Create(ctx, unrelated)).To(Succeed())
		Expect(approverClient.Delete(ctx, unrelated)).To(Satisfy(refusedByPolicy))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(unrelated), unrelated)).To(Succeed())
		unrelated.Labels = map[string]string{"x": "y"}
		Expect(approverClient.Update(ctx, unrelated)).To(Satisfy(refusedByPolicy))
		Expect(approverClient.Delete(ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: approverRole}})).To(Satisfy(refusedByPolicy))
		Expect(k8sClient.Delete(ctx, unrelated)).To(Succeed())
		// A per-switch grant may not be bound to another switch.
		grantX := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: enrollment.RenewalCSRName("access-x")}, Rules: []rbacv1.PolicyRule{renewalRule}}
		Expect(k8sClient.Create(ctx, grantX)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, grantX)).To(Succeed()) })
		Expect(approverClient.Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: enrollment.RenewalCSRName("access-x")},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: enrollment.RenewalCSRName("access-x")},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: a1}},
		})).To(Satisfy(refusedByPolicy))
		// What the controller writes passes: the switch's grant exists.
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: switchRenewalRBACName("access-a")}, &rbacv1.ClusterRoleBinding{})).To(Succeed())
	})

	It("admits the approver's Role, RoleBinding and Lease writes in sonic-switches only as per-switch objects", func() {
		refusedByPolicy := func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "sonic-operator-csr-approver-rbac")
		}
		ns := api.SwitchConfigNamespace
		// The approver's own Role in sonic-switches reads every Secret there.
		approverRole := approverUser + "-sonic-operator-switch-access"
		labels := func(name string) map[string]string {
			return map[string]string{switchAccessLabelSwitch: name, switchAccessLabelComponent: switchAccessComponent, labelManagedBy: managedBySonicOperator}
		}
		owner := func(name string) []metav1.OwnerReference {
			return []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: name,
				UID: types.UID("00000000-0000-0000-0000-0000000000aa"), Controller: ptr.To(true)}}
		}
		objMeta := func(name string) metav1.ObjectMeta {
			return metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels(name), OwnerReferences: owner(name)}
		}
		xUser := rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "switch:access-x:000000000000:1"}
		binding := func(name string, ref rbacv1.RoleRef, subjects ...rbacv1.Subject) *rbacv1.RoleBinding {
			return &rbacv1.RoleBinding{ObjectMeta: objMeta(name), RoleRef: ref, Subjects: subjects}
		}
		roleRef := func(name string) rbacv1.RoleRef {
			return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}
		}

		// It cannot bind its own Role, which reads every Secret, to the switch
		// group, to another subject, or under a per-switch name; nor a
		// per-switch Role to anyone but that switch.
		xRole := &rbacv1.Role{ObjectMeta: objMeta("access-x"), Rules: switchRules("access-x")}
		Expect(k8sClient.Create(ctx, xRole)).To(Succeed())
		for _, rb := range []*rbacv1.RoleBinding{
			binding("access-x", roleRef(approverRole), rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: api.SwitchIdentityGroup}),
			binding("access-x", roleRef(approverRole), xUser),
			binding("access-x", rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: approverUser + "-sonic-operator-csr-approver"}, xUser),
			binding("access-x", roleRef("access-x"), rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: api.SwitchIdentityGroup}),
			binding("access-x", roleRef("access-x"), rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "default", Namespace: ns}),
			binding("access-x", roleRef("access-x"), rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "switch:access-a:000000000000:1"}),
			binding("access-x", roleRef("access-x"), xUser, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: managerUser}),
		} {
			Expect(approverClient.Create(ctx, rb)).To(Satisfy(refusedByPolicy), "%+v", rb)
		}
		Expect(k8sClient.Delete(ctx, xRole)).To(Succeed())
		// It cannot write a Role with other rules than the per-switch ones,
		// even ones it holds.
		broader := switchRules("access-x")
		broader[2].ResourceNames = nil
		otherSwitch := switchRules("access-x")
		otherSwitch[0].ResourceNames = []string{"access-a"}
		for _, rules := range [][]rbacv1.PolicyRule{
			broader, otherSwitch, switchRules("access-x")[:5],
			{{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get", "list", "watch"}}},
		} {
			Expect(approverClient.Create(ctx, &rbacv1.Role{ObjectMeta: objMeta("access-x"), Rules: rules})).To(Satisfy(refusedByPolicy), "%+v", rules)
		}
		// It cannot delete or rewrite its own Role and RoleBinding, or any
		// other object that is not a per-switch one.
		own := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: approverRole}, own)).To(Succeed())
		Expect(approverClient.Delete(ctx, own)).To(Satisfy(refusedByPolicy))
		own.Rules = own.Rules[:1]
		Expect(approverClient.Update(ctx, own)).To(Satisfy(refusedByPolicy))
		ownBinding := &rbacv1.RoleBinding{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: approverRole}, ownBinding)).To(Succeed())
		Expect(approverClient.Delete(ctx, ownBinding)).To(Satisfy(refusedByPolicy))
		ownBinding.Subjects = append(ownBinding.Subjects, rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: api.SwitchIdentityGroup})
		Expect(approverClient.Update(ctx, ownBinding)).To(Satisfy(refusedByPolicy))
		foreignLease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: "foreign-lease", Namespace: ns}}
		Expect(k8sClient.Create(ctx, foreignLease)).To(Succeed())
		foreignLease.Labels = labels("foreign-lease")
		Expect(approverClient.Update(ctx, foreignLease)).To(Satisfy(refusedByPolicy))
		Expect(k8sClient.Delete(ctx, foreignLease)).To(Succeed())

		// Revoking another switch's access is the approver's job: it may
		// delete a per-switch RoleBinding of any switch.
		other := binding("access-y", roleRef("access-y"), rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "switch:access-y:000000000000:1"})
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		Expect(approverClient.Delete(ctx, other)).To(Succeed())
	})

	It("lets the approver set only the labels, owner and no annotations or finalizers on the objects it writes", func() {
		refusedByPolicy := func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "sonic-operator-csr-approver-rbac")
		}
		const name = "access-x"
		ns := api.SwitchConfigNamespace
		renewal := enrollment.RenewalCSRName(name)
		user := "switch:" + name + ":000000000000:1"
		goodMeta := func(objName, namespace string) metav1.ObjectMeta {
			return metav1.ObjectMeta{
				Name: objName, Namespace: namespace,
				Labels: map[string]string{switchAccessLabelSwitch: name, switchAccessLabelComponent: switchAccessComponent, labelManagedBy: managedBySonicOperator},
				OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: name,
					UID: types.UID("00000000-0000-0000-0000-0000000000aa"), Controller: ptr.To(true)}},
			}
		}
		objects := func(mutate func(*metav1.ObjectMeta)) []client.Object {
			meta := func(objName, namespace string) metav1.ObjectMeta {
				m := goodMeta(objName, namespace)
				if mutate != nil {
					mutate(&m)
				}
				return m
			}
			return []client.Object{
				&rbacv1.ClusterRole{ObjectMeta: meta(renewal, ""), Rules: renewalRules(name)},
				&rbacv1.ClusterRoleBinding{ObjectMeta: meta(renewal, ""),
					RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: renewal},
					Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}}},
				&rbacv1.Role{ObjectMeta: meta(name, ns), Rules: switchRules(name)},
				&rbacv1.RoleBinding{ObjectMeta: meta(name, ns),
					RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name},
					Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}}},
				&coordinationv1.Lease{ObjectMeta: meta(name, ns)},
			}
		}
		// The roles exist, so that only the policy refuses the bindings
		// below (RBAC refuses to bind a role that does not exist).
		existingRoles := objects(nil)
		Expect(k8sClient.Create(ctx, existingRoles[0])).To(Succeed())
		Expect(k8sClient.Create(ctx, existingRoles[2])).To(Succeed())
		for desc, mutate := range map[string]func(*metav1.ObjectMeta){
			"label value of another switch": func(m *metav1.ObjectMeta) { m.Labels[switchAccessLabelSwitch] = "access-a" },
			"managed by helm":               func(m *metav1.ObjectMeta) { m.Labels[labelManagedBy] = "helm" },
			"other component":               func(m *metav1.ObjectMeta) { m.Labels[switchAccessLabelComponent] = "x" },
			"missing label":                 func(m *metav1.ObjectMeta) { delete(m.Labels, switchAccessLabelComponent) },
			"no labels":                     func(m *metav1.ObjectMeta) { m.Labels = nil },
			"annotation":                    func(m *metav1.ObjectMeta) { m.Annotations = map[string]string{"example.com/x": "y"} },
			"finalizer":                     func(m *metav1.ObjectMeta) { m.Finalizers = []string{"example.com/hold"} },
			"no owner":                      func(m *metav1.ObjectMeta) { m.OwnerReferences = nil },
			"owner of another kind": func(m *metav1.ObjectMeta) {
				m.OwnerReferences[0].Kind, m.OwnerReferences[0].APIVersion = "ConfigMap", "v1"
			},
			"owner of another switch": func(m *metav1.ObjectMeta) { m.OwnerReferences[0].Name = "access-a" },
			"second owner": func(m *metav1.ObjectMeta) {
				m.OwnerReferences = append(m.OwnerReferences, metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "x", UID: "u"})
			},
		} {
			for _, o := range objects(mutate) {
				Expect(approverClient.Create(ctx, o)).To(Satisfy(refusedByPolicy), "%s: %T", desc, o)
			}
		}
		Expect(k8sClient.Delete(ctx, existingRoles[0])).To(Succeed())
		Expect(k8sClient.Delete(ctx, existingRoles[2])).To(Succeed())
		// Exactly what the controller writes passes, and the approver can
		// delete it again.
		good := objects(nil)
		for _, o := range good {
			Expect(approverClient.Create(ctx, o)).To(Succeed(), "%T", o)
		}
		for _, o := range good {
			if _, isLease := o.(*coordinationv1.Lease); isLease {
				// The approver holds no delete on Leases.
				Expect(k8sClient.Delete(ctx, o)).To(Succeed())
				continue
			}
			Expect(approverClient.Delete(ctx, o)).To(Succeed(), "%T", o)
		}
	})

	It("approves a renewal of the switch's own identity and denies and deletes every other", func() {
		uidA, uidB := getSwitch("access-a").UID, getSwitch("access-b").UID
		a1 := api.SwitchIdentityUsername("access-a", uidA, 1)
		b1 := api.SwitchIdentityUsername("access-b", uidB, 1)
		ca, _ := switchClient("access-a", uidA, 1)

		own := createRenewal(ca, enrollment.RenewalCSRName("access-a"), a1, api.SwitchIdentityGroup)
		reconcileCSR(own)
		Expect(conditionTypes(getCSR(own))).To(ConsistOf(certificatesv1.CertificateApproved))
		Expect(getCSR(own).Spec.Username).To(Equal(a1))

		// The switch collects the issued certificate itself: it can read its
		// own renewal request, and nothing else. envtest has no signer, so
		// the test writes the certificate.
		issued := getCSR(own)
		issued.Status.Certificate = cfg.CAData
		Expect(k8sClient.Status().Update(ctx, issued)).To(Succeed())
		mine := &certificatesv1.CertificateSigningRequest{}
		Expect(ca.Get(ctx, client.ObjectKey{Name: own}, mine)).To(Succeed())
		Expect(mine.Status.Certificate).To(Equal(cfg.CAData))
		w, err := ca.Watch(ctx, &certificatesv1.CertificateSigningRequestList{}, client.MatchingFields{"metadata.name": own})
		Expect(err).NotTo(HaveOccurred())
		w.Stop()
		Expect(ca.List(ctx, &certificatesv1.CertificateSigningRequestList{})).To(Satisfy(forbidden))
		Expect(ca.Get(ctx, client.ObjectKey{Name: enrollment.RenewalCSRName("access-b")}, &certificatesv1.CertificateSigningRequest{})).To(Satisfy(forbidden))
		Expect(ca.Get(ctx, client.ObjectKey{Name: getSwitch("access-a").Status.Enrollment.CertificateSigningRequest}, &certificatesv1.CertificateSigningRequest{})).To(Satisfy(forbidden))
		// It deletes it to renew again under the same name.
		Expect(ca.Delete(ctx, mine)).To(Succeed())
		again := createRenewal(ca, enrollment.RenewalCSRName("access-a"), a1, api.SwitchIdentityGroup)
		reconcileCSR(again)
		Expect(conditionTypes(getCSR(again))).To(ConsistOf(certificatesv1.CertificateApproved))
		Expect(k8sClient.Delete(ctx, getCSR(again))).To(Succeed())
		// The grant is a ClusterRole and ClusterRoleBinding per switch,
		// restricted to that one name.
		cr := &rbacv1.ClusterRole{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: switchRenewalRBACName("access-a")}, cr)).To(Succeed())
		Expect(cr.Rules).To(HaveLen(1))
		Expect(cr.Rules[0].ResourceNames).To(Equal([]string{enrollment.RenewalCSRName("access-a")}))

		for _, tc := range []struct {
			name, cn string
			orgs     []string
		}{
			{"renew-forged-b", b1, []string{api.SwitchIdentityGroup}},
			{"renew-extra-group", a1, []string{"sonic-operator:admins", api.SwitchIdentityGroup}},
			{"renew-nodes-group", a1, []string{"system:nodes"}},
			{"renew-next-gen", api.SwitchIdentityUsername("access-a", uidA, 2), []string{api.SwitchIdentityGroup}},
			{"renew-without-tag", "switch:access-a:1", []string{api.SwitchIdentityGroup}},
			// Its own identity, but not under its renewal name, which is
			// the only request it can read back.
			{"renew-access-a", a1, []string{api.SwitchIdentityGroup}},
			// Another switch's renewal name.
			{enrollment.RenewalCSRName("access-b"), a1, []string{api.SwitchIdentityGroup}},
		} {
			name := createRenewal(ca, tc.name, tc.cn, tc.orgs...)
			reconcileCSR(name)
			Expect(csrGone(name)).To(BeTrue(), "%s must be denied and deleted", tc.name)
		}
		Expect(recorder.has("access-a", "RenewalDenied")).To(BeTrue())

		// A switch that squats a renewal name, another switch's or its own,
		// with a signer the approver cannot deny: deleted all the same, or
		// the other switch's renewal would fail with AlreadyExists.
		for _, tc := range []struct{ name, signer string }{
			{enrollment.RenewalCSRName("access-b"), "example.com/squat"},
			{enrollment.RenewalCSRName("access-b"), "kubernetes.io/kubelet-serving"},
			{enrollment.RenewalCSRName("access-a"), "example.com/squat"},
		} {
			key := newSwitchKey()
			der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: a1}}, key)
			Expect(err).NotTo(HaveOccurred())
			Expect(ca.Create(ctx, &certificatesv1.CertificateSigningRequest{
				ObjectMeta: metav1.ObjectMeta{Name: tc.name},
				Spec: certificatesv1.CertificateSigningRequestSpec{
					Request:    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}),
					SignerName: tc.signer,
					Usages:     []certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature, certificatesv1.UsageServerAuth},
				},
			})).To(Succeed())
			reconcileCSR(tc.name)
			Expect(csrGone(tc.name)).To(BeTrue(), "%s for %s must be deleted", tc.name, tc.signer)
		}
		// A switch's squat that someone else denied first still holds the
		// name; it is deleted as well.
		squat := createRenewal(ca, enrollment.RenewalCSRName("access-b"), a1, api.SwitchIdentityGroup)
		csr := getCSR(squat)
		csr.Status.Conditions = []certificatesv1.CertificateSigningRequestCondition{{
			Type: certificatesv1.CertificateDenied, Status: corev1.ConditionTrue, Reason: "Test", LastUpdateTime: metav1.Now(),
		}}
		Expect(k8sClient.SubResource("approval").Update(ctx, csr)).To(Succeed())
		reconcileCSR(squat)
		Expect(csrGone(squat)).To(BeTrue())

		// A request that only pretends to be an enrollment is a switch
		// request, and is denied.
		fake := createRenewal(ca, "fake-enrollment", b1, api.SwitchIdentityGroup)
		csr = getCSR(fake)
		csr.Labels = map[string]string{enrollment.CSRLabelEnrollment: "true"}
		Expect(k8sClient.Update(ctx, csr)).To(Succeed())
		reconcileCSR(fake)
		Expect(csrGone(fake)).To(BeTrue())

		// Without its RoleBinding the identity cannot renew, even at the
		// current generation. The controller restores the binding while the
		// switch stays enrolled.
		rb, err := binding("access-a")
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Delete(ctx, rb)).To(Succeed())
		unbound := createRenewal(ca, enrollment.RenewalCSRName("access-a"), a1, api.SwitchIdentityGroup)
		reconcileCSR(unbound)
		Expect(csrGone(unbound)).To(BeTrue())
		reconcileAccess("access-a")
		_, err = binding("access-a")
		Expect(err).NotTo(HaveOccurred())

		// Requests from anyone else are left alone.
		admin := createRenewal(k8sClient, "not-a-switch", "alice")
		reconcileCSR(admin)
		Expect(getCSR(admin).Status.Conditions).To(BeEmpty())

		// Create and approve are split: the manager, which creates
		// enrollment requests, cannot approve; the approver cannot create.
		pending := createRenewal(managerClient, "manager-cannot-approve", a1, api.SwitchIdentityGroup)
		csr = getCSR(pending)
		csr.Status.Conditions = []certificatesv1.CertificateSigningRequestCondition{{
			Type: certificatesv1.CertificateApproved, Status: corev1.ConditionTrue, Reason: "Test", LastUpdateTime: metav1.Now(),
		}}
		Expect(managerClient.SubResource("approval").Update(ctx, csr)).To(Satisfy(forbidden))
		Expect(k8sClient.Delete(ctx, csr)).To(Succeed())
		key := newSwitchKey()
		der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "x"}}, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(approverClient.Create(ctx, &certificatesv1.CertificateSigningRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "approver-cannot-create"},
			Spec: certificatesv1.CertificateSigningRequestSpec{
				Request:    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}),
				SignerName: certificatesv1.KubeAPIServerClientSignerName, Usages: []certificatesv1.KeyUsage{certificatesv1.UsageClientAuth},
			},
		})).To(Satisfy(forbidden))
	})

	It("denies and deletes a request for a switch identity from anyone but the provisioning server and the switch", func() {
		a1 := api.SwitchIdentityUsername("access-a", getSwitch("access-a").UID, 1)
		// A user who can create CSRs asks for a switch's identity, with and
		// without the switch group and the enrollment label. Left pending,
		// one mistaken manual approval would grant the switch's access.
		for _, tc := range []struct {
			name, cn string
			orgs     []string
			label    bool
		}{
			{"foreign-switch-identity", a1, []string{api.SwitchIdentityGroup}, false},
			{"foreign-switch-cn", a1, nil, false},
			{"foreign-switch-group", "alice", []string{api.SwitchIdentityGroup}, false},
			{"foreign-enrollment-label", a1, []string{api.SwitchIdentityGroup}, true},
		} {
			name := createRenewal(k8sClient, tc.name, tc.cn, tc.orgs...)
			if tc.label {
				csr := getCSR(name)
				csr.Labels = map[string]string{enrollment.CSRLabelEnrollment: "true"}
				csr.Annotations = map[string]string{enrollment.CSRAnnotationSwitch: "access-a"}
				Expect(k8sClient.Update(ctx, csr)).To(Succeed())
			}
			reconcileCSR(name)
			Expect(csrGone(name)).To(BeTrue(), "%s must be denied and deleted", tc.name)
		}
		Expect(recorder.has("access-a", "ForeignSwitchIdentityDenied")).To(BeTrue())
		// A request for anything else is still left alone.
		other := createRenewal(k8sClient, "foreign-unrelated", "alice", "devs")
		reconcileCSR(other)
		Expect(getCSR(other).Status.Conditions).To(BeEmpty())
		Expect(k8sClient.Delete(ctx, getCSR(other))).To(Succeed())
	})

	It("cuts the old identity off at once when the provisioning generation is bumped, and never lets it back", func() {
		uidA := getSwitch("access-a").UID
		ca, _ := switchClient("access-a", uidA, 1)
		own := client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: "access-a"}
		Expect(ca.Get(ctx, own, &api.SwitchConfig{})).To(Succeed())
		oldEnrollment := getSwitch("access-a").Status.Enrollment.CertificateSigningRequest

		sw := getSwitch("access-a")
		sw.Spec.ProvisioningGeneration = 2
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		reconcileAccess("access-a")
		_, err := binding("access-a")
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		// No waiting: the very next request is denied.
		Expect(ca.Get(ctx, own, &api.SwitchConfig{})).To(Satisfy(forbidden))
		Expect(ca.Get(ctx, own, &corev1.Secret{})).To(Satisfy(forbidden))
		lease := &coordinationv1.Lease{}
		Expect(k8sClient.Get(ctx, own, lease)).To(Succeed())
		Expect(ca.Update(ctx, lease)).To(Satisfy(forbidden))

		// A revoked identity keeps create on CSRs, but its renewal is
		// denied and deleted.
		renewal := createRenewal(ca, enrollment.RenewalCSRName("access-a"), api.SwitchIdentityUsername("access-a", uidA, 1), api.SwitchIdentityGroup)
		Expect(ca.Get(ctx, client.ObjectKey{Name: renewal}, &certificatesv1.CertificateSigningRequest{})).To(Satisfy(forbidden))
		reconcileCSR(renewal)
		Expect(csrGone(renewal)).To(BeTrue())
		// The old approved enrollment request grants nothing again.
		reconcileCSR(oldEnrollment)
		_, err = binding("access-a")
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		// The new generation enrolls; only the new identity has access.
		now = now.Add(time.Minute)
		name := enroll(&fakeSwitch{handler: handler, name: "access-a", remote: "192.0.2.31", serial: "SN-access-a", mac: "AA:BB:CC:00:01:31"})
		reconcileCSR(name)
		Expect(conditionTypes(getCSR(name))).To(ConsistOf(certificatesv1.CertificateApproved))
		rb, err := binding("access-a")
		Expect(err).NotTo(HaveOccurred())
		Expect(rb.Subjects).To(ConsistOf(HaveField("Name", api.SwitchIdentityUsername("access-a", uidA, 2))))
		c2, _ := switchClient("access-a", uidA, 2)
		Expect(c2.Get(ctx, own, &api.SwitchConfig{})).To(Succeed())
		Expect(ca.Get(ctx, own, &api.SwitchConfig{})).To(Satisfy(forbidden))
		reconcileAccess("access-a")
		Expect(ca.Get(ctx, own, &api.SwitchConfig{})).To(Satisfy(forbidden))
	})

	It("waits for an operator with manual approval, and grants access once the operator approved", func() {
		m := newSwitch("access-manual", "192.0.2.33", api.EnrollmentApprovalManual)
		name := enroll(m)
		reconcileCSR(name)
		Expect(getCSR(name).Status.Conditions).To(BeEmpty())
		Expect(getSwitch(m.name).Status.EnrolledProvisioningGeneration).To(BeZero())
		_, err := binding(m.name)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(recorder.has(m.name, "EnrollmentAwaitsApproval")).To(BeTrue())

		csr := getCSR(name)
		csr.Status.Conditions = []certificatesv1.CertificateSigningRequestCondition{{
			Type: certificatesv1.CertificateApproved, Status: corev1.ConditionTrue, Reason: "Operator", LastUpdateTime: metav1.Now(),
		}}
		Expect(k8sClient.SubResource("approval").Update(ctx, csr)).To(Succeed())
		reconcileCSR(name)
		Expect(getSwitch(m.name).Status.EnrolledProvisioningGeneration).To(BeEquivalentTo(1))
		_, err = binding(m.name)
		Expect(err).NotTo(HaveOccurred())
	})

	It("denies a pending manual request as soon as the provisioning generation is bumped", func() {
		// The running approver: it must react to the Switch change, not
		// only to changes of the request.
		mgr, err := ctrl.NewManager(approverConfig, ctrl.Options{
			Scheme:     scheme.Scheme,
			Metrics:    metricsserver.Options{BindAddress: "0"},
			Controller: ctrlconfig.Controller{SkipNameValidation: ptr.To(true)},
		})
		Expect(err).NotTo(HaveOccurred())
		running := *approver
		running.Client, running.APIReader = mgr.GetClient(), mgr.GetAPIReader()
		Expect(running.SetupWithManager(mgr)).To(Succeed())
		mgrCtx, stop := context.WithCancel(ctx)
		defer stop()
		go func() {
			defer GinkgoRecover()
			Expect(mgr.Start(mgrCtx)).To(Succeed())
		}()

		m := newSwitch("access-manual-bump", "192.0.2.37", api.EnrollmentApprovalManual)
		name := enroll(m)
		Eventually(func() bool { return recorder.has(m.name, "EnrollmentAwaitsApproval") }).Should(BeTrue())
		Expect(getCSR(name).Status.Conditions).To(BeEmpty())

		sw := getSwitch(m.name)
		sw.Spec.ProvisioningGeneration = 2
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		// Left pending, an operator could still approve the old identity's
		// certificate.
		Eventually(func() []certificatesv1.RequestConditionType { return conditionTypes(getCSR(name)) }).
			Should(ConsistOf(certificatesv1.CertificateDenied))
	})

	It("does not record the enrolled generation when writing the switch's access fails", func() {
		f := newSwitch("access-grant-fails", "192.0.2.38", "")
		name := enroll(f)
		failing := &SwitchAccessReconciler{
			APIReader: approverClient,
			Client: interceptor.NewClient(approverClient, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*rbacv1.RoleBinding); ok {
						return apierrors.NewServiceUnavailable("injected")
					}
					return c.Create(ctx, obj, opts...)
				},
			}),
		}
		failingApprover := *approver
		failingApprover.Access = failing
		_, err := failingApprover.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).To(HaveOccurred())
		Expect(getCSR(name).Status.Conditions).To(BeEmpty())
		Expect(getSwitch(f.name).Status.EnrolledProvisioningGeneration).To(BeZero())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: f.name}, &rbacv1.Role{})).To(Satisfy(apierrors.IsNotFound))
		// The failure is reported on the Switch with its cause, once per
		// interval however often the request is retried.
		Expect(recorder.has(f.name, "EnrollmentAccessFailed")).To(BeTrue())
		Expect(recorder.notes(f.name, "EnrollmentAccessFailed")).To(ConsistOf(ContainSubstring("injected")))
		_, err = failingApprover.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).To(HaveOccurred())
		Expect(recorder.notes(f.name, "EnrollmentAccessFailed")).To(HaveLen(1))

		// Once writing works, the request is approved and recorded.
		reconcileCSR(name)
		Expect(conditionTypes(getCSR(name))).To(ConsistOf(certificatesv1.CertificateApproved))
		Expect(getSwitch(f.name).Status.EnrolledProvisioningGeneration).To(BeEquivalentTo(1))
	})

	It("denies an enrollment request that is not the one the join token was redeemed for, and does not approve after the window", func() {
		// The provisioning server's identity creates a request that the
		// token was not redeemed for.
		forged := createRenewal(managerClient, "forged-enrollment", api.SwitchIdentityUsername("access-b", getSwitch("access-b").UID, 1), api.SwitchIdentityGroup)
		csr := getCSR(forged)
		Expect(csr.Spec.Username).To(Equal(managerUser))
		csr.Labels = map[string]string{enrollment.CSRLabelEnrollment: "true"}
		csr.Annotations = map[string]string{enrollment.CSRAnnotationSwitch: "access-b"}
		Expect(k8sClient.Update(ctx, csr)).To(Succeed())
		reconcileCSR(forged)
		Expect(conditionTypes(getCSR(forged))).To(ConsistOf(certificatesv1.CertificateDenied))
		Expect(recorder.has("access-b", "EnrollmentDenied")).To(BeTrue())
		// One without the switch annotation is denied, not retried forever.
		unnamed := createRenewal(managerClient, "unnamed-enrollment", "switch:x", api.SwitchIdentityGroup)
		csr = getCSR(unnamed)
		csr.Labels = map[string]string{enrollment.CSRLabelEnrollment: "true"}
		Expect(k8sClient.Update(ctx, csr)).To(Succeed())
		reconcileCSR(unnamed)
		Expect(conditionTypes(getCSR(unnamed))).To(ConsistOf(certificatesv1.CertificateDenied))

		// A valid request that is processed only after its window was
		// replaced is denied too.
		late := newSwitch("access-late", "192.0.2.34", "")
		name := enroll(late)
		sw := getSwitch(late.name)
		sw.Spec.Enrollment = &api.SwitchEnrollment{ReopenWindow: "again"}
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		now = now.Add(time.Minute)
		_, err := windows.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: late.name}})
		Expect(err).NotTo(HaveOccurred())
		reconcileCSR(name)
		Expect(conditionTypes(getCSR(name))).To(ConsistOf(certificatesv1.CertificateDenied))
		_, err = binding(late.name)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("removes access when the Switch is deleted", func() {
		cb, _ := switchClient("access-b", getSwitch("access-b").UID, 1)
		own := client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: "access-b"}
		Expect(cb.Get(ctx, own, &api.SwitchConfig{})).To(Succeed())
		Expect(k8sClient.Delete(ctx, getSwitch("access-b"))).To(Succeed())
		// envtest runs no garbage collector; the controller deletes the
		// RoleBinding itself.
		reconcileAccess("access-b")
		_, err := binding("access-b")
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(k8sClient.Get(ctx, own, &rbacv1.Role{})).To(Satisfy(apierrors.IsNotFound))
		Expect(cb.Get(ctx, own, &api.SwitchConfig{})).To(Satisfy(forbidden))
	})

	It("never lets a certificate of a deleted Switch back in when a Switch of the same name is created again", func() {
		const name = "access-reborn"
		s := newSwitch(name, "192.0.2.36", "")
		first := enroll(s)
		reconcileCSR(first)
		Expect(conditionTypes(getCSR(first))).To(ConsistOf(certificatesv1.CertificateApproved))
		oldUID := getSwitch(name).UID
		oldIdentity := api.SwitchIdentityUsername(name, oldUID, 1)
		old, _ := switchClient(name, oldUID, 1)
		own := client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}
		Expect(old.Get(ctx, own, &api.SwitchConfig{})).To(Succeed())

		// Revocation by deleting the Switch. envtest runs no garbage
		// collector, so the join token Secret the deleted Switch owned stays,
		// as it does until garbage collection gets to it (or for good, if
		// it was orphaned); the new Switch's window replaces it. The
		// SwitchConfig and Secret stay, as the compiler would write them
		// again for the new Switch.
		Expect(k8sClient.Delete(ctx, getSwitch(name))).To(Succeed())
		reconcileAccess(name)
		Expect(old.Get(ctx, own, &api.SwitchConfig{})).To(Satisfy(forbidden))

		// The same name again, at generation 1 again, with a new device.
		Expect(k8sClient.Create(ctx, &api.Switch{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: api.SwitchSpec{
				MacAddress: "AA:BB:CC:00:01:36", SerialNumber: "SN-" + name,
				ZTP: &api.ZTP{SourceAddress: "192.0.2.36"}, ProvisioningGeneration: 1,
			},
		})).To(Succeed())
		newUID := getSwitch(name).UID
		Expect(newUID).NotTo(Equal(oldUID))
		now = now.Add(time.Minute)
		second := enroll(s)
		reconcileCSR(second)
		Expect(conditionTypes(getCSR(second))).To(ConsistOf(certificatesv1.CertificateApproved))
		rb, err := binding(name)
		Expect(err).NotTo(HaveOccurred())
		newIdentity := api.SwitchIdentityUsername(name, newUID, 1)
		Expect(newIdentity).NotTo(Equal(oldIdentity))
		Expect(rb.Subjects).To(ConsistOf(HaveField("Name", newIdentity)))
		current, _ := switchClient(name, newUID, 1)
		Expect(current.Get(ctx, own, &api.SwitchConfig{})).To(Succeed())

		// The old certificate reads nothing of the new Switch ...
		Expect(old.Get(ctx, own, &api.SwitchConfig{})).To(Satisfy(forbidden))
		Expect(old.Get(ctx, own, &corev1.Secret{})).To(Satisfy(forbidden))
		Expect(old.Update(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: api.SwitchConfigNamespace}})).To(Satisfy(forbidden))
		// ... and its renewal is denied and deleted.
		renewal := createRenewal(old, enrollment.RenewalCSRName(name), oldIdentity, api.SwitchIdentityGroup)
		Expect(getCSR(renewal).Spec.Username).To(Equal(oldIdentity))
		reconcileCSR(renewal)
		Expect(csrGone(renewal)).To(BeTrue())
		Expect(recorder.has(name, "RenewalDenied")).To(BeTrue())
		// The new device renews.
		renewal = createRenewal(current, enrollment.RenewalCSRName(name), newIdentity, api.SwitchIdentityGroup)
		reconcileCSR(renewal)
		Expect(conditionTypes(getCSR(renewal))).To(ConsistOf(certificatesv1.CertificateApproved))
		Expect(current.Get(ctx, client.ObjectKey{Name: renewal}, &certificatesv1.CertificateSigningRequest{})).To(Succeed())
		Expect(old.Get(ctx, client.ObjectKey{Name: renewal}, &certificatesv1.CertificateSigningRequest{})).To(Satisfy(forbidden))
	})

	It("refuses to take over RBAC objects it did not create", func() {
		sw := getSwitch("access-manual")
		rb, err := binding(sw.Name)
		Expect(err).NotTo(HaveOccurred())
		rb.Labels = nil
		Expect(k8sClient.Update(ctx, rb)).To(Succeed())
		_, err = access.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: sw.Name}})
		Expect(err).To(MatchError(ContainSubstring("not controlled by Switch")))
		// Revocation leaves a foreign binding alone too.
		sw.Spec.ProvisioningGeneration = 2
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		reconcileAccess(sw.Name)
		_, err = binding(sw.Name)
		Expect(err).NotTo(HaveOccurred())
	})

	It("does not approve, and leaves no access, when the generation is bumped while the approver grants", func() {
		r := newSwitch("access-race", "192.0.2.35", "")
		name := enroll(r)

		// The approver has recorded the enrolled generation and is about to
		// write the Role and RoleBinding when an operator bumps the
		// generation. The switch access controller reconciles that before
		// either exists and so has nothing to revoke.
		bumped := false
		racing := &SwitchAccessReconciler{
			APIReader: approverClient,
			Client: interceptor.NewClient(approverClient, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*rbacv1.Role); ok && !bumped {
						bumped = true
						sw := getSwitch(r.name)
						Expect(sw.Status.EnrolledProvisioningGeneration).To(BeEquivalentTo(1))
						sw.Spec.ProvisioningGeneration = 2
						Expect(k8sClient.Update(ctx, sw)).To(Succeed())
						reconcileAccess(r.name)
					}
					return c.Create(ctx, obj, opts...)
				},
			}),
		}
		racingApprover := *approver
		racingApprover.Access = racing
		_, err := racingApprover.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).To(MatchError(ContainSubstring("changed while access for " + api.SwitchIdentityUsername(r.name, getSwitch(r.name).UID, 1) + " was granted")))
		Expect(bumped).To(BeTrue())

		// The binding the approver wrote for the old generation is gone, and
		// the request was not approved.
		_, err = binding(r.name)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: r.name}, &rbacv1.Role{})).To(Satisfy(apierrors.IsNotFound))
		Expect(getCSR(name).Status.Conditions).To(BeEmpty())
		c1, _ := switchClient(r.name, getSwitch(r.name).UID, 1)
		Expect(c1.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: r.name}, &api.SwitchConfig{})).To(Satisfy(forbidden))

		// Checked again, the request is for an earlier generation and is denied.
		reconcileCSR(name)
		Expect(conditionTypes(getCSR(name))).To(ConsistOf(certificatesv1.CertificateDenied))
		_, err = binding(r.name)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("removes the Role and replaces the Lease left over from an earlier Switch of the same name", func() {
		const name = "access-race"
		earlier := metav1.OwnerReference{
			APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: name,
			UID: types.UID("00000000-0000-0000-0000-00000000dead"), Controller: ptr.To(true),
		}
		meta := func() metav1.ObjectMeta {
			return metav1.ObjectMeta{
				Name: name, Namespace: api.SwitchConfigNamespace,
				Labels: map[string]string{
					switchAccessLabelSwitch: name, switchAccessLabelComponent: switchAccessComponent, labelManagedBy: managedBySonicOperator,
				},
				OwnerReferences: []metav1.OwnerReference{earlier},
			}
		}
		Expect(k8sClient.Create(ctx, &rbacv1.Role{ObjectMeta: meta(), Rules: switchRules(name)})).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: meta(),
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "switch:" + name + ":1"}},
		})).To(Succeed())

		// The Switch is not enrolled: both go, and the controller comes back
		// to check again.
		res, err := access.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(switchAccessResync))
		_, err = binding(name)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, &rbacv1.Role{})).To(Satisfy(apierrors.IsNotFound))

		// A Lease of the earlier Switch, which garbage collection would
		// delete, is replaced by one the current Switch controls.
		lease := &coordinationv1.Lease{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, lease)).To(Succeed())
		lease.OwnerReferences = []metav1.OwnerReference{earlier}
		Expect(k8sClient.Update(ctx, lease)).To(Succeed())
		now = now.Add(time.Minute)
		csr := enroll(&fakeSwitch{handler: handler, name: name, remote: "192.0.2.35", serial: "SN-" + name, mac: "AA:BB:CC:00:01:35"})
		reconcileCSR(csr)
		Expect(conditionTypes(getCSR(csr))).To(ConsistOf(certificatesv1.CertificateApproved))
		sw := getSwitch(name)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, lease)).To(Succeed())
		Expect(metav1.GetControllerOf(lease)).To(HaveField("UID", sw.UID))
		c2, _ := switchClient(name, getSwitch(name).UID, 2)
		Expect(c2.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, lease)).To(Succeed())
		Expect(c2.Update(ctx, lease)).To(Succeed())
	})

	// enrolledSwitch creates a Switch that is enrolled at generation 1,
	// without going through enrollment.
	enrolledSwitch := func(name, mac string) *api.Switch {
		GinkgoHelper()
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{
			MacAddress: mac, SerialNumber: "SN-" + name, ProvisioningGeneration: 1}}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		sw.Status.EnrolledProvisioningGeneration = 1
		Expect(k8sClient.Status().Update(ctx, sw)).To(Succeed())
		return sw
	}

	It("hands the Lease to a re-created Switch whatever the earlier switch wrote to it", func() {
		const name = "access-lease-hold"
		sw1 := enrolledSwitch(name, "AA:BB:CC:00:09:01")
		Expect(access.Grant(ctx, sw1)).To(Succeed())

		// A compromised switch holds get and update on its own Lease. Without
		// switch_policy.yaml (not applied in this suite) it can add a
		// finalizer, labels and annotations.
		sc, _ := switchClient(name, sw1.UID, 1)
		lease := &coordinationv1.Lease{}
		Expect(sc.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, lease)).To(Succeed())
		lease.Finalizers = []string{"example.com/hold"}
		lease.Labels["example.com/extra"] = "x"
		lease.Annotations = map[string]string{"example.com/note": "x", api.LeaseAnnotationClientCertificateNotAfter: "2027-01-01T00:00:00Z"}
		Expect(sc.Update(ctx, lease)).To(Succeed())

		// The Switch is deleted. envtest runs no garbage collector; the test
		// deletes the Lease as it would, and the finalizer keeps it.
		Expect(k8sClient.Delete(ctx, sw1)).To(Succeed())
		Expect(k8sClient.Delete(ctx, lease)).To(Succeed())
		Expect(access.Revoke(ctx, name, "")).To(Succeed())

		sw2 := enrolledSwitch(name, "AA:BB:CC:00:09:01")
		Expect(access.Grant(ctx, sw2)).To(Succeed(), "the approver's grant for the re-created Switch")
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, lease)).To(Succeed())
		Expect(lease.DeletionTimestamp).To(BeNil())
		Expect(lease.Finalizers).To(BeEmpty())
		Expect(lease.Annotations).To(BeEmpty())
		Expect(lease.Labels).To(Equal(switchAccessLabels(name)))
		Expect(metav1.GetControllerOf(lease)).To(HaveField("UID", sw2.UID))
		Expect(lease.Spec.HolderIdentity).To(BeNil())

		// A Lease of the current Switch that carries metadata the controller
		// did not write is reset as well, while its spec is kept.
		sc2, _ := switchClient(name, sw2.UID, 1)
		Expect(sc2.Get(ctx, client.ObjectKeyFromObject(lease), lease)).To(Succeed())
		holder := api.SwitchIdentityUsername(name, sw2.UID, 1)
		lease.Spec.HolderIdentity = &holder
		lease.Finalizers = []string{"example.com/hold"}
		Expect(sc2.Update(ctx, lease)).To(Succeed())
		Expect(access.Grant(ctx, sw2)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lease), lease)).To(Succeed())
		Expect(lease.Finalizers).To(BeEmpty())
		Expect(lease.Spec.HolderIdentity).To(HaveValue(Equal(holder)))

		Expect(k8sClient.Delete(ctx, sw2)).To(Succeed())
		Expect(access.Revoke(ctx, name, "")).To(Succeed())
		Expect(k8sClient.Delete(ctx, lease)).To(Succeed())
	})

	It("repairs drift of every per-switch object whatever annotations, labels or finalizers someone added", func() {
		const name = "access-annotated"
		sw := enrolledSwitch(name, "AA:BB:CC:00:09:03")
		Expect(access.Grant(ctx, sw)).To(Succeed())
		ns := api.SwitchConfigNamespace
		renewal := switchRenewalRBACName(name)
		// An administrator annotates the objects (kubectl annotate, or
		// kubectl apply's last-applied-configuration), adds a label and a
		// finalizer, and changes what they grant.
		tamper := func(obj client.Object, mutate func()) {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
			obj.SetAnnotations(map[string]string{"example.com/note": "x", "kubectl.kubernetes.io/last-applied-configuration": "{}"})
			labels := obj.GetLabels()
			labels["example.com/extra"] = "x"
			obj.SetLabels(labels)
			obj.SetFinalizers([]string{"example.com/hold"})
			mutate()
			Expect(k8sClient.Update(ctx, obj)).To(Succeed())
		}
		role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
		tamper(role, func() { role.Rules = role.Rules[:5] })
		rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
		tamper(rb, func() {
			rb.Subjects = append(rb.Subjects, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "switch:" + name + ":x:2"})
		})
		cr := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: renewal}}
		tamper(cr, func() { cr.Rules[0].Verbs = []string{"get"} })
		crb := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: renewal}}
		tamper(crb, func() { crb.Subjects = nil })

		Expect(access.Grant(ctx, sw)).To(Succeed(), "drift repair")
		for _, obj := range []client.Object{role, rb, cr, crb} {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
			Expect(obj.GetAnnotations()).To(BeEmpty(), "%T", obj)
			Expect(obj.GetFinalizers()).To(BeEmpty(), "%T", obj)
			Expect(obj.GetLabels()).To(Equal(switchAccessLabels(name)), "%T", obj)
		}
		Expect(role.Rules).To(Equal(switchRules(name)))
		Expect(rb.Subjects).To(HaveLen(1))
		Expect(cr.Rules).To(Equal(renewalRules(name)))
		Expect(crb.Subjects).To(HaveLen(1))

		// Annotations alone are drift too, and a finalizer cannot keep a
		// binding, or the access it grants, past revocation.
		tamper(rb, func() {})
		tamper(crb, func() {})
		Expect(access.Grant(ctx, sw)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rb), rb)).To(Succeed())
		Expect(rb.GetAnnotations()).To(BeEmpty())
		tamper(rb, func() {})
		tamper(crb, func() {})
		Expect(k8sClient.Delete(ctx, sw)).To(Succeed())
		Expect(access.Revoke(ctx, name, "")).To(Succeed())
		for _, obj := range []client.Object{role, rb, cr, crb} {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Satisfy(apierrors.IsNotFound), "%T", obj)
		}
		lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
		Expect(k8sClient.Delete(ctx, lease)).To(Succeed())
	})

	// grantedTo lists, by SubjectAccessReview, which of a switch's own
	// objects user may read or write: kube-apiserver's own authorization
	// decision, whatever RBAC objects are left.
	grantedTo := func(user, name string) []string {
		GinkgoHelper()
		var out []string
		for _, a := range []authorizationv1.ResourceAttributes{
			{Namespace: api.SwitchConfigNamespace, Verb: "get", Group: api.GroupVersion.Group, Resource: "switchconfigs", Name: name},
			{Namespace: api.SwitchConfigNamespace, Verb: "get", Resource: "secrets", Name: name},
			{Namespace: api.SwitchConfigNamespace, Verb: "update", Group: coordinationv1.GroupName, Resource: "leases", Name: name},
			{Verb: "get", Group: certificatesv1.GroupName, Resource: "certificatesigningrequests", Name: enrollment.RenewalCSRName(name)},
		} {
			sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
				User: user, Groups: []string{api.SwitchIdentityGroup}, ResourceAttributes: &a,
			}}
			Expect(k8sClient.Create(ctx, sar)).To(Succeed())
			if sar.Status.Allowed {
				out = append(out, a.Verb+" "+a.Resource)
			}
		}
		return out
	}
	// perSwitchObjects are the keys of a switch's Role, RoleBinding,
	// ClusterRole and ClusterRoleBinding.
	perSwitchObjects := func(name string) []client.Object {
		ns, renewal := api.SwitchConfigNamespace, switchRenewalRBACName(name)
		return []client.Object{
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: renewal}},
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}},
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: renewal}},
		}
	}
	// release removes, as an administrator, the finalizers a test put on an
	// object, so that it does not outlive the test.
	release := func(obj client.Object) {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj); err == nil && len(obj.GetFinalizers()) > 0 {
			obj.SetFinalizers(nil)
			_ = k8sClient.Update(ctx, obj)
		}
	}
	const auditFinalizer = "example.com/audit"
	alice := rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "alice"}
	// hold changes a per-switch object as an administrator (or a GitOps or
	// audit tool) would: it adds a finalizer, and whatever change does.
	hold := func(change func(client.Object)) func(client.Object) {
		return func(obj client.Object) {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
			obj.SetFinalizers(append(obj.GetFinalizers(), auditFinalizer))
			if change != nil {
				change(obj)
			}
			Expect(k8sClient.Update(ctx, obj)).To(Succeed())
		}
	}
	extraSubject := func(obj client.Object) {
		switch o := obj.(type) {
		case *rbacv1.RoleBinding:
			o.Subjects = append(o.Subjects, alice)
		case *rbacv1.ClusterRoleBinding:
			o.Subjects = append(o.Subjects, alice)
		}
	}
	noOwner := func(obj client.Object) { obj.SetOwnerReferences(nil) }
	foreignOwner := func(obj client.Object) {
		obj.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "audit",
			UID: types.UID("00000000-0000-0000-0000-0000000000cc"), Controller: ptr.To(true)}})
	}
	changedRules := func(obj client.Object) {
		wide := rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"}}
		switch o := obj.(type) {
		case *rbacv1.Role:
			o.Rules = append(o.Rules[:5], wide)
		case *rbacv1.ClusterRole:
			o.Rules = append(o.Rules, rbacv1.PolicyRule{APIGroups: []string{certificatesv1.GroupName}, Resources: []string{"certificatesigningrequests"}, Verbs: []string{"get"}})
		}
	}
	everything := func(obj client.Object) {
		obj.SetAnnotations(map[string]string{"kubectl.kubernetes.io/last-applied-configuration": "{}"})
		labels := obj.GetLabels()
		labels["example.com/team"] = "net"
		obj.SetLabels(labels)
		extraSubject(obj)
		changedRules(obj)
		noOwner(obj)
	}
	type tampering map[int]func(client.Object) // by index in perSwitchObjects

	DescribeTable("revokes, and leaves no identity any access, when someone else's finalizer holds a per-switch object that also drifted",
		func(name, mac string, deleteSwitch bool, tamper tampering) {
			sw := enrolledSwitch(name, mac)
			Expect(access.Grant(ctx, sw)).To(Succeed())
			old := api.SwitchIdentityUsername(name, sw.UID, 1)
			Expect(grantedTo(old, name)).To(HaveLen(4), "the enrolled identity before revocation")
			objs := perSwitchObjects(name)
			for _, o := range objs {
				DeferCleanup(release, o)
			}
			DeferCleanup(func() {
				_ = k8sClient.Delete(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: name}})
			})
			for i, change := range tamper {
				change(objs[i])
			}

			var err error
			if deleteSwitch {
				// kubectl delete switch --cascade=orphan, or the controller
				// reconciling before garbage collection.
				Expect(k8sClient.Delete(ctx, sw)).To(Succeed())
				err = access.Revoke(ctx, name, "")
			} else {
				sw = getSwitch(name)
				sw.Spec.ProvisioningGeneration = 2
				Expect(k8sClient.Update(ctx, sw)).To(Succeed())
				err = access.Revoke(ctx, name, string(sw.UID))
			}
			// Checked before the error: the access is gone whatever Revoke
			// returned.
			Expect(grantedTo(old, name)).To(BeEmpty(), "the old identity after revocation (Revoke: %v)", err)
			Expect(grantedTo(alice.Name, name)).To(BeEmpty(), "a subject someone added")
			Expect(err).NotTo(HaveOccurred())
			for _, o := range objs {
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(o), o)).To(Satisfy(apierrors.IsNotFound), "%T", o)
			}
		},
		Entry("a second subject on the RoleBinding", "access-hold-rb-subject", "AA:BB:CC:00:0A:01", false,
			tampering{0: hold(extraSubject)}),
		Entry("a second subject on the ClusterRoleBinding", "access-hold-crb-subject", "AA:BB:CC:00:0A:02", false,
			tampering{1: hold(extraSubject)}),
		Entry("no owner reference on the ClusterRoleBinding after the Switch was deleted", "access-hold-crb-orphan", "AA:BB:CC:00:0A:03", true,
			tampering{1: hold(noOwner)}),
		Entry("no owner reference on any object after the Switch was deleted", "access-hold-orphan", "AA:BB:CC:00:0A:04", true,
			tampering{0: hold(noOwner), 1: hold(noOwner), 2: hold(noOwner), 3: hold(noOwner)}),
		Entry("changed rules on the Role and the ClusterRole", "access-hold-rules", "AA:BB:CC:00:0A:05", false,
			tampering{2: hold(changedRules), 3: hold(changedRules)}),
		Entry("a foreign owner on every object", "access-hold-foreign", "AA:BB:CC:00:0A:06", false,
			tampering{0: hold(foreignOwner), 1: hold(foreignOwner), 2: hold(foreignOwner), 3: hold(foreignOwner)}),
		Entry("all of it at once, after a generation bump", "access-hold-all-bump", "AA:BB:CC:00:0A:07", false,
			tampering{0: hold(everything), 1: hold(everything), 2: hold(everything), 3: hold(everything)}),
		Entry("all of it at once, after the Switch was deleted", "access-hold-all-gone", "AA:BB:CC:00:0A:08", true,
			tampering{0: hold(everything), 1: hold(everything), 2: hold(everything), 3: hold(everything)}),
	)

	It("still cuts the old identity off, and reports the object, when a binding it may not rewrite is held", func() {
		const name = "access-hold-stuck"
		sw := enrolledSwitch(name, "AA:BB:CC:00:0A:09")
		Expect(access.Grant(ctx, sw)).To(Succeed())
		old := api.SwitchIdentityUsername(name, sw.UID, 1)
		// An administrator replaces the RoleBinding with one that binds
		// another Role (roleRef is immutable) and holds it with a finalizer.
		// No update the approver's policy admits can remove that finalizer.
		rb, err := binding(name)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Delete(ctx, rb)).To(Succeed())
		stuck := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: name, Labels: switchAccessLabels(name),
				OwnerReferences: rb.OwnerReferences, Finalizers: []string{auditFinalizer}},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name + "-audit"},
			Subjects: rb.Subjects,
		}
		Expect(k8sClient.Create(ctx, stuck)).To(Succeed())
		DeferCleanup(release, stuck)
		// The renewal grant is still in place.
		Expect(grantedTo(old, name)).To(ConsistOf("get certificatesigningrequests"))

		sw = getSwitch(name)
		sw.Spec.ProvisioningGeneration = 2
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		_, err = access.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).To(MatchError(ContainSubstring("RoleBinding")))
		// Every other step ran: the Role and the renewal grant are gone, so
		// the binding that is left grants the old identity nothing.
		Expect(grantedTo(old, name)).To(BeEmpty())
		objs := perSwitchObjects(name)
		for _, o := range objs[1:] {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(o), o)).To(Satisfy(apierrors.IsNotFound), "%T", o)
		}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(stuck), stuck)).To(Succeed())
		Expect(stuck.DeletionTimestamp).NotTo(BeNil())
		cond := meta.FindStatusCondition(getSwitch(name).Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Message).To(ContainSubstring("RoleBinding"))
		Expect(recorder.has(name, ReasonAccessRevocationIncomplete)).To(BeTrue())
		// RBAC reports the missing Role as NotFound; with the Role there,
		// the approver's policy refuses the update. Either way it is stuck.
		audit := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: name + "-audit"}}
		Expect(k8sClient.Create(ctx, audit)).To(Succeed())
		_, err = access.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).To(MatchError(ContainSubstring("sonic-operator-csr-approver-rbac")))
		Expect(grantedTo(old, name)).To(BeEmpty())
		Expect(k8sClient.Delete(ctx, audit)).To(Succeed())

		// Once the administrator releases it, revocation completes and the
		// condition goes.
		release(stuck)
		reconcileAccess(name)
		Expect(meta.FindStatusCondition(getSwitch(name).Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)).To(BeNil())
		Expect(k8sClient.Delete(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: name}})).To(Succeed())
	})

	It("grants over objects of an earlier Switch of the same name that a finalizer holds and that grant something else", func() {
		const name = "access-hold-leftover"
		earlier := metav1.OwnerReference{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: name,
			UID: types.UID("00000000-0000-0000-0000-0000000000ee"), Controller: ptr.To(true)}
		earlierUser := api.SwitchIdentityUsername(name, earlier.UID, 1)
		leftoverMeta := func(objName, ns string) metav1.ObjectMeta {
			return metav1.ObjectMeta{Name: objName, Namespace: ns, Labels: switchAccessLabels(name),
				OwnerReferences: []metav1.OwnerReference{earlier}, Finalizers: []string{auditFinalizer}}
		}
		renewal := switchRenewalRBACName(name)
		subjects := []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: earlierUser}, alice}
		leftovers := []client.Object{
			&rbacv1.RoleBinding{ObjectMeta: leftoverMeta(name, api.SwitchConfigNamespace),
				RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}, Subjects: subjects},
			&rbacv1.ClusterRoleBinding{ObjectMeta: leftoverMeta(renewal, ""),
				RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: renewal}, Subjects: subjects},
			&rbacv1.Role{ObjectMeta: leftoverMeta(name, api.SwitchConfigNamespace), Rules: switchRules(name)},
			&rbacv1.ClusterRole{ObjectMeta: leftoverMeta(renewal, ""), Rules: renewalRules(name)},
		}
		changedRules(leftovers[2])
		changedRules(leftovers[3])
		for _, o := range leftovers {
			Expect(k8sClient.Create(ctx, o)).To(Succeed(), "%T", o)
			DeferCleanup(release, o)
		}
		Expect(grantedTo(earlierUser, name)).To(ContainElements("get switchconfigs", "get secrets"))

		sw := enrolledSwitch(name, "AA:BB:CC:00:0A:0A")
		Expect(access.Grant(ctx, sw)).To(Succeed())
		for _, o := range perSwitchObjects(name) {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(o), o)).To(Succeed(), "%T", o)
			Expect(o.GetDeletionTimestamp()).To(BeNil(), "%T", o)
			Expect(o.GetFinalizers()).To(BeEmpty(), "%T", o)
			Expect(metav1.GetControllerOf(o)).To(HaveField("UID", sw.UID), "%T", o)
		}
		Expect(grantedTo(api.SwitchIdentityUsername(name, sw.UID, 1), name)).To(HaveLen(4))
		Expect(grantedTo(earlierUser, name)).To(BeEmpty())
		Expect(grantedTo(alice.Name, name)).To(BeEmpty())

		Expect(k8sClient.Delete(ctx, sw)).To(Succeed())
		Expect(access.Revoke(ctx, name, "")).To(Succeed())
		Expect(k8sClient.Delete(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: name}})).To(Succeed())
	})

	It("resets annotations someone added to the Lease of the current Switch and keeps the switchlet's", func() {
		const name = "access-lease-annotated"
		sw := enrolledSwitch(name, "AA:BB:CC:00:0A:0B")
		Expect(access.Grant(ctx, sw)).To(Succeed())
		key := client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}
		lease := &coordinationv1.Lease{}
		const notAfter = "2027-01-01T00:00:00Z"
		Expect(k8sClient.Get(ctx, key, lease)).To(Succeed())
		lease.Annotations = map[string]string{api.LeaseAnnotationClientCertificateNotAfter: notAfter}
		Expect(k8sClient.Update(ctx, lease)).To(Succeed())
		// The switchlet's annotation alone is no drift: nothing is written.
		rv := lease.ResourceVersion
		Expect(access.Grant(ctx, sw)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, lease)).To(Succeed())
		Expect(lease.ResourceVersion).To(Equal(rv))

		lease.Annotations["example.com/note"] = "x"
		Expect(k8sClient.Update(ctx, lease)).To(Succeed())
		Expect(access.Grant(ctx, sw)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, lease)).To(Succeed())
		Expect(lease.Annotations).To(Equal(map[string]string{api.LeaseAnnotationClientCertificateNotAfter: notAfter}))

		// What the policy admits of the approver here confers nothing: it
		// can keep the annotation as it is or remove it, never add it or
		// change it, and on no other object.
		refusedByPolicy := func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "sonic-operator-csr-approver-rbac")
		}
		write := func(mutate func(*coordinationv1.Lease)) error {
			l := &coordinationv1.Lease{}
			Expect(approverClient.Get(ctx, key, l)).To(Succeed())
			mutate(l)
			return approverClient.Update(ctx, l)
		}
		Expect(write(func(l *coordinationv1.Lease) {
			l.Annotations[api.LeaseAnnotationClientCertificateNotAfter] = "2099-01-01T00:00:00Z"
		})).To(Satisfy(refusedByPolicy), "changing it")
		Expect(write(func(l *coordinationv1.Lease) { l.Annotations["example.com/note"] = "x" })).To(Satisfy(refusedByPolicy), "adding another")
		Expect(write(func(l *coordinationv1.Lease) { l.Spec.LeaseDurationSeconds = ptr.To(int32(40)) })).To(Succeed(), "keeping it")
		Expect(write(func(l *coordinationv1.Lease) { l.Annotations = nil })).To(Succeed(), "removing it")
		Expect(write(func(l *coordinationv1.Lease) {
			l.Annotations = map[string]string{api.LeaseAnnotationClientCertificateNotAfter: notAfter}
		})).To(Satisfy(refusedByPolicy), "adding it")
		Expect(approverClient.Create(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{
			Namespace: api.SwitchConfigNamespace, Name: "access-lease-created", Labels: switchAccessLabels("access-lease-created"),
			Annotations: map[string]string{api.LeaseAnnotationClientCertificateNotAfter: notAfter},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: "access-lease-created",
				UID: types.UID("00000000-0000-0000-0000-0000000000dd"), Controller: ptr.To(true)}},
		}})).To(Satisfy(refusedByPolicy), "creating a Lease with it")
		role := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, key, role)).To(Succeed())
		role.Annotations = map[string]string{api.LeaseAnnotationClientCertificateNotAfter: notAfter}
		Expect(k8sClient.Update(ctx, role)).To(Succeed())
		Expect(approverClient.Get(ctx, key, role)).To(Succeed())
		role.Labels = switchAccessLabels(name)
		Expect(approverClient.Update(ctx, role)).To(Satisfy(refusedByPolicy), "keeping it on a Role")

		Expect(k8sClient.Delete(ctx, sw)).To(Succeed())
		Expect(access.Revoke(ctx, name, "")).To(Succeed())
		Expect(k8sClient.Delete(ctx, lease)).To(Succeed())
	})

	It("classifies switch requests into the switch flow schema", func() {
		fs := &flowcontrolv1.FlowSchema{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "sonic-operator-switches"}, fs)).To(Succeed())
		for _, c := range []struct {
			name string
			gen  int64
		}{{"access-a", 2}, {"access-a", 1}} { // enrolled and revoked
			_, rc := switchClient(c.name, getSwitch(c.name).UID, c.gen)
			httpClient, err := rest.HTTPClientFor(rc)
			Expect(err).NotTo(HaveOccurred())
			url := fmt.Sprintf("%s/apis/%s/namespaces/%s/switchconfigs/%s", strings.TrimSuffix(rc.Host, "/"), api.GroupVersion.String(), api.SwitchConfigNamespace, c.name)
			Eventually(func(g Gomega) {
				resp, err := httpClient.Get(url)
				g.Expect(err).NotTo(HaveOccurred())
				_ = resp.Body.Close()
				g.Expect(resp.Header.Get("X-Kubernetes-PF-FlowSchema-UID")).To(Equal(string(fs.UID)))
			}).Should(Succeed())
		}
	})
})
