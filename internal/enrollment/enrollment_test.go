// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

func csrPEM(t *testing.T, key crypto.Signer, tmpl *x509.CertificateRequest) string {
	t.Helper()
	der, err := x509.CreateCertificateRequest(rand.Reader, tmpl, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

// leaf1Identity is the identity of the fixture's switch leaf-1 (UID
// uid-leaf-1) at provisioning generation 3.
var leaf1Identity = api.SwitchIdentityUsername("leaf-1", "uid-leaf-1", 3)

func TestSwitchIdentityIsUniquePerObject(t *testing.T) {
	a := api.SwitchIdentityUsername("leaf-1", "6f1c1f0e-0000-4000-8000-000000000001", 1)
	b := api.SwitchIdentityUsername("leaf-1", "6f1c1f0e-0000-4000-8000-000000000002", 1)
	if a == b {
		t.Fatalf("two Switch objects named leaf-1 share the identity %s", a)
	}
	if !strings.HasPrefix(a, "switch:leaf-1:") || !strings.HasSuffix(a, ":1") || len(a) != len("switch:leaf-1::1")+api.SwitchIdentityTagLength {
		t.Fatalf("unexpected identity format %q", a)
	}
}

func TestParseSwitchCSR(t *testing.T) {
	p256, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	p224, _ := ecdsa.GenerateKey(elliptic.P224(), rand.Reader)
	_, ed, _ := ed25519.GenerateKey(rand.Reader)
	rsa1024, _ := rsa.GenerateKey(rand.Reader, 1024)
	subject := pkix.Name{CommonName: leaf1Identity, Organization: []string{api.SwitchIdentityGroup}}
	good := csrPEM(t, p256, &x509.CertificateRequest{Subject: subject})

	for _, tc := range []struct {
		name  string
		pem   string
		valid bool
	}{
		{"p256", good, true},
		{"ed25519", csrPEM(t, ed, &x509.CertificateRequest{Subject: subject}), true},
		{"other switch", csrPEM(t, p256, &x509.CertificateRequest{Subject: pkix.Name{CommonName: api.SwitchIdentityUsername("leaf-2", "uid-leaf-1", 3), Organization: []string{api.SwitchIdentityGroup}}}), false},
		{"other generation", csrPEM(t, p256, &x509.CertificateRequest{Subject: pkix.Name{CommonName: api.SwitchIdentityUsername("leaf-1", "uid-leaf-1", 2), Organization: []string{api.SwitchIdentityGroup}}}), false},
		{"earlier Switch object", csrPEM(t, p256, &x509.CertificateRequest{Subject: pkix.Name{CommonName: api.SwitchIdentityUsername("leaf-1", "uid-of-a-deleted-leaf-1", 3), Organization: []string{api.SwitchIdentityGroup}}}), false},
		{"no object tag", csrPEM(t, p256, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "switch:leaf-1:3", Organization: []string{api.SwitchIdentityGroup}}}), false},
		{"masters", csrPEM(t, p256, &x509.CertificateRequest{Subject: pkix.Name{CommonName: leaf1Identity, Organization: []string{"system:masters"}}}), false},
		{"extra group", csrPEM(t, p256, &x509.CertificateRequest{Subject: pkix.Name{CommonName: leaf1Identity, Organization: []string{api.SwitchIdentityGroup, "system:masters"}}}), false},
		{"extra subject field", csrPEM(t, p256, &x509.CertificateRequest{Subject: pkix.Name{CommonName: leaf1Identity, Organization: []string{api.SwitchIdentityGroup}, OrganizationalUnit: []string{"x"}}}), false},
		{"dns san", csrPEM(t, p256, &x509.CertificateRequest{Subject: subject, DNSNames: []string{"kubernetes"}}), false},
		{"ip san", csrPEM(t, p256, &x509.CertificateRequest{Subject: subject, IPAddresses: []net.IP{net.ParseIP("10.0.0.1")}}), false},
		{"extension", csrPEM(t, p256, &x509.CertificateRequest{Subject: subject, ExtraExtensions: []pkix.Extension{{Id: asn1.ObjectIdentifier{1, 2, 3, 4}, Value: []byte{5, 0}}}}), false},
		{"p224", csrPEM(t, p224, &x509.CertificateRequest{Subject: subject}), false},
		{"rsa1024", csrPEM(t, rsa1024, &x509.CertificateRequest{Subject: subject}), false},
		// Parsing leaves ExtraNames empty: unknown attributes and repeated
		// CN or O show only in Subject.Names and the raw subject.
		{"unknown subject attribute", csrPEM(t, p256, &x509.CertificateRequest{Subject: pkix.Name{CommonName: leaf1Identity, Organization: []string{api.SwitchIdentityGroup},
			ExtraNames: []pkix.AttributeTypeAndValue{{Type: asn1.ObjectIdentifier{0, 9, 2342, 19200300, 100, 1, 1}, Value: "uid"}}}}), false},
		{"second common name", csrPEM(t, p256, &x509.CertificateRequest{Subject: pkix.Name{CommonName: leaf1Identity, Organization: []string{api.SwitchIdentityGroup},
			ExtraNames: []pkix.AttributeTypeAndValue{{Type: asn1.ObjectIdentifier{2, 5, 4, 3}, Value: "system:node:leaf-1"}}}}), false},
		{"common name hidden before the expected one", csrPEM(t, p256, &x509.CertificateRequest{RawSubject: rawSubject(t,
			pkix.RelativeDistinguishedNameSET{{Type: asn1.ObjectIdentifier{2, 5, 4, 3}, Value: "system:node:leaf-1"}},
			pkix.RelativeDistinguishedNameSET{{Type: asn1.ObjectIdentifier{2, 5, 4, 10}, Value: api.SwitchIdentityGroup}},
			pkix.RelativeDistinguishedNameSET{{Type: asn1.ObjectIdentifier{2, 5, 4, 3}, Value: leaf1Identity}})}), false},
		{"multi-valued RDN", csrPEM(t, p256, &x509.CertificateRequest{RawSubject: rawSubject(t,
			pkix.RelativeDistinguishedNameSET{{Type: asn1.ObjectIdentifier{2, 5, 4, 10}, Value: api.SwitchIdentityGroup}, {Type: asn1.ObjectIdentifier{2, 5, 4, 3}, Value: leaf1Identity}})}), false},
		{"subject in raw order CN, O", csrPEM(t, p256, &x509.CertificateRequest{RawSubject: rawSubject(t,
			pkix.RelativeDistinguishedNameSET{{Type: asn1.ObjectIdentifier{2, 5, 4, 3}, Value: leaf1Identity}},
			pkix.RelativeDistinguishedNameSET{{Type: asn1.ObjectIdentifier{2, 5, 4, 10}, Value: api.SwitchIdentityGroup}})}), true},
		{"challenge password attribute", csrPEM(t, p256, &x509.CertificateRequest{Subject: subject, Attributes: []pkix.AttributeTypeAndValueSET{{
			Type: asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 7}, Value: [][]pkix.AttributeTypeAndValue{{{Type: asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 7}, Value: "secret"}}},
		}}}), false},
		{"not pem", "garbage", false},
		{"trailing data", good + "trailing", false},
		{"wrong block", strings.Replace(good, "CERTIFICATE REQUEST", "CERTIFICATE", 2), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseSwitchCSR(tc.pem, leaf1Identity)
			if tc.valid && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.valid && err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func rawSubject(t *testing.T, rdns ...pkix.RelativeDistinguishedNameSET) []byte {
	t.Helper()
	der, err := asn1.Marshal(pkix.RDNSequence(rdns))
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func TestTokenHashing(t *testing.T) {
	token, hash, err := newToken()
	if err != nil {
		t.Fatal(err)
	}
	if len(token) < 40 || strings.Contains(hash, token) {
		t.Fatalf("token %q too short or contained in its hash", token)
	}
	if !tokenMatches(token, hash) || tokenMatches(token+"x", hash) || tokenMatches(token, "zz") {
		t.Fatal("token comparison is wrong")
	}
	other, _, _ := newToken()
	if other == token {
		t.Fatal("tokens repeat")
	}
}

// fixture builds a Server on a fake client with one enrolling switch whose
// window is open.
type fixture struct {
	c      client.Client
	raw    client.Client
	server *Server
	sw     *api.Switch
	now    time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{api.AddToScheme, corev1.AddToScheme, certificatesv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	sw := &api.Switch{
		ObjectMeta: metav1.ObjectMeta{Name: "leaf-1", UID: "uid-leaf-1"},
		Spec:       api.SwitchSpec{MacAddress: "AA:BB:CC:DD:EE:01", SerialNumber: "SN1", ProvisioningGeneration: 3},
	}
	window := NewWindowRecord(sw, now, DefaultWindow)
	window.Annotate(sw)
	sw.Status.Enrollment = window.Status()
	// kube-apiserver sets spec.username to the creator; the fake client
	// does not, so the fixture plays the provisioning server's identity.
	raw := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sw).WithStatusSubresource(&api.Switch{}).Build()
	c := interceptor.NewClient(raw, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if csr, ok := obj.(*certificatesv1.CertificateSigningRequest); ok {
				csr.Spec.Username = fixtureRequester
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	f := &fixture{c: c, raw: raw, sw: sw, now: now}
	f.server = NewServer(c, c, Options{Requester: fixtureRequester, Now: func() time.Time { return f.now }})
	return f
}

const fixtureRequester = "system:serviceaccount:sonic-operator-system:sonic-operator-controller-manager"

func (f *fixture) request(t *testing.T, token string) *EnrollRequest {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	return &EnrollRequest{
		Switch: "leaf-1", Token: token, SerialNumber: "SN1", MACAddress: "aa:bb:cc:dd:ee:01",
		CertificateSigningRequest: csrPEM(t, key, &x509.CertificateRequest{Subject: pkix.Name{CommonName: leaf1Identity, Organization: []string{api.SwitchIdentityGroup}}}),
	}
}

func status(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

func TestConcurrentRedemptionsSucceedOnce(t *testing.T) {
	f := newFixture(t)
	token, err := f.server.IssueToken(context.Background(), f.sw)
	if err != nil {
		t.Fatal(err)
	}
	before := testutil.ToFloat64(enrollmentConflicts.WithLabelValues("leaf-1"))

	const n = 8
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := range n {
		req := f.request(t, token)
		wg.Go(func() {
			_, code, err := f.server.Redeem(context.Background(), req)
			if err != nil {
				code = status(err)
			}
			codes[i] = code
		})
	}
	wg.Wait()
	created, conflicts := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflicts++
		default:
			t.Errorf("unexpected status %d", c)
		}
	}
	if created != 1 || conflicts != n-1 {
		t.Fatalf("created=%d conflicts=%d, want 1 and %d", created, conflicts, n-1)
	}
	csrs := &certificatesv1.CertificateSigningRequestList{}
	if err := f.c.List(context.Background(), csrs); err != nil {
		t.Fatal(err)
	}
	if len(csrs.Items) != 1 {
		t.Fatalf("%d CertificateSigningRequests, want 1", len(csrs.Items))
	}
	if got := testutil.ToFloat64(enrollmentConflicts.WithLabelValues("leaf-1")) - before; got != n-1 {
		t.Errorf("conflict metric rose by %v, want %d", got, n-1)
	}
	sw := &api.Switch{}
	if err := f.c.Get(context.Background(), client.ObjectKey{Name: "leaf-1"}, sw); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range sw.Status.Conditions {
		found = found || (c.Type == api.SwitchConditionEnrollmentConflict && c.Status == metav1.ConditionTrue)
	}
	if !found {
		t.Error("EnrollmentConflict is not set on the Switch")
	}
}

func (f *fixture) conflictSet(t *testing.T) bool {
	t.Helper()
	sw := &api.Switch{}
	if err := f.c.Get(context.Background(), client.ObjectKey{Name: "leaf-1"}, sw); err != nil {
		t.Fatal(err)
	}
	for _, c := range sw.Status.Conditions {
		if c.Type == api.SwitchConditionEnrollmentConflict && c.Status == metav1.ConditionTrue {
			return true
		}
	}
	return false
}

func conflictCount() float64 {
	return testutil.ToFloat64(enrollmentConflicts.WithLabelValues("leaf-1"))
}

func (f *fixture) issue(t *testing.T) string {
	t.Helper()
	token, err := f.server.IssueToken(context.Background(), f.sw)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// A ZTP retry before redemption replaces the token; redeeming the latest
// token is the normal case and raises no alarm.
func TestReissueBeforeRedemptionIsNoConflict(t *testing.T) {
	f := newFixture(t)
	before := conflictCount()
	f.issue(t)
	f.issue(t)
	latest := f.issue(t)
	if _, code, err := f.server.Redeem(context.Background(), f.request(t, latest)); err != nil || code != http.StatusCreated {
		t.Fatalf("redeeming the latest token: %d %v", code, err)
	}
	if got := conflictCount() - before; got != 0 {
		t.Errorf("conflict metric rose by %v on a plain retry", got)
	}
	if f.conflictSet(t) {
		t.Error("EnrollmentConflict set on a plain retry")
	}
}

// Order 1: the switch fetches T1, an attacker fetches T2 (T1 superseded) and
// redeems it first; the switch then presents T1.
func TestSupersededTokenAfterRedemptionIsConflict(t *testing.T) {
	f := newFixture(t)
	before := conflictCount()
	t1 := f.issue(t)
	t2 := f.issue(t)
	if _, code, err := f.server.Redeem(context.Background(), f.request(t, t2)); err != nil || code != http.StatusCreated {
		t.Fatalf("attacker redeem: %d %v", code, err)
	}
	if _, _, err := f.server.Redeem(context.Background(), f.request(t, t1)); status(err) != http.StatusConflict {
		t.Fatalf("superseded token after redemption: %v", err)
	}
	if got := conflictCount() - before; got != 1 {
		t.Errorf("conflict metric rose by %v, want 1", got)
	}
	if !f.conflictSet(t) {
		t.Error("EnrollmentConflict is not set")
	}
}

// Order 1b: the superseded token is presented before the current one is
// redeemed. That is reported, and the current token is then refused too.
func TestSupersededTokenBeforeRedemptionBlocksTheWindow(t *testing.T) {
	f := newFixture(t)
	before := conflictCount()
	t1 := f.issue(t)
	t2 := f.issue(t)
	if _, _, err := f.server.Redeem(context.Background(), f.request(t, t1)); status(err) != http.StatusConflict {
		t.Fatalf("superseded token: %v", err)
	}
	if _, _, err := f.server.Redeem(context.Background(), f.request(t, t2)); status(err) != http.StatusConflict {
		t.Fatalf("current token after a superseded one was presented: %v", err)
	}
	// A reissue keeps the window blocked.
	t3 := f.issue(t)
	if _, _, err := f.server.Redeem(context.Background(), f.request(t, t3)); status(err) != http.StatusConflict {
		t.Fatalf("reissued token after a superseded one was presented: %v", err)
	}
	if got := conflictCount() - before; got != 3 {
		t.Errorf("conflict metric rose by %v, want 3", got)
	}
	if !f.conflictSet(t) {
		t.Error("EnrollmentConflict is not set")
	}
	csrs := &certificatesv1.CertificateSigningRequestList{}
	if err := f.c.List(context.Background(), csrs); err != nil || len(csrs.Items) != 0 {
		t.Fatalf("%d CertificateSigningRequests created, want 0 (%v)", len(csrs.Items), err)
	}
}

// Order 2: the attacker fetches and redeems first; the switch's ZTP request
// is then refused and reported.
func TestIssueAfterRedemptionIsConflict(t *testing.T) {
	f := newFixture(t)
	before := conflictCount()
	t1 := f.issue(t)
	if _, code, err := f.server.Redeem(context.Background(), f.request(t, t1)); err != nil || code != http.StatusCreated {
		t.Fatalf("redeem: %d %v", code, err)
	}
	if _, err := f.server.IssueToken(context.Background(), f.sw); status(err) != http.StatusConflict {
		t.Fatalf("issue after redemption: %v", err)
	}
	if got := conflictCount() - before; got != 1 {
		t.Errorf("conflict metric rose by %v, want 1", got)
	}
	if !f.conflictSet(t) {
		t.Error("EnrollmentConflict is not set")
	}
}

// An unknown token still gets the uniform refusal and no conflict.
func TestUnknownTokenIsNoConflict(t *testing.T) {
	f := newFixture(t)
	before := conflictCount()
	f.issue(t)
	_, _, err := f.server.Redeem(context.Background(), f.request(t, "not-a-token"))
	if status(err) != http.StatusForbidden || err.Error() != "enrollment refused" {
		t.Fatalf("unknown token: %v", err)
	}
	if conflictCount() != before || f.conflictSet(t) {
		t.Error("an unknown token was reported as a conflict")
	}
}

// A genuine token presented with a serial number or MAC address that does
// not match is counted; after maxBindingMismatches the window's token is not
// redeemed any more, also not with the right binding or after a reissue,
// and the conflict is reported. Fewer mismatches leave it redeemable.
func TestBindingMismatchesInvalidateTheToken(t *testing.T) {
	wrong := func(f *fixture, token string) *EnrollRequest {
		req := f.request(t, token)
		req.SerialNumber = "SN-guess"
		return req
	}
	f := newFixture(t)
	token := f.issue(t)
	for range maxBindingMismatches - 1 {
		if _, _, err := f.server.Redeem(context.Background(), wrong(f, token)); status(err) != http.StatusForbidden {
			t.Fatalf("binding mismatch: %v", err)
		}
	}
	if f.conflictSet(t) {
		t.Fatal("EnrollmentConflict set below the mismatch limit")
	}
	if _, code, err := f.server.Redeem(context.Background(), f.request(t, token)); err != nil || code != http.StatusCreated {
		t.Fatalf("redeeming with the right binding below the limit: %d %v", code, err)
	}

	f = newFixture(t)
	before := conflictCount()
	token = f.issue(t)
	for range maxBindingMismatches - 1 {
		if _, _, err := f.server.Redeem(context.Background(), wrong(f, token)); status(err) != http.StatusForbidden {
			t.Fatalf("binding mismatch: %v", err)
		}
	}
	// A reissue within the window keeps the count.
	token = f.issue(t)
	if _, _, err := f.server.Redeem(context.Background(), wrong(f, token)); status(err) != http.StatusForbidden {
		t.Fatalf("binding mismatch: %v", err)
	}
	if !f.conflictSet(t) || conflictCount() == before {
		t.Error("reaching the mismatch limit was not reported as a conflict")
	}
	if _, _, err := f.server.Redeem(context.Background(), f.request(t, token)); status(err) != http.StatusConflict {
		t.Fatalf("redeeming with the right binding after %d mismatches: %v", maxBindingMismatches, err)
	}
	token = f.issue(t)
	if _, _, err := f.server.Redeem(context.Background(), f.request(t, token)); status(err) != http.StatusConflict {
		t.Fatalf("redeeming a reissued token after %d mismatches: %v", maxBindingMismatches, err)
	}
	csrs := &certificatesv1.CertificateSigningRequestList{}
	if err := f.c.List(context.Background(), csrs); err != nil || len(csrs.Items) != 0 {
		t.Fatalf("%d CertificateSigningRequests created, want 0 (%v)", len(csrs.Items), err)
	}
}

func TestReissueIsBounded(t *testing.T) {
	f := newFixture(t)
	for range maxSupersededTokens + 1 {
		f.issue(t)
	}
	if _, err := f.server.IssueToken(context.Background(), f.sw); status(err) != http.StatusForbidden {
		t.Fatalf("issue beyond the reissue bound: %v", err)
	}
}

// The provisioning server holds get on CSRs, not list or watch, so it must
// read them through the uncached reader: a cached read through the client
// would wait for an informer that never syncs.
func TestCSRReadsBypassTheCache(t *testing.T) {
	f := newFixture(t)
	cached := interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*certificatesv1.CertificateSigningRequest); ok {
				return errors.New("cached CSR read: informer never syncs without list and watch")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	f.server = NewServer(cached, f.c, Options{Requester: fixtureRequester, Now: func() time.Time { return f.now }})
	req := f.request(t, f.issue(t))
	if _, code, err := f.server.Redeem(context.Background(), req); err != nil || code != http.StatusCreated {
		t.Fatalf("redeem: %d %v", code, err)
	}
	// The identical retry reads the existing request.
	if _, code, err := f.server.Redeem(context.Background(), req); err != nil || code != http.StatusOK {
		t.Fatalf("retry: %d %v", code, err)
	}
}

func TestIssueAndRedeemRespectTheWindow(t *testing.T) {
	f := newFixture(t)
	token, err := f.server.IssueToken(context.Background(), f.sw)
	if err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(DefaultWindow)
	if _, _, err := f.server.Redeem(context.Background(), f.request(t, token)); status(err) != http.StatusForbidden {
		t.Fatalf("redeem after the window: %v", err)
	}
	if _, err := f.server.IssueToken(context.Background(), f.sw); status(err) != http.StatusForbidden {
		t.Fatalf("issue after the window: %v", err)
	}
	f.sw.Spec.ProvisioningGeneration = 4
	if _, err := f.server.IssueToken(context.Background(), f.sw); status(err) != http.StatusServiceUnavailable {
		t.Fatalf("issue for a generation without a window: %v", err)
	}
}

// The event for a ZTP fetch after the window closed says whether the script
// was served without a token or refused because it carries the control
// kubeconfig.
func TestWindowClosedEventSaysWhatHappened(t *testing.T) {
	for _, inject := range []bool{false, true} {
		f := newFixture(t)
		rec := events.NewFakeRecorder(10)
		f.server = NewServer(f.c, f.c, Options{Requester: fixtureRequester, Recorder: rec, Now: func() time.Time { return f.now }})
		if inject {
			f.sw.Spec.Containers = []api.Container{{Name: "wirelet", InjectControlKubeconfig: true}}
		}
		f.now = f.now.Add(DefaultWindow)
		if _, err := f.server.IssueToken(context.Background(), f.sw); status(err) != http.StatusForbidden {
			t.Fatalf("issue after the window: %v", err)
		}
		if len(rec.Events) != 1 {
			t.Fatalf("%d events, want 1", len(rec.Events))
		}
		e := <-rec.Events
		want, notWant := "Served the ZTP script without a join token", "Refused the ZTP script"
		if inject {
			want, notWant = notWant, want
		}
		if !strings.Contains(e, "JoinTokenRefused") || !strings.Contains(e, want) || strings.Contains(e, notWant) {
			t.Fatalf("inject=%v: event %q", inject, e)
		}
	}
}

// A join token Secret records the window it was issued in.
func TestTokenSecretWindowRecord(t *testing.T) {
	f := newFixture(t)
	f.issue(t)
	secret := &corev1.Secret{}
	if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: DefaultNamespace, Name: f.sw.Name}, secret); err != nil {
		t.Fatal(err)
	}
	got, ok := TokenSecretWindowRecord(secret)
	want, _ := RecordedWindow(f.sw)
	if !ok || got.ProvisioningGeneration != want.ProvisioningGeneration || got.ReopenWindow != want.ReopenWindow ||
		!got.OpenedAt.Equal(want.OpenedAt) || !got.ExpiresAt.Equal(want.ExpiresAt) {
		t.Fatalf("got %+v, %v; want %+v", got, ok, want)
	}
	secret.Data["window"] = []byte("garbage")
	if _, ok := TokenSecretWindowRecord(secret); ok {
		t.Fatal("parsed a malformed window key")
	}
}

// Only the window recorded on the Switch counts. A status that reports
// another one (forged by a writer of switches/status, or wiped) opens and
// extends nothing.
func TestStatusAloneOpensNoWindow(t *testing.T) {
	f := newFixture(t)
	f.now = f.now.Add(DefaultWindow + time.Minute)
	f.sw.Status.Enrollment.WindowExpiresAt = &metav1.Time{Time: f.now.Add(time.Hour)}
	if _, err := f.server.IssueToken(context.Background(), f.sw); status(err) != http.StatusServiceUnavailable {
		t.Fatalf("issued a token in a window extended through status: %v", err)
	}
	delete(f.sw.Annotations, WindowAnnotation)
	f.sw.Status.Enrollment = NewWindowRecord(f.sw, f.now, DefaultWindow).Status()
	if _, err := f.server.IssueToken(context.Background(), f.sw); status(err) != http.StatusServiceUnavailable {
		t.Fatalf("issued a token in a window opened through status: %v", err)
	}
}

// The enrollment endpoints answer unauthenticated clients and every request
// costs uncached reads: they are rate limited per source and globally.
func TestEnrollmentEndpointsAreRateLimited(t *testing.T) {
	f := newFixture(t)
	f.server = NewServer(f.c, f.c, Options{Requester: fixtureRequester, Now: func() time.Time { return f.now },
		RateLimit: RateLimit{PerSource: 1, PerSourceBurst: 3, Global: 1, GlobalBurst: 5}})
	mux := http.NewServeMux()
	f.server.Register(mux)
	post := func(remote string) int {
		req := httptest.NewRequest(http.MethodPost, EnrollPath, strings.NewReader(`{"switch":"leaf-1","token":"wrong"}`))
		req.RemoteAddr = remote + ":40000"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}
	for i := range 3 {
		if code := post("192.0.2.1"); code != http.StatusForbidden {
			t.Fatalf("request %d: %d, want 403", i, code)
		}
	}
	if code := post("192.0.2.1"); code != http.StatusTooManyRequests {
		t.Fatalf("per-source limit: %d, want 429", code)
	}
	// Other sources still get through, until the global limit.
	if code := post("192.0.2.2"); code != http.StatusForbidden {
		t.Fatalf("another source: %d, want 403", code)
	}
	if code := post("192.0.2.3"); code != http.StatusForbidden {
		t.Fatalf("another source: %d, want 403", code)
	}
	if code := post("192.0.2.4"); code != http.StatusTooManyRequests {
		t.Fatalf("global limit: %d, want 429", code)
	}
	// Every refusal says when to retry.
	req := httptest.NewRequest(http.MethodGet, CertificatePath+"x", nil)
	req.RemoteAddr = "192.0.2.1:40000"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("certificate poll beyond the limit: %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
}

// A client rotating through many source addresses must not fill the
// per-source table and lock out switches that have not been seen yet: new
// sources are tracked only within the global limit.
func TestManySourcesDoNotLockOutNewSwitches(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	now := start
	l := newLimiter(RateLimit{}, func() time.Time { return now })
	prefix := netip.MustParsePrefix("2001:db8:1:2::/64").Addr().As16()
	// 1000 new addresses per second for 10 s, all within one /64.
	for i := range 10_000 {
		now = start.Add(time.Duration(i) * time.Millisecond)
		a := prefix
		a[14], a[15] = byte(i>>8), byte(i)
		l.allow(netip.AddrFrom16(a))
	}
	if n := len(l.sources); n > DefaultRateGlobalBurst+DefaultRateGlobal*11 {
		t.Fatalf("%d sources tracked; new sources must enter only within the global limit", n)
	}
	// One second later the global bucket has refilled a little; a switch
	// that was never seen before gets through.
	now = now.Add(time.Second)
	if ok, _ := l.allow(netip.MustParseAddr("192.0.2.77")); !ok {
		t.Fatal("a new switch was refused after a flood of other source addresses")
	}
}

// A client rotating through addresses must not keep the table of tracked
// sources full either: a refused request does not keep its source tracked,
// so only sources the global limit admits recently stay, and a switch that
// was never seen before finds room.
func TestRefusedRequestsDoNotKeepSourcesTracked(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	now := start
	l := newLimiter(RateLimit{}, func() time.Time { return now })
	prefix := netip.MustParsePrefix("2001:db8:1:2::/64").Addr().As16()
	next := uint32(0)
	newAddr := func() netip.Addr {
		a := prefix
		next++
		a[12], a[13], a[14], a[15] = byte(next>>24), byte(next>>16), byte(next>>8), byte(next)
		return netip.AddrFrom16(a)
	}
	// For 400 s: 100 new addresses per second, and every second one more
	// request from every address the table tracks, so that none of them
	// looks idle.
	for step := range 4000 {
		now = start.Add(time.Duration(step) * 100 * time.Millisecond)
		for range 10 {
			l.allow(newAddr())
		}
		if step%10 == 0 {
			tracked := make([]netip.Addr, 0, len(l.sources))
			for a := range l.sources {
				tracked = append(tracked, a)
			}
			for _, a := range tracked {
				l.allow(a)
			}
		}
	}
	// The flood pauses for two seconds, so the global limit has room again.
	now = now.Add(2 * time.Second)
	if ok, _ := l.allow(netip.MustParseAddr("192.0.2.77")); !ok {
		t.Fatalf("a new switch was refused; %d sources tracked", len(l.sources))
	}
}

// Refused requests are counted, but raise one event per switch and reason
// at a time, not one per request.
func TestRefusalsDoNotFloodEvents(t *testing.T) {
	f := newFixture(t)
	rec := events.NewFakeRecorder(100)
	f.server = NewServer(f.c, f.c, Options{Requester: fixtureRequester, Recorder: rec, Now: func() time.Time { return f.now }})
	f.issue(t)
	for range 20 {
		if _, _, err := f.server.Redeem(context.Background(), f.request(t, "wrong")); status(err) != http.StatusForbidden {
			t.Fatalf("wrong token: %v", err)
		}
	}
	rejected := 0
	for len(rec.Events) > 0 {
		if strings.Contains(<-rec.Events, "EnrollmentRejected") {
			rejected++
		}
	}
	if rejected != 1 {
		t.Fatalf("%d EnrollmentRejected events for 20 refusals, want 1", rejected)
	}
	// After the interval the next refusal is reported again.
	f.now = f.now.Add(eventInterval)
	if _, _, err := f.server.Redeem(context.Background(), f.request(t, "wrong")); status(err) != http.StatusForbidden {
		t.Fatalf("wrong token: %v", err)
	}
	if len(rec.Events) != 1 {
		t.Fatalf("%d events after the interval, want 1", len(rec.Events))
	}
}

// A join token Secret left over from an earlier Switch of the same name
// (garbage collection has not removed it yet, or it was orphaned) is
// replaced, not reused and not a reason to fail ZTP.
func TestReplacesTheTokenSecretOfAnEarlierSwitch(t *testing.T) {
	f := newFixture(t)
	earlier := f.sw.DeepCopy()
	earlier.UID = "uid-of-a-deleted-leaf-1"
	old := newTokenSecret(DefaultNamespace, earlier)
	encodeTokenSecret(old, &tokenRecord{TokenHash: hashToken("old"), ProvisioningGeneration: 3, Window: WindowKey(f.sw), RedeemedAt: f.now, CSRHash: "h", CSRName: "n"})
	if err := f.c.Create(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	token, err := f.server.IssueToken(context.Background(), f.sw)
	if err != nil {
		t.Fatalf("ZTP blocked by the token Secret of an earlier Switch: %v", err)
	}
	got := &corev1.Secret{}
	if err := f.c.Get(context.Background(), client.ObjectKeyFromObject(old), got); err != nil {
		t.Fatal(err)
	}
	if !IsTokenSecret(got, f.sw) || IsTokenSecret(got, earlier) {
		t.Fatalf("token Secret is not the current Switch's: %v", got.OwnerReferences)
	}
	if _, code, err := f.server.Redeem(context.Background(), f.request(t, token)); err != nil || code != http.StatusCreated {
		t.Fatalf("redeem: %d %v", code, err)
	}
}

func TestNeverTakesOverAForeignSecret(t *testing.T) {
	f := newFixture(t)
	rec := events.NewFakeRecorder(10)
	f.server = NewServer(f.c, f.c, Options{Requester: fixtureRequester, Recorder: rec, Now: func() time.Time { return f.now }})
	foreign := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: DefaultNamespace, Name: "leaf-1"}, Data: map[string][]byte{"x": []byte("y")}}
	if err := f.c.Create(context.Background(), foreign); err != nil {
		t.Fatal(err)
	}
	if _, err := f.server.IssueToken(context.Background(), f.sw); status(err) != http.StatusConflict {
		t.Fatalf("a foreign Secret must be reported as a conflict, not an internal error: %v", err)
	}
	if len(rec.Events) != 1 || !strings.Contains(<-rec.Events, ReasonTokenSecretConflict) {
		t.Error("no event tells the operator about the foreign Secret")
	}
	got := &corev1.Secret{}
	if err := f.c.Get(context.Background(), client.ObjectKeyFromObject(foreign), got); err != nil || string(got.Data["x"]) != "y" {
		t.Fatalf("foreign Secret changed: %v %v", got.Data, err)
	}
}

// A CertificateSigningRequest that someone else created under the name the
// redemption uses is never answered as the switch's request, whatever its
// labels and annotations say.
func TestForeignRequestUnderTheEnrollmentNameIsNotAnswered(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(csr *certificatesv1.CertificateSigningRequest, other []byte)
	}{
		{"created by someone else", func(csr *certificatesv1.CertificateSigningRequest, _ []byte) { csr.Spec.Username = "mallory" }},
		{"another request", func(csr *certificatesv1.CertificateSigningRequest, other []byte) { csr.Spec.Request = other }},
		{"another signer", func(csr *certificatesv1.CertificateSigningRequest, _ []byte) {
			csr.Spec.SignerName = "example.com/other"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			req := f.request(t, f.issue(t))
			der, err := parseSwitchCSR(req.CertificateSigningRequest, leaf1Identity)
			if err != nil {
				t.Fatal(err)
			}
			// The squatter copies labels and annotations; only the server's
			// identity and the request itself tell it apart.
			name := csrName("leaf-1", 3, WindowKey(f.sw), csrHash(der))
			squat := newCSR(f.sw, name, der, *f.sw.Status.Enrollment.WindowExpiresAt, CertificateLifetime)
			squat.Spec.Username = fixtureRequester
			other := f.request(t, "x").CertificateSigningRequest
			tc.mutate(squat, []byte(other))
			// Bypass the interceptor, which would set the server's identity.
			if err := f.raw.Create(context.Background(), squat); err != nil {
				t.Fatal(err)
			}
			resp, code, err := f.server.Redeem(context.Background(), req)
			if err == nil {
				t.Fatalf("answered a foreign request as the switch's: %d %+v", code, resp)
			}
			if status(err) != http.StatusConflict {
				t.Fatalf("got %v, want a conflict", err)
			}
			if !f.conflictSet(t) {
				t.Error("EnrollmentConflict is not set")
			}
			// Nor is its status served as the switch's certificate.
			mux := http.NewServeMux()
			f.server.Register(mux)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, CertificatePath+name, nil))
			if tc.name == "created by someone else" && rec.Code != http.StatusNotFound {
				t.Errorf("served a foreign request's status: %d %s", rec.Code, rec.Body)
			}
		})
	}
}

