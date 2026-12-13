// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/ceiling"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/controller"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// envtestAssets returns the envtest binaries, or "" when there are none.
func envtestAssets() string {
	if dir := os.Getenv("KUBEBUILDER_ASSETS"); dir != "" {
		return dir
	}
	entries, err := os.ReadDir(filepath.Join("..", "..", "..", "bin", "k8s"))
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() {
			return filepath.Join("..", "..", "..", "bin", "k8s", e.Name())
		}
	}
	return ""
}

// switchletEnv is a kube-apiserver with the CRDs, one enrolled switch with
// its per-switch RBAC, and an agent whose transaction engine confirms
// through the switchlet.
type switchletEnv struct {
	t       *testing.T
	admin   client.Client
	server  *proxyServer
	backend *txBackend
	clock   *txClock
	sl      *switchlet.Switchlet
	sw      *api.Switch
	creds   *switchlet.Credentials
	ep      switchlet.Endpoint
	user    string
	cancel  context.CancelFunc
	// restConfig is the admin's connection, for clients of other users.
	restConfig *rest.Config
	env        *envtest.Environment
}

const switchletTestNamespace = api.SwitchConfigNamespace

// switchletEnvOptions adjust newSwitchletEnv: env before kube-apiserver
// starts, config before the switchlet is built.
type switchletEnvOptions struct {
	env    func(*envtest.Environment)
	config func(*switchletEnv, *switchlet.Config)
}

func newSwitchletEnv(t *testing.T, name string, opts ...switchletEnvOptions) *switchletEnv {
	t.Helper()
	assets := envtestAssets()
	if assets == "" {
		t.Skip("envtest binaries not found; run make setup-envtest or make test")
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true, BinaryAssetsDirectory: assets}
	for _, o := range opts {
		if o.env != nil {
			o.env(env)
		}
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
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: switchletTestNamespace}}); err != nil {
		t.Fatal(err)
	}
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{MacAddress: "aa:bb:cc:00:00:01", SerialNumber: "SN1", ProvisioningGeneration: 1, ConfigDelivery: api.ConfigDeliverySwitchlet}}
	if err := admin.Create(ctx, sw); err != nil {
		t.Fatal(err)
	}
	sw.Status.EnrolledProvisioningGeneration = 1
	if err := admin.Status().Update(ctx, sw); err != nil {
		t.Fatal(err)
	}
	// The approver's grant: Lease, Role and RoleBinding of the identity.
	if err := (&controller.SwitchAccessReconciler{Client: admin, APIReader: admin}).Grant(ctx, sw); err != nil {
		t.Fatal(err)
	}
	username := api.SwitchIdentityUsername(sw.Name, sw.UID, 1)
	user, err := env.AddUser(envtest.User{Name: username, Groups: []string{api.SwitchIdentityGroup}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	uc := user.Config()
	dir := filepath.Join(t.TempDir(), "credentials")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "client.pem"), append(append([]byte{}, uc.KeyData...), uc.CertData...), 0o600); err != nil {
		t.Fatal(err)
	}
	creds, err := switchlet.OpenCredentials(dir)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(uc.CAData)
	e := &switchletEnv{t: t, admin: admin, sw: sw, creds: creds, ep: switchlet.Endpoint{Server: uc.Host, CA: pool}, user: username, restConfig: cfg, env: env}

	// The agent: a backend in memory, the transaction engine on a journal
	// on disk, confirmed by the switchlet.
	e.backend = &txBackend{applied: map[string]bool{}, saved: map[string]bool{}}
	jdir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(jdir, 0o700); err != nil {
		t.Fatal(err)
	}
	e.clock = &txClock{sec: 10}
	confirmer := newSwitchletConfirmer()
	engine, err := txn.Open(jdir, []txn.Group{txGroup{e.backend}}, txn.Options{Clock: e.clock, Logf: t.Logf, ConfirmSettle: -1, Confirm: confirmer.confirm})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	e.backend.guard = engine.Guard
	e.server = &proxyServer{SwitchAgent: e.backend, transactions: engine, switchlet: true}
	writes, err := ceiling.Parse("base,network")
	if err != nil {
		t.Fatal(err)
	}
	slcfg := switchlet.Config{
		Endpoint: e.ep, Credentials: creds, Name: sw.Name, Username: username, Applier: newSwitchletApplier(e.server, writes),
		DriverVersion: "test", RenewInterval: 200 * time.Millisecond, MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
		RequestTimeout: 5 * time.Second, Logf: t.Logf,
	}
	for _, o := range opts {
		if o.config != nil {
			o.config(e, &slcfg)
		}
	}
	e.sl, err = switchlet.New(slcfg)
	if err != nil {
		t.Fatal(err)
	}
	confirmer.bind(e.sl)
	return e
}

