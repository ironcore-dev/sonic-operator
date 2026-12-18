// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

const testUser = "switch:leaf1:0123456789ab:1"

// testCA signs client certificates like the kube-apiserver-client signer.
type testCA struct {
	key  *ecdsa.PrivateKey
	cert *x509.Certificate
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return &testCA{key: key, cert: cert}
}

func (ca *testCA) sign(t *testing.T, pub crypto.PublicKey, cn string, org []string, notBefore, notAfter time.Time) []byte {
	t.Helper()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn, Organization: org},
		NotBefore: notBefore, NotAfter: notAfter, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, pub, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func (ca *testCA) signRequest(t *testing.T, csrPEM []byte, notBefore, notAfter time.Time) []byte {
	t.Helper()
	block, _ := pem.Decode(csrPEM)
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return ca.sign(t, req.PublicKey, req.Subject.CommonName, req.Subject.Organization, notBefore, notAfter)
}

func credentialDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "creds")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCredentialsKeyStaysOnTheSwitchAndIsPrivate(t *testing.T) {
	if _, err := OpenCredentials("relative"); err == nil {
		t.Fatal("a relative directory must be refused")
	}
	open := filepath.Join(t.TempDir(), "open")
	if err := os.Mkdir(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenCredentials(open); err == nil {
		t.Fatal("a directory others can read must be refused")
	}
	dir := credentialDir(t)
	c, err := OpenCredentials(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cert, _ := c.Current(); cert != nil {
		t.Fatal("an empty store has no certificate")
	}
	key, err := c.Key()
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, clientFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v %v", info, err)
	}
	again, _ := c.Key()
	if !key.Public().(*ecdsa.PublicKey).Equal(again.Public()) {
		t.Fatal("the key must be generated once")
	}
	csr, err := CertificateRequest(key, testUser)
	if err != nil {
		t.Fatal(err)
	}
	ca := newTestCA(t)
	now := time.Now()
	// A certificate for another identity, organization or key is refused.
	if err := c.Install(ca.signRequest(t, mustCSR(t, key, "switch:other:0123456789ab:1"), now, now.Add(time.Hour)), testUser); err == nil {
		t.Fatal("another identity must be refused")
	}
	if err := c.Install(ca.sign(t, key.Public(), testUser, []string{"system:masters"}, now, now.Add(time.Hour)), testUser); err == nil {
		t.Fatal("another organization must be refused")
	}
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err := c.Install(ca.sign(t, other.Public(), testUser, []string{api.SwitchIdentityGroup}, now, now.Add(time.Hour)), testUser); err == nil {
		t.Fatal("a certificate for another key must be refused")
	}
	if err := c.Install(ca.signRequest(t, csr, now.Add(-time.Minute), now.Add(time.Hour)), testUser); err != nil {
		t.Fatal(err)
	}
	// Reopened, the store holds the same key and certificate.
	c2, err := OpenCredentials(dir)
	if err != nil {
		t.Fatal(err)
	}
	cert, leaf := c2.Current()
	if cert == nil || leaf.Subject.CommonName != testUser || !Valid(leaf, now) || Valid(leaf, now.Add(2*time.Hour)) {
		t.Fatalf("reopened: %+v", leaf)
	}
	// A key file others can read is refused.
	if err := os.Chmod(filepath.Join(dir, clientFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenCredentials(dir); err == nil {
		t.Fatal("a readable key file must be refused")
	}
}

func mustCSR(t *testing.T, key crypto.Signer, cn string) []byte {
	t.Helper()
	csr, err := CertificateRequest(key, cn)
	if err != nil {
		t.Fatal(err)
	}
	return csr
}

func TestRenewAtTwoThirdsOfTheIssuedLifetime(t *testing.T) {
	nb := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	leaf := &x509.Certificate{NotBefore: nb, NotAfter: nb.Add(30 * time.Hour)}
	if got := RenewAt(leaf); !got.Equal(nb.Add(20 * time.Hour)) {
		t.Fatalf("RenewAt = %s", got)
	}
}

func writeBootstrap(t *testing.T, b enrollment.Bootstrap, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bootstrap.json")
	data, _ := json.Marshal(b)
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestEnrollRedeemsTheJoinTokenAndPollsForTheCertificate(t *testing.T) {
	ca := newTestCA(t)
	var polls atomic.Int32
	var got enrollment.EnrollRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/enroll":
			_ = json.NewDecoder(r.Body).Decode(&got)
			if got.Token != "tok" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(enrollment.EnrollResponse{CertificateSigningRequestName: "csr-1", Username: testUser, Approval: "Automatic"})
		case r.Method == http.MethodGet && r.URL.Path == "/enroll/certificate/csr-1":
			if polls.Add(1) < 2 {
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(enrollment.CertificateResponse{Status: "Pending"})
				return
			}
			now := time.Now()
			_ = json.NewEncoder(w).Encode(enrollment.CertificateResponse{Status: "Issued", Certificate: string(ca.signRequest(t, []byte(got.CertificateSigningRequest), now.Add(-time.Minute), now.Add(time.Hour)))})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	b := enrollment.Bootstrap{Switch: "leaf1", Username: testUser, JoinToken: "tok", EnrollURL: srv.URL + "/enroll", CertificateURL: srv.URL + "/enroll/certificate/"}
	creds, err := OpenCredentials(credentialDir(t))
	if err != nil {
		t.Fatal(err)
	}
	key, _ := creds.Key()
	e := &Enroller{Poll: 10 * time.Millisecond, Logf: t.Logf}
	certPEM, err := e.Enroll(t.Context(), &b, Device{SerialNumber: "SN1", MACAddress: "aa:bb:cc:dd:ee:ff"}, mustCSR(t, key, testUser))
	if err != nil {
		t.Fatal(err)
	}
	if got.Switch != "leaf1" || got.SerialNumber != "SN1" || got.MACAddress != "aa:bb:cc:dd:ee:ff" {
		t.Fatalf("request: %+v", got)
	}
	if err := creds.Install(certPEM, testUser); err != nil {
		t.Fatal(err)
	}
	// A refused token is reported as refused, not retried as transient.
	b.JoinToken = "spent"
	if _, err := e.Enroll(t.Context(), &b, Device{SerialNumber: "SN1", MACAddress: "x"}, mustCSR(t, key, testUser)); !errors.Is(err, ErrEnrollmentRefused) {
		t.Fatalf("spent token: %v", err)
	}
}

func TestLoadBootstrapRequiresAPrivateFileAndAValidAPIServer(t *testing.T) {
	ca := newTestCA(t)
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw}))
	b := enrollment.Bootstrap{Switch: "leaf1", Username: testUser, APIServer: "https://10.0.0.1:6443", APIServerCABundle: caPEM}
	if _, err := LoadBootstrap(writeBootstrap(t, b, 0o644)); err == nil {
		t.Fatal("a bootstrap others can read must be refused")
	}
	got, err := LoadBootstrap(writeBootstrap(t, b, 0o600))
	if err != nil || got.Switch != "leaf1" {
		t.Fatalf("load: %+v %v", got, err)
	}
	b.APIServer = "http://10.0.0.1:6443"
	if _, err := LoadBootstrap(writeBootstrap(t, b, 0o600)); err == nil {
		t.Fatal("a plain-HTTP API server must be refused")
	}
}

func TestReadDevice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "address")
	_ = os.WriteFile(path, []byte("aa:bb:cc:dd:ee:ff\n"), 0o644)
	d, err := ReadDevice("SN", "", path)
	if err != nil || d.MACAddress != "aa:bb:cc:dd:ee:ff" {
		t.Fatalf("%+v %v", d, err)
	}
	if _, err := ReadDevice("", "aa", ""); err == nil {
		t.Fatal("a serial number is required")
	}
}

