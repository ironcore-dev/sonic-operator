// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// fakeAPI is a kube-apiserver for the switchlet's own requests over HTTP/2
// with client certificates. Like kube-apiserver it authenticates every
// request with the certificate of its connection, and it does not end an
// established watch when that certificate is no longer accepted.
type fakeAPI struct {
	t   *testing.T
	ca  *testCA
	sc  *api.SwitchConfig
	srv *httptest.Server

	// csrIssued is closed by the test to let a renewal request through.
	csrIssued chan struct{}
	done      chan struct{}

	mu       sync.Mutex
	rejected map[string]bool
	// openWatches counts the open watches per certificate serial.
	openWatches map[string]int
	// watches and leases count the watches opened and the Lease updates
	// accepted per certificate serial.
	watches map[string]int
	leases  map[string]int
	csr     *certificatesv1.CertificateSigningRequest
	nonH2   int
	// statusWrites counts the status patches of the SwitchConfig.
	statusWrites int
}

func newFakeAPI(t *testing.T, ca *testCA, sc *api.SwitchConfig) *fakeAPI {
	f := &fakeAPI{t: t, ca: ca, sc: sc, csrIssued: make(chan struct{}), done: make(chan struct{}),
		rejected: map[string]bool{}, openWatches: map[string]int{}, watches: map[string]int{}, leases: map[string]int{}}
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(f.serve))
	f.srv.EnableHTTP2 = true
	f.srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}
	f.srv.StartTLS()
	t.Cleanup(func() {
		close(f.done)
		f.srv.CloseClientConnections()
		f.srv.Close()
	})
	return f
}

func (f *fakeAPI) endpoint() Endpoint {
	pool := x509.NewCertPool()
	pool.AddCert(f.srv.Certificate())
	return Endpoint{Server: f.srv.URL, CA: pool}
}

func serial(c *x509.Certificate) string { return c.SerialNumber.String() }

func (f *fakeAPI) reject(c *x509.Certificate) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rejected[serial(c)] = true
}

func (f *fakeAPI) counts(c *x509.Certificate) (open, watches, leases int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := serial(c)
	return f.openWatches[s], f.watches[s], f.leases[s]
}

func (f *fakeAPI) writeJSON(w http.ResponseWriter, code int, obj any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(obj)
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		http.Error(w, "no client certificate", http.StatusUnauthorized)
		return
	}
	id := serial(r.TLS.PeerCertificates[0])
	f.mu.Lock()
	rejected := f.rejected[id]
	if r.ProtoMajor != 2 {
		f.nonH2++
	}
	f.mu.Unlock()
	if rejected {
		f.writeJSON(w, http.StatusUnauthorized, &metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
			Status: metav1.StatusFailure, Code: http.StatusUnauthorized, Reason: metav1.StatusReasonUnauthorized, Message: "Unauthorized"})
		return
	}
	ns := api.SwitchConfigNamespace
	switchConfigs := "/apis/sonic.k8c.io/v1alpha1/namespaces/" + ns + "/switchconfigs"
	lease := "/apis/coordination.k8s.io/v1/namespaces/" + ns + "/leases/" + f.sc.Name
	csrs := "/apis/certificates.k8s.io/v1/certificatesigningrequests"
	switch p := r.URL.Path; {
	case p == switchConfigs && r.URL.Query().Get("watch") == "true":
		f.watch(w, r, id)
	case p == switchConfigs:
		f.writeJSON(w, http.StatusOK, &api.SwitchConfigList{TypeMeta: metav1.TypeMeta{Kind: "SwitchConfigList", APIVersion: api.GroupVersion.String()},
			ListMeta: metav1.ListMeta{ResourceVersion: f.sc.ResourceVersion}, Items: []api.SwitchConfig{*f.sc}})
	case p == switchConfigs+"/"+f.sc.Name || p == switchConfigs+"/"+f.sc.Name+"/status":
		if r.Method == http.MethodPatch {
			f.mu.Lock()
			f.statusWrites++
			f.mu.Unlock()
		}
		f.writeJSON(w, http.StatusOK, f.sc)
	case p == lease:
		l := &coordinationv1.Lease{TypeMeta: metav1.TypeMeta{Kind: "Lease", APIVersion: "coordination.k8s.io/v1"},
			ObjectMeta: metav1.ObjectMeta{Name: f.sc.Name, Namespace: ns, ResourceVersion: "1"}}
		if r.Method == http.MethodPut {
			f.decode(r, l)
			f.mu.Lock()
			f.leases[id]++
			f.mu.Unlock()
		}
		f.writeJSON(w, http.StatusOK, l)
	case p == csrs && r.Method == http.MethodPost:
		select {
		case <-f.csrIssued:
		case <-r.Context().Done():
			return
		}
		csr := &certificatesv1.CertificateSigningRequest{}
		f.decode(r, csr)
		// kube-apiserver records the requester and assigns a UID.
		csr.Spec.Username, csr.UID = testUser, "uid-renewal"
		now := time.Now()
		csr.Status.Certificate = f.ca.signRequest(f.t, csr.Spec.Request, now.Add(-time.Minute), now.Add(3*time.Hour))
		f.mu.Lock()
		f.csr = csr
		f.mu.Unlock()
		f.writeJSON(w, http.StatusCreated, csr)
	case strings.HasPrefix(p, csrs+"/") && r.Method == http.MethodGet:
		f.mu.Lock()
		csr := f.csr
		f.mu.Unlock()
		if csr == nil {
			f.writeJSON(w, http.StatusNotFound, &metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
				Status: metav1.StatusFailure, Reason: metav1.StatusReasonNotFound, Code: http.StatusNotFound})
			return
		}
		f.writeJSON(w, http.StatusOK, csr)
	case strings.HasPrefix(p, csrs+"/") && r.Method == http.MethodDelete:
		f.mu.Lock()
		f.csr = nil
		f.mu.Unlock()
		f.writeJSON(w, http.StatusOK, &metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusSuccess})
	default:
		http.NotFound(w, r)
	}
}