func (e *switchletEnv) run() {
	ctx, cancel := context.WithCancel(e.t.Context())
	e.cancel = cancel
	done := make(chan struct{})
	go func() { defer close(done); e.sl.Run(ctx) }()
	e.t.Cleanup(func() { cancel(); <-done })
}

func (e *switchletEnv) switchConfig() *api.SwitchConfig {
	e.t.Helper()
	sc := &api.SwitchConfig{}
	if err := e.admin.Get(e.t.Context(), client.ObjectKey{Namespace: switchletTestNamespace, Name: e.sw.Name}, sc); err != nil {
		e.t.Fatal(err)
	}
	return sc
}

func (e *switchletEnv) setSpec(spec api.SwitchConfigSpec) int64 {
	e.t.Helper()
	sc := &api.SwitchConfig{}
	err := e.admin.Get(e.t.Context(), client.ObjectKey{Namespace: switchletTestNamespace, Name: e.sw.Name}, sc)
	if err != nil {
		sc = &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: switchletTestNamespace, Name: e.sw.Name}, Spec: spec}
		if err := e.admin.Create(e.t.Context(), sc); err != nil {
			e.t.Fatal(err)
		}
		return sc.Generation
	}
	sc.Spec = spec
	if err := e.admin.Update(e.t.Context(), sc); err != nil {
		e.t.Fatal(err)
	}
	return sc.Generation
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func vrfs(names ...string) api.SwitchConfigSpec {
	spec := api.SwitchConfigSpec{SchemaVersion: 1}
	for _, n := range names {
		spec.VRFs = append(spec.VRFs, api.SwitchConfigVRF{Name: n})
	}
	return spec
}

func condition(sc *api.SwitchConfig, t string) *metav1.Condition {
	return meta.FindStatusCondition(sc.Status.Conditions, t)
}