func TestSwitchletArtifactValidation(t *testing.T) {
	if err := (&SwitchletArtifact{Digest: "sha256:" + strings.Repeat("0", 64)}).Validate(); err != nil {
		t.Fatal(err)
	}
	for _, a := range []SwitchletArtifact{{Digest: "sha256:abc"}, {Digest: "md5:" + strings.Repeat("0", 32)}, {Digest: "sha256:" + strings.Repeat("0", 64), SigningKey: "nope"}} {
		if err := a.Validate(); err == nil {
			t.Errorf("accepted %+v", a)
		}
	}
	if err := ValidateAPIServer("http://api:6443", nil); err == nil {
		t.Error("accepted a plain-HTTP API server")
	}
}

// TestManagerCannotApproveCertificates guards the create/approve split in
// every shipped manifest (config/rbac, config/enrollment, config/switch-access):
// no identity holds both create on CertificateSigningRequests and any way to
// approve them; the provisioning server's identity (the manager's
// ServiceAccount) can create but not approve, and writes no RBAC; the
// approver's identity can approve but not create. Whoever can do both can get
// any identity except system:masters signed (docs/design/spikes/k8s-mechanics.md, Q2).
func TestManagerCannotApproveCertificates(t *testing.T) {
	perms := shippedPermissions(t)
	const (
		provisioning = "ServiceAccount:sonic-operator-system/sonic-operator-controller-manager"
		approver     = "ServiceAccount:sonic-operator-system/sonic-operator-csr-approver"
	)
	for subject, p := range perms {
		if p.createCSR && p.approve {
			t.Errorf("%s can both create and approve CertificateSigningRequests (%v)", subject, p.approveRules)
		}
	}
	if p := perms[provisioning]; !p.createCSR || p.approve || p.writeRBAC || p.signOrStatus {
		t.Errorf("provisioning server %s: create=%v approve=%v (%v) writeRBAC=%v csr status/sign=%v; want create only",
			provisioning, p.createCSR, p.approve, p.approveRules, p.writeRBAC, p.signOrStatus)
	}
	if p := perms[approver]; !p.approve || p.createCSR || p.signOrStatus {
		t.Errorf("approver %s: create=%v approve=%v csr status/sign=%v; want approve only", approver, p.createCSR, p.approve, p.signOrStatus)
	}
}

