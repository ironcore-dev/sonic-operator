// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
	"github.com/kubermatic-labs/sonic-operator/internal/ztp"
)

// recordedEvents is an events.EventRecorder that keeps every event.
type recordedEvents struct {
	mu     sync.Mutex
	events []string
}

var _ events.EventRecorder = &recordedEvents{}

func (r *recordedEvents) Eventf(regarding runtime.Object, _ runtime.Object, eventtype, reason, _, note string, args ...interface{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	name := ""
	if o, ok := regarding.(client.Object); ok {
		name = o.GetName()
	}
	r.events = append(r.events, fmt.Sprintf("%s %s %s: %s", name, eventtype, reason, fmt.Sprintf(note, args...)))
}

func (r *recordedEvents) has(switchName, reason string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.events {
		if strings.HasPrefix(e, switchName+" ") && strings.Contains(e, " "+reason+":") {
			return true
		}
	}
	return false
}

// notes returns the notes of a switch's events with the given reason.
func (r *recordedEvents) notes(switchName, reason string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, e := range r.events {
		if strings.HasPrefix(e, switchName+" ") {
			if _, note, ok := strings.Cut(e, " "+reason+": "); ok {
				out = append(out, note)
			}
		}
	}
	return out
}

// fakeSwitch plays a switch: it fetches its generated ZTP script from its
// ZTP source address, generates a key on the device, and redeems the join
// token at the enrollment endpoint.
type fakeSwitch struct {
	handler http.Handler
	name    string
	remote  string
	serial  string
	mac     string
}

func (s *fakeSwitch) do(method, target string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://provisioning.example"+target, bytes.NewReader(body))
	req.RemoteAddr = s.remote + ":40000"
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, req)
	return rec
}

var bootstrapLine = regexp.MustCompile(`printf '%s' '([A-Za-z0-9+/=]+)' \| base64 -d >'` + regexp.QuoteMeta(enrollment.BootstrapPath) + `'`)

// fetchBootstrap runs GET /ztp and extracts the enrollment bootstrap.
func (s *fakeSwitch) fetchBootstrap() (string, *enrollment.Bootstrap) {
	GinkgoHelper()
	rec := s.do(http.MethodGet, "/ztp", nil)
	Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
	script := rec.Body.String()
	m := bootstrapLine.FindStringSubmatch(script)
	Expect(m).To(HaveLen(2), "script carries no enrollment bootstrap:\n%s", script)
	raw, err := base64.StdEncoding.DecodeString(m[1])
	Expect(err).NotTo(HaveOccurred())
	b := &enrollment.Bootstrap{}
	Expect(json.Unmarshal(raw, b)).To(Succeed())
	return script, b
}

func newSwitchKey() *ecdsa.PrivateKey {
	GinkgoHelper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	return key
}

func switchCSR(key *ecdsa.PrivateKey, cn string, orgs ...string) string {
	GinkgoHelper()
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: cn, Organization: orgs},
	}, key)
	Expect(err).NotTo(HaveOccurred())
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

func (s *fakeSwitch) enroll(b *enrollment.Bootstrap, token string, key *ecdsa.PrivateKey) *httptest.ResponseRecorder {
	GinkgoHelper()
	Expect(b.EnrollURL).To(Equal("http://provisioning.example" + enrollment.EnrollPath))
	body, err := json.Marshal(enrollment.EnrollRequest{
		Switch: b.Switch, Token: token, SerialNumber: s.serial, MACAddress: s.mac,
		CertificateSigningRequest: switchCSR(key, b.Username, b.Group),
	})
	Expect(err).NotTo(HaveOccurred())
	return s.do(http.MethodPost, enrollment.EnrollPath, body)
}

func enrolledCSRName(rec *httptest.ResponseRecorder) string {
	GinkgoHelper()
	resp := enrollment.EnrollResponse{}
	Expect(json.Unmarshal(rec.Body.Bytes(), &resp)).To(Succeed(), rec.Body.String())
	Expect(resp.CertificateSigningRequestName).NotTo(BeEmpty())
	return resp.CertificateSigningRequestName
}

// loadManifest reads one object from a generated or hand-written manifest.
func loadManifest(path string, obj client.Object) {
	GinkgoHelper()
	data, err := os.ReadFile(path)
	Expect(err).NotTo(HaveOccurred())
	Expect(yaml.Unmarshal(data, obj)).To(Succeed())
}