// The switchlet converges a SwitchConfig through the agent's transaction
// engine with its own switch identity: it watches by name, confirms by
// writing attemptedGeneration over a new connection, reports status only
// when it changes and renews its Lease. It keeps the last applied
// generation while the API refuses it, and a rolled-back generation is
// latched.
func TestSwitchletConvergesThroughTheTransactionEngine(t *testing.T) {
	e := newSwitchletEnv(t, "sl-leaf")
	ctx := t.Context()
	gen := e.setSpec(vrfs("Vrf-red"))
	e.run()

	// 1. Converges.
	eventually(t, "generation 1 applied", func() bool {
		sc := e.switchConfig()
		c := condition(sc, api.SwitchConfigConditionConfigured)
		return sc.Status.AppliedGeneration == gen && c != nil && c.Status == metav1.ConditionTrue
	})
	sc := e.switchConfig()
	if sc.Status.AttemptedGeneration != gen || !slices.Equal(sc.Status.SupportedSchemaVersions, []int32{1}) || sc.Status.Driver == nil || sc.Status.Driver.Name != "sonic-community" || sc.Status.Driver.Version != "test" {
		t.Fatalf("status: %+v", sc.Status)
	}
	for _, typ := range []string{api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
		if c := condition(sc, typ); c == nil || c.Status != metav1.ConditionTrue || c.ObservedGeneration != gen {
			t.Fatalf("%s: %+v", typ, c)
		}
	}
	red := switchlet.OwnerID("VRF", "Vrf-red")
	if !e.backend.saved[red] {
		t.Fatalf("VRF not persisted: %+v", e.backend.saved)
	}
	st, err := e.server.transactions.Status(ctx)
	if err != nil || st.Applied == nil || st.Applied.UID != string(sc.UID) || st.Applied.Number != gen || st.Entry != nil {
		t.Fatalf("engine: %+v %v", st, err)
	}

	// 2. The heartbeat: the switch renews its own Lease.
	eventually(t, "Lease renewed", func() bool {
		lease := &coordinationv1.Lease{}
		if err := e.admin.Get(ctx, client.ObjectKey{Namespace: switchletTestNamespace, Name: e.sw.Name}, lease); err != nil {
			return false
		}
		return lease.Spec.HolderIdentity != nil && *lease.Spec.HolderIdentity == e.user && lease.Spec.RenewTime != nil &&
			lease.Annotations[api.LeaseAnnotationClientCertificateNotAfter] != ""
	})

	// 3. Status is written only when it changes.
	rv := e.switchConfig().ResourceVersion
	if r := e.sl.Sync(ctx); r != 0 {
		t.Fatalf("sync of a converged generation: %v", r)
	}
	if got := e.switchConfig().ResourceVersion; got != rv {
		t.Fatalf("an unchanged status was written: %s -> %s", rv, got)
	}

	// 4. Confirmation opens a new connection.
	before := switchlet.Dials()
	if err := e.sl.Confirm(ctx, txn.Generation{UID: string(sc.UID), Number: gen}); err != nil {
		t.Fatal(err)
	}
	if switchlet.Dials() <= before {
		t.Fatal("the confirmation did not open a new connection")
	}
	// A confirmation of a generation of another object than the one being
	// applied is refused locally, before any request. The server-side
	// check, for an object replaced under the same name, is step 8.
	if err := e.sl.Confirm(ctx, txn.Generation{UID: "other-uid", Number: gen}); err == nil {
		t.Fatal("confirmation of another SwitchConfig must fail")
	}

	// 5. API refuses the switch (RoleBinding gone): a new generation is not
	// applied and the last applied one stays.
	rb := &rbacv1.RoleBinding{}
	rbName := controller.SwitchRoleName(api.SwitchIdentityUsername(e.sw.Name, e.sw.UID, e.sw.Spec.ProvisioningGeneration))
	if err := e.admin.Get(ctx, client.ObjectKey{Namespace: switchletTestNamespace, Name: rbName}, rb); err != nil {
		t.Fatal(err)
	}
	saved := rb.DeepCopy()
	if err := e.admin.Delete(ctx, rb); err != nil {
		t.Fatal(err)
	}
	gen2 := e.setSpec(vrfs("Vrf-red", "Vrf-blue"))
	blue := switchlet.OwnerID("VRF", "Vrf-blue")
	time.Sleep(2 * time.Second)
	if e.backend.applied[blue] {
		t.Fatal("a generation was applied while the switch could not confirm it")
	}
	if !e.backend.saved[red] {
		t.Fatal("the last applied generation was reverted while the API refused the switch")
	}
	if st, _ := e.server.transactions.Status(ctx); st.Applied == nil || st.Applied.Number != gen || st.Failed != nil {
		t.Fatalf("engine after outage: %+v", st)
	}
	saved.ResourceVersion = ""
	if err := e.admin.Create(ctx, saved); err != nil {
		t.Fatal(err)
	}
	eventually(t, "generation 2 applied after access returned", func() bool {
		return e.switchConfig().Status.AppliedGeneration == gen2
	})
	if !e.backend.saved[blue] {
		t.Fatal("generation 2 not persisted")
	}

	// 6. A generation the backend fails is rolled back, latched and
	// reported; it is not attempted again.
	e.backend.failOwn = switchlet.OwnerID("VRF", "Vrf-bad")
	gen3 := e.setSpec(vrfs("Vrf-red", "Vrf-blue", "Vrf-bad"))
	eventually(t, "generation 3 rolled back", func() bool {
		sc := e.switchConfig()
		c := condition(sc, api.SwitchConfigConditionConfigured)
		return sc.Status.FailedGeneration == gen3 && c != nil && c.Reason == switchlet.ReasonRolledBack
	})
	sc = e.switchConfig()
	if sc.Status.AppliedGeneration != gen2 || sc.Status.AttemptedGeneration != gen3 {
		t.Fatalf("status after rollback: %+v", sc.Status)
	}
	attempts := len(e.backend.ensured)
	e.sl.Sync(ctx)
	if len(e.backend.ensured) != attempts {
		t.Fatal("a latched generation was attempted again")
	}

	// 7. A section the switchlet cannot apply refuses the whole generation.
	e.backend.failOwn = ""
	spec := vrfs("Vrf-red", "Vrf-green")
	spec.VLANs = []api.SwitchConfigVLAN{{ID: 10}}
	gen4 := e.setSpec(spec)
	eventually(t, "generation 4 refused", func() bool {
		c := condition(e.switchConfig(), api.SwitchConfigConditionConfigured)
		return c != nil && c.ObservedGeneration == gen4 && c.Reason == switchlet.ReasonNotSupportedBySwitchlet
	})
	if e.backend.applied[switchlet.OwnerID("VRF", "Vrf-green")] {
		t.Fatal("part of a refused generation was applied")
	}

	// 8. The SwitchConfig is deleted and created again under the same name
	// while the switchlet still holds the old one as the object it applies.
	// Neither the confirmation of the old object's generation nor its status
	// is written onto the new object: the check is made against the object
	// kube-apiserver holds, not against the switchlet's own record.
	old := e.switchConfig()
	if err := e.admin.Delete(ctx, old); err != nil {
		t.Fatal(err)
	}
	replacement := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: switchletTestNamespace, Name: e.sw.Name}, Spec: spec}
	if err := e.admin.Create(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the replacement refused", func() bool {
		sc := e.switchConfig()
		c := condition(sc, api.SwitchConfigConditionConfigured)
		return sc.UID == replacement.UID && c != nil && c.Reason == switchlet.ReasonNotSupportedBySwitchlet
	})
	err = e.sl.Confirm(ctx, txn.Generation{UID: string(old.UID), Number: gen3})
	if !errors.Is(err, switchlet.ErrReplaced) {
		t.Fatalf("confirmation of the deleted object's generation on its replacement: %v", err)
	}
	if got := e.switchConfig(); got.Status.AttemptedGeneration != 0 || got.Status.AppliedGeneration != 0 || got.Status.FailedGeneration != 0 {
		t.Fatalf("the deleted object's generations were written onto its replacement: %+v", got.Status)
	}
}