// TestApproverRBACWritesAreConfined guards the admission policy that admits
// the approver's ClusterRole, ClusterRoleBinding, Role, RoleBinding and Lease
// writes only in the shape of the per-switch objects. RBAC cannot restrict
// create by name; without the policy the approver could bind its own
// ClusterRole, which approves CSRs, to an identity that can create them, or
// its own Role, which reads every Secret in sonic-switches, to the switch
// group. The behaviour is tested against
// kube-apiserver in internal/controller (Switch API access).
func TestApproverRBACWritesAreConfined(t *testing.T) {
	dir := filepath.Join("..", "..", "config", "switch-access")
	kustomization, err := os.ReadFile(filepath.Join(dir, "kustomization.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(kustomization), "\n- approver_rbac_policy.yaml\n") {
		t.Fatal("config/switch-access does not apply approver_rbac_policy.yaml")
	}
	data, err := os.ReadFile(filepath.Join(dir, "approver_rbac_policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(string(data), "\n---")
	if len(parts) != 2 {
		t.Fatalf("want a policy and its binding, got %d documents", len(parts))
	}
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	if err := yaml.Unmarshal([]byte(parts[0]), policy); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal([]byte(parts[1]), binding); err != nil {
		t.Fatal(err)
	}
	if binding.Spec.PolicyName != policy.Name || !slices.Contains(binding.Spec.ValidationActions, admissionregistrationv1.Deny) {
		t.Errorf("binding %s does not deny with policy %s", binding.Name, policy.Name)
	}
	if policy.Spec.FailurePolicy == nil || *policy.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Error("the policy must fail closed")
	}
	if len(policy.Spec.MatchConditions) == 0 || !strings.Contains(policy.Spec.MatchConditions[0].Expression, "':sonic-operator-csr-approver'") {
		t.Errorf("the policy does not match the approver's ServiceAccount: %+v", policy.Spec.MatchConditions)
	}
	// Match conditions narrow what the policy checks. Besides the approver's
	// identity, only Leases outside sonic-switches (its leader election
	// Lease) are exempt.
	for _, c := range policy.Spec.MatchConditions[1:] {
		if c.Expression != "request.resource.resource != 'leases' || request.namespace == 'sonic-switches'" {
			t.Errorf("unexpected match condition %s: %s", c.Name, c.Expression)
		}
	}
	ops := map[admissionregistrationv1.OperationType]bool{}
	resources := map[string]bool{}
	for _, r := range policy.Spec.MatchConstraints.ResourceRules {
		for _, op := range r.Operations {
			ops[op] = true
		}
		for _, res := range r.Resources {
			resources[res] = true
		}
	}
	if !ops[admissionregistrationv1.Create] || !ops[admissionregistrationv1.Update] || !ops[admissionregistrationv1.Delete] ||
		!resources["clusterroles"] || !resources["clusterrolebindings"] || !resources["roles"] || !resources["rolebindings"] || !resources["leases"] {
		t.Errorf("the policy must cover create, update and delete of clusterroles, clusterrolebindings, roles, rolebindings and leases: %v %v", ops, resources)
	}
}

type csrPermissions struct {
	createCSR, approve, writeRBAC, signOrStatus bool
	approveRules                                []string
}

// shippedPermissions reads every Role, ClusterRole and binding in the shipped
// manifests and returns what each subject can do with CSRs. Names in
// config/rbac get the prefix and namespace config/default gives them. A
// ServiceAccount also gets what is bound to the groups it is a member of.
func shippedPermissions(t *testing.T) map[string]*csrPermissions {
	t.Helper()
	type doc struct {
		Kind     string              `json:"kind"`
		Metadata metav1.ObjectMeta   `json:"metadata"`
		Rules    []rbacv1.PolicyRule `json:"rules"`
		RoleRef  rbacv1.RoleRef      `json:"roleRef"`
		Subjects []rbacv1.Subject    `json:"subjects"`
	}
	roles := map[string][]rbacv1.PolicyRule{}
	var bindings []doc
	for _, dir := range []string{"rbac", "enrollment", "switch-access"} {
		files, err := filepath.Glob(filepath.Join("..", "..", "config", dir, "*.yaml"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no manifests in config/%s: %v", dir, err)
		}
		for _, file := range files {
			if filepath.Base(file) == "kustomization.yaml" {
				continue
			}
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			for _, part := range strings.Split(string(data), "\n---") {
				d := doc{}
				if err := yaml.Unmarshal([]byte(part), &d); err != nil {
					t.Fatalf("%s: %v", file, err)
				}
				name, ns := d.Metadata.Name, d.Metadata.Namespace
				if dir == "rbac" {
					// config/default: namePrefix sonic-operator-, namespace sonic-operator-system.
					name, d.RoleRef.Name = "sonic-operator-"+name, "sonic-operator-"+d.RoleRef.Name
					for i, s := range d.Subjects {
						if s.Kind == rbacv1.ServiceAccountKind {
							d.Subjects[i].Name, d.Subjects[i].Namespace = "sonic-operator-"+s.Name, "sonic-operator-system"
						}
					}
				}
				switch d.Kind {
				case "ClusterRole":
					roles["ClusterRole/"+name] = d.Rules
				case "Role":
					roles["Role/"+ns+"/"+name] = d.Rules
				case "ClusterRoleBinding", "RoleBinding":
					d.Metadata.Name = name
					bindings = append(bindings, d)
				}
			}
		}
	}
	has := func(list []string, want ...string) bool {
		for _, v := range list {
			if v == "*" || slicesContains(want, v) {
				return true
			}
		}
		return false
	}
	bySubject := map[string][]rbacv1.PolicyRule{}
	for _, b := range bindings {
		key := "ClusterRole/" + b.RoleRef.Name
		if b.RoleRef.Kind == "Role" {
			key = "Role/" + b.Metadata.Namespace + "/" + b.RoleRef.Name
		}
		rules, ok := roles[key]
		if !ok {
			t.Errorf("binding %s refers to %s, which is not shipped", b.Metadata.Name, key)
		}
		for _, s := range b.Subjects {
			id := s.Kind + ":" + s.Name
			if s.Kind == rbacv1.ServiceAccountKind {
				id = s.Kind + ":" + s.Namespace + "/" + s.Name
			}
			bySubject[id] = append(bySubject[id], rules...)
		}
	}
	out := map[string]*csrPermissions{}
	for id, rules := range bySubject {
		if ns, _, ok := strings.Cut(strings.TrimPrefix(id, "ServiceAccount:"), "/"); ok && strings.HasPrefix(id, "ServiceAccount:") {
			for _, g := range []string{"system:authenticated", "system:serviceaccounts", "system:serviceaccounts:" + ns} {
				rules = append(rules, bySubject["Group:"+g]...)
			}
		}
		p := &csrPermissions{}
		for _, r := range rules {
			if has(r.APIGroups, "rbac.authorization.k8s.io") && has(r.Resources, "roles", "rolebindings", "clusterroles", "clusterrolebindings") &&
				has(r.Verbs, "create", "update", "patch", "delete", "escalate", "bind") {
				p.writeRBAC = true
			}
			if !has(r.APIGroups, certificatesv1.GroupName) {
				continue
			}
			if has(r.Resources, "certificatesigningrequests") && has(r.Verbs, "create") {
				p.createCSR = true
			}
			if (has(r.Resources, "certificatesigningrequests/approval", "certificatesigningrequests/*") && has(r.Verbs, "update", "patch")) ||
				(has(r.Resources, "signers") && has(r.Verbs, "approve")) {
				p.approve = true
				p.approveRules = append(p.approveRules, r.String())
			}
			if (has(r.Resources, "certificatesigningrequests/status", "certificatesigningrequests/*") && has(r.Verbs, "update", "patch")) ||
				(has(r.Resources, "signers") && has(r.Verbs, "sign")) {
				p.signOrStatus = true
			}
		}
		out[id] = p
	}
	return out
}

func slicesContains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// A new window can open between IssueToken's read of the Switch and its
// write of the join token Secret. The Secret written for the earlier window
// is removed again, and no token is handed out.
func TestIssueTokenRemovesASecretWrittenForAReplacedWindow(t *testing.T) {
	f := newFixture(t)
	c := interceptor.NewClient(f.raw.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := c.Create(ctx, obj, opts...); err != nil {
				return err
			}
			if _, ok := obj.(*corev1.Secret); ok {
				// The enrollment controller opens a new window right now.
				sw := &api.Switch{}
				if err := c.Get(ctx, client.ObjectKey{Name: "leaf-1"}, sw); err != nil {
					return err
				}
				sw.Spec.Enrollment = &api.SwitchEnrollment{ReopenWindow: "b"}
				next := NewWindowRecord(sw, f.now.Add(time.Minute), DefaultWindow)
				next.Annotate(sw)
				if err := c.Update(ctx, sw); err != nil {
					return err
				}
				sw.Status.Enrollment = next.Status()
				return c.Status().Update(ctx, sw)
			}
			return nil
		},
	})
	f.server = NewServer(c, c, Options{Requester: fixtureRequester, Now: func() time.Time { return f.now }})
	if _, err := f.server.IssueToken(context.Background(), f.sw); status(err) != http.StatusServiceUnavailable {
		t.Fatalf("issued a token for a replaced window: %v", err)
	}
	err := f.raw.Get(context.Background(), client.ObjectKey{Namespace: DefaultNamespace, Name: "leaf-1"}, &corev1.Secret{})
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("the join token Secret of the replaced window was left behind: %v", err)
	}
}

