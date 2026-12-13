// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

const newIdentity = "switch:leaf1:0123456789ab:2"

// identityFixture is a switchlet with a certificate for testUser that is
// valid for an hour, so that neither renewal nor expiry is due, and a
// bootstrap whose identity the test sets.
type identityFixture struct {
	s          *Switchlet
	creds      *Credentials
	bootstrap  atomic.Value // [2]string{switch, username}
	reenrolled atomic.Int32
}

func newIdentityFixture(t *testing.T, interval time.Duration) *identityFixture {
	t.Helper()
	return newIdentityFixtureAs(t, interval, testUser)
}

// newIdentityFixtureAs is newIdentityFixture with a certificate and
// bootstrap for user.
func newIdentityFixtureAs(t *testing.T, interval time.Duration, testUser string) *identityFixture {
	t.Helper()
	return newIdentityFixtureAt(t, interval, testUser, Endpoint{Server: "https://127.0.0.1:1"})
}

// newIdentityFixtureAt is newIdentityFixtureAs against the API at endpoint.
func newIdentityFixtureAt(t *testing.T, interval time.Duration, testUser string, endpoint Endpoint) *identityFixture {
	t.Helper()
	ca := newTestCA(t)
	creds, err := OpenCredentials(credentialDir(t))
	if err != nil {
		t.Fatal(err)
	}
	key, _ := creds.Key()
	now := time.Now()
	if err := creds.Install(ca.signRequest(t, mustCSR(t, key, testUser), now.Add(-time.Minute), now.Add(time.Hour)), testUser); err != nil {
		t.Fatal(err)
	}
	f := &identityFixture{creds: creds}
	f.bootstrap.Store([2]string{"leaf1", testUser})
	f.s, err = New(Config{
		Endpoint: endpoint, Credentials: creds, Name: "leaf1", Username: testUser, Applier: nopApplier{}, Logf: t.Logf,
		Renewal: &RenewalConfig{
			Retry: 10 * time.Millisecond, IdentityInterval: interval,
			Identity: func() (string, string, error) {
				b := f.bootstrap.Load().([2]string)
				return b[0], b[1], nil
			},
			// Like enrollSwitch: enroll as the bootstrap's identity with the
			// existing key.
			Reenroll: func(context.Context) error {
				f.reenrolled.Add(1)
				b := f.bootstrap.Load().([2]string)
				csr, err := creds.EnrollmentRequest(b[1])
				if err != nil {
					return err
				}
				return creds.Install(ca.signRequest(t, csr, time.Now().Add(-time.Minute), time.Now().Add(time.Hour)), b[1])
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *identityFixture) run(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); f.s.rotate(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

// ZTP after a bumped spec.provisioningGeneration writes a bootstrap with a
// new identity while the old certificate is still valid. The cluster
// revoked the old identity, so the switchlet re-enrolls as the new one
// without a restart, once.
func TestRotationReenrollsWhenTheBootstrapNamesANewIdentity(t *testing.T) {
	f := newIdentityFixture(t, 20*time.Millisecond)
	f.run(t)
	time.Sleep(100 * time.Millisecond)
	if n := f.reenrolled.Load(); n != 0 {
		t.Fatalf("re-enrolled %d times with an unchanged bootstrap", n)
	}
	f.bootstrap.Store([2]string{"leaf1", newIdentity})
	waitFor(t, "re-enrollment as the new identity", func() bool { return f.s.Username() == newIdentity })
	time.Sleep(100 * time.Millisecond)
	if n := f.reenrolled.Load(); n != 1 {
		t.Fatalf("re-enrolled %d times, want 1", n)
	}
}

// A bootstrap for another switch is not this switchlet's identity: it
// does not re-enroll as that switch.
func TestRotationIgnoresABootstrapOfAnotherSwitch(t *testing.T) {
	f := newIdentityFixture(t, 20*time.Millisecond)
	f.bootstrap.Store([2]string{"leaf2", "switch:leaf2:0123456789ab:1"})
	f.run(t)
	time.Sleep(200 * time.Millisecond)
	if n := f.reenrolled.Load(); n != 0 || f.s.Username() != testUser {
		t.Fatalf("re-enrolled %d times as %s for another switch's bootstrap", n, f.s.Username())
	}
}

// A request refused with 403 or 401 makes the switchlet read the bootstrap
// at once, not only on the next interval.
func TestRefusedRequestChecksTheBootstrapIdentity(t *testing.T) {
	f := newIdentityFixture(t, time.Hour)
	f.run(t)
	// Let rotation pass its first check, of the unchanged bootstrap.
	time.Sleep(100 * time.Millisecond)
	f.bootstrap.Store([2]string{"leaf1", newIdentity})
	time.Sleep(100 * time.Millisecond)
	if n := f.reenrolled.Load(); n != 0 {
		t.Fatalf("re-enrolled %d times before the interval or a refusal", n)
	}
	f.s.refused(errors.New("connection reset"))
	time.Sleep(100 * time.Millisecond)
	if n := f.reenrolled.Load(); n != 0 {
		t.Fatalf("re-enrolled %d times after an error that is no refusal", n)
	}
	f.s.refused(apierrors.NewForbidden(schema.GroupResource{Resource: "leases"}, "leaf1", errors.New("denied")))
	waitFor(t, "re-enrollment after a refusal", func() bool { return f.s.Username() == newIdentity })
}

// A bootstrap that names an earlier provisioning generation of this Switch
// object than the certificate is stale (an old ZTP run, a restored file):
// the switchlet keeps its identity and does not re-enroll as the old one.
func TestRotationIgnoresAnEarlierIdentityInTheBootstrap(t *testing.T) {
	f := newIdentityFixtureAs(t, 20*time.Millisecond, newIdentity)
	f.bootstrap.Store([2]string{"leaf1", testUser})
	f.run(t)
	time.Sleep(200 * time.Millisecond)
	if n := f.reenrolled.Load(); n != 0 || f.s.Username() != newIdentity {
		t.Fatalf("re-enrolled %d times as %s for an earlier generation", n, f.s.Username())
	}
	// Also when kube-apiserver refuses a request.
	f.s.refused(apierrors.NewForbidden(schema.GroupResource{Resource: "leases"}, "leaf1", errors.New("denied")))
	time.Sleep(200 * time.Millisecond)
	if n := f.reenrolled.Load(); n != 0 {
		t.Fatalf("re-enrolled %d times as an earlier generation after a refusal", n)
	}
}

// A bootstrap for another Switch object of the same name (another tag: the
// Switch was deleted and created again) cannot be ordered against the
// certificate's. The switchlet re-enrolls as it only once kube-apiserver
// refuses the current identity, which it does once the old object is gone.
func TestRotationReenrollsAsAnotherSwitchObjectOnlyWhenRefused(t *testing.T) {
	const otherObject = "switch:leaf1:ba9876543210:1"
	f := newIdentityFixture(t, 20*time.Millisecond)
	f.bootstrap.Store([2]string{"leaf1", otherObject})
	f.run(t)
	time.Sleep(200 * time.Millisecond)
	if n := f.reenrolled.Load(); n != 0 {
		t.Fatalf("re-enrolled %d times as another Switch object while the current identity works", n)
	}
	// The heartbeat's read of the switch's own Lease is refused: the
	// credential is no longer accepted.
	f.s.leaseRenewed(&leaseReadError{err: apierrors.NewForbidden(schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"}, "leaf1", errors.New("RBAC: access denied"))})
	waitFor(t, "re-enrollment as the new Switch object", func() bool { return f.s.Username() == otherObject })
}

// leaseAPI is a kube-apiserver that answers only the switch's Lease, with
// the status the test sets for the GET and for the update.
type leaseAPI struct {
	srv           *httptest.Server
	mu            sync.Mutex
	get, update   *metav1.Status
	gets, updates int
}

func newLeaseAPI(t *testing.T) *leaseAPI {
	t.Helper()
	a := &leaseAPI{}
	a.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		get, update := a.get, a.update
		if r.Method == http.MethodGet {
			a.gets++
		} else {
			a.updates++
		}
		a.mu.Unlock()
		lease := "/apis/coordination.k8s.io/v1/namespaces/" + api.SwitchConfigNamespace + "/leases/leaf1"
		answer := func(st *metav1.Status, ok runtime.Object) {
			w.Header().Set("Content-Type", "application/json")
			if st != nil {
				w.WriteHeader(int(st.Code))
				_ = json.NewEncoder(w).Encode(st)
				return
			}
			_ = json.NewEncoder(w).Encode(ok)
		}
		l := &coordinationv1.Lease{TypeMeta: metav1.TypeMeta{Kind: "Lease", APIVersion: "coordination.k8s.io/v1"}, ObjectMeta: metav1.ObjectMeta{Name: "leaf1", Namespace: api.SwitchConfigNamespace, ResourceVersion: "1"}}
		switch {
		case r.URL.Path != lease:
			http.NotFound(w, r)
		case r.Method == http.MethodGet:
			answer(get, l)
		default:
			answer(update, l)
		}
	}))
	a.srv.EnableHTTP2 = true
	a.srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}
	a.srv.StartTLS()
	t.Cleanup(a.srv.Close)
	return a
}

func (a *leaseAPI) endpoint() Endpoint {
	pool := x509.NewCertPool()
	pool.AddCert(a.srv.Certificate())
	return Endpoint{Server: a.srv.URL, CA: pool}
}

func (a *leaseAPI) answer(get, update *metav1.Status) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.get, a.update = get, update
}

func apiStatus(code int32, reason metav1.StatusReason, message string, causes ...metav1.StatusCause) *metav1.Status {
	return &metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusFailure, Code: code, Reason: reason, Message: message,
		Details: &metav1.StatusDetails{Name: "leaf1", Group: "coordination.k8s.io", Kind: "leases", Causes: causes}}
}

// policyDenial is how kube-apiserver answers a request that a
// ValidatingAdmissionPolicy denies (k8s.io/apiserver validating
// dispatcher): the validation's reason (Invalid, 422, when the policy sets
// none, as config/switch-access/switch_policy.yaml does; or Forbidden, 403)
// and a cause that names the policy.
func policyDenial(code int32, reason metav1.StatusReason) *metav1.Status {
	message := "ValidatingAdmissionPolicy 'sonic-operator-switch-lease' with binding 'sonic-operator-switch-lease' denied request: a switch may change only the annotation sonic.k8c.io/client-certificate-not-after of its Lease"
	return apiStatus(code, reason, `leases.coordination.k8s.io "leaf1" is forbidden: `+message, metav1.StatusCause{Message: message})
}

// Only a refusal of the credential itself counts as identity refused: a 401
// from any request, or a 401 or 403 on the switch's read of its own Lease,
// which RBAC grants every enrolled identity and no admission policy sees.
// An update of the Lease refused by an admission policy or by RBAC, after
// the read was answered, shows that kube-apiserver accepts the credential.
func TestLeaseRenewalJudgesTheIdentity(t *testing.T) {
	rbac := apiStatus(http.StatusForbidden, metav1.StatusReasonForbidden, `leases.coordination.k8s.io "leaf1" is forbidden: User "switch:leaf1:0123456789ab:1" cannot update resource "leases" in API group "coordination.k8s.io" in the namespace "sonic-switches"`)
	unauthorized := apiStatus(http.StatusUnauthorized, metav1.StatusReasonUnauthorized, "Unauthorized")
	unavailable := apiStatus(http.StatusServiceUnavailable, metav1.StatusReasonServiceUnavailable, "etcd unavailable")
	for _, tc := range []struct {
		name        string
		get, update *metav1.Status
		refused     bool
	}{
		{name: "renewed"},
		{name: "update denied by an admission policy with reason Forbidden", update: policyDenial(http.StatusForbidden, metav1.StatusReasonForbidden)},
		{name: "update denied by an admission policy without a reason", update: policyDenial(http.StatusUnprocessableEntity, metav1.StatusReasonInvalid)},
		{name: "update denied by RBAC", update: rbac},
		{name: "update refused with 401", update: unauthorized, refused: true},
		{name: "read denied by RBAC", get: rbac, refused: true},
		{name: "read refused with 401", get: unauthorized, refused: true},
		{name: "read failed otherwise", get: unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lapi := newLeaseAPI(t)
			f := newIdentityFixtureAt(t, time.Hour, testUser, lapi.endpoint())
			// A refusal seen before: the outcome of this renewal decides.
			f.s.identityRefusal()
			lapi.answer(tc.get, tc.update)
			f.s.leaseRenewed(f.s.RenewLease(t.Context()))
			if got := f.s.identityRefused(); got != tc.refused && tc.get != unavailable {
				t.Fatalf("identity refused %t, want %t", got, tc.refused)
			}
			// No evidence either way: a failed read keeps what was seen
			// before, within its bound.
			if tc.get == unavailable && !f.s.identityRefused() {
				t.Fatal("a failed read cleared the evidence of a refusal")
			}
			// Without an earlier refusal, the same answer sets it only
			// for a refusal of the credential.
			f.s.identityAccepted()
			f.s.leaseRenewed(f.s.RenewLease(t.Context()))
			if got := f.s.identityRefused(); got != tc.refused {
				t.Fatalf("identity refused %t, want %t", got, tc.refused)
			}
		})
	}
}

// A 403 of any other request (here the renewal request's create, denied by
// sonic-operator-switch-csr) is no evidence about the credential; a 401 is.
func TestRefusedRequestSetsIdentityRefusedOnlyFor401(t *testing.T) {
	f := newIdentityFixture(t, time.Hour)
	denied := &apierrors.StatusError{ErrStatus: *policyDenial(http.StatusForbidden, metav1.StatusReasonForbidden)}
	f.s.refused(denied)
	if f.s.identityRefused() {
		t.Fatal("an admission policy denial counts as a refused identity")
	}
	f.s.refused(apierrors.NewForbidden(schema.GroupResource{Group: "certificates.k8s.io", Resource: "certificatesigningrequests"}, "", errors.New("RBAC: access denied")))
	if f.s.identityRefused() {
		t.Fatal("a 403 outside the identity probe counts as a refused identity")
	}
	f.s.refused(apierrors.NewUnauthorized("Unauthorized"))
	if !f.s.identityRefused() {
		t.Fatal("a 401 does not count as a refused identity")
	}
}

// The evidence of a refusal lapses without fresh evidence: the heartbeat
// renews it every renew interval while the refusal lasts.
func TestIdentityRefusalLapsesWithoutFreshEvidence(t *testing.T) {
	f := newIdentityFixture(t, time.Hour)
	f.s.identityRefusal()
	if !f.s.identityRefused() {
		t.Fatal("fresh evidence does not count")
	}
	f.s.mu.Lock()
	f.s.identityRefusedAt = time.Now().Add(-f.s.identityRefusalEvidence() - time.Second)
	f.s.mu.Unlock()
	if f.s.identityRefused() {
		t.Fatalf("a refusal older than %s still counts", f.s.identityRefusalEvidence())
	}
}

// A switchlet whose Lease updates an admission policy denies, and whose
// bootstrap names another Switch object of the same name, keeps its
// working certificate: it does not try to re-enroll as the other object on
// every retry interval. Once the read of its own Lease is refused, it does.
func TestPolicyDeniedLeaseUpdateDoesNotReenrollAsAnotherSwitchObject(t *testing.T) {
	const otherObject = "switch:leaf1:ba9876543210:1"
	lapi := newLeaseAPI(t)
	f := newIdentityFixtureAt(t, 20*time.Millisecond, testUser, lapi.endpoint())
	f.bootstrap.Store([2]string{"leaf1", otherObject})
	lapi.answer(nil, policyDenial(http.StatusForbidden, metav1.StatusReasonForbidden))
	f.s.leaseRenewed(f.s.RenewLease(t.Context()))
	f.run(t)
	for range 5 {
		f.s.leaseRenewed(f.s.RenewLease(t.Context()))
		time.Sleep(50 * time.Millisecond)
	}
	if n := f.reenrolled.Load(); n != 0 || f.s.Username() != testUser {
		t.Fatalf("re-enrolled %d times as %s while kube-apiserver accepts the certificate", n, f.s.Username())
	}
	lapi.answer(apiStatus(http.StatusForbidden, metav1.StatusReasonForbidden, `leases.coordination.k8s.io "leaf1" is forbidden: RBAC: access denied`), nil)
	f.s.leaseRenewed(f.s.RenewLease(t.Context()))
	waitFor(t, "re-enrollment once the identity probe is refused", func() bool { return f.s.Username() == otherObject })
}

// The heartbeat records the evidence of a refused identity probe before it
// wakes rotation: a rotation woken by the refusal must find the evidence,
// or it would not re-enroll as another Switch object until the next
// identity interval. The test holds the switchlet's lock while the
// heartbeat judges the refused read, so that recording the evidence
// blocks; a wake that arrives meanwhile arrived before the evidence.
func TestHeartbeatRecordsTheRefusalBeforeWakingRotation(t *testing.T) {
	lapi := newLeaseAPI(t)
	f := newIdentityFixtureAt(t, time.Hour, testUser, lapi.endpoint())
	f.s.cfg.RenewInterval = time.Hour
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	f.s.cfg.Now = func() time.Time { return now }
	lapi.answer(apiStatus(http.StatusForbidden, metav1.StatusReasonForbidden, `leases.coordination.k8s.io "leaf1" is forbidden: RBAC: access denied`), nil)

	f.s.mu.Lock()
	locked := true
	defer func() {
		if locked {
			f.s.mu.Unlock()
		}
	}()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); f.s.heartbeat(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	select {
	case <-f.s.identityWake:
		recorded := !f.s.identityRefusedAt.IsZero()
		if !recorded {
			t.Fatal("rotation was woken before the heartbeat recorded the refusal of the identity probe")
		}
	case <-time.After(time.Second):
		// The heartbeat waits for the lock to record the evidence; no
		// wake before it.
	}
	f.s.mu.Unlock()
	locked = false
	select {
	case <-f.s.identityWake:
	case <-time.After(10 * time.Second):
		t.Fatal("the refused identity probe did not wake rotation")
	}
	if !f.s.identityRefused() {
		t.Fatal("the refusal of the identity probe is not recorded")
	}
	lapi.mu.Lock()
	gets := lapi.gets
	lapi.mu.Unlock()
	if gets != 1 {
		t.Fatalf("%d Lease reads, want the heartbeat's one", gets)
	}
}

// End to end through the heartbeat goroutine: a refused read of the
// switch's own Lease makes rotation re-enroll as the bootstrap's other
// Switch object at once, not after the identity interval.
func TestHeartbeatRefusalReenrollsWithoutWaitingForTheInterval(t *testing.T) {
	const otherObject = "switch:leaf1:ba9876543210:1"
	lapi := newLeaseAPI(t)
	f := newIdentityFixtureAt(t, time.Hour, testUser, lapi.endpoint())
	f.s.cfg.RenewInterval = time.Hour
	f.bootstrap.Store([2]string{"leaf1", otherObject})
	f.run(t)
	time.Sleep(100 * time.Millisecond)
	if n := f.reenrolled.Load(); n != 0 {
		t.Fatalf("re-enrolled %d times while the identity works", n)
	}
	lapi.answer(apiStatus(http.StatusForbidden, metav1.StatusReasonForbidden, `leases.coordination.k8s.io "leaf1" is forbidden: RBAC: access denied`), nil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); f.s.heartbeat(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	waitFor(t, "re-enrollment after the heartbeat's refused read", func() bool { return f.s.Username() == otherObject })
}