// decode reads a request body in any encoding client-go sends.
func (f *fakeAPI) decode(r *http.Request, into runtime.Object) {
	body, err := io.ReadAll(r.Body)
	if err == nil {
		_, _, err = clientgoscheme.Codecs.UniversalDeserializer().Decode(body, nil, into)
	}
	if err != nil {
		f.t.Errorf("decoding %s %s: %v", r.Method, r.URL.Path, err)
	}
}

// watch streams the SwitchConfig's initial events when asked to, and then
// keeps the watch open until the client or the test ends it.
func (f *fakeAPI) watch(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if r.URL.Query().Get("sendInitialEvents") == "true" {
		enc := json.NewEncoder(w)
		_ = enc.Encode(metav1.WatchEvent{Type: "ADDED", Object: rawJSON(f.t, f.sc)})
		_ = enc.Encode(metav1.WatchEvent{Type: "BOOKMARK", Object: rawJSON(f.t, &api.SwitchConfig{
			TypeMeta:   f.sc.TypeMeta,
			ObjectMeta: metav1.ObjectMeta{ResourceVersion: f.sc.ResourceVersion, Annotations: map[string]string{metav1.InitialEventsAnnotationKey: "true"}},
		})})
	}
	w.(http.Flusher).Flush()
	f.mu.Lock()
	f.openWatches[id]++
	f.watches[id]++
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.openWatches[id]--
		f.mu.Unlock()
	}()
	select {
	case <-r.Context().Done():
	case <-f.done:
	}
}

// countingApplier applies every generation and remembers it like the
// transaction engine.
type countingApplier struct {
	mu      sync.Mutex
	applied []int64
	last    *txn.Generation
}

func (a *countingApplier) ApplySwitchConfig(_ context.Context, d *agent.SwitchConfigDelivery) (ApplyResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.applied = append(a.applied, d.Generation)
	a.last = &txn.Generation{UID: d.SwitchConfigUID, Number: d.Generation}
	return ApplyResult{}, nil
}

func (a *countingApplier) EngineStatus(context.Context) (txn.Status, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return txn.Status{Applied: a.last}, nil
}
func (a *countingApplier) Claims(context.Context) ([]string, error)       { return nil, nil }
func (a *countingApplier) OwnershipUnknown(context.Context) (bool, error) { return false, nil }