// A presentation with a wrong binding writes the mismatch counter to the
// token Secret. A correct redemption that read the Secret just before must
// not lose to that write: it is checked again and redeems.
func TestCorrectRedemptionSurvivesAConcurrentMismatchCount(t *testing.T) {
	for _, mismatches := range []int{1, maxBindingMismatches - 1} {
		f := newFixture(t)
		token := f.issue(t)
		before := conflictCount()
		counted := 0
		// The server's writes go through c; the wrong presentations are made
		// with a second server on the raw client, so they are not intercepted.
		other := NewServer(f.raw, f.raw, Options{Requester: fixtureRequester, Now: func() time.Time { return f.now }})
		c := interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, ok := obj.(*corev1.Secret); ok && counted < mismatches {
					for counted < mismatches {
						counted++
						req := f.request(t, token)
						req.SerialNumber = "SN-guess"
						if _, _, err := other.Redeem(ctx, req); status(err) != http.StatusForbidden {
							t.Errorf("binding mismatch: %v", err)
						}
					}
				}
				return c.Update(ctx, obj, opts...)
			},
		})
		f.server = NewServer(c, c, Options{Requester: fixtureRequester, Now: func() time.Time { return f.now }})
		_, code, err := f.server.Redeem(context.Background(), f.request(t, token))
		if err != nil || code != http.StatusCreated {
			t.Fatalf("%d mismatches counted during a correct redemption: %d %v", mismatches, code, err)
		}
		if counted != mismatches {
			t.Fatalf("counted %d mismatches, want %d", counted, mismatches)
		}
		if f.conflictSet(t) || conflictCount() != before {
			t.Errorf("%d mismatches counted during a correct redemption were reported as a conflict", mismatches)
		}
	}

	// Reaching the limit in between still stops the redemption.
	f := newFixture(t)
	token := f.issue(t)
	other := NewServer(f.raw, f.raw, Options{Requester: fixtureRequester, Now: func() time.Time { return f.now }})
	done := false
	c := interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*corev1.Secret); ok && !done {
				done = true
				for range maxBindingMismatches {
					req := f.request(t, token)
					req.SerialNumber = "SN-guess"
					_, _, _ = other.Redeem(ctx, req)
				}
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	f.server = NewServer(c, c, Options{Requester: fixtureRequester, Now: func() time.Time { return f.now }})
	if _, _, err := f.server.Redeem(context.Background(), f.request(t, token)); status(err) != http.StatusConflict {
		t.Fatalf("redemption while the mismatch limit was reached: %v", err)
	}
}