// renewalAPI is a fake CSR API that records the requester in spec.username
// and assigns UIDs, as kube-apiserver does.
func renewalAPI(requester string) (*fake.Clientset, *int) {
	cs := fake.NewClientset()
	creates := 0
	cs.PrependReactor("create", "certificatesigningrequests", func(a k8stesting.Action) (bool, runtime.Object, error) {
		csr := a.(k8stesting.CreateAction).GetObject().(*certificatesv1.CertificateSigningRequest)
		csr.Spec.Username = requester
		creates++
		csr.UID = types.UID(fmt.Sprintf("uid-%d", creates))
		return false, nil, nil
	})
	return cs, &creates
}

// renewal over a fake CSR API: created under the switch's fixed name,
// issued, collected and deleted; stale and denied requests under the name
// are deleted; a request that disappears is reported; and nothing is
// created while the switch may not read its request back.
func TestRenewal(t *testing.T) {
	ca := newTestCA(t)
	creds, err := OpenCredentials(credentialDir(t))
	if err != nil {
		t.Fatal(err)
	}
	key, _ := creds.Key()
	now := time.Now()
	if err := creds.Install(ca.signRequest(t, mustCSR(t, key, testUser), now.Add(-20*time.Hour), now.Add(10*time.Hour)), testUser); err != nil {
		t.Fatal(err)
	}
	csrs := func(cs *fake.Clientset) []certificatesv1.CertificateSigningRequest {
		l, err := cs.CertificatesV1().CertificateSigningRequests().List(t.Context(), metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return l.Items
	}
	name := RenewalCSRName("leaf1")
	if name != "sonic-switch-renewal-leaf1" {
		t.Fatalf("renewal name %q is not the one the approver and the per-switch ClusterRole use", name)
	}

	cs, creates := renewalAPI(testUser)
	r := &renewer{cs: cs, creds: creds, switchName: "leaf1"}
	if _, err := r.renew(t.Context(), testUser, 30*time.Hour); !errors.Is(err, errRenewalPending) {
		t.Fatalf("first attempt: %v", err)
	}
	created, err := cs.CertificatesV1().CertificateSigningRequests().Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if created.Spec.SignerName != certificatesv1.KubeAPIServerClientSignerName ||
		*created.Spec.ExpirationSeconds != int32((30*time.Hour)/time.Second) || !slices.Contains(created.Spec.Usages, certificatesv1.UsageClientAuth) {
		t.Fatalf("renewal request: %+v", created.Spec)
	}
	// Pending: polling creates nothing more.
	if _, err := r.renew(t.Context(), testUser, 30*time.Hour); !errors.Is(err, errRenewalPending) || *creates != 1 {
		t.Fatalf("polling a pending request: %v, %d creates", err, *creates)
	}
	// The approver approves and the signer issues it.
	created.Status.Certificate = ca.signRequest(t, created.Spec.Request, now, now.Add(30*time.Hour))
	if _, err := cs.CertificatesV1().CertificateSigningRequests().UpdateStatus(t.Context(), created, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	certPEM, err := r.renew(t.Context(), testUser, 30*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := creds.InstallRenewal(certPEM, testUser); err != nil {
		t.Fatal(err)
	}
	r.collected(t.Context())
	if n := len(csrs(cs)); n != 0 {
		t.Fatalf("%d requests left after the certificate was collected, want 0", n)
	}
	_, leaf := creds.Current()
	if !leaf.NotAfter.After(now.Add(20 * time.Hour)) {
		t.Fatalf("renewed certificate: %s", leaf.NotAfter)
	}
	newKey, _ := creds.Key()
	if newKey.Public().(*ecdsa.PublicKey).Equal(key.Public()) {
		t.Fatal("renewal must rotate the key")
	}
	if _, err := os.Stat(filepath.Join(creds.dir, renewalFile)); !os.IsNotExist(err) {
		t.Fatal("the pending renewal key must be dropped")
	}

	// A request left under the name by an earlier identity of the switch
	// (or for a key the switch no longer holds) is deleted, and the
	// renewal is requested in the same attempt.
	oldKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	stale := &certificatesv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: "uid-earlier"},
		Spec: certificatesv1.CertificateSigningRequestSpec{
			Request: mustCSR(t, oldKey, "switch:leaf1:0123456789ab:0"), Username: "switch:leaf1:0123456789ab:0",
			SignerName: certificatesv1.KubeAPIServerClientSignerName,
		},
	}
	cs, creates = renewalAPI(testUser)
	if err := cs.Tracker().Add(stale); err != nil {
		t.Fatal(err)
	}
	r = &renewer{cs: cs, creds: creds, switchName: "leaf1"}
	if _, err := r.renew(t.Context(), testUser, 30*time.Hour); !errors.Is(err, errRenewalPending) {
		t.Fatalf("stale request: %v", err)
	}
	if l := csrs(cs); len(l) != 1 || l[0].Spec.Username != testUser || l[0].UID == stale.UID {
		t.Fatalf("stale request not replaced: %+v", l)
	}

	// The own request was denied (by an operator; the approver deletes
	// those it denies itself): it is deleted and reported, and the next
	// attempt requests the renewal again.
	denied := csrs(cs)[0]
	denied.Status.Conditions = []certificatesv1.CertificateSigningRequestCondition{{Type: certificatesv1.CertificateDenied, Status: corev1.ConditionTrue, Reason: "Operator", Message: "no"}}
	if _, err := cs.CertificatesV1().CertificateSigningRequests().UpdateStatus(t.Context(), &denied, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.renew(t.Context(), testUser, 30*time.Hour); err == nil || !strings.Contains(err.Error(), "Denied") {
		t.Fatalf("denied request: %v", err)
	}
	if n := len(csrs(cs)); n != 0 {
		t.Fatalf("the denied request was not deleted: %d requests", n)
	}
	if _, err := r.renew(t.Context(), testUser, 30*time.Hour); !errors.Is(err, errRenewalPending) {
		t.Fatalf("after a denial: %v", err)
	}

	// The approver denied and deleted it: reported once, not created again
	// at the polling interval.
	before := *creates
	if err := cs.CertificatesV1().CertificateSigningRequests().Delete(t.Context(), name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.renew(t.Context(), testUser, 30*time.Hour); err == nil || !strings.Contains(err.Error(), "disappeared") || *creates != before {
		t.Fatalf("disappeared request: %v, %d creates", err, *creates-before)
	}

	// Without the per-switch grant the switch may not read its request
	// back; it creates nothing it could not collect.
	blocked, blockedCreates := renewalAPI(testUser)
	blocked.PrependReactor("get", "certificatesigningrequests", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(certificatesv1.Resource("certificatesigningrequests"), "x", errors.New("no get"))
	})
	if _, err := (&renewer{cs: blocked, creds: creds, switchName: "leaf1"}).renew(t.Context(), testUser, 30*time.Hour); !errors.Is(err, ErrRenewalUnreadable) || *blockedCreates != 0 {
		t.Fatalf("unreadable: %v, %d creates", err, *blockedCreates)
	}
}

func TestTranslate(t *testing.T) {
	mp := uint32(100)
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "uid-1", Generation: 4}, Spec: api.SwitchConfigSpec{
		SchemaVersion: 1,
		VRFs:          []api.SwitchConfigVRF{{Name: "Vrf-red"}},
		StaticRoutes:  []api.SwitchConfigStaticRoute{{Prefix: "10.0.0.0/8", NextHops: []api.StaticRouteNextHop{{Address: "192.0.2.1"}}}},
		BGPPeers:      []api.SwitchConfigBGPPeer{{Address: "2001:db8:0:0::1", RemoteASN: 65001, MaxPrefixes: &mp}},
	}}
	d, err := Translate(sc, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if d.SwitchConfigUID != "uid-1" || d.Generation != 4 || !d.RequireTransaction || len(d.Entries) != 3 {
		t.Fatalf("delivery: %+v", d)
	}
	var route api.SwitchStaticRouteSpec
	_ = json.Unmarshal(d.Entries[1].Network.Spec, &route)
	if route.VRF != "default" || route.NextHops[0].Distance != 1 || route.SwitchRef.Name != "leaf1" || d.Entries[1].Network.OwnerID != OwnerID("StaticRoute", "default/10.0.0.0/8") {
		t.Fatalf("route: %+v %s", route, d.Entries[1].Network.OwnerID)
	}
	if d.Entries[2].Network.OwnerID != OwnerID("BGPPeer", "default/2001:db8::1") {
		t.Fatal("peer owner must use the canonical address")
	}
	// Every unsupported delivered kind is claimed as a kind, so nothing of
	// it is deleted.
	if !slices.Contains(d.Ownership.Claims, agent.KindClaim("ACLPolicy")) || slices.Contains(d.Ownership.Claims, agent.KindClaim("VRF")) {
		t.Fatalf("claims: %v", d.Ownership.Claims)
	}
	// The owner IDs are stable.
	d2, _ := Translate(sc, 0, nil)
	if d2.Entries[0].Network.OwnerID != d.Entries[0].Network.OwnerID || !strings.HasPrefix(d.Entries[0].Network.OwnerID, OwnerPrefix) {
		t.Fatal("owner IDs must be stable and prefixed")
	}

	sc.Spec.VLANs = []api.SwitchConfigVLAN{{ID: 10}}
	var unsupported *UnsupportedError
	if _, err := Translate(sc, 0, nil); !errors.As(err, &unsupported) || !slices.Contains(unsupported.Parts, "vlans") {
		t.Fatalf("unsupported: %v", err)
	}
	sc.Spec.VLANs = nil
	sc.Spec.SchemaVersion = 9
	if _, err := Translate(sc, 0, nil); err == nil {
		t.Fatal("unknown schema must be refused")
	}
}

func TestPushDeliveryClaims(t *testing.T) {
	got := PushDeliveryClaims([]string{"VRF/" + OwnerID("VRF", "a"), "VRF/7b1d-uid", "ACLPolicy/7b1d-uid", "VRF/*"})
	if !slices.Equal(got, []string{"VRF/7b1d-uid"}) {
		t.Fatalf("%v", got)
	}
}

// Every enrollment attempt sends the identical request of the switch's key,
// also after a restart; a request for another identity is a new one.
func TestEnrollmentRequestIsStable(t *testing.T) {
	dir := credentialDir(t)
	c, err := OpenCredentials(dir)
	if err != nil {
		t.Fatal(err)
	}
	first, err := c.EnrollmentRequest(testUser)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := c.EnrollmentRequest(testUser)
	reopened, err := OpenCredentials(dir)
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := reopened.EnrollmentRequest(testUser)
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(again) || string(first) != string(restarted) {
		t.Fatal("the enrollment request changed between attempts")
	}
	key, _ := reopened.Key()
	if !requestOf(restarted, key.Public(), testUser) {
		t.Fatal("the request is not of the switch's key and identity")
	}
	info, err := os.Stat(filepath.Join(dir, enrollmentRequestFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("request file: %v %v", info, err)
	}
	const next = "switch:leaf1:0123456789ab:2"
	other, err := reopened.EnrollmentRequest(next)
	if err != nil || string(other) == string(first) || !requestOf(other, key.Public(), next) {
		t.Fatalf("request for a new identity: %v", err)
	}
}

// nopApplier applies nothing; rotation does not use it.
type nopApplier struct{}

func (nopApplier) ApplySwitchConfig(context.Context, *agent.SwitchConfigDelivery) (ApplyResult, error) {
	return ApplyResult{}, errors.New("not used")
}
func (nopApplier) EngineStatus(context.Context) (txn.Status, error) { return txn.Status{}, nil }
func (nopApplier) Claims(context.Context) ([]string, error)         { return nil, nil }
func (nopApplier) OwnershipUnknown(context.Context) (bool, error)   { return false, nil }

// Once the certificate expired, rotation re-enrolls. A re-enrollment under a
// new identity (a bumped provisioning generation) makes the switchlet renew
// its Lease and request renewals as the identity of the new certificate.
func TestReenrollmentAfterExpiryTakesTheNewIdentity(t *testing.T) {
	ca := newTestCA(t)
	creds, err := OpenCredentials(credentialDir(t))
	if err != nil {
		t.Fatal(err)
	}
	key, _ := creds.Key()
	now := time.Now()
	if err := creds.Install(ca.signRequest(t, mustCSR(t, key, testUser), now.Add(-2*time.Hour), now.Add(-time.Hour)), testUser); err != nil {
		t.Fatal(err)
	}
	const newUser = "switch:leaf1:0123456789ab:2"
	csr, err := creds.EnrollmentRequest(newUser)
	if err != nil {
		t.Fatal(err)
	}
	issued := ca.signRequest(t, csr, now.Add(-time.Minute), now.Add(time.Hour))
	reenrolled := make(chan struct{})
	s, err := New(Config{
		Endpoint: Endpoint{Server: "https://127.0.0.1:1"}, Credentials: creds, Name: "leaf1", Username: testUser, Applier: nopApplier{}, Logf: t.Logf,
		Renewal: &RenewalConfig{Retry: 10 * time.Millisecond, Reenroll: func(context.Context) error {
			if err := creds.Install(issued, newUser); err != nil {
				return err
			}
			close(reenrolled)
			return nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.Username() != testUser {
		t.Fatalf("identity before re-enrollment: %s", s.Username())
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.rotate(ctx) }()
	select {
	case <-reenrolled:
	case <-time.After(10 * time.Second):
		t.Fatal("an expired certificate did not lead to re-enrollment")
	}
	cancel()
	<-done
	if _, leaf := creds.Current(); !Valid(leaf, time.Now()) || s.Username() != newUser {
		t.Fatalf("after re-enrollment: identity %s", s.Username())
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for h, want := range map[string]time.Duration{
		"":                              0,
		"x":                             0,
		"-3":                            0,
		"2":                             2 * time.Second,
		"86400":                         maxRetryAfter,
		"Tue, 01 Dec 2026 10:00:30 GMT": 30 * time.Second,
		"Tue, 01 Dec 2026 09:00:00 GMT": 0,
		// Out of range, fractional, padded and far-future values.
		"0":                             0,
		"99999999999999999999":          0,
		"9223372036854775807":           maxRetryAfter,
		"1.5":                           0,
		" 30 ":                          30 * time.Second,
		"Wed, 21 Oct 2015 07:28:00 GMT": 0,
		"Fri, 01 Jan 2027 00:00:00 GMT": maxRetryAfter,
	} {
		if got := parseRetryAfter(h, now); got != want {
			t.Errorf("Retry-After %q: %s, want %s", h, got, want)
		}
	}
}

// The approver denies and deletes a renewal it refuses right after it was
// created. The switchlet reports the disappearance instead of creating the
// request again on every attempt.
func TestRenewalDeletedByTheApproverIsNotCreatedOnEveryAttempt(t *testing.T) {
	creds, err := OpenCredentials(credentialDir(t))
	if err != nil {
		t.Fatal(err)
	}
	cs := fake.NewClientset()
	creates := 0
	cs.PrependReactor("create", "certificatesigningrequests", func(a k8stesting.Action) (bool, runtime.Object, error) {
		creates++
		obj := a.(k8stesting.CreateAction).GetObject().(*certificatesv1.CertificateSigningRequest).DeepCopy()
		obj.ObjectMeta = metav1.ObjectMeta{Name: obj.Name, UID: "uid"}
		return true, obj, nil // not stored: deleted at once
	})
	r := &renewer{cs: cs, creds: creds, switchName: "leaf1"}
	for range 20 {
		_, _ = r.renew(t.Context(), testUser, time.Hour)
	}
	if creates > 10 {
		t.Fatalf("%d creates in 20 attempts", creates)
	}
}

// The agent can stop after InstallRenewal wrote client.pem and before it
// removed renewal.pem. The renewal key is then the key of the current
// certificate, and the issued request is still under the renewal name: the
// next renewal must not collect that request's certificate, the current
// one, again, and must not request a renewal for the current key.
func TestRenewalAfterACrashDuringInstallRenewal(t *testing.T) {
	ca := newTestCA(t)
	dir := credentialDir(t)
	creds, err := OpenCredentials(dir)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := creds.Key()
	now := time.Now()
	if err := creds.Install(ca.signRequest(t, mustCSR(t, key, testUser), now.Add(-20*time.Hour), now.Add(10*time.Hour)), testUser); err != nil {
		t.Fatal(err)
	}
	// kube-apiserver records the requester; the fake does not.
	cs := fake.NewClientset()
	created := 0
	cs.PrependReactor("create", "certificatesigningrequests", func(a k8stesting.Action) (bool, runtime.Object, error) {
		created++
		csr := a.(k8stesting.CreateAction).GetObject().(*certificatesv1.CertificateSigningRequest)
		csr.Spec.Username, csr.UID = testUser, types.UID(fmt.Sprintf("renewal-%d", created))
		return false, nil, nil
	})
	r := &renewer{cs: cs, creds: creds, switchName: "leaf1"}
	if _, err := r.renew(t.Context(), testUser, 30*time.Hour); !errors.Is(err, errRenewalPending) {
		t.Fatal(err)
	}
	csrs := cs.CertificatesV1().CertificateSigningRequests()
	issued, err := csrs.Get(t.Context(), RenewalCSRName("leaf1"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	issued.Status.Certificate = ca.signRequest(t, issued.Spec.Request, now, now.Add(30*time.Hour))
	if _, err := csrs.UpdateStatus(t.Context(), issued, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	renewalKey, err := creds.RenewalKey()
	if err != nil {
		t.Fatal(err)
	}
	// InstallRenewal up to the crash: client.pem written, renewal.pem kept.
	creds.mu.Lock()
	err = creds.install(renewalKey, issued.Status.Certificate, testUser)
	creds.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, renewalFile)); err != nil {
		t.Fatal(err)
	}

	// The agent restarts.
	creds, err = OpenCredentials(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, current := creds.Current()
	next, err := creds.RenewalKey()
	if err != nil {
		t.Fatal(err)
	}
	if next.Public().(interface{ Equal(crypto.PublicKey) bool }).Equal(current.PublicKey) {
		t.Fatal("the renewal key is the current certificate's key")
	}
	r = &renewer{cs: cs, creds: creds, switchName: "leaf1"}
	pemCert, err := r.renew(t.Context(), testUser, 30*time.Hour)
	if err == nil {
		t.Fatalf("collected the already installed certificate again: %s", pemCert)
	}
	if !errors.Is(err, errRenewalPending) {
		t.Fatalf("renewal after the crash: %v", err)
	}
	pending, err := csrs.Get(t.Context(), RenewalCSRName("leaf1"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pending.Status.Certificate) != 0 || !requestOf(pending.Spec.Request, next.Public(), testUser) {
		t.Fatal("the renewal request is not a new request for the new renewal key")
	}
}

// kubeSignerLifetime is the lifetime Kubernetes' kube-apiserver-client
// signer issues for a requested one: notBefore is backdated 5 minutes, and
// for a lifetime under 8 hours notAfter is not.
func kubeSignerLifetime(requested time.Duration) time.Duration {
	if requested < 8*time.Hour {
		return requested + 5*time.Minute
	}
	return requested
}

// A renewal asks for the lifetime the switch was enrolled with, not for the
// one it observes on its certificate, which for a short certificate includes
// the signer's backdating: renewals do not grow it
// (kubermatic-labs/sonic-operator#162).
func TestRenewalLifetimeDoesNotGrow(t *testing.T) {
	for _, enrolled := range []time.Duration{10 * time.Minute, 15 * time.Minute, time.Hour, 7*time.Hour + 55*time.Minute, 8 * time.Hour, 24 * time.Hour, enrollment.CertificateLifetime} {
		requested := enrolled
		for i := range 20 {
			next := RenewalLifetime(kubeSignerLifetime(requested))
			if next > requested {
				t.Fatalf("enrolled with %s: renewal %d asks for %s after %s", enrolled, i+1, next, requested)
			}
			requested = next
		}
		if enrolled != 8*time.Hour && requested != enrolled {
			t.Errorf("enrolled with %s: renewals settle at %s", enrolled, requested)
		}
		// At the boundary the signer's policy cannot be told apart; the
		// lifetime shrinks once by the backdating and stays.
		if enrolled == 8*time.Hour && requested != 8*time.Hour-5*time.Minute {
			t.Errorf("enrolled with 8h: renewals settle at %s", requested)
		}
	}
	for observed, want := range map[time.Duration]time.Duration{
		0: enrollment.CertificateLifetime, 5 * time.Minute: enrollment.MinCertificateLifetime,
		10 * time.Minute: enrollment.MinCertificateLifetime, 15 * time.Minute: 10 * time.Minute,
		2 * enrollment.CertificateLifetime: enrollment.CertificateLifetime,
	} {
		if got := RenewalLifetime(observed); got != want {
			t.Errorf("RenewalLifetime(%s) = %s, want %s", observed, got, want)
		}
	}

	// The request carries it: a 15-minute certificate (10 minutes asked
	// for, backdated by 5) is renewed with 10 minutes.
	ca := newTestCA(t)
	creds, err := OpenCredentials(credentialDir(t))
	if err != nil {
		t.Fatal(err)
	}
	key, _ := creds.Key()
	now := time.Now()
	if err := creds.Install(ca.signRequest(t, mustCSR(t, key, testUser), now.Add(-5*time.Minute), now.Add(10*time.Minute)), testUser); err != nil {
		t.Fatal(err)
	}
	cs, _ := renewalAPI(testUser)
	r := &renewer{cs: cs, creds: creds, switchName: "leaf1"}
	if _, err := r.renew(t.Context(), testUser, 15*time.Minute); !errors.Is(err, errRenewalPending) {
		t.Fatalf("renewal: %v", err)
	}
	created, err := cs.CertificatesV1().CertificateSigningRequests().Get(t.Context(), RenewalCSRName("leaf1"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := *created.Spec.ExpirationSeconds; got != 600 {
		t.Fatalf("a 15m certificate is renewed asking for %ds, want 600", got)
	}
}