func (a *countingApplier) generations() []int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]int64(nil), a.applied...)
}

func rawJSON(t *testing.T, obj any) runtime.RawExtension {
	t.Helper()
	data, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return runtime.RawExtension{Raw: data}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// After the client certificate is replaced, by a renewal, a re-enrollment
// after expiry, or on disk while the old one is refused, the switchlet's
// watch, Lease renewals and every later request authenticate with the new
// certificate: the connection that carried the open watch over HTTP/2 must
// not keep the old certificate alive. The switchlet keeps its applied
// generation through the reconnect and applies it only once.
func TestNewCertificateReplacesOpenConnections(t *testing.T) {
	for _, tc := range []string{"renewal", "reenrollment after expiry", "refused on an open connection"} {
		t.Run(tc, func(t *testing.T) {
			ca := newTestCA(t)
			creds, err := OpenCredentials(credentialDir(t))
			if err != nil {
				t.Fatal(err)
			}
			key, _ := creds.Key()
			start := time.Now()
			if err := creds.Install(ca.signRequest(t, mustCSR(t, key, testUser), start.Add(-time.Hour), start.Add(time.Hour)), testUser); err != nil {
				t.Fatal(err)
			}
			_, old := creds.Current()
			sc := &api.SwitchConfig{TypeMeta: metav1.TypeMeta{Kind: "SwitchConfig", APIVersion: api.GroupVersion.String()},
				ObjectMeta: metav1.ObjectMeta{Name: "leaf1", Namespace: api.SwitchConfigNamespace, UID: "uid-1", Generation: 1, ResourceVersion: "7"},
				Spec:       api.SwitchConfigSpec{SchemaVersion: 1}}
			f := newFakeAPI(t, ca, sc)

			// The switchlet's clock; rotation reads it.
			var offset atomic.Int64
			now := func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
			release := make(chan struct{})
			var renewal *RenewalConfig
			switch tc {
			case "renewal":
				// Past two thirds of the lifetime: rotation requests a
				// renewal at once, and the fake API issues it on release.
				offset.Store(int64(30 * time.Minute))
				renewal = &RenewalConfig{Retry: 10 * time.Millisecond}
				go func() {
					<-release
					close(f.csrIssued)
				}()
			case "reenrollment after expiry":
				offset.Store(int64(2 * time.Hour))
				renewal = &RenewalConfig{Retry: 10 * time.Millisecond, Reenroll: func(ctx context.Context) error {
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
					csr, err := creds.EnrollmentRequest(testUser)
					if err != nil {
						return err
					}
					issued := ca.signRequest(t, csr, time.Now().Add(-time.Minute), time.Now().Add(3*time.Hour))
					offset.Store(0)
					return creds.Install(issued, testUser)
				}}
			}
			applier := &countingApplier{}
			s, err := New(Config{Endpoint: f.endpoint(), Credentials: creds, Name: "leaf1", Username: testUser, Applier: applier,
				RenewInterval: 50 * time.Millisecond, MinBackoff: 50 * time.Millisecond, RequestTimeout: 5 * time.Second,
				Renewal: renewal, Logf: t.Logf, Now: now})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			stopped := make(chan struct{})
			go func() { defer close(stopped); s.Run(ctx) }()
			defer func() {
				cancel()
				<-stopped
			}()

			waitFor(t, "the switchlet watches and renews its Lease with the first certificate", func() bool {
				open, _, leases := f.counts(old)
				return open == 1 && leases > 0
			})
			waitFor(t, "generation 1 is applied", func() bool { return len(applier.generations()) == 1 })

			switch tc {
			case "renewal":
				close(release)
			case "reenrollment after expiry":
				// kube-apiserver refuses the expired certificate on new
				// requests but keeps the established watch open.
				f.reject(old)
				close(release)
			case "refused on an open connection":
				csr, err := creds.EnrollmentRequest(testUser)
				if err != nil {
					t.Fatal(err)
				}
				if err := creds.Install(ca.signRequest(t, csr, time.Now().Add(-time.Minute), time.Now().Add(3*time.Hour)), testUser); err != nil {
					t.Fatal(err)
				}
				f.reject(old)
			}
			waitFor(t, "a new certificate is installed", func() bool {
				_, leaf := creds.Current()
				return serial(leaf) != serial(old)
			})
			_, current := creds.Current()
			waitFor(t, "the switchlet watches and renews its Lease with the new certificate", func() bool {
				openOld, _, leasesOld := f.counts(old)
				open, watches, leases := f.counts(current)
				t.Logf("old certificate: %d open watches, %d Lease updates; new certificate: %d open watches, %d opened, %d Lease updates", openOld, leasesOld, open, watches, leases)
				return openOld == 0 && open == 1 && watches > 0 && leases > 0
			})
			// Every later Lease renewal goes over a connection with the new
			// certificate.
			_, _, before := f.counts(current)
			waitFor(t, "the Lease is renewed again", func() bool {
				_, _, leases := f.counts(current)
				return leases >= before+2
			})
			// Repeated reconnects leave one watch and no connections behind.
			_, watched, _ := f.counts(current)
			for range 5 {
				s.reconnect("test")
				time.Sleep(20 * time.Millisecond)
			}
			waitFor(t, "the watch is opened again", func() bool {
				open, watches, _ := f.counts(current)
				return open == 1 && watches > watched
			})
			s.clients.conns.mu.Lock()
			conns := len(s.clients.conns.conns)
			s.clients.conns.mu.Unlock()
			if conns > 2 {
				t.Fatalf("%d connections are open after repeated reconnects", conns)
			}
			if got := applier.generations(); len(got) != 1 || got[0] != 1 {
				t.Fatalf("applied generations: %v; the reconnect must neither apply a generation again nor skip one", got)
			}
			f.mu.Lock()
			nonH2 := f.nonH2
			f.mu.Unlock()
			if nonH2 != 0 {
				t.Fatalf("%d requests did not use HTTP/2", nonH2)
			}
		})
	}
}

// Re-enrolling as the bootstrap's new identity can fail for good (a spent
// or refused join token) or hang. The current certificate is still valid:
// rotation keeps renewing it meanwhile, and tries the re-enrollment again
// later, so that the switch never runs out of a working certificate.
func TestRotationRenewsWhileReenrollmentFails(t *testing.T) {
	ca := newTestCA(t)
	creds, err := OpenCredentials(credentialDir(t))
	if err != nil {
		t.Fatal(err)
	}
	key, _ := creds.Key()
	start := time.Now()
	if err := creds.Install(ca.signRequest(t, mustCSR(t, key, testUser), start.Add(-time.Hour), start.Add(time.Hour)), testUser); err != nil {
		t.Fatal(err)
	}
	_, old := creds.Current()
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", Namespace: api.SwitchConfigNamespace, UID: "uid-1", Generation: 1, ResourceVersion: "7"}}
	f := newFakeAPI(t, ca, sc)
	close(f.csrIssued)
	var attempts atomic.Int32
	s, err := New(Config{Endpoint: f.endpoint(), Credentials: creds, Name: "leaf1", Username: testUser, Applier: nopApplier{},
		RequestTimeout: 5 * time.Second, Logf: t.Logf,
		// Past two thirds of the lifetime: renewal is due.
		Now: func() time.Time { return time.Now().Add(30 * time.Minute) },
		Renewal: &RenewalConfig{Retry: 10 * time.Millisecond, IdentityInterval: 10 * time.Millisecond, ReenrollTimeout: 50 * time.Millisecond,
			Identity: func() (string, string, error) { return "leaf1", newIdentity, nil },
			// Like retryUntil with a refused token: it returns only when
			// its context ends.
			Reenroll: func(ctx context.Context) error {
				attempts.Add(1)
				<-ctx.Done()
				return ctx.Err()
			},
		}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.rotate(ctx) }()
	defer func() { cancel(); <-done }()
	waitFor(t, "the current certificate is renewed", func() bool {
		_, leaf := creds.Current()
		return serial(leaf) != serial(old)
	})
	if _, leaf := creds.Current(); leaf.Subject.CommonName != testUser {
		t.Fatalf("renewed as %s", leaf.Subject.CommonName)
	}
	waitFor(t, "the re-enrollment is tried again", func() bool { return attempts.Load() >= 2 })
}