// The provisioning server asks for the configured certificate lifetime, and
// for 30 days without one.
func TestEnrollmentRequestAsksForTheConfiguredLifetime(t *testing.T) {
	for _, tc := range []struct {
		lifetime time.Duration
		want     int32
	}{
		{0, int32(CertificateLifetime / time.Second)},
		{10 * time.Minute, 600},
	} {
		f := newFixture(t)
		f.server = NewServer(f.c, f.c, Options{Requester: fixtureRequester, CertificateLifetime: tc.lifetime, Now: func() time.Time { return f.now }})
		resp, code, err := f.server.Redeem(context.Background(), f.request(t, f.issue(t)))
		if err != nil || code != http.StatusCreated {
			t.Fatalf("lifetime %s: redeeming: %d %v", tc.lifetime, code, err)
		}
		csr := &certificatesv1.CertificateSigningRequest{}
		if err := f.raw.Get(context.Background(), client.ObjectKey{Name: resp.CertificateSigningRequestName}, csr); err != nil {
			t.Fatal(err)
		}
		if csr.Spec.ExpirationSeconds == nil || *csr.Spec.ExpirationSeconds != tc.want {
			t.Errorf("lifetime %s: expirationSeconds %v, want %d", tc.lifetime, csr.Spec.ExpirationSeconds, tc.want)
		}
		if err := ValidateCertificateLifetime(time.Duration(tc.want) * time.Second); err != nil {
			t.Errorf("lifetime %s: the approver would refuse it: %v", tc.lifetime, err)
		}
	}
	for _, d := range []time.Duration{0, 9 * time.Minute, CertificateLifetime + time.Second} {
		if ValidateCertificateLifetime(d) == nil {
			t.Errorf("ValidateCertificateLifetime accepted %s", d)
		}
	}
}