// While the agent runs as switchlet, a generation pushed over gRPC is
// refused: the switch takes SwitchConfig only from kube-apiserver.
func TestSwitchletRefusesGRPCDelivery(t *testing.T) {
	s, _, _ := txServer(t)
	s.switchlet = true
	_, err := s.ApplySwitchConfig(onConnection(t.Context(), "c1"), switchConfigRequest([2]string{"VRF", "a"}))
	if grpcstatus.Code(err) != codes.FailedPrecondition {
		t.Fatalf("gRPC delivery to a switchlet: %v", err)
	}
}

// The switchlet's applier enforces the same local write ceiling as the gRPC
// interceptors: an observe-only switch applies nothing.
func TestSwitchletApplierEnforcesTheWriteCeiling(t *testing.T) {
	s, b, _ := txServer(t)
	s.switchlet = true
	observe, err := ceiling.Parse(ceiling.ObserveOnly)
	if err != nil {
		t.Fatal(err)
	}
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "sw", UID: "uid-1", Generation: 1}, Spec: vrfs("Vrf-red")}
	d, err := switchlet.Translate(sc, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newSwitchletApplier(s, observe).ApplySwitchConfig(t.Context(), d); grpcstatus.Code(err) != codes.PermissionDenied {
		t.Fatalf("observe-only ceiling: %v", err)
	}
	if len(b.ensured) != 0 {
		t.Fatalf("written: %v", b.ensured)
	}
	// Without a confirmation hook the engine waits for a confirmation that
	// a switchlet never sends by delivery; with the hook it is applied.
	network, _ := ceiling.Parse("network")
	res, err := newSwitchletApplier(s, network).ApplySwitchConfig(t.Context(), d)
	if err != nil || res.Code != agenterrors.CONFIRMATION_REQUIRED {
		t.Fatalf("apply without confirmation hook: %+v %v", res, err)
	}
}