var _ = Describe("Switch enrollment", Ordered, func() {
	const managerUser = "enrollment-test-manager"
	var (
		managerClient client.Client
		recorder      *recordedEvents
		now           time.Time
		clock         = func() time.Time { return now }
		handler       http.Handler
		reconciler    *EnrollmentReconciler
		server        *enrollment.Server
		caBundle      []byte
	)

	BeforeAll(func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: enrollment.DefaultNamespace}}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, ns))).To(Succeed())

		// Run the provisioning server and the controller with exactly the
		// generated manager ClusterRole and the config/enrollment Role.
		clusterRole := &rbacv1.ClusterRole{}
		loadManifest(filepath.Join("..", "..", "config", "rbac", "role.yaml"), clusterRole)
		clusterRole.Name = managerUser
		Expect(k8sClient.Create(ctx, clusterRole)).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: managerUser},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: managerUser},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: managerUser}},
		})).To(Succeed())
		role := &rbacv1.Role{}
		loadManifest(filepath.Join("..", "..", "config", "enrollment", "role.yaml"), role)
		Expect(role.Namespace).To(Equal(enrollment.DefaultNamespace))
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: managerUser, Namespace: enrollment.DefaultNamespace},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: managerUser}},
		})).To(Succeed())

		user, err := testEnv.AddUser(envtest.User{Name: managerUser}, cfg)
		Expect(err).NotTo(HaveOccurred())
		managerClient, err = client.New(user.Config(), client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		caBundle = cfg.CAData
	})

	BeforeEach(func() {
		now = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		recorder = &recordedEvents{}
		reconciler = &EnrollmentReconciler{Client: managerClient, APIReader: managerClient, Recorder: recorder, Now: clock}
		server = enrollment.NewServer(managerClient, managerClient, enrollment.Options{Recorder: recorder, Requester: managerUser, Now: clock})
		mux := http.NewServeMux()
		ztp.RegisterGenerated(mux, managerClient, ztp.GeneratedOptions{Enrollment: &ztp.EnrollmentOptions{
			Issuer:            server,
			APIServer:         "https://api.fabric.example:6443",
			APIServerCABundle: caBundle,
			Switchlet:         &enrollment.SwitchletArtifact{URL: "https://artifacts.example/switchlet", Digest: "sha256:" + strings.Repeat("ab", 32)},
		}})
		server.Register(mux)
		handler = mux
	})

	reconcile := func(name string) ctrl.Result {
		GinkgoHelper()
		res, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	getSwitch := func(name string) *api.Switch {
		GinkgoHelper()
		sw := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, sw)).To(Succeed())
		return sw
	}
	newEnrollingSwitch := func(name, addr string, approval api.EnrollmentApproval) *fakeSwitch {
		GinkgoHelper()
		sw := &api.Switch{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: api.SwitchSpec{
				MacAddress: "AA:BB:CC:00:00:" + addr[len(addr)-2:], SerialNumber: "SN-" + name,
				ZTP:                    &api.ZTP{SourceAddress: addr},
				ProvisioningGeneration: 1,
			},
		}
		if approval != "" {
			sw.Spec.Enrollment = &api.SwitchEnrollment{Approval: approval}
		}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		return &fakeSwitch{handler: handler, name: name, remote: addr, serial: "SN-" + name, mac: "aa-bb-cc-00-00-" + addr[len(addr)-2:]}
	}
	bump := func(name string, mutate func(*api.Switch)) {
		GinkgoHelper()
		sw := getSwitch(name)
		mutate(sw)
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
	}

	It("enrolls a switch from first boot with no credential in the ZTP script, and refuses and reports a second redemption", func() {
		s := newEnrollingSwitch("enroll-leaf-1", "192.0.2.11", "")

		// Before the controller opened the window, no token is served; the
		// switch is told to retry.
		rec := s.do(http.MethodGet, "/ztp", nil)
		Expect(rec.Code).To(Equal(http.StatusServiceUnavailable), rec.Body.String())

		res := reconcile(s.name)
		Expect(res.RequeueAfter).To(BeNumerically("~", enrollment.DefaultWindow, 2*time.Second))
		sw := getSwitch(s.name)
		Expect(sw.Status.Enrollment).NotTo(BeNil())
		Expect(sw.Status.Enrollment.WindowExpiresAt.Time).To(BeTemporally("==", now.Add(enrollment.DefaultWindow)))
		Expect(meta.IsStatusConditionTrue(sw.Status.Conditions, api.SwitchConditionProvisioningWindowOpen)).To(BeTrue())
		Expect(recorder.has(s.name, "ProvisioningWindowOpened")).To(BeTrue())

		script, b := s.fetchBootstrap()
		Expect(b.Switch).To(Equal(s.name))
		Expect(b.Username).To(Equal(api.SwitchIdentityUsername(s.name, getSwitch(s.name).UID, 1)))
		Expect(b.Username).To(MatchRegexp(`^switch:enroll-leaf-1:[0-9a-f]{12}:1$`))
		Expect(b.Group).To(Equal(api.SwitchIdentityGroup))
		Expect(b.APIServer).To(Equal("https://api.fabric.example:6443"))
		Expect(b.APIServerCABundle).To(Equal(string(caBundle)))
		Expect(b.Switchlet.Digest).To(HavePrefix("sha256:"))
		Expect(b.JoinToken).NotTo(BeEmpty())
		// No Kubernetes credential: no kubeconfig, no private key, no client
		// certificate, no bearer token.
		for _, forbidden := range []string{"kubeconfig", "KUBECONFIG", "PRIVATE KEY", "client-certificate", "Bearer"} {
			Expect(script).NotTo(ContainSubstring(forbidden))
			Expect(fmt.Sprintf("%+v", *b)).NotTo(ContainSubstring(forbidden))
		}

		// The token is stored hashed and bound to serial and MAC.
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: enrollment.DefaultNamespace, Name: s.name}, secret)).To(Succeed())
		for k, v := range secret.Data {
			Expect(string(v)).NotTo(ContainSubstring(b.JoinToken), "key %s", k)
		}
		Expect(string(secret.Data["serialNumber"])).To(Equal("SN-enroll-leaf-1"))
		Expect(string(secret.Data["macAddress"])).To(Equal("aa:bb:cc:00:00:11"))

		// A wrong serial number is refused without consuming the token.
		key := newSwitchKey()
		wrong := *s
		wrong.serial = "SN-other"
		rec = wrong.enroll(b, b.JoinToken, key)
		Expect(rec.Code).To(Equal(http.StatusForbidden), rec.Body.String())
		Expect(rec.Body.String()).NotTo(ContainSubstring("serial"))
		// A wrong token is refused.
		rec = s.enroll(b, "not-the-token", key)
		Expect(rec.Code).To(Equal(http.StatusForbidden))
		// A request for another identity is refused, again without consuming the token.
		body, _ := json.Marshal(enrollment.EnrollRequest{Switch: s.name, Token: b.JoinToken, SerialNumber: s.serial, MACAddress: s.mac,
			CertificateSigningRequest: switchCSR(key, "system:admin", "system:masters")})
		rec = s.do(http.MethodPost, enrollment.EnrollPath, body)
		Expect(rec.Code).To(Equal(http.StatusBadRequest), rec.Body.String())

		rec = s.enroll(b, b.JoinToken, key)
		Expect(rec.Code).To(Equal(http.StatusCreated), rec.Body.String())
		name := enrolledCSRName(rec)

		csr := &certificatesv1.CertificateSigningRequest{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, csr)).To(Succeed())
		Expect(csr.Spec.SignerName).To(Equal(certificatesv1.KubeAPIServerClientSignerName))
		Expect(csr.Spec.Usages).To(ConsistOf(certificatesv1.UsageClientAuth))
		Expect(*csr.Spec.ExpirationSeconds).To(BeEquivalentTo(30 * 24 * 3600))
		Expect(csr.Spec.Username).To(Equal(managerUser))
		Expect(csr.Annotations).To(HaveKeyWithValue(enrollment.CSRAnnotationSwitch, s.name))
		Expect(csr.Annotations).To(HaveKeyWithValue(enrollment.CSRAnnotationProvisioningGeneration, "1"))
		Expect(csr.Annotations).To(HaveKeyWithValue(enrollment.CSRAnnotationApproval, "Automatic"))
		Expect(csr.Status.Conditions).To(BeEmpty(), "the provisioning server must not approve")

		// The provisioning server's identity cannot approve.
		csr.Status.Conditions = []certificatesv1.CertificateSigningRequestCondition{{
			Type: certificatesv1.CertificateApproved, Status: corev1.ConditionTrue, Reason: "Test", LastUpdateTime: metav1.Now(),
		}}
		err := managerClient.SubResource("approval").Update(ctx, csr)
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "got %v", err)

		sw = getSwitch(s.name)
		Expect(sw.Status.Enrollment.RedeemedAt).NotTo(BeNil())
		Expect(sw.Status.Enrollment.CertificateSigningRequest).To(Equal(name))
		Expect(recorder.has(s.name, "EnrollmentRequested")).To(BeTrue())

		// Retrying the identical request is not a second redemption.
		// (ECDSA signatures differ per call, so replay the exact bytes.)
		rec = s.do(http.MethodPost, enrollment.EnrollPath, mustRequestBody(s, b, csr.Spec.Request))
		Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
		Expect(enrolledCSRName(rec)).To(Equal(name))
		Expect(meta.IsStatusConditionTrue(getSwitch(s.name).Status.Conditions, api.SwitchConditionEnrollmentConflict)).To(BeFalse())

		// The certificate is pending until approved and signed.
		rec = s.do(http.MethodGet, enrollment.CertificatePath+name, nil)
		Expect(rec.Code).To(Equal(http.StatusAccepted))

		// A captured ZTP script is useless: no new token is served, and its
		// token cannot be redeemed again. Fetching ZTP again after
		// redemption is reported as a conflict; the rest of the script is
		// still served, without a bootstrap.
		rec = s.do(http.MethodGet, "/ztp", nil)
		Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
		Expect(rec.Body.String()).NotTo(ContainSubstring(enrollment.BootstrapPath))
		Expect(rec.Header().Get(ztp.EnrollmentHeader)).To(Equal(enrollment.ReasonAlreadyRedeemed))
		Expect(meta.IsStatusConditionTrue(getSwitch(s.name).Status.Conditions, api.SwitchConditionEnrollmentConflict)).To(BeTrue())
		attacker := newSwitchKey()
		rec = s.enroll(b, b.JoinToken, attacker)
		Expect(rec.Code).To(Equal(http.StatusConflict), rec.Body.String())
		sw = getSwitch(s.name)
		conflict := meta.FindStatusCondition(sw.Status.Conditions, api.SwitchConditionEnrollmentConflict)
		Expect(conflict).NotTo(BeNil())
		Expect(conflict.Status).To(Equal(metav1.ConditionTrue))
		Expect(recorder.has(s.name, enrollment.ReasonConflict)).To(BeTrue())

		// An operator (not the provisioning server) approves; the signer
		// issues. envtest has no signer, so the test writes the certificate.
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, csr)).To(Succeed())
		csr.Status.Conditions = []certificatesv1.CertificateSigningRequestCondition{{
			Type: certificatesv1.CertificateApproved, Status: corev1.ConditionTrue, Reason: "Test", LastUpdateTime: metav1.Now(),
		}}
		Expect(k8sClient.SubResource("approval").Update(ctx, csr)).To(Succeed())
		csr.Status.Certificate = caBundle
		Expect(k8sClient.Status().Update(ctx, csr)).To(Succeed())
		rec = s.do(http.MethodGet, enrollment.CertificatePath+name, nil)
		Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
		cert := enrollment.CertificateResponse{}
		Expect(json.Unmarshal(rec.Body.Bytes(), &cert)).To(Succeed())
		Expect(cert.Status).To(Equal("Issued"))
		Expect(cert.Certificate).To(Equal(string(caBundle)))
	})

	It("marks manual approval on the request", func() {
		s := newEnrollingSwitch("enroll-leaf-manual", "192.0.2.12", api.EnrollmentApprovalManual)
		reconcile(s.name)
		_, b := s.fetchBootstrap()
		rec := s.enroll(b, b.JoinToken, newSwitchKey())
		Expect(rec.Code).To(Equal(http.StatusCreated), rec.Body.String())
		csr := &certificatesv1.CertificateSigningRequest{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: enrolledCSRName(rec)}, csr)).To(Succeed())
		Expect(csr.Annotations).To(HaveKeyWithValue(enrollment.CSRAnnotationApproval, "Manual"))
		Expect(csr.Status.Conditions).To(BeEmpty())
	})

	It("closes the window, re-enrolls with the existing key after reopening, and invalidates tokens on a generation bump", func() {
		s := newEnrollingSwitch("enroll-leaf-2", "192.0.2.13", "")
		reconcile(s.name)
		_, b := s.fetchBootstrap()
		key := newSwitchKey()

		// A ZTP retry before redemption replaces the token and reports it as
		// an event; redeeming the latest token is not a conflict.
		_, b2 := s.fetchBootstrap()
		Expect(b2.JoinToken).NotTo(Equal(b.JoinToken))
		Expect(recorder.has(s.name, "JoinTokenReissued")).To(BeTrue())
		rec := s.enroll(b2, b2.JoinToken, key)
		Expect(rec.Code).To(Equal(http.StatusCreated), rec.Body.String())
		first := enrolledCSRName(rec)
		Expect(meta.IsStatusConditionTrue(getSwitch(s.name).Status.Conditions, api.SwitchConditionEnrollmentConflict)).To(BeFalse())
		// The replaced token, presented afterwards, is a conflict.
		Expect(s.enroll(b, b.JoinToken, newSwitchKey()).Code).To(Equal(http.StatusConflict))
		Expect(meta.IsStatusConditionTrue(getSwitch(s.name).Status.Conditions, api.SwitchConditionEnrollmentConflict)).To(BeTrue())

		// The window closes.
		now = now.Add(enrollment.DefaultWindow + time.Second)
		Expect(reconcile(s.name).RequeueAfter).To(BeZero())
		sw := getSwitch(s.name)
		Expect(meta.FindStatusCondition(sw.Status.Conditions, api.SwitchConditionProvisioningWindowOpen).Reason).To(Equal("Expired"))
		// After the window closed, ZTP still works, without a bootstrap.
		rec = s.do(http.MethodGet, "/ztp", nil)
		Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
		Expect(rec.Body.String()).To(ContainSubstring("config hostname"))
		Expect(rec.Body.String()).NotTo(ContainSubstring(enrollment.BootstrapPath))
		Expect(rec.Header().Get(ztp.EnrollmentHeader)).To(Equal(enrollment.ReasonWindowClosed))

		// Reopening the window lets the switch re-enroll with its existing
		// key and the same identity, without an ONIE reinstall.
		bump(s.name, func(sw *api.Switch) {
			sw.Spec.Enrollment = &api.SwitchEnrollment{ReopenWindow: "2026-12-01T10:31:00Z"}
		})
		reconcile(s.name)
		_, b3 := s.fetchBootstrap()
		Expect(b3.Username).To(Equal(api.SwitchIdentityUsername(s.name, getSwitch(s.name).UID, 1)))
		rec = s.enroll(b3, b3.JoinToken, key)
		Expect(rec.Code).To(Equal(http.StatusCreated), rec.Body.String())
		second := enrolledCSRName(rec)
		Expect(second).NotTo(Equal(first))
		csr := &certificatesv1.CertificateSigningRequest{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: second}, csr)).To(Succeed())
		req, _ := pem.Decode(csr.Spec.Request)
		parsed, err := x509.ParseCertificateRequest(req.Bytes)
		Expect(err).NotTo(HaveOccurred())
		Expect(parsed.PublicKey.(*ecdsa.PublicKey).Equal(&key.PublicKey)).To(BeTrue())

		// Bumping the generation opens a new window for a new identity; the
		// previous window's token Secret is gone.
		bump(s.name, func(sw *api.Switch) { sw.Spec.ProvisioningGeneration = 2 })
		reconcile(s.name)
		secret := &corev1.Secret{}
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Namespace: enrollment.DefaultNamespace, Name: s.name}, secret))).To(BeTrue())
		rec = s.enroll(b3, b3.JoinToken, key)
		Expect(rec.Code).To(Equal(http.StatusForbidden), rec.Body.String())
		Expect(meta.IsStatusConditionTrue(getSwitch(s.name).Status.Conditions, api.SwitchConditionEnrollmentConflict)).To(BeFalse())
		_, b4 := s.fetchBootstrap()
		Expect(b4.Username).To(Equal(api.SwitchIdentityUsername(s.name, getSwitch(s.name).UID, 2)))

		// The generation must not decrease.
		sw = getSwitch(s.name)
		sw.Spec.ProvisioningGeneration = 1
		Expect(apierrors.IsInvalid(k8sClient.Update(ctx, sw))).To(BeTrue())
	})

	It("does not reopen or extend a window when the Switch's status is wiped or forged", func() {
		s := newEnrollingSwitch("enroll-leaf-wipe", "192.0.2.16", "")
		reconcile(s.name)
		opened := getSwitch(s.name).Status.Enrollment.WindowOpenedAt
		expires := getSwitch(s.name).Status.Enrollment.WindowExpiresAt
		now = now.Add(enrollment.DefaultWindow + time.Second)
		reconcile(s.name)

		// A status wipe, or a restore from a backup without status, leaves
		// the closed window closed.
		sw := getSwitch(s.name)
		sw.Status = api.SwitchStatus{}
		Expect(k8sClient.Status().Update(ctx, sw)).To(Succeed())
		reconcile(s.name)
		got := getSwitch(s.name)
		Expect(got.Status.Enrollment).NotTo(BeNil())
		Expect(got.Status.Enrollment.WindowOpenedAt.Equal(opened)).To(BeTrue(), "window reopened at %v", got.Status.Enrollment.WindowOpenedAt)
		Expect(got.Status.Enrollment.WindowExpiresAt.Equal(expires)).To(BeTrue())
		Expect(meta.FindStatusCondition(got.Status.Conditions, api.SwitchConditionProvisioningWindowOpen).Reason).To(Equal("Expired"))
		Expect(s.do(http.MethodGet, "/ztp", nil).Body.String()).NotTo(ContainSubstring(enrollment.BootstrapPath))

		// A writer of switches/status cannot extend the window either.
		sw = getSwitch(s.name)
		sw.Status.Enrollment.WindowExpiresAt = &metav1.Time{Time: now.Add(time.Hour)}
		Expect(k8sClient.Status().Update(ctx, sw)).To(Succeed())
		Expect(s.do(http.MethodGet, "/ztp", nil).Body.String()).NotTo(ContainSubstring(enrollment.BootstrapPath))
		reconcile(s.name)
		Expect(getSwitch(s.name).Status.Enrollment.WindowExpiresAt.Equal(expires)).To(BeTrue())
		Expect(recorder.has(s.name, "ProvisioningWindowRestored")).To(BeTrue())

		// A window an earlier version kept in status only is recorded as it
		// is, but never longer than a window lasts.
		legacy := newEnrollingSwitch("enroll-leaf-legacywin", "192.0.2.17", "")
		sw = getSwitch(legacy.name)
		sw.Status.Enrollment = &api.SwitchEnrollmentStatus{ProvisioningGeneration: 1,
			WindowOpenedAt: &metav1.Time{Time: now}, WindowExpiresAt: &metav1.Time{Time: now.Add(24 * time.Hour)}}
		Expect(k8sClient.Status().Update(ctx, sw)).To(Succeed())
		reconcile(legacy.name)
		got = getSwitch(legacy.name)
		Expect(got.Annotations).To(HaveKey(enrollment.WindowAnnotation))
		Expect(got.Status.Enrollment.WindowOpenedAt.Unix()).To(Equal(now.Unix()))
		Expect(got.Status.Enrollment.WindowExpiresAt.Unix()).To(Equal(now.Add(enrollment.DefaultWindow).Unix()))
	})

	It("never adopts a status-only window that opens later or lasts longer than one opened now, nor reopens a spent one", func() {
		forge := func(name string, opened, expires time.Time) {
			GinkgoHelper()
			sw := getSwitch(name)
			sw.Status.Enrollment = &api.SwitchEnrollmentStatus{ProvisioningGeneration: sw.Spec.ProvisioningGeneration,
				WindowOpenedAt: &metav1.Time{Time: opened}, WindowExpiresAt: &metav1.Time{Time: expires}}
			Expect(k8sClient.Status().Update(ctx, sw)).To(Succeed())
		}
		dropAnnotation := func(name string) {
			GinkgoHelper()
			sw := getSwitch(name)
			delete(sw.Annotations, enrollment.WindowAnnotation)
			Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		}

		// A status writer cannot open a window that starts in the future and
		// so outlasts --provisioning-window: no version of the controller
		// writes one. It is recorded as closed.
		future := newEnrollingSwitch("enroll-leaf-futurewin", "192.0.2.41", "")
		forge(future.name, now.Add(30*24*time.Hour), now.Add(31*24*time.Hour))
		reconcile(future.name)
		got := getSwitch(future.name)
		Expect(got.Annotations).To(HaveKey(enrollment.WindowAnnotation))
		Expect(enrollment.WindowOpen(got, now)).To(BeFalse())
		Expect(enrollment.WindowOpen(got, now.Add(20*24*time.Hour))).To(BeFalse())
		Expect(got.Status.Enrollment.WindowExpiresAt.Time).NotTo(BeTemporally(">", now.Add(enrollment.DefaultWindow)))
		Expect(meta.FindStatusCondition(got.Status.Conditions, api.SwitchConditionProvisioningWindowOpen).Reason).To(Equal("Expired"))
		Expect(recorder.has(future.name, "ProvisioningWindowRefused")).To(BeTrue())
		// The event names the observed skew, so that replicas with clocks
		// apart can be told from a forged window.
		Expect(recorder.notes(future.name, "ProvisioningWindowRefused")).To(ContainElement(ContainSubstring("720h0m0s ahead of this manager's clock")))
		Expect(future.do(http.MethodGet, "/ztp", nil).Body.String()).NotTo(ContainSubstring(enrollment.BootstrapPath))
		// Nor a later status write.
		forge(future.name, now, now.Add(enrollment.DefaultWindow))
		reconcile(future.name)
		Expect(enrollment.WindowOpen(getSwitch(future.name), now)).To(BeFalse())

		// A window that opened in the past ends no later than it would
		// have, and never later than status says.
		past := newEnrollingSwitch("enroll-leaf-pastwin", "192.0.2.42", "")
		forge(past.name, now.Add(-10*time.Minute), now.Add(31*24*time.Hour))
		reconcile(past.name)
		got = getSwitch(past.name)
		Expect(got.Status.Enrollment.WindowExpiresAt.Unix()).To(Equal(now.Add(-10 * time.Minute).Add(enrollment.DefaultWindow).Unix()))
		Expect(enrollment.WindowOpen(got, now)).To(BeTrue())
		Expect(enrollment.WindowOpen(got, now.Add(enrollment.DefaultWindow))).To(BeFalse())
		short := newEnrollingSwitch("enroll-leaf-shortwin", "192.0.2.43", "")
		forge(short.name, now.Add(-10*time.Minute), now.Add(5*time.Minute))
		reconcile(short.name)
		Expect(getSwitch(short.name).Status.Enrollment.WindowExpiresAt.Unix()).To(Equal(now.Add(5 * time.Minute).Unix()))

		// A spent window stays spent when the annotation is lost (kubectl
		// replace, GitOps) and status is rewritten or wiped: the join token
		// Secret of that window is the evidence.
		spent := newEnrollingSwitch("enroll-leaf-spentwin", "192.0.2.44", "")
		reconcile(spent.name)
		_, _ = spent.fetchBootstrap()
		opened := getSwitch(spent.name).Status.Enrollment.WindowOpenedAt.Time
		expires := getSwitch(spent.name).Status.Enrollment.WindowExpiresAt.Time
		now = now.Add(enrollment.DefaultWindow + time.Second)
		reconcile(spent.name)
		dropAnnotation(spent.name)
		forge(spent.name, now, now.Add(enrollment.DefaultWindow))
		reconcile(spent.name)
		got = getSwitch(spent.name)
		Expect(enrollment.WindowOpen(got, now)).To(BeFalse())
		Expect(got.Status.Enrollment.WindowOpenedAt.Unix()).To(Equal(opened.Unix()))
		Expect(got.Status.Enrollment.WindowExpiresAt.Unix()).To(Equal(expires.Unix()))

		dropAnnotation(spent.name)
		sw := getSwitch(spent.name)
		sw.Status = api.SwitchStatus{}
		Expect(k8sClient.Status().Update(ctx, sw)).To(Succeed())
		reconcile(spent.name)
		got = getSwitch(spent.name)
		Expect(enrollment.WindowOpen(got, now)).To(BeFalse())
		Expect(got.Status.Enrollment.WindowOpenedAt.Unix()).To(Equal(opened.Unix()))
		Expect(spent.do(http.MethodGet, "/ztp", nil).Body.String()).NotTo(ContainSubstring(enrollment.BootstrapPath))
	})

	It("bounds a window recorded in the annotation like one opened now", func() {
		// The annotation is metadata: anyone who can write the Switch can
		// write it, together with a status that reports it.
		forge := func(name string, opened, expires time.Time) {
			GinkgoHelper()
			sw := getSwitch(name)
			rec := enrollment.WindowRecord{ProvisioningGeneration: sw.Spec.ProvisioningGeneration, OpenedAt: opened.UTC(), ExpiresAt: expires.UTC()}
			rec.Annotate(sw)
			Expect(k8sClient.Update(ctx, sw)).To(Succeed())
			sw.Status.Enrollment = rec.Status()
			Expect(k8sClient.Status().Update(ctx, sw)).To(Succeed())
		}

		// A window that lasts ten years ends at its opening plus the window
		// length.
		long := newEnrollingSwitch("enroll-leaf-longrec", "192.0.2.56", "")
		reconcile(long.name)
		forge(long.name, now, now.Add(10*365*24*time.Hour))
		reconcile(long.name)
		got := getSwitch(long.name)
		Expect(got.Status.Enrollment.WindowExpiresAt.Unix()).To(Equal(now.Add(enrollment.DefaultWindow).Unix()))
		rec, ok := enrollment.RecordedWindow(got)
		Expect(ok).To(BeTrue())
		Expect(rec.ExpiresAt.Unix()).To(Equal(now.Add(enrollment.DefaultWindow).Unix()))
		Expect(recorder.has(long.name, "ProvisioningWindowShortened")).To(BeTrue())
		Expect(enrollment.WindowOpen(got, now)).To(BeTrue())
		later := now.Add(365 * 24 * time.Hour)
		now = later
		reconcile(long.name)
		Expect(enrollment.WindowOpen(getSwitch(long.name), later)).To(BeFalse())
		now = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

		// A window that opens in the future is refused and recorded as
		// closed, also when the switch is still within it later on.
		future := newEnrollingSwitch("enroll-leaf-futurerec", "192.0.2.57", "")
		reconcile(future.name)
		forge(future.name, now.Add(24*time.Hour), now.Add(24*time.Hour+enrollment.DefaultWindow))
		reconcile(future.name)
		got = getSwitch(future.name)
		Expect(recorder.has(future.name, "ProvisioningWindowRefused")).To(BeTrue())
		Expect(enrollment.WindowOpen(got, now)).To(BeFalse())
		Expect(enrollment.WindowOpen(got, now.Add(24*time.Hour+time.Minute))).To(BeFalse())
		Expect(got.Status.Enrollment.WindowExpiresAt.Time).NotTo(BeTemporally(">", now))
		Expect(meta.FindStatusCondition(got.Status.Conditions, api.SwitchConditionProvisioningWindowOpen).Reason).To(Equal("Expired"))
		Expect(future.do(http.MethodGet, "/ztp", nil).Body.String()).NotTo(ContainSubstring(enrollment.BootstrapPath))

		// A window the controller recorded a moment ago on a replica whose
		// clock runs ahead is kept as it is.
		skewed := newEnrollingSwitch("enroll-leaf-skewrec", "192.0.2.58", "")
		reconcile(skewed.name)
		forge(skewed.name, now.Add(20*time.Second), now.Add(20*time.Second+enrollment.DefaultWindow))
		reconcile(skewed.name)
		got = getSwitch(skewed.name)
		Expect(got.Status.Enrollment.WindowOpenedAt.Unix()).To(Equal(now.Add(20 * time.Second).Unix()))
		Expect(got.Status.Enrollment.WindowExpiresAt.Unix()).To(Equal(now.Add(20 * time.Second).Add(enrollment.DefaultWindow).Unix()))
		Expect(recorder.has(skewed.name, "ProvisioningWindowRefused")).To(BeFalse())
		Expect(recorder.has(skewed.name, "ProvisioningWindowShortened")).To(BeFalse())
	})

	It("opens a new window on a spec change even when a join token Secret of an earlier window was left behind", func() {
		s := newEnrollingSwitch("enroll-leaf-stalesecret", "192.0.2.45", "")
		tokenKey := client.ObjectKey{Namespace: enrollment.DefaultNamespace, Name: s.name}
		reconcile(s.name)
		_, _ = s.fetchBootstrap()
		w1 := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, tokenKey, w1)).To(Succeed())

		// The spec writer sets reopenWindow; deleting the first window's
		// Secret fails once (the provisioning server wrote it at the same
		// moment). The retry deletes it, although the window is open by then.
		now = now.Add(time.Minute)
		bump(s.name, func(sw *api.Switch) { sw.Spec.Enrollment = &api.SwitchEnrollment{ReopenWindow: "b"} })
		failing := &EnrollmentReconciler{Client: &conflictingSecretDeletes{Client: managerClient, n: 1}, APIReader: managerClient, Recorder: recorder, Now: clock}
		_, err := failing.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: s.name}})
		Expect(apierrors.IsConflict(err)).To(BeTrue(), "%v", err)
		Expect(enrollment.WindowOpen(getSwitch(s.name), now)).To(BeTrue())
		Expect(k8sClient.Get(ctx, tokenKey, &corev1.Secret{})).To(Succeed())
		reconcile(s.name)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, tokenKey, &corev1.Secret{}))).To(BeTrue(), "the stale join token Secret was not deleted")

		// Both windows close. Even if the first window's Secret reappears (a
		// write from a stale read), removing reopenWindow is a spec change
		// after the recorded window and opens a new one; the earlier, spent
		// window is not adopted from the Secret.
		now = now.Add(enrollment.DefaultWindow + time.Second)
		reconcile(s.name)
		Expect(enrollment.WindowOpen(getSwitch(s.name), now)).To(BeFalse())
		stale := w1.DeepCopy()
		stale.ResourceVersion, stale.UID, stale.CreationTimestamp = "", "", metav1.Time{}
		Expect(k8sClient.Create(ctx, stale)).To(Succeed())
		bump(s.name, func(sw *api.Switch) { sw.Spec.Enrollment = nil })
		reconcile(s.name)
		got := getSwitch(s.name)
		Expect(enrollment.WindowOpen(got, now)).To(BeTrue(), "no window opened for the spec change; status %+v", got.Status.Enrollment)
		Expect(got.Status.Enrollment.WindowOpenedAt.Unix()).To(Equal(now.Unix()))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, tokenKey, &corev1.Secret{}))).To(BeTrue())
		_, b := s.fetchBootstrap()
		Expect(s.enroll(b, b.JoinToken, newSwitchKey()).Code).To(Equal(http.StatusCreated))

		// The same spec never reopens its spent window, however often the
		// controller runs.
		now = now.Add(enrollment.DefaultWindow + time.Second)
		reconcile(s.name)
		reconcile(s.name)
		Expect(enrollment.WindowOpen(getSwitch(s.name), now)).To(BeFalse())
	})

	It("never stores a join token for a window that a newer one replaced while the token was issued", func() {
		s := newEnrollingSwitch("enroll-leaf-staleissue", "192.0.2.46", "")
		tokenKey := client.ObjectKey{Namespace: enrollment.DefaultNamespace, Name: s.name}
		reconcile(s.name)
		stale := getSwitch(s.name)

		// A new window opens while the provisioning server works on the read
		// of the first one.
		now = now.Add(time.Minute)
		bump(s.name, func(sw *api.Switch) { sw.Spec.Enrollment = &api.SwitchEnrollment{ReopenWindow: "b"} })
		reconcile(s.name)
		_, err := server.IssueToken(ctx, stale)
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, tokenKey, &corev1.Secret{}))).To(BeTrue(), "a join token Secret of the replaced window was stored")

		// Nor does it overwrite the current window's token.
		_, b := s.fetchBootstrap()
		before := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, tokenKey, before)).To(Succeed())
		_, err = server.IssueToken(ctx, stale)
		Expect(err).To(HaveOccurred())
		after := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, tokenKey, after)).To(Succeed())
		Expect(after.Data).To(Equal(before.Data))
		Expect(s.enroll(b, b.JoinToken, newSwitchKey()).Code).To(Equal(http.StatusCreated))
	})

	It("rejects a Switch whose identity would not fit a certificate common name", func() {
		// switch:<name>:<12-character tag>:<generation> has at most 64
		// characters, so name and generation digits share 43.
		mk := func(name string, gen int64) *api.Switch {
			return &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{MacAddress: "aa:bb:cc:00:00:20", ProvisioningGeneration: gen}}
		}
		name42, name43 := strings.Repeat("a", 42), strings.Repeat("b", 43)
		Expect(api.SwitchIdentityUsername(name42, "uid", 9)).To(HaveLen(api.SwitchIdentityMaxLength))

		err := k8sClient.Create(ctx, mk(name43, 1))
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
		Expect(err.Error()).To(ContainSubstring("64"))
		Expect(k8sClient.Create(ctx, mk(name42, 9))).To(Succeed())
		// Names of switches that do not enroll are not limited.
		Expect(k8sClient.Create(ctx, mk(name43, 0))).To(Succeed())
		// Neither enrolling a long name nor a generation that grows by a
		// digit is accepted.
		sw := getSwitch(name43)
		sw.Spec.ProvisioningGeneration = 1
		Expect(apierrors.IsInvalid(k8sClient.Update(ctx, sw))).To(BeTrue())
		sw = getSwitch(name42)
		sw.Spec.ProvisioningGeneration = 10
		Expect(apierrors.IsInvalid(k8sClient.Update(ctx, sw))).To(BeTrue())
	})

	It("keeps a Switch that predates the CN rule writable and deletable", func() {
		// The CN-length rule must not lock out a Switch created before it
		// existed: status, label and finalizer writes and the deletion
		// must still work, or every reconciler fails and the Switch stays
		// Terminating. Only a change of spec.provisioningGeneration is
		// checked again.
		crdScheme := runtime.NewScheme()
		Expect(apiextensionsv1.AddToScheme(crdScheme)).To(Succeed())
		crdClient, err := client.New(cfg, client.Options{Scheme: crdScheme})
		Expect(err).NotTo(HaveOccurred())
		crdKey := client.ObjectKey{Name: "switches." + api.GroupVersion.Group}
		setRootRules := func(rules apiextensionsv1.ValidationRules) {
			GinkgoHelper()
			Eventually(func() error {
				crd := &apiextensionsv1.CustomResourceDefinition{}
				if err := crdClient.Get(ctx, crdKey, crd); err != nil {
					return err
				}
				crd.Spec.Versions[0].Schema.OpenAPIV3Schema.XValidations = rules
				return crdClient.Update(ctx, crd)
			}).Should(Succeed())
		}
		crd := &apiextensionsv1.CustomResourceDefinition{}
		Expect(crdClient.Get(ctx, crdKey, crd)).To(Succeed())
		Expect(crd.Spec.Versions).To(HaveLen(1))
		shipped := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.XValidations
		Expect(shipped).NotTo(BeEmpty())
		DeferCleanup(func() { setRootRules(shipped) })

		// A Switch created under a CRD without the rule.
		setRootRules(nil)
		legacy := "leaf-rack01-row02-pod03-dc-frankfurt-north1"
		Expect(legacy).To(HaveLen(43))
		mk := func(name string) *api.Switch {
			return &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{"sonic.k8c.io/test"}},
				Spec: api.SwitchSpec{MacAddress: "aa:bb:cc:00:00:21", ProvisioningGeneration: 1}}
		}
		Eventually(func() error { return k8sClient.Create(ctx, mk(legacy)) }).Should(Succeed())

		// The rule is back: a new Switch like it is refused.
		setRootRules(shipped)
		Eventually(func() bool {
			probe := mk(strings.Repeat("c", 43))
			probe.Finalizers = nil
			err := k8sClient.Create(ctx, probe)
			if err == nil {
				Expect(k8sClient.Delete(ctx, probe)).To(Succeed())
			}
			return apierrors.IsInvalid(err)
		}).Should(BeTrue())

		// The existing one still takes status, label and finalizer writes.
		sw := getSwitch(legacy)
		patched := sw.DeepCopy()
		patched.Status.SwitchConfigGeneration = 7
		Expect(k8sClient.Status().Patch(ctx, patched, client.MergeFrom(sw))).To(Succeed())
		sw = getSwitch(legacy)
		patched = sw.DeepCopy()
		patched.Labels = map[string]string{"rack": "01"}
		Expect(k8sClient.Patch(ctx, patched, client.MergeFrom(sw))).To(Succeed())
		// A generation bump is checked again and refused.
		sw = getSwitch(legacy)
		sw.Spec.ProvisioningGeneration = 2
		err = k8sClient.Update(ctx, sw)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
		Expect(err.Error()).To(ContainSubstring("64"))
		// It can be deleted.
		Expect(k8sClient.Delete(ctx, getSwitch(legacy))).To(Succeed())
		sw = getSwitch(legacy)
		sw.Finalizers = nil
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: legacy}, &api.Switch{}))
		}).Should(BeTrue())
	})

	It("does not open a window without serial number and MAC address, and leaves non-enrolling switches alone", func() {
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "enroll-leaf-noserial"}, Spec: api.SwitchSpec{
			MacAddress: "aa:bb:cc:00:00:14", ZTP: &api.ZTP{SourceAddress: "192.0.2.14"}, ProvisioningGeneration: 1,
		}}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		reconcile(sw.Name)
		got := getSwitch(sw.Name)
		Expect(got.Status.Enrollment).To(BeNil())
		Expect(meta.FindStatusCondition(got.Status.Conditions, api.SwitchConditionProvisioningWindowOpen).Reason).To(Equal(enrollment.ReasonMissingIdentity))

		legacy := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "enroll-leaf-legacy"}, Spec: api.SwitchSpec{
			MacAddress: "aa:bb:cc:00:00:15", ZTP: &api.ZTP{SourceAddress: "192.0.2.15"},
		}}
		Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
		reconcile(legacy.Name)
		Expect(getSwitch(legacy.Name).Status.Conditions).To(BeEmpty())
		// Generated ZTP still works for it, without enrollment.
		rec := (&fakeSwitch{handler: handler, remote: "192.0.2.15"}).do(http.MethodGet, "/ztp", nil)
		Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
		Expect(rec.Body.String()).NotTo(ContainSubstring(enrollment.BootstrapPath))
	})
})

func mustRequestBody(s *fakeSwitch, b *enrollment.Bootstrap, csrPEM []byte) []byte {
	GinkgoHelper()
	body, err := json.Marshal(enrollment.EnrollRequest{Switch: b.Switch, Token: b.JoinToken, SerialNumber: s.serial, MACAddress: s.mac,
		CertificateSigningRequest: string(csrPEM)})
	Expect(err).NotTo(HaveOccurred())
	return body
}

// conflictingSecretDeletes fails the next n Secret deletes with a Conflict,
// as when the provisioning server writes the Secret at the same moment.
type conflictingSecretDeletes struct {
	client.Client
	mu sync.Mutex
	n  int
}

func (c *conflictingSecretDeletes) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if _, ok := obj.(*corev1.Secret); ok {
		c.mu.Lock()
		fail := c.n > 0
		if fail {
			c.n--
		}
		c.mu.Unlock()
		if fail {
			return apierrors.NewConflict(corev1.Resource("secrets"), obj.GetName(), fmt.Errorf("injected conflict"))
		}
	}
	return c.Client.Delete(ctx, obj, opts...)
}
