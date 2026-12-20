// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	"sigs.k8s.io/controller-runtime/pkg/event"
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
				// Other specs load the same file; the policy may be there already.
				Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, policy))).To(Succeed())
				policies++
			case "ValidatingAdmissionPolicyBinding":
				policyBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
				Expect(yaml.UnmarshalStrict([]byte(part), policyBinding)).To(Succeed())
				Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, policyBinding))).To(Succeed())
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
	// binding returns the switch's one RoleBinding, of whatever identity,
	// found by its per-switch label; NotFound if there is none.
	binding := func(name string) (*rbacv1.RoleBinding, error) {
		list := &rbacv1.RoleBindingList{}
		if err := k8sClient.List(ctx, list, client.InNamespace(api.SwitchConfigNamespace), client.MatchingLabels{switchAccessLabelSwitch: name}); err != nil {
			return nil, err
		}
		switch len(list.Items) {
		case 0:
			return nil, apierrors.NewNotFound(rbacv1.Resource("rolebindings"), name)
		case 1:
			return &list.Items[0], nil
		}
		return nil, fmt.Errorf("switch %s has %d RoleBindings", name, len(list.Items))
	}
	// accessLeft lists the Roles, RoleBindings, ClusterRoles and
	// ClusterRoleBindings that carry the switch's label.
	accessLeft := func(name string) []string {
		GinkgoHelper()
		var out []string
		sel := client.MatchingLabels{switchAccessLabelSwitch: name}
		for _, k := range []accessKind{kindRoleBinding, kindClusterRoleBinding, kindRole, kindClusterRole} {
			objs, err := k.list(ctx, k8sClient, sel)
			Expect(err).NotTo(HaveOccurred())
			for _, o := range objs {
				out = append(out, k.kind+" "+o.GetName())
			}
		}
		return out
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
		aIdentity := api.SwitchIdentityUsername(a.name, getSwitch(a.name).UID, 1)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: SwitchRoleName(aIdentity)}, role)).To(Succeed())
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
			for _, name := range []string{"approver-escape", enrollment.RenewalCSRName("access-a"), SwitchRenewalRoleName(a1)} {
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
		x1 := SwitchRenewalRoleName("switch:access-x:000000000000:1")
		for _, cr := range []*rbacv1.ClusterRole{
			{ObjectMeta: metav1.ObjectMeta{Name: "approver-escape"}, Rules: []rbacv1.PolicyRule{renewalRule}},
			// The name of an earlier release, with the right rule: never
			// written again.
			{ObjectMeta: metav1.ObjectMeta{Name: enrollment.RenewalCSRName("access-x")}, Rules: []rbacv1.PolicyRule{renewalRule}},
			// Another switch's renewal request.
			{ObjectMeta: metav1.ObjectMeta{Name: x1}, Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{certificatesv1.GroupName}, Resources: []string{"certificatesigningrequests"},
				ResourceNames: []string{enrollment.RenewalCSRName("access-a")}, Verbs: []string{"get"},
			}}},
			// A malformed tag or generation.
			{ObjectMeta: metav1.ObjectMeta{Name: SwitchRenewalRoleName("switch:access-x:00000000000g:1")}, Rules: []rbacv1.PolicyRule{renewalRule}},
			{ObjectMeta: metav1.ObjectMeta{Name: SwitchRenewalRoleName("switch:access-x:000000000000:01")}, Rules: []rbacv1.PolicyRule{renewalRule}},
			{ObjectMeta: metav1.ObjectMeta{Name: x1}, Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{certificatesv1.GroupName}, Resources: []string{"signers"},
				ResourceNames: []string{certificatesv1.KubeAPIServerClientSignerName}, Verbs: []string{"approve"},
			}}},
			{ObjectMeta: metav1.ObjectMeta{Name: x1}, Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{certificatesv1.GroupName}, Resources: []string{"certificatesigningrequests"}, Verbs: []string{"get"},
			}}},
			{ObjectMeta: metav1.ObjectMeta{Name: x1,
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
		grantX := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: x1}, Rules: []rbacv1.PolicyRule{renewalRule}}
		Expect(k8sClient.Create(ctx, grantX)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, grantX)).To(Succeed()) })
		Expect(approverClient.Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: x1},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: x1},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: a1}},
		})).To(Satisfy(refusedByPolicy))
		// What the controller writes passes: the switch's grant exists.
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: SwitchRenewalRoleName(a1)}, &rbacv1.ClusterRoleBinding{})).To(Succeed())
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
		// objMeta is the metadata of a per-switch object of switch sw.
		objMeta := func(objName, sw string) metav1.ObjectMeta {
			return metav1.ObjectMeta{Name: objName, Namespace: ns, Labels: labels(sw), OwnerReferences: owner(sw)}
		}
		xUser := rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "switch:access-x:000000000000:1"}
		xName := SwitchRoleName(xUser.Name)
		binding := func(name string, ref rbacv1.RoleRef, subjects ...rbacv1.Subject) *rbacv1.RoleBinding {
			sw := parseAccessName(name, true)
			return &rbacv1.RoleBinding{ObjectMeta: objMeta(name, sw), RoleRef: ref, Subjects: subjects}
		}
		roleRef := func(name string) rbacv1.RoleRef {
			return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}
		}

		// It cannot bind its own Role, which reads every Secret, to the switch
		// group, to another subject, or under a per-switch name; nor a
		// per-switch Role to anyone but that switch.
		xRole := &rbacv1.Role{ObjectMeta: objMeta(xName, "access-x"), Rules: switchRules("access-x")}
		Expect(k8sClient.Create(ctx, xRole)).To(Succeed())
		x2Name := SwitchRoleName("switch:access-x:000000000000:2")
		x2Role := &rbacv1.Role{ObjectMeta: objMeta(x2Name, "access-x"), Rules: switchRules("access-x")}
		Expect(k8sClient.Create(ctx, x2Role)).To(Succeed())
		legacyRole := &rbacv1.Role{ObjectMeta: objMeta("access-x", "access-x"), Rules: switchRules("access-x")}
		Expect(k8sClient.Create(ctx, legacyRole)).To(Succeed())
		for _, rb := range []*rbacv1.RoleBinding{
			binding(xName, roleRef(approverRole), rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: api.SwitchIdentityGroup}),
			binding(xName, roleRef(approverRole), xUser),
			binding(xName, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: approverUser + "-sonic-operator-csr-approver"}, xUser),
			binding(xName, roleRef(xName), rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: api.SwitchIdentityGroup}),
			binding(xName, roleRef(xName), rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "default", Namespace: ns}),
			binding(xName, roleRef(xName), rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "switch:access-a:000000000000:1"}),
			binding(xName, roleRef(xName), xUser, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: managerUser}),
			// Another identity of the same switch than the one in its name,
			// or the role of another identity.
			binding(xName, roleRef(xName), rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "switch:access-x:000000000000:2"}),
			binding(xName, roleRef(x2Name), xUser),
			// The names of an earlier release, which the approver no longer
			// writes, in the old shape.
			binding("access-x", roleRef("access-x"), xUser),
		} {
			Expect(approverClient.Create(ctx, rb)).To(Satisfy(refusedByPolicy), "%+v", rb)
		}
		Expect(k8sClient.Delete(ctx, xRole)).To(Succeed())
		Expect(k8sClient.Delete(ctx, x2Role)).To(Succeed())
		Expect(k8sClient.Delete(ctx, legacyRole)).To(Succeed())
		// It cannot write a Role with other rules than the per-switch ones,
		// even ones it holds.
		broader := switchRules("access-x")
		broader[2].ResourceNames = nil
		otherSwitch := switchRules("access-x")
		otherSwitch[0].ResourceNames = []string{"access-a"}
		for _, rules := range [][]rbacv1.PolicyRule{
			broader, otherSwitch, switchRules("access-x")[:5],
			{{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get", "list", "watch"}}},
			// The rules of the Role's own name instead of the switch's.
			switchRules(xName),
		} {
			Expect(approverClient.Create(ctx, &rbacv1.Role{ObjectMeta: objMeta(xName, "access-x"), Rules: rules})).To(Satisfy(refusedByPolicy), "%+v", rules)
		}
		// Nor a Role under the name of an earlier release, or a malformed
		// per-identity name.
		for _, n := range []string{"access-x", "sonic-switch:access-x:000000000000:0", "sonic-switch:access-x:000000000000", "sonic-switch:access-x:00000000000:1", "sonic-switch:access-x:x:000000000000:1"} {
			sw := parseAccessName(n, true)
			if sw == "" {
				sw = "access-x"
			}
			Expect(approverClient.Create(ctx, &rbacv1.Role{ObjectMeta: objMeta(n, sw), Rules: switchRules(sw)})).To(Satisfy(refusedByPolicy), n)
		}
		// Exactly the per-switch Role passes.
		good := &rbacv1.Role{ObjectMeta: objMeta(xName, "access-x"), Rules: switchRules("access-x")}
		Expect(approverClient.Create(ctx, good)).To(Succeed())
		Expect(approverClient.Delete(ctx, good)).To(Succeed())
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
		yName := SwitchRoleName("switch:access-y:000000000000:1")
		other := binding(yName, roleRef(yName), rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "switch:access-y:000000000000:1"})
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		Expect(approverClient.Delete(ctx, other)).To(Succeed())
		// And one under the name of an earlier release.
		legacy := binding("access-y", roleRef("access-y"), rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "switch:access-y:000000000000:1"})
		Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
		Expect(approverClient.Delete(ctx, legacy)).To(Succeed())
	})

	It("lets the approver set only the labels, owner and no annotations or finalizers on the objects it writes", func() {
		refusedByPolicy := func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "sonic-operator-csr-approver-rbac")
		}
		const name = "access-x"
		ns := api.SwitchConfigNamespace
		user := "switch:" + name + ":000000000000:1"
		renewal, roleName := SwitchRenewalRoleName(user), SwitchRoleName(user)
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
				&rbacv1.Role{ObjectMeta: meta(roleName, ns), Rules: switchRules(name)},
				&rbacv1.RoleBinding{ObjectMeta: meta(roleName, ns),
					RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: roleName},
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
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: SwitchRenewalRoleName(a1)}, cr)).To(Succeed())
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
		Expect(accessLeft(f.name)).To(BeEmpty())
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

	// kubermatic-labs/sonic-operator#125: the approver records the enrolled
	// generation and writes the access before it approves. If it stops in
	// between and the request is denied afterwards, the Switch no longer
	// shows an enrolled generation for which no certificate was issued.
	It("takes back an enrolled generation whose request is denied after the approver stopped before approving it", func() {
		// stopsBeforeApproval is the approver until a restart: it records
		// the generation and writes the access, and is gone before its
		// approval reaches kube-apiserver.
		stopsBeforeApproval := *approver
		stopsBeforeApproval.Client = interceptor.NewClient(approverClient, interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if sub == "approval" {
					return apierrors.NewServiceUnavailable("the approver stopped")
				}
				return c.SubResource(sub).Update(ctx, obj, opts...)
			},
		})

		// Approved after the restart: the marker goes, the generation stays.
		a := newSwitch("access-restart-approved", "192.0.2.39", "")
		name := enroll(a)
		_, err := stopsBeforeApproval.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).To(HaveOccurred())
		sw := getSwitch(a.name)
		Expect(sw.Status.EnrolledProvisioningGeneration).To(BeEquivalentTo(1))
		Expect(sw.Status.PendingEnrollmentGrant).NotTo(BeNil())
		Expect(sw.Status.PendingEnrollmentGrant.CertificateSigningRequest).To(Equal(name))
		reconcileCSR(name)
		Expect(conditionTypes(getCSR(name))).To(ConsistOf(certificatesv1.CertificateApproved))
		sw = getSwitch(a.name)
		Expect(sw.Status.EnrolledProvisioningGeneration).To(BeEquivalentTo(1))
		Expect(sw.Status.PendingEnrollmentGrant).To(BeNil())
		_, err = binding(a.name)
		Expect(err).NotTo(HaveOccurred())

		// Denied after the restart (its window was replaced meanwhile): the
		// generation is set back and the access written for it removed.
		d := newSwitch("access-restart-denied", "192.0.2.40", "")
		name = enroll(d)
		_, err = stopsBeforeApproval.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).To(HaveOccurred())
		Expect(getSwitch(d.name).Status.EnrolledProvisioningGeneration).To(BeEquivalentTo(1))
		_, err = binding(d.name)
		Expect(err).NotTo(HaveOccurred())
		sw = getSwitch(d.name)
		sw.Spec.Enrollment = &api.SwitchEnrollment{ReopenWindow: "again"}
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		now = now.Add(time.Minute)
		_, err = windows.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: d.name}})
		Expect(err).NotTo(HaveOccurred())
		reconcileCSR(name)
		Expect(conditionTypes(getCSR(name))).To(ConsistOf(certificatesv1.CertificateDenied))
		sw = getSwitch(d.name)
		Expect(sw.Status.EnrolledProvisioningGeneration).To(BeZero())
		Expect(sw.Status.PendingEnrollmentGrant).To(BeNil())
		Expect(accessLeft(d.name)).To(BeEmpty())
		Expect(recorder.has(d.name, "EnrollmentGrantWithdrawn")).To(BeTrue())
	})

	// stoppedBeforeApproval returns the approver until a restart: it records
	// the generation and writes the access, and is gone before its approval
	// reaches kube-apiserver. Only requests of switch only fail that way if
	// only is set.
	stoppedBeforeApproval := func(c client.WithWatch, only string) *CSRApproverReconciler {
		r := *approver
		r.Client = interceptor.NewClient(c, interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if sub == "approval" && (only == "" || obj.GetAnnotations()[enrollment.CSRAnnotationSwitch] == only) {
					return apierrors.NewServiceUnavailable("the approver stopped")
				}
				return c.SubResource(sub).Update(ctx, obj, opts...)
			},
		})
		return &r
	}
	// decide adds a condition to a request as someone other than the
	// approver: Approved and Denied through the approval subresource, as
	// kubectl certificate does, Failed through status, as a signer does.
	decide := func(name string, t certificatesv1.RequestConditionType) {
		GinkgoHelper()
		csr := getCSR(name)
		csr.Status.Conditions = append(csr.Status.Conditions, certificatesv1.CertificateSigningRequestCondition{
			Type: t, Status: corev1.ConditionTrue, Reason: "SomeoneElse", LastUpdateTime: metav1.Now(),
		})
		if t == certificatesv1.CertificateFailed {
			Expect(k8sClient.Status().Update(ctx, csr)).To(Succeed())
			return
		}
		Expect(k8sClient.SubResource("approval").Update(ctx, csr)).To(Succeed())
	}
	// issue writes a certificate to an approved request, as the signer does.
	// envtest has no signer.
	issue := func(name string) {
		GinkgoHelper()
		csr := getCSR(name)
		csr.Status.Certificate = cfg.CAData
		Expect(k8sClient.Status().Update(ctx, csr)).To(Succeed())
	}
	// grantedNotApproved enrolls s through an approver that stops before its
	// approval, and returns the request the grant marker names.
	grantedNotApproved := func(s *fakeSwitch) string {
		GinkgoHelper()
		name := enroll(s)
		_, err := stoppedBeforeApproval(approverClient, "").Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).To(HaveOccurred())
		sw := getSwitch(s.name)
		Expect(sw.Status.EnrolledProvisioningGeneration).To(BeEquivalentTo(1))
		Expect(sw.Status.PendingEnrollmentGrant).To(HaveField("CertificateSigningRequest", name))
		return name
	}
	reopen := func(name, token string) {
		GinkgoHelper()
		sw := getSwitch(name)
		sw.Spec.Enrollment = &api.SwitchEnrollment{ReopenWindow: token}
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		now = now.Add(time.Minute)
		_, err := windows.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).NotTo(HaveOccurred())
	}

	// kubermatic-labs/sonic-operator#182, item 1: a request whose approval
	// landed but whose marker was not removed, and which then fails the
	// checks, must not leave the marker for a later request of the same
	// generation, whose denial would take back the access the approved
	// request's certificate uses.
	It("removes the grant marker of an approved request that fails the checks, so a later request's denial keeps its access", func() {
		s := newSwitch("access-stale-marker", "192.0.2.171", "")
		first := grantedNotApproved(s)
		// The approval reached kube-apiserver, the marker's removal did not.
		decide(first, certificatesv1.CertificateApproved)
		// The window moves before the approver sees the approval.
		reopen(s.name, "again")
		reconcileCSR(first)
		sw := getSwitch(s.name)
		Expect(sw.Status.EnrolledProvisioningGeneration).To(BeEquivalentTo(1))
		Expect(sw.Status.PendingEnrollmentGrant).To(BeNil())

		// A later request of the same generation is granted, and the approver
		// stops before approving it again ...
		second := enroll(s)
		Expect(second).NotTo(Equal(first))
		_, err := stoppedBeforeApproval(approverClient, "").Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: second}})
		Expect(err).To(HaveOccurred())
		// ... then it is denied: the first request's certificate keeps its
		// generation and access.
		reopen(s.name, "once-more")
		reconcileCSR(second)
		Expect(conditionTypes(getCSR(second))).To(ConsistOf(certificatesv1.CertificateDenied))
		sw = getSwitch(s.name)
		Expect(sw.Status.EnrolledProvisioningGeneration).To(BeEquivalentTo(1))
		Expect(sw.Status.PendingEnrollmentGrant).To(BeNil())
		rb, err := binding(s.name)
		Expect(err).NotTo(HaveOccurred())
		Expect(rb.Subjects).To(ConsistOf(HaveField("Name", api.SwitchIdentityUsername(s.name, sw.UID, 1))))
		Expect(recorder.has(s.name, "EnrollmentGrantWithdrawn")).To(BeFalse())
	})

	// kubermatic-labs/sonic-operator#182, item 2: a grant recorded for a
	// request that someone else denies, or that fails, before the approver
	// approved it is taken back too; one whose request was approved is not.
	It("takes back a grant whose request someone else denied or that failed before the approver approved it", func() {
		for _, c := range []struct {
			name, addr string
			decide     []certificatesv1.RequestConditionType
		}{
			{"access-denied-elsewhere", "192.0.2.172", []certificatesv1.RequestConditionType{certificatesv1.CertificateDenied}},
			{"access-failed", "192.0.2.173", []certificatesv1.RequestConditionType{certificatesv1.CertificateFailed}},
		} {
			s := newSwitch(c.name, c.addr, "")
			name := grantedNotApproved(s)
			for _, t := range c.decide {
				decide(name, t)
			}
			reconcileCSR(name)
			sw := getSwitch(s.name)
			Expect(sw.Status.EnrolledProvisioningGeneration).To(BeZero(), c.name)
			Expect(sw.Status.PendingEnrollmentGrant).To(BeNil(), c.name)
			Expect(accessLeft(s.name)).To(BeEmpty(), c.name)
			Expect(recorder.has(s.name, "EnrollmentGrantWithdrawn")).To(BeTrue(), c.name)
		}

		// Approved, then failed by the signer: no certificate was issued, so
		// the grant is taken back as well (kubermatic-labs/sonic-operator#196,
		// item 1).
		s := newSwitch("access-approved-failed", "192.0.2.174", "")
		name := grantedNotApproved(s)
		decide(name, certificatesv1.CertificateApproved)
		decide(name, certificatesv1.CertificateFailed)
		reconcileCSR(name)
		sw := getSwitch(s.name)
		Expect(sw.Status.EnrolledProvisioningGeneration).To(BeZero())
		Expect(sw.Status.PendingEnrollmentGrant).To(BeNil())
		Expect(accessLeft(s.name)).To(BeEmpty())
		Expect(recorder.has(s.name, "EnrollmentGrantWithdrawn")).To(BeTrue())
	})

	It("takes back a grant whose request is deleted before the approver approved it, and keeps one whose request was approved", func() {
		// The running approver: the request's last state reaches it only
		// through the watch. Its approvals of this switch's request never
		// land.
		mgr, err := ctrl.NewManager(approverConfig, ctrl.Options{
			Scheme:     scheme.Scheme,
			Metrics:    metricsserver.Options{BindAddress: "0"},
			Controller: ctrlconfig.Controller{SkipNameValidation: ptr.To(true)},
		})
		Expect(err).NotTo(HaveOccurred())
		d := newSwitch("access-deleted", "192.0.2.175", "")
		running := stoppedBeforeApproval(approverClient, d.name)
		running.APIReader = approverClient
		Expect(running.SetupWithManager(mgr)).To(Succeed())
		mgrCtx, stop := context.WithCancel(ctx)
		defer stop()
		go func() {
			defer GinkgoRecover()
			Expect(mgr.Start(mgrCtx)).To(Succeed())
		}()

		name := enroll(d)
		Eventually(func() *api.PendingEnrollmentGrant { return getSwitch(d.name).Status.PendingEnrollmentGrant }).
			WithTimeout(time.Minute).Should(HaveField("CertificateSigningRequest", name))
		Expect(getSwitch(d.name).Status.EnrolledProvisioningGeneration).To(BeEquivalentTo(1))
		Expect(k8sClient.Delete(ctx, getCSR(name))).To(Succeed())
		Eventually(func() int64 { return getSwitch(d.name).Status.EnrolledProvisioningGeneration }).WithTimeout(time.Minute).Should(BeZero())
		Expect(getSwitch(d.name).Status.PendingEnrollmentGrant).To(BeNil())
		Eventually(func() []string { return accessLeft(d.name) }).WithTimeout(time.Minute).Should(BeEmpty())
		Expect(recorder.has(d.name, "EnrollmentGrantWithdrawn")).To(BeTrue())
		stop()

		// Issued before it was deleted, while the marker still named it: its
		// certificate is in use, so only the marker goes.
		tracking := stoppedBeforeApproval(approverClient, "")
		tracking.deleted = newDeletedEnrollments()
		a := newSwitch("access-approved-deleted", "192.0.2.176", "")
		name = grantedNotApproved(a)
		decide(name, certificatesv1.CertificateApproved)
		issue(name)
		final := getCSR(name)
		Expect(k8sClient.Delete(ctx, final)).To(Succeed())
		Expect(tracking.recordDeletion().Delete(event.DeleteEvent{Object: final})).To(BeTrue())
		_, err = tracking.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		sw := getSwitch(a.name)
		Expect(sw.Status.EnrolledProvisioningGeneration).To(BeEquivalentTo(1))
		Expect(sw.Status.PendingEnrollmentGrant).To(BeNil())
		_, err = binding(a.name)
		Expect(err).NotTo(HaveOccurred())
		Expect(recorder.has(a.name, "EnrollmentGrantWithdrawn")).To(BeFalse())

		// Approved, but deleted before the signer issued a certificate: none
		// will ever be issued, so the grant is taken back
		// (kubermatic-labs/sonic-operator#196, item 1).
		u := newSwitch("access-approved-unissued-deleted", "198.51.100.130", "")
		name = grantedNotApproved(u)
		decide(name, certificatesv1.CertificateApproved)
		final = getCSR(name)
		Expect(k8sClient.Delete(ctx, final)).To(Succeed())
		Expect(tracking.recordDeletion().Delete(event.DeleteEvent{Object: final})).To(BeTrue())
		_, err = tracking.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		sw = getSwitch(u.name)
		Expect(sw.Status.EnrolledProvisioningGeneration).To(BeZero())
		Expect(sw.Status.PendingEnrollmentGrant).To(BeNil())
		Expect(accessLeft(u.name)).To(BeEmpty())
		Expect(recorder.has(u.name, "EnrollmentGrantWithdrawn")).To(BeTrue())
	})

	// keepsGrant checks that switch s is still enrolled at generation 1 with
	// its access, and that nothing was taken back.
	keepsGrant := func(s *fakeSwitch, desc string) {
		GinkgoHelper()
		sw := getSwitch(s.name)
		Expect(sw.Status.EnrolledProvisioningGeneration).To(BeEquivalentTo(1), desc)
		Expect(sw.Status.PendingEnrollmentGrant).To(BeNil(), desc)
		rb, err := binding(s.name)
		Expect(err).NotTo(HaveOccurred(), desc)
		Expect(rb.Subjects).To(ConsistOf(HaveField("Name", api.SwitchIdentityUsername(s.name, sw.UID, 1))), desc)
		Expect(recorder.has(s.name, "EnrollmentGrantWithdrawn")).To(BeFalse(), desc)
	}

	// kubermatic-labs/sonic-operator#191, item 1: the marker names R0, which
	// the approver granted but never approved. R1, of the same switch and
	// generation, is approved by someone else and then fails the checks.
	// R1's certificate uses the generation recorded for R0, so R0's later
	// denial must not take it back. kubermatic-labs/sonic-operator#196,
	// item 1: if the signer fails R1 instead, no certificate is issued for
	// it, so R0's marker stays and R0's denial takes the generation back.
	It("clears another request's grant marker of the generation when an approved request fails the checks, and keeps it when the signer failed it", func() {
		for _, c := range []struct {
			name, addr string
			failed     bool
		}{
			{"access-gen-marker-checks", "192.0.2.177", false},
			{"access-gen-marker-failed", "192.0.2.178", true},
		} {
			s := newSwitch(c.name, c.addr, "")
			r0 := grantedNotApproved(s)
			reopen(s.name, "again")
			r1 := enroll(s)
			Expect(r1).NotTo(Equal(r0), c.name)
			decide(r1, certificatesv1.CertificateApproved)
			if c.failed {
				decide(r1, certificatesv1.CertificateFailed)
			} else {
				// The window moves, so R1 fails the checks.
				reopen(s.name, "once-more")
			}
			reconcileCSR(r1)
			if c.failed {
				Expect(getSwitch(s.name).Status.PendingEnrollmentGrant).To(HaveField("CertificateSigningRequest", r0), c.name)
			} else {
				Expect(getSwitch(s.name).Status.PendingEnrollmentGrant).To(BeNil(), c.name)
			}

			// R0 is denied by someone else while still unapproved.
			decide(r0, certificatesv1.CertificateDenied)
			reconcileCSR(r0)
			if !c.failed {
				keepsGrant(s, c.name)
				continue
			}
			sw := getSwitch(s.name)
			Expect(sw.Status.EnrolledProvisioningGeneration).To(BeZero(), c.name)
			Expect(sw.Status.PendingEnrollmentGrant).To(BeNil(), c.name)
			Expect(accessLeft(s.name)).To(BeEmpty(), c.name)
			Expect(recorder.has(s.name, "EnrollmentGrantWithdrawn")).To(BeTrue(), c.name)
		}
	})

	// kubermatic-labs/sonic-operator#191, item 2: R1 was approved, but its
	// marker was not cleared. Granting R2 of the same generation must clear
	// the marker instead of moving it to R2, or R2's denial would take back
	// the access R1's certificate uses.
	It("clears instead of moving a grant marker that names an approved request when a later request of the generation is granted", func() {
		s := newSwitch("access-marker-approved", "192.0.2.179", "")
		r1 := grantedNotApproved(s)
		decide(r1, certificatesv1.CertificateApproved)

		reopen(s.name, "again")
		r2 := enroll(s)
		Expect(r2).NotTo(Equal(r1))
		_, err := stoppedBeforeApproval(approverClient, "").Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: r2}})
		Expect(err).To(HaveOccurred())
		Expect(getSwitch(s.name).Status.PendingEnrollmentGrant).To(BeNil())

		// R2 is denied by someone else before it is approved.
		decide(r2, certificatesv1.CertificateDenied)
		reconcileCSR(r2)
		keepsGrant(s, s.name)
	})

	// kubermatic-labs/sonic-operator#196, item 3: R1's marker was never
	// cleared, and R1 is gone, with the approver's record of its deletion
	// (a restart). A certificate may have been issued for R1, so granting R2
	// of the same generation clears the marker instead of moving it to R2,
	// whose denial would otherwise take back the access R1's certificate uses.
	It("clears instead of moving a grant marker that names a request that no longer exists", func() {
		s := newSwitch("access-marker-gone", "198.51.100.131", "")
		r1 := grantedNotApproved(s)
		decide(r1, certificatesv1.CertificateApproved)
		issue(r1)
		Expect(k8sClient.Delete(ctx, getCSR(r1))).To(Succeed())

		reopen(s.name, "again")
		r2 := enroll(s)
		Expect(r2).NotTo(Equal(r1))
		_, err := stoppedBeforeApproval(approverClient, "").Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: r2}})
		Expect(err).To(HaveOccurred())
		Expect(getSwitch(s.name).Status.PendingEnrollmentGrant).To(BeNil())
		Expect(recorder.has(s.name, "EnrollmentGrantMarkerCleared")).To(BeTrue(), "clearing the marker of a gone request is not reported")

		decide(r2, certificatesv1.CertificateDenied)
		reconcileCSR(r2)
		keepsGrant(s, s.name)
	})

	// kubermatic-labs/sonic-operator#196 (review N3): the marker names R0. R1
	// of the same generation is approved and issued; then R0 is approved and
	// failed by the signer, and R0 is reconciled before R1. R0 never got a
	// certificate, but R1's certificate uses the recorded generation: only the
	// marker goes.
	It("does not take back a grant that another issued request of the generation uses", func() {
		s := newSwitch("access-other-issued", "198.51.100.133", "")
		r0 := grantedNotApproved(s)
		reopen(s.name, "again")
		r1 := enroll(s)
		Expect(r1).NotTo(Equal(r0))
		decide(r1, certificatesv1.CertificateApproved)
		issue(r1)
		decide(r0, certificatesv1.CertificateApproved)
		decide(r0, certificatesv1.CertificateFailed)
		reconcileCSR(r0)
		keepsGrant(s, s.name)
	})

	// kubermatic-labs/sonic-operator#208, item 1: the approver is down for
	// more than an hour. R1, of the generation R0's marker was recorded for,
	// is approved and issued, then removed by kube's CSR cleaner; the switch
	// renews with R1's certificate. When R0 is denied at last, the renewal
	// request shows that a certificate of the generation is in use: only the
	// marker goes, whatever the renewal's state.
	It("does not take back a grant whose generation a renewal request of the switch shows in use, after a long approver outage", func() {
		for _, c := range []struct {
			name, addr string
			issued     bool
		}{
			{"access-outage-renewing", "198.51.100.134", false},
			{"access-outage-renewed", "198.51.100.135", true},
		} {
			s := newSwitch(c.name, c.addr, "")
			r0 := grantedNotApproved(s)
			reopen(s.name, "again")
			r1 := enroll(s)
			Expect(r1).NotTo(Equal(r0), c.name)
			decide(r1, certificatesv1.CertificateApproved)
			issue(r1)
			// The cleaner removes R1 while the approver is down: no record of
			// its deletion.
			Expect(k8sClient.Delete(ctx, getCSR(r1))).To(Succeed(), c.name)

			uid := getSwitch(s.name).UID
			sc, _ := switchClient(s.name, uid, 1)
			renewal := createRenewal(sc, enrollment.RenewalCSRName(s.name), api.SwitchIdentityUsername(s.name, uid, 1), api.SwitchIdentityGroup)
			if c.issued {
				decide(renewal, certificatesv1.CertificateApproved)
				issue(renewal)
			}

			// The approver is back; R0's window was replaced, so it is denied.
			reopen(s.name, "once-more")
			reconcileCSR(r0)
			Expect(conditionTypes(getCSR(r0))).To(ConsistOf(certificatesv1.CertificateDenied), c.name)
			keepsGrant(s, c.name)
			Expect(k8sClient.Delete(ctx, getCSR(renewal))).To(Succeed(), c.name)
		}

		// A renewal request of another generation, or of an earlier Switch
		// of the same name, shows nothing about this one: the grant is taken
		// back.
		s := newSwitch("access-outage-other-identity", "198.51.100.136", "")
		r0 := grantedNotApproved(s)
		uid := getSwitch(s.name).UID
		sc, _ := switchClient(s.name, uid, 2)
		renewal := createRenewal(sc, enrollment.RenewalCSRName(s.name), api.SwitchIdentityUsername(s.name, uid, 2), api.SwitchIdentityGroup)
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, &certificatesv1.CertificateSigningRequest{ObjectMeta: metav1.ObjectMeta{Name: renewal}})
		})
		reopen(s.name, "again")
		reconcileCSR(r0)
		sw := getSwitch(s.name)
		Expect(sw.Status.EnrolledProvisioningGeneration).To(BeZero())
		Expect(sw.Status.PendingEnrollmentGrant).To(BeNil())
		Expect(accessLeft(s.name)).To(BeEmpty())
		Expect(recorder.has(s.name, "EnrollmentGrantWithdrawn")).To(BeTrue())
	})

	// kubermatic-labs/sonic-operator#208, item 2: R1 of the generation is
	// approved and issued in the moment between the approver's uncached list
	// and its status patch that takes the generation back. The approver lists
	// again after the patch and restores the generation before it removes any
	// access.
	It("restores a generation it took back when another request of it was issued meanwhile", func() {
		s := newSwitch("access-withdraw-race", "198.51.100.137", "")
		r0 := grantedNotApproved(s)
		reopen(s.name, "again")
		r1 := enroll(s)
		Expect(r1).NotTo(Equal(r0))

		racing := *approver
		var once sync.Once
		racing.Client = interceptor.NewClient(approverClient, interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if err := c.SubResource(sub).Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				if sw, ok := obj.(*api.Switch); ok && sub == "status" && sw.Name == s.name && sw.Status.EnrolledProvisioningGeneration == 0 {
					once.Do(func() {
						decide(r1, certificatesv1.CertificateApproved)
						issue(r1)
					})
				}
				return nil
			},
		})
		reopen(s.name, "once-more")
		_, err := racing.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: r0}})
		Expect(err).NotTo(HaveOccurred())
		Expect(conditionTypes(getCSR(r0))).To(ConsistOf(certificatesv1.CertificateDenied))
		keepsGrant(s, s.name)
		Expect(recorder.has(s.name, "EnrollmentGrantRestored")).To(BeTrue())
	})

	// kubermatic-labs/sonic-operator#208 (review of PR 216): once the
	// withdrawal is written the marker is gone, so a retry of the reconcile
	// would not check again. The re-check is retried inline; if it keeps
	// failing, the withdrawal stands and a warning names the manual step.
	It("retries the re-check after a withdrawal inline, and reports it when it keeps failing", func() {
		for _, c := range []struct {
			name, addr string
			// failures is how many re-check lists fail; -1 for all.
			failures int32
		}{
			{"access-recheck-retried", "198.51.100.138", 2},
			{"access-recheck-failed", "198.51.100.139", -1},
		} {
			s := newSwitch(c.name, c.addr, "")
			r0 := grantedNotApproved(s)
			reopen(s.name, "again")
			r1 := enroll(s)
			Expect(r1).NotTo(Equal(r0), c.name)

			checking := *approver
			var withdrawn atomic.Bool
			var failed atomic.Int32
			checking.Client = interceptor.NewClient(approverClient, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, cl client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if err := cl.SubResource(sub).Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					if sw, ok := obj.(*api.Switch); ok && sub == "status" && sw.Name == s.name && sw.Status.EnrolledProvisioningGeneration == 0 &&
						withdrawn.CompareAndSwap(false, true) {
						// R1 is issued between the list and the patch.
						decide(r1, certificatesv1.CertificateApproved)
						issue(r1)
					}
					return nil
				},
			})
			checking.APIReader = interceptor.NewClient(approverClient, interceptor.Funcs{
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*certificatesv1.CertificateSigningRequestList); ok && withdrawn.Load() &&
						(c.failures < 0 || failed.Load() < c.failures) {
						failed.Add(1)
						return apierrors.NewServiceUnavailable("kube-apiserver is unavailable")
					}
					return cl.List(ctx, list, opts...)
				},
			})
			reopen(s.name, "once-more")
			_, err := checking.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: r0}})
			Expect(err).NotTo(HaveOccurred(), c.name)
			Expect(conditionTypes(getCSR(r0))).To(ConsistOf(certificatesv1.CertificateDenied), c.name)
			if c.failures >= 0 {
				Expect(failed.Load()).To(Equal(c.failures), c.name)
				keepsGrant(s, c.name)
				Expect(recorder.has(s.name, "EnrollmentGrantRestored")).To(BeTrue(), c.name)
				Expect(recorder.has(s.name, "EnrollmentGrantRecheckFailed")).To(BeFalse(), c.name)
				continue
			}
			Expect(failed.Load()).To(BeNumerically(">", 1), c.name)
			sw := getSwitch(s.name)
			Expect(sw.Status.EnrolledProvisioningGeneration).To(BeZero(), c.name)
			Expect(sw.Status.PendingEnrollmentGrant).To(BeNil(), c.name)
			Expect(recorder.has(s.name, "EnrollmentGrantRecheckFailed")).To(BeTrue(), c.name)
			Expect(recorder.notes(s.name, "EnrollmentGrantRecheckFailed")).To(ContainElement(ContainSubstring("spec.enrollment.reopenWindow")), c.name)
			Expect(recorder.has(s.name, "EnrollmentGrantWithdrawn")).To(BeTrue(), c.name)
		}
	})

	// kubermatic-labs/sonic-operator#196, item 1: a marked request that was
	// approved and then failed by the signer has no certificate, so a later
	// request of the generation takes the marker over, and its denial takes
	// the generation back.
	It("moves a grant marker that names an approved request the signer failed", func() {
		s := newSwitch("access-marker-failed", "198.51.100.132", "")
		r1 := grantedNotApproved(s)
		decide(r1, certificatesv1.CertificateApproved)
		decide(r1, certificatesv1.CertificateFailed)

		reopen(s.name, "again")
		r2 := enroll(s)
		Expect(r2).NotTo(Equal(r1))
		_, err := stoppedBeforeApproval(approverClient, "").Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: r2}})
		Expect(err).To(HaveOccurred())
		Expect(getSwitch(s.name).Status.PendingEnrollmentGrant).To(HaveField("CertificateSigningRequest", r2))

		decide(r2, certificatesv1.CertificateDenied)
		reconcileCSR(r2)
		sw := getSwitch(s.name)
		Expect(sw.Status.EnrolledProvisioningGeneration).To(BeZero())
		Expect(sw.Status.PendingEnrollmentGrant).To(BeNil())
		Expect(accessLeft(s.name)).To(BeEmpty())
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
		Expect(accessLeft("access-b")).To(BeEmpty())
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

	It("replaces its own binding whose labels someone removed, and does not write the switch's access over a binding that is not the switch's", func() {
		sw := getSwitch("access-manual")
		current := api.SwitchIdentityUsername(sw.Name, sw.UID, sw.Spec.ProvisioningGeneration)
		// The switch's own binding, with its labels removed (a GitOps tool
		// that re-labels what it adopts): it still binds the switch's
		// identity, so the grant deletes it and writes it anew.
		rb, err := binding(sw.Name)
		Expect(err).NotTo(HaveOccurred())
		rb.Labels = nil
		Expect(k8sClient.Update(ctx, rb)).To(Succeed())
		reconcileAccess(sw.Name)
		rb, err = binding(sw.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(rb.Labels).To(Equal(switchAccessLabels(sw.Name)))
		Expect(rb.Subjects).To(ConsistOf(HaveField("Name", current)))

		// A binding of that name that is someone else's (no per-switch
		// labels, no owner, binds alice to the switch's Role): the grant
		// writes nothing while it is there, and reports it.
		Expect(k8sClient.Delete(ctx, rb)).To(Succeed())
		foreign := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: SwitchRoleName(current)},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: SwitchRoleName(current)},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "alice"}},
		}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		role := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), role)).To(Succeed())
		role.Rules = role.Rules[:5]
		Expect(k8sClient.Update(ctx, role)).To(Succeed())
		_, err = access.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: sw.Name}})
		var incomplete *RevocationIncompleteError
		Expect(errors.As(err, &incomplete)).To(BeTrue(), "%v", err)
		Expect(err).To(MatchError(ContainSubstring("not the switch's")))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(role), role)).To(Succeed())
		Expect(role.Rules).To(HaveLen(5), "the Role is not written while someone else's binding refers to it")
		cond := meta.FindStatusCondition(getSwitch(sw.Name).Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(ReasonAccessGrantBlocked))
		Expect(recorder.has(sw.Name, ReasonAccessGrantBlocked)).To(BeTrue())

		// Revocation cannot delete a foreign binding (the approver may not),
		// and reports it: it refers to a role of the switch. That Role is
		// deleted and never written again under that name, so the binding
		// grants nothing and does not block the next identity's grant.
		sw = getSwitch(sw.Name)
		sw.Spec.ProvisioningGeneration = 2
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		_, err = access.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: sw.Name}})
		Expect(errors.As(err, &incomplete)).To(BeTrue(), "%v", err)
		Expect(incomplete.blocksGrant()).To(BeFalse(), "%v", err)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), &rbacv1.RoleBinding{})).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(role), role)).To(Satisfy(apierrors.IsNotFound))
		cond = meta.FindStatusCondition(getSwitch(sw.Name).Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(ReasonAccessRevocationIncomplete))
		Expect(k8sClient.Delete(ctx, foreign)).To(Succeed())
		reconcileAccess(sw.Name)
		Expect(meta.FindStatusCondition(getSwitch(sw.Name).Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)).To(BeNil())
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
		Expect(accessLeft(r.name)).To(BeEmpty())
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

		// The Switch is not enrolled: both go. The resync pass (orphanSweep),
		// not a requeue of each switch, checks again later.
		res, err := access.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())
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
		identity := api.SwitchIdentityUsername(name, sw.UID, 1)
		renewal, roleName := SwitchRenewalRoleName(identity), SwitchRoleName(identity)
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
		role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: roleName}}
		tamper(role, func() { role.Rules = role.Rules[:5] })
		rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: roleName}}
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
	// perSwitchObjects are the keys of the Role, RoleBinding, ClusterRole
	// and ClusterRoleBinding of a switch identity.
	perSwitchObjects := func(name string, uid types.UID, gen int64) []client.Object {
		identity := api.SwitchIdentityUsername(name, uid, gen)
		ns, renewal, roleName := api.SwitchConfigNamespace, SwitchRenewalRoleName(identity), SwitchRoleName(identity)
		return []client.Object{
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: roleName}},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: renewal}},
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: roleName}},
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
	// unheldRules adds to a role a rule the approver does not hold itself
	// (configmaps). RBAC refuses the approver every write of a binding to
	// such a role.
	unheldRules := func(obj client.Object) {
		wide := rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{obj.GetLabels()[switchAccessLabelSwitch]}, Verbs: []string{"get"}}
		switch o := obj.(type) {
		case *rbacv1.Role:
			o.Rules = append(o.Rules, wide)
		case *rbacv1.ClusterRole:
			o.Rules = append(o.Rules, wide)
		}
	}
	// edit changes a per-switch object as an administrator would, without a
	// finalizer.
	edit := func(change func(client.Object)) func(client.Object) {
		return func(obj client.Object) {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
			change(obj)
			Expect(k8sClient.Update(ctx, obj)).To(Succeed())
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
	// unlabel removes one of the per-switch labels, as a GitOps tool that
	// re-labels what it adopts would.
	unlabel := func(o client.Object) {
		l := o.GetLabels()
		delete(l, labelManagedBy)
		o.SetLabels(l)
	}
	type tampering map[int]func(client.Object) // by index in perSwitchObjects

	DescribeTable("revokes, and leaves no identity any access, when someone else's finalizer holds a per-switch object that also drifted",
		func(name, mac string, deleteSwitch bool, tamper tampering) {
			sw := enrolledSwitch(name, mac)
			Expect(access.Grant(ctx, sw)).To(Succeed())
			old := api.SwitchIdentityUsername(name, sw.UID, 1)
			Expect(grantedTo(old, name)).To(HaveLen(4), "the enrolled identity before revocation")
			objs := perSwitchObjects(name, sw.UID, 1)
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
		Entry("rules the approver does not hold on the Role and the ClusterRole", "access-hold-unheld", "AA:BB:CC:00:0A:0C", false,
			tampering{2: hold(unheldRules), 3: hold(unheldRules)}),
		Entry("a held RoleBinding whose Role carries a rule the approver does not hold", "access-hold-rb-unheld", "AA:BB:CC:00:0A:0D", false,
			tampering{0: hold(nil), 2: edit(unheldRules)}),
		Entry("held bindings with a second subject, whose roles carry rules the approver does not hold", "access-hold-unheld-subject", "AA:BB:CC:00:0A:0E", false,
			tampering{0: hold(extraSubject), 1: hold(extraSubject), 2: edit(unheldRules), 3: edit(unheldRules)}),
		Entry("the same after the Switch was deleted", "access-hold-unheld-gone", "AA:BB:CC:00:0A:0F", true,
			tampering{0: hold(extraSubject), 1: hold(extraSubject), 2: hold(unheldRules), 3: hold(unheldRules)}),
		Entry("a foreign owner on every object", "access-hold-foreign", "AA:BB:CC:00:0A:06", false,
			tampering{0: hold(foreignOwner), 1: hold(foreignOwner), 2: hold(foreignOwner), 3: hold(foreignOwner)}),
		Entry("all of it at once, after a generation bump", "access-hold-all-bump", "AA:BB:CC:00:0A:07", false,
			tampering{0: hold(everything), 1: hold(everything), 2: hold(everything), 3: hold(everything)}),
		Entry("all of it at once, after the Switch was deleted", "access-hold-all-gone", "AA:BB:CC:00:0A:08", true,
			tampering{0: hold(everything), 1: hold(everything), 2: hold(everything), 3: hold(everything)}),
	)

	It("still cuts the old identity off, and reports the object, when a held binding it may not release is left", func() {
		const name = "access-hold-stuck"
		sw := enrolledSwitch(name, "AA:BB:CC:00:0A:09")
		Expect(access.Grant(ctx, sw)).To(Succeed())
		old := api.SwitchIdentityUsername(name, sw.UID, 1)
		objs := perSwitchObjects(name, sw.UID, 1)
		// An administrator, or a GitOps tool that adopts it, removes one of
		// the per-switch labels of the RoleBinding and holds it with a
		// finalizer. The approver may delete it (it binds only the switch's
		// identity), but the policy admits no update of it, so the finalizer
		// stays.
		stuck := objs[0]
		hold(unlabel)(stuck)
		DeferCleanup(release, stuck)

		sw = getSwitch(name)
		sw.Spec.ProvisioningGeneration = 2
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		_, err := access.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).To(MatchError(ContainSubstring("RoleBinding")))
		// Every other step ran: the Role and the renewal grant are gone, so
		// the binding that is left grants the old identity nothing.
		Expect(grantedTo(old, name)).To(BeEmpty())
		for _, o := range objs[1:] {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(o), o)).To(Satisfy(apierrors.IsNotFound), "%T", o)
		}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(stuck), stuck)).To(Succeed())
		Expect(stuck.GetDeletionTimestamp()).NotTo(BeNil())
		cond := meta.FindStatusCondition(getSwitch(name).Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(ReasonAccessRevocationIncomplete))
		Expect(cond.Message).To(ContainSubstring("RoleBinding"))
		Expect(recorder.has(name, ReasonAccessRevocationIncomplete)).To(BeTrue())

		// Once the administrator releases it, revocation completes and the
		// condition goes.
		release(stuck)
		reconcileAccess(name)
		Expect(meta.FindStatusCondition(getSwitch(name).Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)).To(BeNil())
		Expect(k8sClient.Delete(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: name}})).To(Succeed())
	})

	It("grants over objects of an earlier Switch of the same name, and of an earlier release, that a finalizer holds and that grant something else", func() {
		const name = "access-hold-leftover"
		earlier := metav1.OwnerReference{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: name,
			UID: types.UID("00000000-0000-0000-0000-0000000000ee"), Controller: ptr.To(true)}
		earlierUser := api.SwitchIdentityUsername(name, earlier.UID, 1)
		leftoverMeta := func(objName, ns string) metav1.ObjectMeta {
			return metav1.ObjectMeta{Name: objName, Namespace: ns, Labels: switchAccessLabels(name),
				OwnerReferences: []metav1.OwnerReference{earlier}, Finalizers: []string{auditFinalizer}}
		}
		subjects := []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: earlierUser}, alice}
		var leftovers []client.Object
		// Under the earlier identity's names, and under the names an
		// earlier release gave every identity of the switch.
		for _, names := range [][2]string{
			{SwitchRoleName(earlierUser), SwitchRenewalRoleName(earlierUser)},
			{legacyAccessName(name, true), legacyAccessName(name, false)},
		} {
			roleName, renewal := names[0], names[1]
			objs := []client.Object{
				&rbacv1.RoleBinding{ObjectMeta: leftoverMeta(roleName, api.SwitchConfigNamespace),
					RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: roleName}, Subjects: subjects},
				&rbacv1.ClusterRoleBinding{ObjectMeta: leftoverMeta(renewal, ""),
					RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: renewal}, Subjects: subjects},
				&rbacv1.Role{ObjectMeta: leftoverMeta(roleName, api.SwitchConfigNamespace), Rules: switchRules(name)},
				&rbacv1.ClusterRole{ObjectMeta: leftoverMeta(renewal, ""), Rules: renewalRules(name)},
			}
			changedRules(objs[2])
			changedRules(objs[3])
			leftovers = append(leftovers, objs...)
		}
		for _, o := range leftovers {
			Expect(k8sClient.Create(ctx, o)).To(Succeed(), "%T", o)
			DeferCleanup(release, o)
		}
		Expect(grantedTo(earlierUser, name)).To(ContainElements("get switchconfigs", "get secrets"))

		sw := enrolledSwitch(name, "AA:BB:CC:00:0A:0A")
		Expect(access.Grant(ctx, sw)).To(Succeed())
		for _, o := range perSwitchObjects(name, sw.UID, 1) {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(o), o)).To(Succeed(), "%T", o)
			Expect(o.GetDeletionTimestamp()).To(BeNil(), "%T", o)
			Expect(o.GetFinalizers()).To(BeEmpty(), "%T", o)
			Expect(metav1.GetControllerOf(o)).To(HaveField("UID", sw.UID), "%T", o)
		}
		for _, o := range leftovers {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(o), o)).To(Satisfy(apierrors.IsNotFound), "%T %s", o, o.GetName())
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
		roleKey := client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: SwitchRoleName(api.SwitchIdentityUsername(name, sw.UID, 1))}
		Expect(k8sClient.Get(ctx, roleKey, role)).To(Succeed())
		role.Annotations = map[string]string{api.LeaseAnnotationClientCertificateNotAfter: notAfter}
		Expect(k8sClient.Update(ctx, role)).To(Succeed())
		Expect(approverClient.Get(ctx, roleKey, role)).To(Succeed())
		role.Labels = switchAccessLabels(name)
		Expect(approverClient.Update(ctx, role)).To(Satisfy(refusedByPolicy), "keeping it on a Role")

		Expect(k8sClient.Delete(ctx, sw)).To(Succeed())
		Expect(access.Revoke(ctx, name, "")).To(Succeed())
		Expect(k8sClient.Delete(ctx, lease)).To(Succeed())
	})

	// accessOf is grantedTo, and whatever a rule someone added to the
	// switch's roles grants: kube-apiserver's own decision.
	accessOf := func(user, name string) []string {
		GinkgoHelper()
		out := grantedTo(user, name)
		sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User: user, Groups: []string{api.SwitchIdentityGroup}, ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: api.SwitchConfigNamespace, Verb: "get", Resource: "configmaps", Name: name},
		}}
		Expect(k8sClient.Create(ctx, sar)).To(Succeed())
		if sar.Status.Allowed {
			out = append(out, "get configmaps")
		}
		return out
	}
	expectNoGain := func(before, after []string, what string) {
		GinkgoHelper()
		for _, a := range after {
			Expect(before).To(ContainElement(a), "%s gained %q", what, a)
		}
	}
	bumpSwitch := func(name string) *api.Switch {
		GinkgoHelper()
		sw := getSwitch(name)
		sw.Spec.ProvisioningGeneration++
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		return sw
	}
	enrollAt := func(sw *api.Switch) *api.Switch {
		GinkgoHelper()
		sw = getSwitch(sw.Name)
		sw.Status.EnrolledProvisioningGeneration = sw.Spec.ProvisioningGeneration
		Expect(k8sClient.Status().Update(ctx, sw)).To(Succeed())
		return sw
	}
	// cleanupSwitch removes, as an administrator, what a spec left of a
	// switch.
	cleanupSwitch := func(name string) {
		sel := client.MatchingLabels{switchAccessLabelSwitch: name}
		for _, k := range []accessKind{kindRoleBinding, kindClusterRoleBinding, kindRole, kindClusterRole} {
			objs, _ := k.list(ctx, k8sClient, sel)
			for _, o := range objs {
				release(o)
				_ = k8sClient.Delete(ctx, o)
			}
		}
		_ = k8sClient.Delete(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}})
		_ = k8sClient.Delete(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: name}})
	}
	errCrash := errors.New("crashed")
	// crashing is the switch access controller acting as the approver,
	// which stops (crashes) before its nth write: that write and every
	// later one fail. writes counts the writes tried.
	crashing := func(n int) (*SwitchAccessReconciler, *int) {
		writes := 0
		fail := func() error {
			writes++
			if writes >= n {
				return errCrash
			}
			return nil
		}
		c := interceptor.NewClient(approverClient, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if err := fail(); err != nil {
					return err
				}
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if err := fail(); err != nil {
					return err
				}
				return c.Update(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if err := fail(); err != nil {
					return err
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if err := fail(); err != nil {
					return err
				}
				return c.Delete(ctx, obj, opts...)
			},
		})
		return &SwitchAccessReconciler{Client: c, APIReader: approverClient}, &writes
	}
	// driftAndHold is the drift of the revocation specs below: an
	// administrator adds alice to both bindings and holds them with a
	// finalizer, and adds a rule the approver does not hold to both roles.
	driftAndHold := func(sw *api.Switch) {
		GinkgoHelper()
		objs := perSwitchObjects(sw.Name, sw.UID, sw.Spec.ProvisioningGeneration)
		hold(extraSubject)(objs[0])
		hold(extraSubject)(objs[1])
		edit(unheldRules)(objs[2])
		edit(unheldRules)(objs[3])
	}

	It("revokes in one pass when a held binding's Role carries a rule the approver does not hold", func() {
		const name = "access-unheld-steps"
		sw := enrolledSwitch(name, "AA:BB:CC:00:0B:01")
		DeferCleanup(cleanupSwitch, name)
		Expect(access.Grant(ctx, sw)).To(Succeed())
		old := api.SwitchIdentityUsername(name, sw.UID, 1)
		objs := perSwitchObjects(name, sw.UID, 1)
		hold(nil)(objs[0])
		edit(unheldRules)(objs[2])
		Expect(accessOf(old, name)).To(ContainElement("get configmaps"))
		sw = bumpSwitch(name)

		Expect(access.Revoke(ctx, name, string(sw.UID))).To(Succeed())
		Expect(accessOf(old, name)).To(BeEmpty())
		for _, o := range objs {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(o), o)).To(Satisfy(apierrors.IsNotFound), "%T", o)
		}
		Expect(access.Revoke(ctx, name, string(sw.UID))).To(Succeed(), "converged")
	})

	It("does not re-grant an earlier identity when the next generation's Role is written, nor after the whole grant", func() {
		const name = "access-regrant"
		sw := enrolledSwitch(name, "AA:BB:CC:00:0B:08")
		DeferCleanup(cleanupSwitch, name)
		Expect(access.Grant(ctx, sw)).To(Succeed())
		old := api.SwitchIdentityUsername(name, sw.UID, 1)
		hold(nil)(perSwitchObjects(name, sw.UID, 1)[0])
		edit(unheldRules)(perSwitchObjects(name, sw.UID, 1)[2])
		sw = bumpSwitch(name)
		_ = access.Revoke(ctx, name, string(sw.UID))
		Expect(accessOf(old, name)).To(BeEmpty(), "after revocation")
		sw = enrollAt(sw)
		Expect(access.ensureLease(ctx, sw)).To(Succeed())
		Expect(access.ensureRole(ctx, sw, access.accessPairs(sw)[0])).To(Succeed())
		Expect(accessOf(old, name)).To(BeEmpty(), "between the Role and the RoleBinding step of the next grant")
		Expect(access.Grant(ctx, sw)).To(Succeed())
		Expect(accessOf(old, name)).To(BeEmpty())
		Expect(accessOf(api.SwitchIdentityUsername(name, sw.UID, 2), name)).To(HaveLen(4))
	})

	It("revokes from the state an earlier revocation left: the Role deleted and its binding held", func() {
		const name = "access-role-gone"
		sw := enrolledSwitch(name, "AA:BB:CC:00:0B:02")
		DeferCleanup(cleanupSwitch, name)
		Expect(access.Grant(ctx, sw)).To(Succeed())
		old := api.SwitchIdentityUsername(name, sw.UID, 1)
		objs := perSwitchObjects(name, sw.UID, 1)
		hold(nil)(objs[0])
		hold(nil)(objs[1])
		// What the previous version of Revoke left when RBAC refused to
		// rewrite the binding: deleted, held, and its role gone.
		for _, o := range objs {
			Expect(k8sClient.Delete(ctx, o)).To(Succeed())
		}
		Expect(accessOf(old, name)).To(BeEmpty())
		sw = bumpSwitch(name)
		Expect(access.Revoke(ctx, name, string(sw.UID))).To(Succeed())
		for _, o := range objs {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(o), o)).To(Satisfy(apierrors.IsNotFound), "%T", o)
		}
	})

	// Revoke stops before its nth write, for every n, and the next
	// generation's Grant then stops before its 1st, 2nd, ... write, each
	// attempt continuing from where the one before stopped, so that every
	// state between two of its writes is checked.
	It("gives no identity more access at any point at which revocation or the next grant stops, and none once they ran", func() {
		for n := 1; ; n++ {
			name := fmt.Sprintf("access-crash-revoke-%d", n)
			sw := enrolledSwitch(name, fmt.Sprintf("AA:BB:CC:00:0C:%02X", n))
			Expect(access.Grant(ctx, sw)).To(Succeed())
			old := api.SwitchIdentityUsername(name, sw.UID, 1)
			driftAndHold(sw)
			beforeOld, beforeAlice := accessOf(old, name), accessOf(alice.Name, name)
			Expect(beforeAlice).NotTo(BeEmpty())
			sw = bumpSwitch(name)

			crashed, writes := crashing(n)
			err := crashed.Revoke(ctx, name, string(sw.UID))
			expectNoGain(beforeOld, accessOf(old, name), fmt.Sprintf("the old identity, Revoke stopped before write %d (%v)", n, err))
			expectNoGain(beforeAlice, accessOf(alice.Name, name), fmt.Sprintf("alice, Revoke stopped before write %d", n))
			revokeDone := *writes < n

			// The next generation enrolls while revocation is incomplete,
			// and the grant stops at every point in turn.
			sw = enrollAt(sw)
			current := api.SwitchIdentityUsername(name, sw.UID, 2)
			startOld, startAlice := accessOf(old, name), accessOf(alice.Name, name)
			for m := 1; ; m++ {
				crashed, writes := crashing(m)
				err := crashed.Grant(ctx, sw)
				what := fmt.Sprintf("Revoke stopped before write %d, Grant before write %d (%v)", n, m, err)
				expectNoGain(startOld, accessOf(old, name), "the old identity, "+what)
				expectNoGain(startAlice, accessOf(alice.Name, name), "alice, "+what)
				if revokeDone {
					Expect(accessOf(old, name)).To(BeEmpty(), what)
					Expect(accessOf(alice.Name, name)).To(BeEmpty(), what)
				}
				if *writes < m {
					break
				}
			}
			Expect(access.Grant(ctx, sw)).To(Succeed())
			Expect(accessOf(current, name)).To(HaveLen(4))
			Expect(accessOf(old, name)).To(BeEmpty())
			Expect(accessOf(alice.Name, name)).To(BeEmpty())
			cleanupSwitch(name)
			if revokeDone {
				break
			}
		}
	})

	It("refuses to grant, and writes nothing, while a binding of an earlier identity is left that the approver may not remove", func() {
		const name = "access-unsafe-binding"
		sw := enrolledSwitch(name, "AA:BB:CC:00:0B:03")
		DeferCleanup(cleanupSwitch, name)
		Expect(access.Grant(ctx, sw)).To(Succeed())
		old := api.SwitchIdentityUsername(name, sw.UID, 1)
		objs := perSwitchObjects(name, sw.UID, 1)
		// Someone takes the RoleBinding over (removes a per-switch label),
		// adds alice and holds it with a finalizer: the approver may neither
		// update it nor delete it (it binds someone else too).
		hold(func(o client.Object) { unlabel(o); extraSubject(o) })(objs[0])
		sw = bumpSwitch(name)
		_, err := access.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		var incomplete *RevocationIncompleteError
		Expect(errors.As(err, &incomplete)).To(BeTrue(), "%v", err)
		Expect(accessOf(old, name)).To(BeEmpty())
		Expect(accessOf(alice.Name, name)).To(BeEmpty())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(objs[2]), objs[2])).To(Satisfy(apierrors.IsNotFound), "the Role is deleted")

		// Generation 2 enrolls, through the switch access controller and
		// through the CSR approver: neither writes anything while the old
		// binding is left.
		sw = enrollAt(sw)
		current := api.SwitchIdentityUsername(name, sw.UID, 2)
		_, err = access.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(errors.As(err, &incomplete)).To(BeTrue(), "%v", err)
		Expect(err).To(MatchError(ContainSubstring("RoleBinding")))
		for _, o := range perSwitchObjects(name, sw.UID, 2) {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(o), o)).To(Satisfy(apierrors.IsNotFound), "%T is not written", o)
		}
		cond := meta.FindStatusCondition(getSwitch(name).Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(ReasonAccessGrantBlocked), "an earlier identity's object left holds up the grant")
		Expect(cond.Message).To(ContainSubstring("RoleBinding"))
		for _, u := range []string{old, alice.Name, current} {
			Expect(accessOf(u, name)).To(BeEmpty(), u)
		}
		sw = getSwitch(name)
		sw.Status.EnrolledProvisioningGeneration = 1
		Expect(k8sClient.Status().Update(ctx, sw)).To(Succeed())
		Expect(approver.grant(ctx, getSwitch(name), &certificatesv1.CertificateSigningRequest{}, true)).NotTo(Succeed())
		Expect(getSwitch(name).Status.EnrolledProvisioningGeneration).To(Equal(int64(1)), "the approver takes the enrolled generation back")
		for _, o := range perSwitchObjects(name, sw.UID, 2) {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(o), o)).To(Satisfy(apierrors.IsNotFound), "%T is not written", o)
		}
		for _, u := range []string{old, alice.Name, current} {
			Expect(accessOf(u, name)).To(BeEmpty(), u)
		}

		// Once the administrator removes the binding, the grant goes ahead.
		Expect(k8sClient.Delete(ctx, objs[0])).To(Succeed())
		release(objs[0])
		enrollAt(sw)
		reconcileAccess(name)
		Expect(accessOf(current, name)).To(HaveLen(4))
		Expect(accessOf(old, name)).To(BeEmpty())
		Expect(accessOf(alice.Name, name)).To(BeEmpty())
		Expect(meta.FindStatusCondition(getSwitch(name).Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)).To(BeNil())
	})

	It("revokes a binding and a Role whose per-switch labels someone removed, and reports one it may not delete", func() {
		const name = "access-unlabelled"
		sw := enrolledSwitch(name, "AA:BB:CC:00:0B:04")
		DeferCleanup(cleanupSwitch, name)
		Expect(access.Grant(ctx, sw)).To(Succeed())
		old := api.SwitchIdentityUsername(name, sw.UID, 1)
		objs := perSwitchObjects(name, sw.UID, 1)
		for _, o := range objs {
			edit(unlabel)(o)
		}
		sw = bumpSwitch(name)
		reconcileAccess(name)
		Expect(accessOf(old, name)).To(BeEmpty())
		for _, o := range objs {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(o), o)).To(Satisfy(apierrors.IsNotFound), "%T", o)
		}

		// One the approver may not delete: it binds alice too and has no
		// owner reference. Revocation reports it, and every other step
		// runs, so it grants nothing.
		sw = enrollAt(sw)
		Expect(access.Grant(ctx, sw)).To(Succeed())
		current := api.SwitchIdentityUsername(name, sw.UID, 2)
		objs = perSwitchObjects(name, sw.UID, 2)
		edit(func(o client.Object) { unlabel(o); extraSubject(o); noOwner(o) })(objs[0])
		bumpSwitch(name)
		_, err := access.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		var incomplete *RevocationIncompleteError
		Expect(errors.As(err, &incomplete)).To(BeTrue(), "%v", err)
		Expect(incomplete.Objects).To(ConsistOf(HaveField("Kind", "RoleBinding")))
		Expect(accessOf(current, name)).To(BeEmpty())
		Expect(accessOf(alice.Name, name)).To(BeEmpty())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(objs[2]), objs[2])).To(Satisfy(apierrors.IsNotFound))
		cond := meta.FindStatusCondition(getSwitch(name).Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Message).To(ContainSubstring("lacks the per-switch labels"))
		Expect(recorder.notes(name, ReasonAccessRevocationIncomplete)).NotTo(BeEmpty())
		Expect(k8sClient.Delete(ctx, objs[0])).To(Succeed())
		reconcileAccess(name)
		Expect(meta.FindStatusCondition(getSwitch(name).Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)).To(BeNil())
	})

	It("admits the approver's delete of an RBAC object without the per-switch labels only if it is the switch's", func() {
		refusedByPolicy := func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "sonic-operator-csr-approver-rbac")
		}
		ns := api.SwitchConfigNamespace
		user := func(n string) rbacv1.Subject {
			return rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: n}
		}
		switchOwner := func(n string) []metav1.OwnerReference {
			return []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: n,
				UID: types.UID("00000000-0000-0000-0000-0000000000a1")}}
		}
		roleRef := func(kind, n string) rbacv1.RoleRef {
			return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kind, Name: n}
		}
		renewal := legacyAccessName("access-del", false)
		deletable := []client.Object{
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "access-del"}, RoleRef: roleRef("Role", "access-del"),
				Subjects: []rbacv1.Subject{user("switch:access-del:x:1"), user("switch:access-del:y:2")}},
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "access-del-owned", OwnerReferences: switchOwner("access-del-owned")},
				RoleRef: roleRef("Role", "access-del-owned"), Subjects: []rbacv1.Subject{alice}},
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "access-del", OwnerReferences: switchOwner("access-del")}},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: renewal}, RoleRef: roleRef("ClusterRole", renewal),
				Subjects: []rbacv1.Subject{user("switch:access-del:x:1")}},
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: renewal, OwnerReferences: switchOwner("access-del")}},
		}
		notDeletable := []client.Object{
			// another subject besides the switch's
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "access-nodel-1"}, RoleRef: roleRef("Role", "access-nodel-1"),
				Subjects: []rbacv1.Subject{user("switch:access-nodel-1:x:1"), alice}},
			// another switch's identity
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "access-nodel-2"}, RoleRef: roleRef("Role", "access-nodel-2"),
				Subjects: []rbacv1.Subject{user("switch:access-other:x:1")}},
			// a group, or a ServiceAccount, of the switch's name
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "access-nodel-3"}, RoleRef: roleRef("Role", "access-nodel-3"),
				Subjects: []rbacv1.Subject{{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "switch:access-nodel-3:x"}}},
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "access-nodel-4"}, RoleRef: roleRef("Role", "access-nodel-4"),
				Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: ns, Name: "access-nodel-4"}}},
			// no subjects, owned by another Switch, or by something else
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "access-nodel-5"}, RoleRef: roleRef("Role", "access-nodel-5")},
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "access-nodel-6", OwnerReferences: switchOwner("access-other")},
				RoleRef: roleRef("Role", "access-nodel-6"), Subjects: []rbacv1.Subject{alice}},
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "access-nodel-7"}},
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "access-nodel-8", OwnerReferences: switchOwner("access-other")}},
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "access-nodel-9", OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1", Kind: "ConfigMap", Name: "access-nodel-9", UID: types.UID("00000000-0000-0000-0000-0000000000a2")}}}},
			// cluster-wide: outside the renewal names, or not the switch's
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "access-nodel-10"}, RoleRef: roleRef("ClusterRole", "access-nodel-10"),
				Subjects: []rbacv1.Subject{user("switch:access-nodel-10:x:1")}},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: legacyAccessName("access-nodel-11", false)}, RoleRef: roleRef("ClusterRole", "x"),
				Subjects: []rbacv1.Subject{user("switch:access-nodel-11:x:1"), alice}},
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: legacyAccessName("access-nodel-12", false)}},
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "access-nodel-13", OwnerReferences: switchOwner("access-nodel-13")}},
		}
		for _, o := range append(slices.Clone(deletable), notDeletable...) {
			Expect(k8sClient.Create(ctx, o)).To(Succeed(), "%T %s", o, o.GetName())
		}
		for _, o := range notDeletable {
			Expect(approverClient.Delete(ctx, o)).To(Satisfy(refusedByPolicy), "%T %s", o, o.GetName())
			Expect(k8sClient.Delete(ctx, o)).To(Succeed())
		}
		// Never an update without the labels, of what it may delete either.
		rb := deletable[0].(*rbacv1.RoleBinding)
		Expect(approverClient.Get(ctx, client.ObjectKeyFromObject(rb), rb)).To(Succeed())
		rb.Subjects = rb.Subjects[:1]
		Expect(approverClient.Update(ctx, rb)).To(Satisfy(refusedByPolicy))
		for _, o := range deletable {
			Expect(approverClient.Delete(ctx, o)).To(Succeed(), "%T %s", o, o.GetName())
		}
		// Nor anything of the cluster's or its own.
		for _, o := range []client.Object{
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "cluster-admin"}},
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "cluster-admin"}},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: approverUser + "-sonic-operator-csr-approver"}},
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: approverUser + "-sonic-operator-switch-access"}},
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: approverUser + "-sonic-operator-switch-access"}},
		} {
			Expect(approverClient.Get(ctx, client.ObjectKeyFromObject(o), o)).To(Succeed())
			Expect(approverClient.Delete(ctx, o, client.DryRunAll)).To(Satisfy(refusedByPolicy), "%T %s", o, o.GetName())
		}
		// Leases: the approver may not delete them at all.
		lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "access-del", OwnerReferences: switchOwner("access-del")}}
		Expect(k8sClient.Create(ctx, lease)).To(Succeed())
		Expect(approverClient.Delete(ctx, lease)).To(Satisfy(apierrors.IsForbidden))
		Expect(k8sClient.Delete(ctx, lease)).To(Succeed())
	})

	It("releases a held binding of the switch whatever role it refers to and whoever else it binds, also when that role does not exist", func() {
		const name = "access-stuck-notfound"
		sw := enrolledSwitch(name, "AA:BB:CC:00:0B:05")
		DeferCleanup(cleanupSwitch, name)
		Expect(access.Grant(ctx, sw)).To(Succeed())
		// A binding to a Role that does not exist, with a second subject, an
		// annotation and a finalizer. RBAC would answer a rewrite of its
		// subjects with NotFound for that Role; the release changes only the
		// finalizers, which RBAC does not check.
		rb, err := binding(name)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Delete(ctx, rb)).To(Succeed())
		held := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: rb.Name, Labels: switchAccessLabels(name),
				Annotations: map[string]string{"example.com/note": "x"}, OwnerReferences: rb.OwnerReferences, Finalizers: []string{auditFinalizer}},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name + "-missing"},
			Subjects: append(rb.Subjects, alice),
		}
		Expect(k8sClient.Create(ctx, held)).To(Succeed())
		DeferCleanup(release, held)
		sw = bumpSwitch(name)
		Expect(access.Revoke(ctx, name, string(sw.UID))).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(held), held)).To(Satisfy(apierrors.IsNotFound))
		Expect(accessLeft(name)).To(BeEmpty())
	})

	It("reports a stuck revocation once, not on every retry, and a transient error not at all", func() {
		const name = "access-report-once"
		sw := enrolledSwitch(name, "AA:BB:CC:00:0B:06")
		DeferCleanup(cleanupSwitch, name)
		Expect(access.Grant(ctx, sw)).To(Succeed())
		bumpSwitch(name)
		// A conflict on the delete precondition (the object changed between
		// the read and the delete) is retried without a condition or event.
		conflicting := &SwitchAccessReconciler{
			Client: interceptor.NewClient(approverClient, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					return apierrors.NewConflict(rbacv1.Resource("rolebindings"), obj.GetName(), errors.New("the object has been modified"))
				},
			}),
			APIReader: approverClient, Recorder: recorder,
		}
		_, err := conflicting.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(apierrors.IsConflict(err)).To(BeTrue(), "%v", err)
		Expect(meta.FindStatusCondition(getSwitch(name).Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)).To(BeNil())
		Expect(recorder.notes(name, ReasonAccessRevocationIncomplete)).To(BeEmpty())

		// A binding that needs an operator: one event on the Switch and
		// one on the object, however often it is retried.
		stuck, err := binding(name)
		Expect(err).NotTo(HaveOccurred())
		hold(unlabel)(stuck)
		DeferCleanup(release, stuck)
		reporting := &SwitchAccessReconciler{Client: approverClient, APIReader: approverClient, Recorder: recorder}
		for range 3 {
			_, err = reporting.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
			Expect(err).To(HaveOccurred())
		}
		Expect(recorder.notes(name, ReasonAccessRevocationIncomplete)).To(HaveLen(1))
		Expect(recorder.notes(stuck.Name, ReasonAccessRevocationIncomplete)).To(HaveLen(1))
		release(stuck)
		_, err = reporting.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(meta.FindStatusCondition(getSwitch(name).Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)).To(BeNil())
	})

	It("removes the condition once revocation succeeds, even if the cached Switch lags behind", func() {
		const name = "access-stale-condition"
		sw := enrolledSwitch(name, "AA:BB:CC:00:0B:07")
		DeferCleanup(cleanupSwitch, name)
		Expect(access.Grant(ctx, sw)).To(Succeed())
		stuck, err := binding(name)
		Expect(err).NotTo(HaveOccurred())
		hold(unlabel)(stuck)
		DeferCleanup(release, stuck)
		bumpSwitch(name)
		// The manager's cache: the Switch as it was before the condition was
		// written (the status write does not pass the controller's predicate).
		cached := getSwitch(name)
		lagging := &SwitchAccessReconciler{
			Client: interceptor.NewClient(approverClient, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if s, ok := obj.(*api.Switch); ok && k.Name == name {
						cached.DeepCopyInto(s)
						return nil
					}
					return c.Get(ctx, k, obj, opts...)
				},
			}),
			APIReader: approverClient, Recorder: recorder,
		}
		_, err = lagging.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).To(HaveOccurred())
		Expect(meta.FindStatusCondition(getSwitch(name).Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)).NotTo(BeNil())
		release(stuck)
		_, err = lagging.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(meta.FindStatusCondition(getSwitch(name).Status.Conditions, api.SwitchConditionAccessRevocationIncomplete)).To(BeNil())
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