// A switch that lost its ownership record keeps reporting OwnershipUnknown
// on every pass, not only on the pass that applied the generation, and an
// operator's confirmation of the applied generation is sent to the agent
// even though the generation did not change. From then on dropped claims
// are deleted again.
func TestSwitchletOwnershipUnknownUntilConfirmed(t *testing.T) {
	e := newSwitchletEnv(t, "sl-own")
	ctx := t.Context()
	own := &ownBackend{txBackend: e.backend, blocked: map[string]bool{}}
	e.server.SwitchAgent = own
	writes, err := ceiling.Parse("base,network")
	if err != nil {
		t.Fatal(err)
	}
	e.server.writes = writes
	dir := filepath.Join(t.TempDir(), "own")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ownership.json")
	if err := configureOwnership(ctx, e.server, path, true); err != nil {
		t.Fatal(err)
	}
	red, blue, green := switchlet.OwnerID("VRF", "Vrf-red"), switchlet.OwnerID("VRF", "Vrf-blue"), switchlet.OwnerID("VRF", "Vrf-green")
	configured := func(gen int64, reason string) bool {
		sc := e.switchConfig()
		c := condition(sc, api.SwitchConfigConditionConfigured)
		return sc.Status.AppliedGeneration == gen && c != nil && c.ObservedGeneration == gen && c.Status == metav1.ConditionTrue && c.Reason == reason
	}

	gen1 := e.setSpec(vrfs("Vrf-red", "Vrf-blue"))
	e.run()
	eventually(t, "generation 1 applied", func() bool { return configured(gen1, switchlet.ReasonApplied) })

	// The record is lost; the next generation drops Vrf-blue, which is
	// not deleted.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	gen2 := e.setSpec(vrfs("Vrf-red"))
	eventually(t, "generation 2 reported OwnershipUnknown", func() bool { return configured(gen2, switchlet.ReasonOwnershipUnknown) })
	// Later passes (the status write itself wakes the switchlet) keep the
	// warning.
	time.Sleep(time.Second)
	for range 3 {
		if r := e.sl.Sync(ctx); r != 0 {
			t.Fatalf("sync: %v", r)
		}
	}
	c := condition(e.switchConfig(), api.SwitchConfigConditionConfigured)
	if c.Reason != switchlet.ReasonOwnershipUnknown || !strings.Contains(c.Message, fmt.Sprintf("%s=%d", switchlet.ConfirmOwnershipAnnotation, gen2)) {
		t.Fatalf("the OwnershipUnknown warning was not kept: %+v", c)
	}
	if len(own.deletes) != 0 || !own.applied[blue] {
		t.Fatalf("deleted while ownership is unknown: %v", own.deletes)
	}

	// The operator confirms generation 2. The generation does not change,
	// yet the confirmation reaches the agent, which records the claims.
	sc := e.switchConfig()
	sc.Annotations = map[string]string{switchlet.ConfirmOwnershipAnnotation: fmt.Sprint(gen2)}
	if err := e.admin.Update(ctx, sc); err != nil {
		t.Fatal(err)
	}
	eventually(t, "confirmation recorded", func() bool {
		r, err := (&ownershipStore{path: path}).load()
		return err == nil && r != nil && configured(gen2, switchlet.ReasonApplied)
	})
	if got := recordedClaims(t, path); !slices.Equal(got, []string{agent.ClaimID("VRF", red)}) {
		t.Fatalf("recorded claims %v", got)
	}
	if len(own.deletes) != 0 || !own.applied[blue] {
		t.Fatalf("the confirmation deleted: %v", own.deletes)
	}

	// Dropped claims are deleted again.
	gen3 := e.setSpec(vrfs("Vrf-green"))
	eventually(t, "generation 3 applied", func() bool { return configured(gen3, switchlet.ReasonApplied) })
	if !slices.Equal(own.deletes, []string{agent.ClaimID("VRF", red)}) || own.applied[red] || !own.applied[green] {
		t.Fatalf("deletes after confirmation: %v", own.deletes)
	}
}

