// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	certificatesv1 "k8s.io/api/certificates/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/controller"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// testSigner authenticates envtest's users with client certificates of its
// own CA, which also plays the kubernetes.io/kube-apiserver-client signer:
// envtest runs no kube-controller-manager, and a certificate it issues for
// an approved request authenticates at kube-apiserver like a real one.
type testSigner struct {
	key     *ecdsa.PrivateKey
	cert    *x509.Certificate
	certPEM []byte
	caFile  string
}

func newTestSigner(t *testing.T) *testSigner {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test-kube-apiserver-client-signer"}, IsCA: true,
		BasicConstraintsValid: true, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return &testSigner{key: key, cert: cert, certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// Configure, Start, AddUser and Stop make the signer envtest's
// authenticator (envtest.Authn).
func (s *testSigner) Configure(workDir string, args *envtest.Arguments) error {
	s.caFile = filepath.Join(workDir, "test-signer-ca.crt")
	args.Set("client-ca-file", s.caFile)
	return nil
}

func (s *testSigner) Start() error { return os.WriteFile(s.caFile, s.certPEM, 0o600) }

func (s *testSigner) Stop() error { return nil }

func (s *testSigner) AddUser(user envtest.User, base *rest.Config) (*rest.Config, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	certPEM, err := s.issue(key.Public(), pkix.Name{CommonName: user.Name, Organization: user.Groups}, now.Add(-time.Minute), now.Add(time.Hour))
	if err != nil {
		return nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	cfg := rest.CopyConfig(base)
	cfg.CertData, cfg.KeyData = certPEM, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return cfg, nil
}

func (s *testSigner) issue(pub any, subject pkix.Name, notBefore, notAfter time.Time) ([]byte, error) {
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: subject, NotBefore: notBefore, NotAfter: notAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, s.cert, pub, s.key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

// issueRequest signs a PEM certificate request as the signer does: the
// subject of the request, for spec.expirationSeconds.
func (s *testSigner) issueRequest(requestPEM []byte, notBefore, notAfter time.Time) ([]byte, error) {
	block, _ := pem.Decode(requestPEM)
	if block == nil {
		return nil, fmt.Errorf("no PEM certificate request")
	}
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, err
	}
	return s.issue(req.PublicKey, req.Subject, notBefore, notAfter)
}

// sign issues every approved, unissued request for the
// kube-apiserver-client signer until ctx ends, and records each request it
// issued.
func (s *testSigner) sign(ctx context.Context, t *testing.T, admin client.Client, issued func(certificatesv1.CertificateSigningRequest)) {
	for {
		list := &certificatesv1.CertificateSigningRequestList{}
		if err := admin.List(ctx, list); err != nil && ctx.Err() == nil {
			t.Errorf("signer: %v", err)
		}
		for _, csr := range list.Items {
			if csr.Spec.SignerName != certificatesv1.KubeAPIServerClientSignerName || len(csr.Status.Certificate) > 0 || !enrollment.IsApproved(&csr) ||
				enrollment.IsDenied(&csr) || enrollment.IsFailed(&csr) || csr.Spec.ExpirationSeconds == nil {
				continue
			}
			now := time.Now()
			// kube-controller-manager backdates notBefore.
			cert, err := s.issueRequest(csr.Spec.Request, now.Add(-time.Minute), now.Add(time.Duration(*csr.Spec.ExpirationSeconds)*time.Second))
			if err != nil {
				t.Errorf("signer: %s: %v", csr.Name, err)
				continue
			}
			csr.Status.Certificate = cert
			if err := admin.Status().Update(ctx, &csr); err != nil {
				if ctx.Err() == nil && !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
					t.Errorf("signer: %s: %v", csr.Name, err)
				}
				continue
			}
			issued(csr)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// approverUser is the approver's ServiceAccount user name, which the shipped
// admission policy on its RBAC and Lease writes matches.
const approverUser = "system:serviceaccount:sonic-operator-system:sonic-operator-csr-approver"

// accessEnv is kube-apiserver with the CRDs, the shipped switch-access RBAC
// and admission policy, and the real CSR approver and switch access
// controller running as the approver's ServiceAccount.
type accessEnv struct {
	t        *testing.T
	env      *envtest.Environment
	cfg      *rest.Config
	admin    client.Client
	signer   *testSigner
	approver client.Client
}

func repoFile(p ...string) string {
	return filepath.Join(append([]string{"..", "..", ".."}, p...)...)
}

// manifests decodes every object of a multi-document manifest.
func manifests(t *testing.T, path string) [][]byte {
	t.Helper()
	data, err := os.ReadFile(repoFile(path))
	if err != nil {
		t.Fatal(err)
	}
	var out [][]byte
	for _, part := range strings.Split(string(data), "\n---") {
		if strings.TrimSpace(part) != "" {
			out = append(out, []byte(part))
		}
	}
	return out
}

func newAccessEnv(t *testing.T) *accessEnv {
	t.Helper()
	assets := envtestAssets()
	if assets == "" {
		t.Skip("envtest binaries not found; run make setup-envtest or make test")
	}
	signer := newTestSigner(t)
	env := &envtest.Environment{
		CRDDirectoryPaths: []string{repoFile("config", "crd", "bases")}, ErrorIfCRDPathMissing: true, BinaryAssetsDirectory: assets,
		ControlPlane: envtest.ControlPlane{APIServer: &envtest.APIServer{SecureServing: envtest.SecureServing{Authn: signer}}},
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	admin, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for _, ns := range []string{api.SwitchConfigNamespace, enrollment.DefaultNamespace} {
		if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatal(err)
		}
	}
	// The shipped switch-access RBAC: the approver's ClusterRole and Roles
	// bound to its ServiceAccount, the switch group's create on CSRs, and
	// the admission policy on the approver's writes.
	bind := func(name, kind, namespace string) {
		var b client.Object
		subjects := []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: approverUser}}
		ref := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kind, Name: name}
		if kind == "ClusterRole" {
			b = &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "test-" + name}, RoleRef: ref, Subjects: subjects}
		} else {
			b = &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "test-" + name, Namespace: namespace}, RoleRef: ref, Subjects: subjects}
		}
		if err := admin.Create(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{
		"config/switch-access/approver_role.yaml", "config/switch-access/access_role.yaml",
		"config/switch-access/approver_enrollment_role.yaml", "config/switch-access/switch_role.yaml",
		"config/switch-access/switch_role_binding.yaml", "config/switch-access/approver_rbac_policy.yaml",
		"config/switch-access/switch_policy.yaml",
	} {
		for _, doc := range manifests(t, path) {
			kind := &metav1.TypeMeta{}
			if err := yaml.Unmarshal(doc, kind); err != nil {
				t.Fatal(err)
			}
			var obj client.Object
			switch kind.Kind {
			case "RoleBinding":
				// Binds the real ServiceAccount; the test binds its user.
				continue
			case "ClusterRole":
				obj = &rbacv1.ClusterRole{}
			case "ClusterRoleBinding":
				obj = &rbacv1.ClusterRoleBinding{}
			case "Role":
				obj = &rbacv1.Role{}
			case "ValidatingAdmissionPolicy":
				obj = &admissionregistrationv1.ValidatingAdmissionPolicy{}
			case "ValidatingAdmissionPolicyBinding":
				obj = &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
			default:
				t.Fatalf("%s: unexpected %s", path, kind.Kind)
			}
			if err := yaml.UnmarshalStrict(doc, obj); err != nil {
				t.Fatal(err)
			}
			if err := admin.Create(ctx, obj); err != nil {
				t.Fatal(err)
			}
			switch {
			case path == "config/switch-access/approver_role.yaml":
				bind(obj.GetName(), "ClusterRole", "")
			case kind.Kind == "Role":
				bind(obj.GetName(), "Role", obj.GetNamespace())
			}
		}
	}
	approverIdentity, err := env.AddUser(envtest.User{Name: approverUser}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	approver, err := client.New(approverIdentity.Config(), client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	// Wait until the policy is in force: a ClusterRole outside the
	// per-switch names is refused.
	eventually(t, "the approver's admission policy is in force", func() bool {
		probe := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "approver-policy-probe"}}
		err := approver.Create(ctx, probe)
		if err == nil {
			_ = admin.Delete(ctx, probe)
			return false
		}
		return strings.Contains(err.Error(), "sonic-operator-csr-approver-rbac")
	})

	// And the policies on a switch's own writes: a switch may not create a
	// renewal request under another switch's name. The switchlet under test
	// then renews its Lease and its certificate with both in force.
	probeName := api.SwitchIdentityUsername("policy-probe", "00000000-0000-0000-0000-000000000000", 1)
	probeIdentity, err := env.AddUser(envtest.User{Name: probeName, Groups: []string{api.SwitchIdentityGroup}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	probe, err := client.New(probeIdentity.Config(), client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	probeKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	probeDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: probeName, Organization: []string{api.SwitchIdentityGroup}},
	}, probeKey)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the switch's admission policy on renewal requests is in force", func() bool {
		squat := &certificatesv1.CertificateSigningRequest{
			ObjectMeta: metav1.ObjectMeta{Name: enrollment.RenewalCSRName("another-switch")},
			Spec: certificatesv1.CertificateSigningRequestSpec{
				Request:    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: probeDER}),
				SignerName: certificatesv1.KubeAPIServerClientSignerName,
				Usages:     []certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature, certificatesv1.UsageClientAuth},
			},
		}
		err := probe.Create(ctx, squat)
		if err == nil {
			_ = admin.Delete(ctx, squat)
			return false
		}
		return strings.Contains(err.Error(), "sonic-operator-switch-csr")
	})

	// The approver process: the CSR approver and the switch access
	// controller in a manager of the approver's identity.
	mgr, err := ctrl.NewManager(approverIdentity.Config(), ctrl.Options{
		Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	access := &controller.SwitchAccessReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader()}
	if err := access.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	if err := (&controller.CSRApproverReconciler{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Access: access,
		EnrollmentRequester: "system:serviceaccount:sonic-operator-system:sonic-operator-controller-manager",
	}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	mctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := mgr.Start(mctx); err != nil {
			t.Errorf("approver manager: %v", err)
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	return &accessEnv{t: t, env: env, cfg: cfg, admin: admin, signer: signer, approver: approver}
}

// enrolledSwitch creates a Switch whose enrollment was approved at
// provisioning generation 1, as the approver records it, and waits until
// the switch access controller granted its access.
func (e *accessEnv) enrolledSwitch(name string) *api.Switch {
	e.t.Helper()
	ctx := e.t.Context()
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{
		MacAddress: "aa:bb:cc:00:00:02", SerialNumber: "SN-" + name, ProvisioningGeneration: 1, ConfigDelivery: api.ConfigDeliverySwitchlet,
	}}
	if err := e.admin.Create(ctx, sw); err != nil {
		e.t.Fatal(err)
	}
	sw.Status.EnrolledProvisioningGeneration = 1
	if err := e.admin.Status().Update(ctx, sw); err != nil {
		e.t.Fatal(err)
	}
	username := api.SwitchIdentityUsername(name, sw.UID, 1)
	eventually(e.t, "the switch's RoleBinding and renewal ClusterRoleBinding", func() bool {
		rb, crb := &rbacv1.RoleBinding{}, &rbacv1.ClusterRoleBinding{}
		return e.admin.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: controller.SwitchRoleName(username)}, rb) == nil &&
			metav1.IsControlledBy(rb, sw) &&
			e.admin.Get(ctx, client.ObjectKey{Name: controller.SwitchRenewalRoleName(username)}, crb) == nil && metav1.IsControlledBy(crb, sw)
	})
	return sw
}

