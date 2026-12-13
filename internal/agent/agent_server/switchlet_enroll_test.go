// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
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
	"strings"
	"sync"
	"testing"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// enrollFixture is the provisioning server on a fake API with one switch
// whose provisioning window is open, and the signer's CA.
type enrollFixture struct {
	t      *testing.T
	c      client.Client
	server *enrollment.Server
	url    string
	caKey  *ecdsa.PrivateKey
	caCert *x509.Certificate
	caPEM  string
	sw     *api.Switch
	o      switchletOptions

	mu sync.Mutex
	// answers counts the provisioning server's answers by status code.
	answers map[int]int
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (f *enrollFixture) answered(code int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.answers[code]
}

func newEnrollFixture(t *testing.T, opts ...func(*enrollment.Options)) *enrollFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{api.AddToScheme, corev1.AddToScheme, certificatesv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	sw := &api.Switch{
		ObjectMeta: metav1.ObjectMeta{Name: "leaf-1", UID: "uid-leaf-1"},
		Spec:       api.SwitchSpec{MacAddress: "AA:BB:CC:DD:EE:01", SerialNumber: "SN1", ProvisioningGeneration: 1},
	}
	// The window as the enrollment controller opens it: recorded in the
	// window annotation, which is the authority, and reported in status.
	window := enrollment.NewWindowRecord(sw, now, enrollment.DefaultWindow)
	window.Annotate(sw)
	sw.Status.Enrollment = window.Status()
	// kube-apiserver sets spec.username to the creator; the fake client does
	// not, so the fixture plays the provisioning server's identity. The
	// server answers only for requests it created itself.
	const requester = "system:serviceaccount:sonic-operator-system:sonic-operator-controller-manager"
	raw := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sw).WithStatusSubresource(&api.Switch{}).Build()
	c := interceptor.NewClient(raw, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if csr, ok := obj.(*certificatesv1.CertificateSigningRequest); ok {
				csr.Spec.Username = requester
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	o := enrollment.Options{Requester: requester}
	for _, opt := range opts {
		opt(&o)
	}
	f := &enrollFixture{t: t, c: c, server: enrollment.NewServer(c, c, o), sw: sw, answers: map[int]int{}}
	mux := http.NewServeMux()
	f.server.Register(mux)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		mux.ServeHTTP(rec, r)
		f.mu.Lock()
		f.answers[rec.status]++
		f.mu.Unlock()
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL

	f.caKey, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, f.caKey.Public(), f.caKey)
	if err != nil {
		t.Fatal(err)
	}
	f.caCert, _ = x509.ParseCertificate(der)
	f.caPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))

	dir := filepath.Join(t.TempDir(), "credentials")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f.o = switchletOptions{
		BootstrapFile: filepath.Join(t.TempDir(), "bootstrap.json"), CredentialsDir: dir, Logf: t.Logf,
		Device: func() (switchlet.Device, error) {
			return switchlet.Device{SerialNumber: "SN1", MACAddress: "aa:bb:cc:dd:ee:01"}, nil
		},
	}
	return f
}