// When the operator's confirmation of the applied generation is sent again
// and that transaction rolls back, the generation that is running stays
// reported as applied: the rollback restored it. It is neither reported as
// failed nor sent again on every pass; the warning says that the claims can
// be confirmed with the next generation.
func TestSwitchletOwnershipConfirmationRolledBack(t *testing.T) {
	e := newSwitchletEnv(t, "sl-own-rb")
	ctx := t.Context()
	own := &ownBackend{txBackend: e.backend, blocked: map[string]bool{}}
	e.server.SwitchAgent = own
	writes, err := ceiling.Parse("base,network")
	if err != nil {
		t.Fatal(err)
	}
	e.server.writes = writes
	dir := filepath.Join(t.TempDir(), "own")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ownership.json")
	if err := configureOwnership(ctx, e.server, path, true); err != nil {
		t.Fatal(err)
	}
	red := switchlet.OwnerID("VRF", "Vrf-red")
	configured := func(gen int64, reason string) bool {
		sc := e.switchConfig()
		c := condition(sc, api.SwitchConfigConditionConfigured)
		return sc.Status.AppliedGeneration == gen && c != nil && c.ObservedGeneration == gen && c.Status == metav1.ConditionTrue && c.Reason == reason
	}
	gen1 := e.setSpec(vrfs("Vrf-red"))
	e.run()
	eventually(t, "generation 1 applied", func() bool { return configured(gen1, switchlet.ReasonApplied) })
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	gen2 := e.setSpec(vrfs("Vrf-red", "Vrf-blue"))
	eventually(t, "generation 2 reported OwnershipUnknown", func() bool { return configured(gen2, switchlet.ReasonOwnershipUnknown) })

	// The confirmation's transaction fails and rolls back.
	e.backend.mu.Lock()
	e.backend.failOwn = red
	e.backend.mu.Unlock()
	sc := e.switchConfig()
	sc.Annotations = map[string]string{switchlet.ConfirmOwnershipAnnotation: fmt.Sprint(gen2)}
	if err := e.admin.Update(ctx, sc); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the confirmation rolled back", func() bool {
		st, err := e.server.transactions.Status(ctx)
		return err == nil && st.Entry == nil && st.Failed != nil && st.Failed.Generation.UID == string(sc.UID) && st.Failed.Generation.Number == gen2
	})
	eventually(t, "the rollback reported", func() bool {
		c := condition(e.switchConfig(), api.SwitchConfigConditionConfigured)
		return c != nil && strings.Contains(c.Message, "rolled back")
	})
	time.Sleep(time.Second)
	e.backend.mu.Lock()
	attempts := len(e.backend.ensured)
	e.backend.mu.Unlock()
	for range 3 {
		if r := e.sl.Sync(ctx); r != 0 {
			t.Fatalf("sync: %v", r)
		}
	}
	got := e.switchConfig()
	if !configured(gen2, switchlet.ReasonOwnershipUnknown) || got.Status.FailedGeneration == gen2 {
		t.Fatalf("the running generation is reported as rolled back: %+v", got.Status)
	}
	for _, typ := range []string{api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
		if c := condition(got, typ); c == nil || c.Status != metav1.ConditionTrue {
			t.Fatalf("%s: %+v", typ, c)
		}
	}
	e.backend.mu.Lock()
	defer e.backend.mu.Unlock()
	if len(e.backend.ensured) != attempts || !e.backend.applied[red] || !e.backend.applied[switchlet.OwnerID("VRF", "Vrf-blue")] {
		t.Fatalf("after the rolled-back confirmation: ensured %v applied %v", e.backend.ensured[attempts:], e.backend.applied)
	}
}