func (e *accessEnv) lease(name string) *coordinationv1.Lease {
	e.t.Helper()
	l := &coordinationv1.Lease{}
	if err := e.admin.Get(e.t.Context(), client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, l); err != nil {
		e.t.Fatal(err)
	}
	return l
}

// recordingApplier applies every generation and remembers it like the
// transaction engine.
type recordingApplier struct {
	mu      sync.Mutex
	applied []int64
	last    *txn.Generation
}

func (a *recordingApplier) ApplySwitchConfig(_ context.Context, d *agent.SwitchConfigDelivery) (switchlet.ApplyResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.applied = append(a.applied, d.Generation)
	a.last = &txn.Generation{UID: d.SwitchConfigUID, Number: d.Generation}
	return switchlet.ApplyResult{}, nil
}

func (a *recordingApplier) EngineStatus(context.Context) (txn.Status, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return txn.Status{Applied: a.last}, nil
}

func (a *recordingApplier) Claims(context.Context) ([]string, error)       { return nil, nil }
func (a *recordingApplier) OwnershipUnknown(context.Context) (bool, error) { return false, nil }

func (a *recordingApplier) has(gen int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, g := range a.applied {
		if g == gen {
			return true
		}
	}
	return false
}

// The switchlet renews its client certificate end to end with the shipped
// RBAC and the real approver: it creates its renewal request under the
// fixed name, the approver approves it as a renewal of the switch's own
// identity, the switch reads the issued certificate back through the
// per-switch ClusterRole the access controller granted, installs it,
// deletes the request, and keeps watching its SwitchConfig and renewing
// its Lease with the new certificate after the old one expired. The
// switch's own Lease writes, with the certificate-expiry annotation, are
// not subject to the approver's admission policy.
func TestSwitchletRenewsItsCertificateThroughTheApprover(t *testing.T) {
	e := newAccessEnv(t)
	ctx := t.Context()
	const name = "renew-leaf"
	sw := e.enrolledSwitch(name)
	username := api.SwitchIdentityUsername(name, sw.UID, 1)
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: name}, Spec: vrfs("Vrf1")}
	if err := e.admin.Create(ctx, sc); err != nil {
		t.Fatal(err)
	}

	// The signer issued the enrolled certificate; it is due for renewal in
	// two seconds and expires 15 seconds from now.
	dir := filepath.Join(t.TempDir(), "credentials")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	creds, err := switchlet.OpenCredentials(dir)
	if err != nil {
		t.Fatal(err)
	}
	key, err := creds.Key()
	if err != nil {
		t.Fatal(err)
	}
	req, err := switchlet.CertificateRequest(key, username)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	enrolled, err := e.signer.issueRequest(req, now.Add(-24*time.Second), now.Add(15*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if err := creds.Install(enrolled, username); err != nil {
		t.Fatal(err)
	}
	_, oldLeaf := creds.Current()

	var mu sync.Mutex
	var renewals []certificatesv1.CertificateSigningRequest
	sctx, stopSigner := context.WithCancel(ctx)
	signed := make(chan struct{})
	go func() {
		defer close(signed)
		e.signer.sign(sctx, t, e.admin, func(csr certificatesv1.CertificateSigningRequest) {
			mu.Lock()
			renewals = append(renewals, csr)
			mu.Unlock()
		})
	}()
	t.Cleanup(func() { stopSigner(); <-signed })

	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(e.cfg.CAData)
	applier := &recordingApplier{}
	sl, err := switchlet.New(switchlet.Config{
		Endpoint: switchlet.Endpoint{Server: e.cfg.Host, CA: pool}, Credentials: creds, Name: name, Username: username,
		Applier: applier, DriverVersion: "test", RenewInterval: 200 * time.Millisecond,
		MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond, RequestTimeout: 5 * time.Second,
		Renewal: &switchlet.RenewalConfig{Retry: 200 * time.Millisecond}, Logf: t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	rctx, stop := context.WithCancel(ctx)
	ran := make(chan struct{})
	go func() { defer close(ran); sl.Run(rctx) }()
	t.Cleanup(func() { stop(); <-ran })

	eventually(t, "the first generation is applied and the Lease renewed with the enrolled certificate", func() bool {
		l := e.lease(name)
		return applier.has(1) && l.Spec.HolderIdentity != nil && *l.Spec.HolderIdentity == username &&
			l.Annotations[api.LeaseAnnotationClientCertificateNotAfter] == oldLeaf.NotAfter.UTC().Format(time.RFC3339)
	})

	// Renewed: a new key and a certificate issued for the approved request.
	eventually(t, "the renewed certificate is installed", func() bool {
		_, leaf := creds.Current()
		return leaf.NotAfter.After(oldLeaf.NotAfter.Add(time.Minute))
	})
	_, newLeaf := creds.Current()
	if newLeaf.Subject.CommonName != username {
		t.Fatalf("renewed certificate is for %q, want %q", newLeaf.Subject.CommonName, username)
	}
	if k, _ := creds.Key(); k.Public().(*ecdsa.PublicKey).Equal(key.Public()) {
		t.Fatal("the renewal did not rotate the key")
	}
	mu.Lock()
	issued := append([]certificatesv1.CertificateSigningRequest(nil), renewals...)
	mu.Unlock()
	if len(issued) != 1 {
		t.Fatalf("%d requests issued, want the one renewal", len(issued))
	}
	r := issued[0]
	if r.Name != enrollment.RenewalCSRName(name) || r.Spec.Username != username || enrollment.ClassifyCSR(&r, "") != enrollment.CSRRenewal {
		t.Fatalf("renewal request %s by %s (%s)", r.Name, r.Spec.Username, enrollment.ClassifyCSR(&r, ""))
	}
	approved := false
	for _, c := range r.Status.Conditions {
		approved = approved || (c.Type == certificatesv1.CertificateApproved && c.Reason == "SonicOperatorApproved")
	}
	if !approved {
		t.Fatalf("the renewal was not approved by the approver: %+v", r.Status.Conditions)
	}
	// The switch deleted the collected request, freeing the name.
	eventually(t, "the collected renewal request is deleted", func() bool {
		return apierrors.IsNotFound(e.admin.Get(ctx, client.ObjectKey{Name: r.Name}, &certificatesv1.CertificateSigningRequest{}))
	})

	// After the enrolled certificate expired, every request must
	// authenticate with the renewed one: the watch delivers a new
	// generation, and the Lease is renewed with the new expiry.
	time.Sleep(time.Until(oldLeaf.NotAfter) + time.Second)
	cur := &api.SwitchConfig{}
	if err := e.admin.Get(ctx, client.ObjectKeyFromObject(sc), cur); err != nil {
		t.Fatal(err)
	}
	cur.Spec = vrfs("Vrf1", "Vrf2")
	if err := e.admin.Update(ctx, cur); err != nil {
		t.Fatal(err)
	}
	expired := time.Now()
	eventually(t, "the switchlet applies the next generation and renews its Lease with the renewed certificate", func() bool {
		l := e.lease(name)
		return applier.has(cur.Generation) && l.Spec.RenewTime != nil && l.Spec.RenewTime.After(expired) &&
			l.Annotations[api.LeaseAnnotationClientCertificateNotAfter] == newLeaf.NotAfter.UTC().Format(time.RFC3339)
	})
	if p := sl.RenewalProblem(); p != nil {
		t.Fatalf("renewal problem: %v", p)
	}
}

// A Switch deleted and created again under the same name keeps its Lease,
// which the earlier switchlet annotated with its certificate's expiry. The
// approver hands the Lease over to the new Switch; the shipped admission
// policy admits an approver write only without annotations, so the
// hand-over drops the earlier holder's annotation with its record, and the
// new switch is granted its access.
func TestApproverHandsOverAnAnnotatedLease(t *testing.T) {
	e := newAccessEnv(t)
	ctx := t.Context()
	const name = "lease-leaf"
	first := e.enrolledSwitch(name)

	// The switch renews its Lease with its own identity, as the
	// switchlet's heartbeat does, with the certificate-expiry annotation.
	username := api.SwitchIdentityUsername(name, first.UID, 1)
	user, err := e.env.AddUser(envtest.User{Name: username, Groups: []string{api.SwitchIdentityGroup}}, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	switchClient, err := client.New(user.Config(), client.Options{Scheme: e.admin.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	l := &coordinationv1.Lease{}
	if err := switchClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, l); err != nil {
		t.Fatal(err)
	}
	l.Annotations = map[string]string{api.LeaseAnnotationClientCertificateNotAfter: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
	// The holder is the switch's user name, as the switchlet writes it and
	// as the policy on a switch's Lease writes requires.
	l.Spec.HolderIdentity = ptr.To(username)
	if err := switchClient.Update(ctx, l); err != nil {
		t.Fatalf("the switch's own Lease write: %v", err)
	}

	// The Switch is deleted and created again. envtest runs no garbage
	// collector, so the Lease stays, as it does until garbage collection
	// gets to it.
	if err := e.admin.Delete(ctx, first); err != nil {
		t.Fatal(err)
	}
	firstUser := api.SwitchIdentityUsername(name, first.UID, 1)
	eventually(t, "the earlier switch's access is revoked", func() bool {
		return apierrors.IsNotFound(e.admin.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: controller.SwitchRoleName(firstUser)}, &rbacv1.RoleBinding{}))
	})
	second := e.enrolledSwitch(name)
	handed := e.lease(name)
	if !metav1.IsControlledBy(handed, second) {
		t.Fatalf("the Lease was not handed to the new Switch: %+v", handed.OwnerReferences)
	}
	if _, ok := handed.Annotations[api.LeaseAnnotationClientCertificateNotAfter]; ok || handed.Spec.HolderIdentity != nil {
		t.Fatalf("the earlier holder's record was kept: %v %+v", handed.Annotations, handed.Spec)
	}
}