// ztp issues a join token in the current window and writes the bootstrap,
// as a ZTP run of the generated script does.
func (f *enrollFixture) ztp() {
	f.t.Helper()
	sw := &api.Switch{}
	if err := f.c.Get(f.t.Context(), client.ObjectKey{Name: f.sw.Name}, sw); err != nil {
		f.t.Fatal(err)
	}
	token, err := f.server.IssueToken(f.t.Context(), sw)
	if err != nil {
		f.t.Fatal(err)
	}
	b := enrollment.Bootstrap{
		Switch: sw.Name, ProvisioningGeneration: 1, Username: api.SwitchIdentityUsername(sw.Name, sw.UID, 1), Group: api.SwitchIdentityGroup,
		JoinToken: token, EnrollURL: f.url + enrollment.EnrollPath, CertificateURL: f.url + enrollment.CertificatePath,
		APIServer: "https://api.fabric.example:6443", APIServerCABundle: f.caPEM,
	}
	data, _ := json.Marshal(b)
	if err := os.WriteFile(f.o.BootstrapFile, data, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// enroll runs one enrollment attempt of a freshly started agent.
func (f *enrollFixture) enroll(timeout time.Duration) (*switchlet.Credentials, error) {
	f.t.Helper()
	creds, err := switchlet.OpenCredentials(f.o.CredentialsDir)
	if err != nil {
		f.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(f.t.Context(), timeout)
	defer cancel()
	return creds, enrollSwitch(ctx, creds, f.o)
}

func (f *enrollFixture) csrs() []certificatesv1.CertificateSigningRequest {
	f.t.Helper()
	list := &certificatesv1.CertificateSigningRequestList{}
	if err := f.c.List(f.t.Context(), list); err != nil {
		f.t.Fatal(err)
	}
	return list.Items
}

// issue signs the enrollment request name, as the approver and the signer
// would.
func (f *enrollFixture) issue(name string, notAfter time.Time) {
	f.t.Helper()
	csr := &certificatesv1.CertificateSigningRequest{}
	if err := f.c.Get(f.t.Context(), client.ObjectKey{Name: name}, csr); err != nil {
		f.t.Fatal(err)
	}
	block, _ := pem.Decode(csr.Spec.Request)
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		f.t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: req.Subject,
		NotBefore: time.Now().Add(-time.Minute), NotAfter: notAfter, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, f.caCert, req.PublicKey, f.caKey)
	if err != nil {
		f.t.Fatal(err)
	}
	csr.Status.Certificate = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := f.c.Status().Update(f.t.Context(), csr); err != nil {
		f.t.Fatal(err)
	}
}

func (f *enrollFixture) conflict() bool {
	f.t.Helper()
	sw := &api.Switch{}
	if err := f.c.Get(f.t.Context(), client.ObjectKey{Name: f.sw.Name}, sw); err != nil {
		f.t.Fatal(err)
	}
	return meta.IsStatusConditionTrue(sw.Status.Conditions, api.SwitchConditionEnrollmentConflict)
}

// An agent that restarts while its redeemed enrollment waits for approval
// sends the same request again and is answered with the same
// CertificateSigningRequest, not with an EnrollmentConflict. After its
// certificate expired, the switch re-enrolls with its existing key once an
// operator opened a new window and ZTP wrote the window's join token.
func TestSwitchletEnrollmentSurvivesRestartsAndReenrollsInANewWindow(t *testing.T) {
	f := newEnrollFixture(t)
	f.ztp()

	// Redeemed, waiting for approval; the agent restarts twice.
	for i := range 3 {
		if _, err := f.enroll(500 * time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("attempt %d while the request is pending: %v", i, err)
		}
	}
	if f.conflict() {
		t.Fatal("a retried enrollment was reported as EnrollmentConflict")
	}
	csrs := f.csrs()
	if len(csrs) != 1 {
		t.Fatalf("%d enrollment requests, want 1", len(csrs))
	}
	first := csrs[0]

	// Approved; the certificate is short-lived so that it expires below.
	f.issue(first.Name, time.Now().Add(2*time.Second))
	creds, err := f.enroll(10 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, leaf := creds.Current()
	if !switchlet.Valid(leaf, time.Now()) {
		t.Fatal("no valid certificate after enrollment")
	}
	time.Sleep(time.Until(leaf.NotAfter) + 100*time.Millisecond)

	// The operator reopens the window. The token in the bootstrap belongs to
	// the old window and is refused until ZTP runs again.
	sw := &api.Switch{}
	if err := f.c.Get(t.Context(), client.ObjectKey{Name: f.sw.Name}, sw); err != nil {
		t.Fatal(err)
	}
	// As the enrollment controller does: the new window is recorded in the
	// annotation together with the spec change and then reported in status.
	sw.Spec.Enrollment = &api.SwitchEnrollment{ReopenWindow: "after-expiry"}
	reopened := enrollment.NewWindowRecord(sw, time.Now(), enrollment.DefaultWindow)
	reopened.Annotate(sw)
	if err := f.c.Update(t.Context(), sw); err != nil {
		t.Fatal(err)
	}
	sw.Status.Enrollment = reopened.Status()
	if err := f.c.Status().Update(t.Context(), sw); err != nil {
		t.Fatal(err)
	}
	if _, err := f.enroll(5 * time.Second); !errors.Is(err, switchlet.ErrEnrollmentRefused) || !strings.Contains(err.Error(), "run ZTP on the switch again") {
		t.Fatalf("old token in a reopened window: %v", err)
	}

	// ZTP runs again and writes the new window's token: the switch enrolls
	// with its existing key and the same request.
	f.ztp()
	if _, err := f.enroll(500 * time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("re-enrollment while pending: %v", err)
	}
	csrs = f.csrs()
	if len(csrs) != 2 {
		t.Fatalf("%d enrollment requests, want 2", len(csrs))
	}
	second := csrs[0]
	if second.Name == first.Name {
		second = csrs[1]
	}
	if string(second.Spec.Request) != string(first.Spec.Request) {
		t.Fatal("re-enrollment did not use the existing key's request")
	}
	f.issue(second.Name, time.Now().Add(time.Hour))
	creds, err = f.enroll(10 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, leaf := creds.Current(); !switchlet.Valid(leaf, time.Now()) {
		t.Fatal("no valid certificate after re-enrollment")
	}
	if f.conflict() {
		t.Fatal("EnrollmentConflict after re-enrollment")
	}
}

// A switch whose clock is behind the signer's backdated notBefore gets a
// certificate that is not valid yet by its own clock. Enrollment keeps it
// and reports the clock skew; it neither reports the token as spent nor
// enrolls again.
func TestSwitchletEnrollmentKeepsACertificateNotYetValid(t *testing.T) {
	f := newEnrollFixture(t)
	var logs strings.Builder
	f.o.Logf = func(format string, args ...any) { fmt.Fprintf(&logs, format+"\n", args...) }
	f.o.Now = func() time.Time { return time.Now().Add(-10 * time.Minute) }
	f.ztp()
	if _, err := f.enroll(500 * time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("pending: %v", err)
	}
	csrs := f.csrs()
	if len(csrs) != 1 {
		t.Fatalf("%d enrollment requests, want 1", len(csrs))
	}
	f.issue(csrs[0].Name, time.Now().Add(time.Hour))
	creds, err := f.enroll(10 * time.Second)
	if err != nil {
		t.Fatalf("enrollment with the switch clock behind: %v", err)
	}
	_, leaf := creds.Current()
	if leaf == nil || !switchlet.NotYetValid(leaf, f.o.Now()) {
		t.Fatal("the issued certificate was not kept")
	}
	if !strings.Contains(logs.String(), "clock") {
		t.Fatalf("no clock skew reported: %s", logs.String())
	}
	// A restarted agent keeps it too, without another enrollment.
	if _, err := f.enroll(time.Second); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if n := len(f.csrs()); n != 1 {
		t.Fatalf("%d enrollment requests after restart, want 1", n)
	}
}

// The switchlet's normal enrollment traffic fits the provisioning server's
// default per-source rate limit: one request and the first poll at once,
// then one poll every DefaultEnrollPoll.
func TestSwitchletEnrollmentPollingFitsTheDefaultRateLimit(t *testing.T) {
	if perSecond := float64(time.Second) / float64(switchlet.DefaultEnrollPoll); perSecond > enrollment.DefaultRatePerSource {
		t.Fatalf("polling every %s is %.2f requests per second, above the default per-source limit of %d", switchlet.DefaultEnrollPoll, perSecond, enrollment.DefaultRatePerSource)
	}
	// An agent that restarts while its request is pending sends the
	// request and one poll again; a few restarts stay inside the burst.
	f := newEnrollFixture(t)
	f.ztp()
	for range 4 {
		if _, err := f.enroll(200 * time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	}
	if n := f.answered(http.StatusTooManyRequests); n != 0 {
		t.Fatalf("%d requests were rate-limited under the default limit", n)
	}
}

// A switch the provisioning server rate-limits waits as long as the
// server's Retry-After asks: it polls no faster than the limit lets
// through, instead of hot-looping on 429.
func TestSwitchletEnrollmentHonoursRetryAfter(t *testing.T) {
	// One request every two seconds: Retry-After is 2.
	f := newEnrollFixture(t, func(o *enrollment.Options) {
		o.RateLimit = enrollment.RateLimit{PerSource: 0.5, PerSourceBurst: 2}
	})
	f.o.EnrollPoll = 20 * time.Millisecond
	f.ztp()
	start := time.Now()
	if _, err := f.enroll(5 * time.Second); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	limited, served := f.answered(http.StatusTooManyRequests), f.answered(http.StatusCreated)+f.answered(http.StatusAccepted)
	// Polling every 20ms would send about 250 requests. Honouring
	// Retry-After, the switch sends the request and a poll (the burst),
	// and then at most one poll that is let through and one that is
	// refused per two seconds.
	if most := 2 + 2*int(elapsed/(2*time.Second)+1); limited+served > most {
		t.Fatalf("%d requests (%d rate-limited) in %s, want at most %d", limited+served, limited, elapsed, most)
	}
	if limited == 0 || served < 3 {
		t.Fatalf("%d rate-limited and %d served requests: the limit did not apply as expected", limited, served)
	}

	// The enrollment request itself is rate-limited too: Enroll returns
	// the server's Retry-After, and retryUntil waits that long.
	f2 := newEnrollFixture(t, func(o *enrollment.Options) {
		o.RateLimit = enrollment.RateLimit{PerSource: 0.2, PerSourceBurst: 1}
	})
	f2.ztp()
	if _, err := f2.enroll(200 * time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	_, err := f2.enroll(time.Second)
	if got := switchlet.RetryAfter(err); got != 5*time.Second {
		t.Fatalf("rate-limited enrollment request: %v (Retry-After %s), want Retry-After 5s", err, got)
	}
	if wait := enrollmentRetryWait(err); wait != 10*time.Second {
		t.Fatalf("retry after a 429 with Retry-After 5s: %s, want the regular 10s", wait)
	}
	if wait := enrollmentRetryWait(fmt.Errorf("enroll: %w", &switchlet.RateLimitedError{RetryAfter: 2 * time.Minute})); wait != 2*time.Minute {
		t.Fatalf("retry after a 429 with Retry-After 2m: %s", wait)
	}
}

// installValid installs a certificate for username, valid for an hour, for
// the switch's key, as an earlier enrollment would have.
func (f *enrollFixture) installValid(username string) *x509.Certificate {
	f.t.Helper()
	creds, err := switchlet.OpenCredentials(f.o.CredentialsDir)
	if err != nil {
		f.t.Fatal(err)
	}
	key, err := creds.Key()
	if err != nil {
		f.t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: username, Organization: []string{api.SwitchIdentityGroup}},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, f.caCert, key.Public(), f.caKey)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := creds.Install(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), username); err != nil {
		f.t.Fatal(err)
	}
	_, leaf := creds.Current()
	return leaf
}

// A re-enrollment whose join token was already redeemed for a certificate
// that has expired fails, and leaves the switch's current, valid
// certificate in place: the expired one is never installed.
func TestSwitchletEnrollmentKeepsTheValidCertificateWhenTheIssuedOneExpired(t *testing.T) {
	f := newEnrollFixture(t)
	valid := f.installValid(api.SwitchIdentityUsername(f.sw.Name, "an-earlier-object", 1))
	f.ztp()
	if _, err := f.enroll(500 * time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("pending: %v", err)
	}
	csrs := f.csrs()
	if len(csrs) != 1 {
		t.Fatalf("%d enrollment requests, want 1", len(csrs))
	}
	f.issue(csrs[0].Name, time.Now().Add(-time.Second))
	creds, err := f.enroll(10 * time.Second)
	if !errors.Is(err, switchlet.ErrEnrollmentRefused) {
		t.Fatalf("enrollment that returned an expired certificate: %v", err)
	}
	if _, leaf := creds.Current(); leaf == nil || leaf.SerialNumber.Cmp(valid.SerialNumber) != 0 {
		t.Fatalf("the valid certificate was replaced: %s", describeLeaf(leaf))
	}
	// Also on disk.
	reopened, err := switchlet.OpenCredentials(f.o.CredentialsDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, leaf := reopened.Current(); leaf == nil || leaf.SerialNumber.Cmp(valid.SerialNumber) != 0 {
		t.Fatalf("client.pem holds another certificate: %s", describeLeaf(leaf))
	}
}

// At start, a switchlet with a valid certificate enrolls as the bootstrap's
// identity only when it is newer; a stale bootstrap must not block the
// start on a spent join token.
func TestSwitchletEnrollsAtStartOnlyForANewerIdentity(t *testing.T) {
	const tag, otherTag = "0123456789ab", "ba9876543210"
	id := func(tag string, gen int) string { return fmt.Sprintf("switch:leaf-1:%s:%d", tag, gen) }
	for _, tc := range []struct {
		name, current, bootstrap string
		renewal, want            bool
	}{
		{name: "same", current: id(tag, 2), bootstrap: id(tag, 2), renewal: true},
		{name: "newer generation", current: id(tag, 1), bootstrap: id(tag, 2), renewal: true, want: true},
		{name: "earlier generation", current: id(tag, 2), bootstrap: id(tag, 1), renewal: true},
		{name: "another object, with rotation", current: id(tag, 2), bootstrap: id(otherTag, 1), renewal: true},
		{name: "another object, without rotation", current: id(tag, 2), bootstrap: id(otherTag, 1), want: true},
		{name: "certificate of another switch", current: "switch:leaf-2:" + tag + ":1", bootstrap: id(tag, 1), renewal: true, want: true},
		{name: "certificate in the format before tags", current: "switch:leaf-1:1", bootstrap: id(tag, 1), renewal: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &enrollment.Bootstrap{Switch: "leaf-1", Username: tc.bootstrap}
			if got := enrollAtStart(tc.current, b, switchletOptions{Renewal: tc.renewal, Logf: t.Logf}); got != tc.want {
				t.Fatalf("enrollAtStart = %v, want %v", got, tc.want)
			}
		})
	}
}

func describeLeaf(leaf *x509.Certificate) string {
	if leaf == nil {
		return "none"
	}
	return fmt.Sprintf("%s, serial %s, valid until %s", leaf.Subject.CommonName, leaf.SerialNumber, leaf.NotAfter.UTC().Format(time.RFC3339))
}

// A switchlet that holds a valid certificate but must first enroll as a
// newer identity does not start while the new join token is refused. It
// says why and what the operator can do, at the first failed attempt and
// then at a bounded rate, not on every attempt.
func TestSwitchletExplainsAHeldStart(t *testing.T) {
	const current, newer = "switch:leaf-1:0123456789ab:1", "switch:leaf-1:0123456789ab:2"
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var logs []string
	o := switchletOptions{BootstrapFile: "/etc/sonic-operator/enrollment/bootstrap.json", Renewal: true, Now: func() time.Time { return now },
		Logf: func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }}
	refused := fmt.Errorf("%w: join token spent", switchlet.ErrEnrollmentRefused)
	result := refused
	attempts := 0
	enroll := func(context.Context) error { attempts++; return result }
	b := &enrollment.Bootstrap{Switch: "leaf-1", Username: newer}
	attempt := explainHeldStart(enroll, current, now.Add(time.Hour), b, o, 5*time.Minute)

	for i := range 6 {
		if err := attempt(t.Context()); !errors.Is(err, switchlet.ErrEnrollmentRefused) {
			t.Fatalf("attempt %d: %v", i, err)
		}
		now = now.Add(time.Minute)
	}
	// Attempts at 0..5 minutes: explained at 0 and at 5 minutes.
	if attempts != 6 || len(logs) != 2 {
		t.Fatalf("%d attempts, %d explanations, want 6 and 2: %q", attempts, len(logs), logs)
	}
	for _, want := range []string{"not starting", newer, current, "spec.provisioningGeneration", "spec.enrollment.reopenWindow", "run ZTP", "join token spent", o.BootstrapFile} {
		if !strings.Contains(logs[0], want) {
			t.Fatalf("explanation lacks %q: %s", want, logs[0])
		}
	}
	result = nil
	if err := attempt(t.Context()); err != nil || len(logs) != 2 {
		t.Fatalf("a successful enrollment: %v, %d explanations", err, len(logs))
	}
}

// writeHeldBootstrap writes a bootstrap for username to path, as a ZTP run
// does, and returns it.
func writeHeldBootstrap(t *testing.T, path, username string) *enrollment.Bootstrap {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	b := &enrollment.Bootstrap{Switch: "leaf-1", Username: username, JoinToken: "token", EnrollURL: "https://provisioning.example/enroll",
		CertificateURL: "https://provisioning.example/certificates", APIServer: "https://api.fabric.example:6443",
		APIServerCABundle: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
	data, _ := json.Marshal(b)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return b
}

// The explanation of a held start names the identity the switchlet enrolls
// as now. Every enrollment attempt reads the bootstrap again; after ZTP
// rewrote it for a newer generation, the explanation must not keep telling
// the operator to open a window for the identity it no longer enrolls as.
func TestSwitchletHeldStartExplainsTheBootstrapItEnrollsWith(t *testing.T) {
	const current, gen2, gen3 = "switch:leaf-1:0123456789ab:1", "switch:leaf-1:0123456789ab:2", "switch:leaf-1:0123456789ab:3"
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var logs []string
	o := switchletOptions{BootstrapFile: filepath.Join(t.TempDir(), "bootstrap.json"), Renewal: true, Now: func() time.Time { return now },
		Logf: func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }}
	b := writeHeldBootstrap(t, o.BootstrapFile, gen2)
	// enrollSwitch reads the bootstrap on every attempt.
	enroll := func(context.Context) error {
		onDisk, err := switchlet.LoadBootstrap(o.BootstrapFile)
		if err != nil {
			return err
		}
		return fmt.Errorf("%w: provisioning server answered 403: join token for %s refused", switchlet.ErrEnrollmentRefused, onDisk.Username)
	}
	attempt := explainHeldStart(enroll, current, now.Add(time.Hour), b, o, 5*time.Minute)
	_ = attempt(t.Context())
	// The operator bumped the generation again and ran ZTP: the file now
	// names generation 3, and enrollment tries generation 3.
	writeHeldBootstrap(t, o.BootstrapFile, gen3)
	now = now.Add(6 * time.Minute)
	_ = attempt(t.Context())
	if len(logs) != 2 {
		t.Fatalf("%d explanations: %q", len(logs), logs)
	}
	if !strings.Contains(logs[0], "window for "+gen2) {
		t.Fatalf("the first explanation does not name the bootstrap's identity %s:\n%s", gen2, logs[0])
	}
	if !strings.Contains(logs[1], "enrolled as "+gen3) || !strings.Contains(logs[1], "window for "+gen3) || strings.Contains(logs[1], gen2) {
		t.Fatalf("the explanation names the stale bootstrap identity %s while the switchlet enrolls as %s:\n%s", gen2, gen3, logs[1])
	}
}

// Only a refused join token needs a new provisioning window. A rate limit
// or an unreachable provisioning server is explained as what it is.
func TestSwitchletHeldStartAdviceByError(t *testing.T) {
	const current, newer = "switch:leaf-1:0123456789ab:1", "switch:leaf-1:0123456789ab:2"
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		err       error
		want      []string
		blameless bool
	}{
		{"refused token", fmt.Errorf("%w: join token spent", switchlet.ErrEnrollmentRefused), []string{"open a provisioning window for " + newer, "run ZTP"}, false},
		{"rate limited", &switchlet.RateLimitedError{RetryAfter: time.Minute}, []string{"rate-limits", "--enrollment-rate-per-source"}, true},
		{"unreachable", fmt.Errorf("Post \"https://provisioning.example/enroll\": dial tcp 192.0.2.1:443: connect: connection refused"), []string{"could not be reached", "https://provisioning.example/enroll"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs []string
			o := switchletOptions{BootstrapFile: filepath.Join(t.TempDir(), "bootstrap.json"), Renewal: true, Now: func() time.Time { return now },
				Logf: func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }}
			b := writeHeldBootstrap(t, o.BootstrapFile, newer)
			_ = explainHeldStart(func(context.Context) error { return tc.err }, current, now.Add(time.Hour), b, o, 5*time.Minute)(t.Context())
			if len(logs) != 1 {
				t.Fatalf("%d explanations", len(logs))
			}
			for _, w := range tc.want {
				if !strings.Contains(logs[0], w) {
					t.Fatalf("explanation lacks %q: %s", w, logs[0])
				}
			}
			if tc.blameless && (strings.Contains(logs[0], "make the join token") || strings.Contains(logs[0], "open a provisioning window")) {
				t.Fatalf("the explanation blames the join token: %s", logs[0])
			}
		})
	}
}
