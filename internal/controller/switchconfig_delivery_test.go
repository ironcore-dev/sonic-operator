// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

// switchConfigTestAgent applies deliveries in memory. It records every
// delivery and every direct Ensure call separately.
type switchConfigTestAgent struct {
	*networkTestAgent
	deliveries []agent.SwitchConfigDelivery
	failSource string
	txn        *txnAgent
}

func (a *switchConfigTestAgent) ApplySwitchConfig(_ context.Context, d *agent.SwitchConfigDelivery) ([]agent.SwitchConfigEntryResult, error) {
	a.deliveries = append(a.deliveries, *d)
	// Like the agent client: an answered delivery has a result slice, also
	// one without entries (a delivery of the ownership only).
	out := make([]agent.SwitchConfigEntryResult, 0, len(d.Entries))
	failed := false
	for _, e := range d.Entries {
		if e.Source == a.failSource {
			failed = true
			out = append(out, agent.SwitchConfigEntryResult{Source: e.Source, Attempted: true, Status: &agent.Status{Code: agenterrors.ALREADY_EXISTS, Message: "network identity owned by a different UID or kind"}})
			continue
		}
		out = append(out, agent.SwitchConfigEntryResult{Source: e.Source, Attempted: true, Status: &agent.Status{}, Network: &agent.NetworkResult{Exists: true, ConfigurationVerified: true, RuntimeVerified: true, PersistenceVerified: true, Observed: json.RawMessage(`{}`)}})
	}
	if failed {
		return out, context.DeadlineExceeded
	}
	a.current = &agent.NetworkResult{Exists: true, ConfigurationVerified: true, RuntimeVerified: true, PersistenceVerified: true, Observed: json.RawMessage(`{}`)}
	return out, nil
}

// ownershipTestAgent also returns a configurable ownership report.
type ownershipTestAgent struct {
	*switchConfigTestAgent
	report *agent.SwitchConfigReport
}

func (a *ownershipTestAgent) ApplySwitchConfigReport(ctx context.Context, d *agent.SwitchConfigDelivery) ([]agent.SwitchConfigEntryResult, *agent.SwitchConfigReport, error) {
	out, err := a.ApplySwitchConfig(ctx, d)
	return out, a.report, err
}

// switchConfigTxnConn is one connection to a switchConfigTestAgent that
// behaves like the agent's transaction engine.
type switchConfigTxnConn struct {
	*switchConfigTestAgent
	id int
}

// txnAgent holds the transaction state of switchConfigTestAgent. Like the
// agent, it reports a resource as persisted only once a confirmed
// transaction saved it and no transaction is in flight, and it confirms the
// in-flight transaction with a request of the same generation that contains
// every in-flight entry unchanged (and then applies the rest of that request
// as a new transaction).
type txnAgent struct {
	connections int
	pendingConn int
	inflight    *agent.SwitchConfigDelivery
	rollBack    bool
	connsSeen   []int
	// early is how many confirmations are refused as too early.
	early int
	// dropConfirmations is how many confirmations fail in transport before
	// they reach the agent.
	dropConfirmations int
	// applied and saved hold, per owner UID, whether the resource is in the
	// running and in the saved configuration.
	applied, saved map[string]bool
}

func (t *txnAgent) results(d *agent.SwitchConfigDelivery) []agent.SwitchConfigEntryResult {
	// Like the agent client: an answered delivery has a result slice, also
	// one without entries.
	out := make([]agent.SwitchConfigEntryResult, 0, len(d.Entries))
	for _, e := range d.Entries {
		out = append(out, agent.SwitchConfigEntryResult{Source: e.Source, Attempted: true, Status: &agent.Status{}, Network: t.observe(e.Network.OwnerID)})
	}
	return out
}

func (t *txnAgent) observe(owner string) *agent.NetworkResult {
	if !t.applied[owner] {
		return &agent.NetworkResult{Observed: json.RawMessage(`{"present":false}`)}
	}
	return &agent.NetworkResult{Exists: true, ConfigurationVerified: true, RuntimeVerified: true, PersistenceVerified: t.saved[owner] && t.inflight == nil, Observed: json.RawMessage(`{}`)}
}

// contains reports whether d carries every entry of the in-flight
// transaction unchanged.
func (t *txnAgent) contains(d *agent.SwitchConfigDelivery) bool {
	if d.SwitchConfigUID != t.inflight.SwitchConfigUID || d.Generation != t.inflight.Generation {
		return false
	}
	for _, want := range t.inflight.Entries {
		found := false
		for _, e := range d.Entries {
			found = found || reflect.DeepEqual(e, want)
		}
		if !found {
			return false
		}
	}
	return true
}

func (c *switchConfigTxnConn) GetNetworkResource(_ context.Context, r *agent.NetworkRequest) (*agent.NetworkResult, error) {
	return c.txn.observe(r.OwnerID), nil
}

func (c *switchConfigTxnConn) ApplySwitchConfig(_ context.Context, d *agent.SwitchConfigDelivery) ([]agent.SwitchConfigEntryResult, error) {
	t := c.txn
	if t.inflight != nil && t.pendingConn != c.id && t.dropConfirmations > 0 {
		t.dropConfirmations--
		return nil, errors.New("connection reset")
	}
	t.connsSeen = append(t.connsSeen, c.id)
	c.deliveries = append(c.deliveries, *d)
	if t.rollBack {
		out := make([]agent.SwitchConfigEntryResult, 0, len(d.Entries))
		for _, e := range d.Entries {
			out = append(out, agent.SwitchConfigEntryResult{Source: e.Source, Attempted: true, Status: &agent.Status{Code: agenterrors.ROLLED_BACK, Message: "rolled back"}})
		}
		return out, &agentclient.SwitchConfigStatusError{Code: agenterrors.ROLLED_BACK, Message: "generation rolled back: deadline expired before confirmation"}
	}
	if t.inflight != nil {
		if t.pendingConn == c.id {
			return t.results(d), &agentclient.SwitchConfigStatusError{Code: agenterrors.CONFIRMATION_REQUIRED, Message: "confirm over a new connection"}
		}
		if !t.contains(d) {
			var out []agent.SwitchConfigEntryResult
			for _, e := range d.Entries {
				out = append(out, agent.SwitchConfigEntryResult{Source: e.Source, Status: &agent.Status{Code: agenterrors.SERVER_ERROR, Message: "not attempted: another generation is in flight"}})
			}
			return out, &agentclient.SwitchConfigStatusError{Code: agenterrors.SERVER_ERROR, Message: "transaction: another generation is in flight"}
		}
		if t.early > 0 {
			t.early--
			return t.results(d), &agentclient.SwitchConfigStatusError{Code: agenterrors.CONFIRMATION_REQUIRED, Message: "confirmation too early"}
		}
		same := len(d.Entries) == len(t.inflight.Entries)
		for _, e := range t.inflight.Entries {
			t.saved[e.Network.OwnerID] = true
		}
		t.inflight, t.pendingConn = nil, 0
		if same {
			return t.results(d), nil
		}
	}
	for _, e := range d.Entries {
		t.applied[e.Network.OwnerID] = true
	}
	inflight := *d
	t.inflight, t.pendingConn = &inflight, c.id
	return t.results(d), &agentclient.SwitchConfigStatusError{Code: agenterrors.CONFIRMATION_REQUIRED, Message: "confirm over a new connection"}
}

// The per-kind reconciler of a delivered kind runs its checks but neither
// binds nor writes; kinds that stay on the per-kind path are unchanged.
func TestNetworkDeliverThroughSwitchConfig(t *testing.T) {
	t.Parallel()
	for _, resource := range networkTestSpecs {
		t.Run(resource.kind, func(t *testing.T) {
			t.Parallel()
			obj, _, a, c, r := networkFixture(t, resource.kind, resource.spec)
			r.DeliverThroughSwitchConfig = true
			for i := 0; i < 3; i++ {
				if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}); err != nil {
					t.Fatalf("reconcile %d: %v", i, err)
				}
			}
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
				t.Fatal(err)
			}
			if !switchConfigDelivers(resource.kind) {
				if len(a.requests) != 1 {
					t.Fatalf("kind on the per-kind path must still write once, got %d", len(a.requests))
				}
				return
			}
			if len(a.requests) != 0 {
				t.Fatalf("delivered kind wrote directly: %+v", a.requests)
			}
			if obj.GetAnnotations()[networkRequestAnnotation] != "" || controllerutil.ContainsFinalizer(obj, networkRecoveryFinalizer) {
				t.Fatalf("delivered kind must leave binding to the delivery: %v %v", obj.GetAnnotations(), obj.GetFinalizers())
			}
			_, status, _ := networkFields(obj)
			if c := meta.FindStatusCondition(status.Conditions, "Ready"); c == nil || c.Reason != networkReasonAwaitingSwitchConfig || c.Status != metav1.ConditionFalse {
				t.Fatalf("Ready: %+v", c)
			}
		})
	}
}

// Recovery of a recorded operation still runs on the per-kind path of a
// delivered kind, and deletion still releases the finalizer only after it.
func TestNetworkDeliverThroughSwitchConfigKeepsRecovery(t *testing.T) {
	t.Parallel()
	obj, _, a, c, r := networkFixture(t, "VRF", `{"name":"VrfBlue"}`)
	// Bind and write once on the per-kind path, then hand over.
	for i := 0; i < 2; i++ {
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}); err != nil {
			t.Fatal(err)
		}
	}
	if len(a.requests) != 1 {
		t.Fatalf("setup: writes=%d", len(a.requests))
	}
	r.DeliverThroughSwitchConfig = true
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}); err != nil {
		t.Fatal(err)
	}
	if len(a.recoveries) == 0 {
		t.Fatal("recovery of the recorded request must still run")
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(t.Context(), obj); err != nil {
		t.Fatal(err)
	}
	before := len(a.recoveries)
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}); err != nil {
		t.Fatal(err)
	}
	if len(a.recoveries) != before+1 {
		t.Fatal("deletion must recover before releasing the finalizer")
	}
}

// With RecoveryOnSwitch, the SwitchConfig delivery's stage (the only stage
// that binds) persists the target binding of a delivered kind without the
// recorded request and the recovery finalizer, and no recovery RPC is called
// for it. Without RecoveryOnSwitch the same stage persists both, so the test
// fails without the feature. Kinds on the per-kind write path are unchanged.
func TestNetworkRecoveryOnSwitch(t *testing.T) {
	t.Parallel()
	for _, resource := range networkTestSpecs {
		t.Run(resource.kind, func(t *testing.T) {
			t.Parallel()
			if !switchConfigDelivers(resource.kind) {
				obj, _, a, c, r := networkFixture(t, resource.kind, resource.spec)
				r.DeliverThroughSwitchConfig, r.RecoveryOnSwitch = true, true
				for i := 0; i < 3; i++ {
					if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}); err != nil {
						t.Fatalf("reconcile %d: %v", i, err)
					}
				}
				if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
					t.Fatal(err)
				}
				if len(a.requests) != 1 || !controllerutil.ContainsFinalizer(obj, networkRecoveryFinalizer) || obj.GetAnnotations()[networkRequestAnnotation] == "" {
					t.Fatalf("kind on the per-kind path must keep its recovery: writes=%d %v %v", len(a.requests), obj.GetAnnotations(), obj.GetFinalizers())
				}
				return
			}
			for _, onSwitch := range []bool{false, true} {
				obj, _, a, c, r := networkFixture(t, resource.kind, resource.spec)
				r.DeliverThroughSwitchConfig, r.RecoveryOnSwitch = true, onSwitch
				staged := 0
				stage := &networkStage{bind: true, run: func(client.Object, *api.Switch, string, *agent.NetworkRequest, func() error) (string, string) {
					staged++
					return networkReasonSwitchConfigStaged, "staged"
				}}
				for i := 0; i < 3; i++ {
					if _, err := r.reconcileNetwork(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}, stage, nil); err != nil {
						t.Fatalf("onSwitch=%v reconcile %d: %v", onSwitch, i, err)
					}
				}
				if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
					t.Fatal(err)
				}
				if staged == 0 {
					t.Fatalf("onSwitch=%v: the stage never ran after binding", onSwitch)
				}
				if obj.GetAnnotations()[networkTargetAnnotation] == "" {
					t.Fatalf("onSwitch=%v: the target binding must be persisted", onSwitch)
				}
				if len(a.requests) != 0 {
					t.Fatalf("onSwitch=%v: delivered kind written directly: writes=%d", onSwitch, len(a.requests))
				}
				// Without RecoveryOnSwitch the recorded request is recovered
				// on every reconcile that finds the finalizer.
				if onSwitch && len(a.recoveries) != 0 {
					t.Fatalf("with recovery on the switch, no recovery RPC may be called: %d", len(a.recoveries))
				}
				if !onSwitch && len(a.recoveries) == 0 {
					t.Fatal("control: without recovery on the switch the recorded request is recovered")
				}
				recorded := obj.GetAnnotations()[networkRequestAnnotation] != ""
				finalizer := controllerutil.ContainsFinalizer(obj, networkRecoveryFinalizer)
				if onSwitch && (recorded || finalizer) {
					t.Fatalf("with recovery on the switch, no recovery state may be recorded: %v %v", obj.GetAnnotations(), obj.GetFinalizers())
				}
				if !onSwitch && (!recorded || !finalizer) {
					t.Fatalf("control: without recovery on the switch the stage must record the request and the finalizer: %v %v", obj.GetAnnotations(), obj.GetFinalizers())
				}
			}
		})
	}
}

// An object that still carries the recovery finalizer of the per-kind path
// is recovered once; then the finalizer and recorded request are removed and
// no further recovery RPC is called, also not on deletion. A failed recovery
// keeps the finalizer.
func TestNetworkRecoveryOnSwitchDrainsLegacyFinalizer(t *testing.T) {
	t.Parallel()
	obj, _, a, c, r := networkFixture(t, "VRF", `{"name":"VrfBlue"}`)
	key := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}
	for i := 0; i < 2; i++ {
		if _, err := r.Reconcile(t.Context(), key); err != nil {
			t.Fatal(err)
		}
	}
	if len(a.requests) != 1 {
		t.Fatalf("setup: writes=%d", len(a.requests))
	}
	r.DeliverThroughSwitchConfig, r.RecoveryOnSwitch = true, true

	a.recoverErr = context.DeadlineExceeded
	if _, err := r.Reconcile(t.Context(), key); err == nil {
		t.Fatal("a failed recovery must fail the reconcile")
	}
	if err := c.Get(t.Context(), key.NamespacedName, obj); err != nil {
		t.Fatal(err)
	}
	if !controllerutil.ContainsFinalizer(obj, networkRecoveryFinalizer) || obj.GetAnnotations()[networkRequestAnnotation] == "" {
		t.Fatal("a failed recovery must keep the finalizer and the recorded request")
	}

	a.recoverErr = nil
	a.recoveries = nil
	for i := 0; i < 3; i++ {
		if _, err := r.Reconcile(t.Context(), key); err != nil {
			t.Fatal(err)
		}
	}
	if len(a.recoveries) != 1 {
		t.Fatalf("the recorded operation must be recovered exactly once, got %d", len(a.recoveries))
	}
	if err := c.Get(t.Context(), key.NamespacedName, obj); err != nil {
		t.Fatal(err)
	}
	if controllerutil.ContainsFinalizer(obj, networkRecoveryFinalizer) || obj.GetAnnotations()[networkRequestAnnotation] != "" {
		t.Fatalf("drain must remove finalizer and recorded request: %v %v", obj.GetAnnotations(), obj.GetFinalizers())
	}
	if obj.GetAnnotations()[networkTargetAnnotation] == "" {
		t.Fatal("the target binding must stay")
	}
	if len(a.requests) != 1 {
		t.Fatalf("no direct write after the hand-over, got %d", len(a.requests))
	}
	if err := c.Delete(t.Context(), obj); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	if len(a.recoveries) != 1 {
		t.Fatal("deletion must not call recovery after the drain")
	}
}

// reportTestAgent returns a fixed generation report or error. Like the agent
// client, it answers a generation status (a SwitchConfigStatusError) with a
// result slice, empty but not nil for a delivery without entries, and a
// transport or gRPC error (a refusal by a switchlet, Unavailable,
// Unimplemented) with no result and no report.
type reportTestAgent struct {
	*switchConfigTestAgent
	report *agent.SwitchConfigReport
	err    error
}

func (a *reportTestAgent) ApplySwitchConfigReport(ctx context.Context, d *agent.SwitchConfigDelivery) ([]agent.SwitchConfigEntryResult, *agent.SwitchConfigReport, error) {
	if a.err != nil {
		a.deliveries = append(a.deliveries, *d)
		var status *agentclient.SwitchConfigStatusError
		if !errors.As(a.err, &status) {
			return nil, nil, a.err
		}
		out := make([]agent.SwitchConfigEntryResult, 0, len(d.Entries))
		for _, e := range d.Entries {
			out = append(out, agent.SwitchConfigEntryResult{Source: e.Source, Status: &agent.Status{Code: status.Code, Message: "not attempted"}})
		}
		return out, a.report, a.err
	}
	out, err := a.ApplySwitchConfig(ctx, d)
	return out, a.report, err
}

var _ = Describe("SwitchConfig delivery", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	setup := func(name, host string) (*api.Switch, []*api.SwitchVRF, *switchConfigTestAgent, *SwitchConfigReconciler) {
		GinkgoHelper()
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{Management: api.Management{Host: host, Port: "50051"}}}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		var vrfs []*api.SwitchVRF
		for _, n := range []string{"VrfA", "VrfB"} {
			vrf := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: name + "-" + strings.ToLower(n)}, Spec: api.SwitchVRFSpec{
				NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: name}, ManagementPolicy: api.NetworkManagementPolicyManage},
				Name:                n,
			}}
			Expect(k8sClient.Create(ctx, vrf)).To(Succeed())
			vrfs = append(vrfs, vrf)
		}
		a := &switchConfigTestAgent{networkTestAgent: &networkTestAgent{current: &agent.NetworkResult{Observed: json.RawMessage(`{"present":false}`)}}}
		r := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, Delivery: &SwitchConfigDelivery{Network: NetworkReconciler{
			Client: k8sClient, APIReader: k8sClient, AllowNetworkConfig: true,
			NewAgentClient: func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
				return a, nil
			},
		}}}
		return sw, vrfs, a, r
	}
	reconcile := func(r *SwitchConfigReconciler, name string) {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(err).NotTo(HaveOccurred())
	}
	switchConfig := func(name string) *api.SwitchConfig {
		GinkgoHelper()
		sc := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, sc)).To(Succeed())
		return sc
	}
	applied := func(obj client.Object) *metav1.Condition {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		return meta.FindStatusCondition(*compileSourceConditions(obj), ConditionApplied)
	}

	It("binds every object, then delivers the generation in one call and reports appliedGeneration", func() {
		const name = "delivery-leaf-a"
		sw, vrfs, a, r := setup(name, "192.0.2.201")

		By("binding target, request and recovery finalizer before any write")
		reconcile(r, name)
		Expect(a.deliveries).To(BeEmpty())
		for _, vrf := range vrfs {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vrf), vrf)).To(Succeed())
			Expect(vrf.Finalizers).To(ContainElement(networkRecoveryFinalizer))
			Expect(vrf.Annotations).To(HaveKey(networkRequestAnnotation))
			Expect(applied(vrf)).To(HaveField("Status", metav1.ConditionUnknown))
		}
		sc := switchConfig(name)
		Expect(sc.Status.AttemptedGeneration).To(BeZero(), "nothing was sent, so nothing was attempted")
		Expect(sc.Status.AppliedGeneration).To(BeZero())

		By("delivering both objects as one generation")
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(1))
		Expect(a.deliveries[0].Generation).To(Equal(sc.Generation))
		Expect(a.deliveries[0].SwitchConfigUID).To(Equal(string(sc.UID)))
		Expect(a.deliveries[0].Entries).To(HaveLen(2))
		for i, vrf := range vrfs {
			Expect(a.deliveries[0].Entries[i].Network.OwnerID).To(Equal(string(vrf.UID)))
			Expect(string(a.deliveries[0].Entries[i].Network.Spec)).To(Equal(vrf.Annotations[networkRequestAnnotation]))
		}
		Expect(a.requests).To(BeEmpty(), "no direct Ensure")

		sc = switchConfig(name)
		Expect(sc.Status.AppliedGeneration).To(Equal(sc.Generation))
		Expect(sc.Status.AttemptedGeneration).To(Equal(sc.Generation))
		for _, t := range []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
			c := meta.FindStatusCondition(sc.Status.Conditions, t)
			Expect(c).NotTo(BeNil())
			Expect(c.Status).To(Equal(metav1.ConditionTrue))
			Expect(c.ObservedGeneration).To(Equal(sc.Generation))
		}
		for _, vrf := range vrfs {
			Expect(applied(vrf)).To(HaveField("Status", metav1.ConditionTrue))
		}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sw), sw)).To(Succeed())
		Expect(sw.Status.SwitchConfigGeneration).To(Equal(sc.Generation))
		Expect(sw.Status.AppliedSwitchConfigGeneration).To(Equal(sc.Generation))

		By("not sending an applied generation again")
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(1))
	})

	It("names the object that failed and does not report the generation as applied", func() {
		const name = "delivery-leaf-b"
		_, vrfs, a, r := setup(name, "192.0.2.202")
		a.failSource = sourceID("VRF", vrfs[0].Name)
		reconcile(r, name)
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(1))

		failed := applied(vrfs[0])
		Expect(failed.Status).To(Equal(metav1.ConditionFalse))
		Expect(failed.Reason).To(Equal(appliedReasonFailed))
		Expect(failed.Message).To(ContainSubstring("owned by a different UID"))
		Expect(applied(vrfs[1])).To(HaveField("Status", metav1.ConditionTrue), "a failing entry does not hold back the others")

		sc := switchConfig(name)
		Expect(sc.Status.AppliedGeneration).To(BeZero())
		Expect(sc.Status.AttemptedGeneration).To(Equal(sc.Generation))
		c := meta.FindStatusCondition(sc.Status.Conditions, api.SwitchConfigConditionConfigured)
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal(switchConfigReasonFailed))
		Expect(c.Message).To(ContainSubstring(vrfs[0].Name))
	})

	transactional := func(a *switchConfigTestAgent, r *SwitchConfigReconciler) {
		a.txn = &txnAgent{applied: map[string]bool{}, saved: map[string]bool{}}
		r.Delivery.ConfirmInterval = time.Millisecond
		r.Delivery.Network.NewAgentClient = func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
			a.txn.connections++
			return &switchConfigTxnConn{switchConfigTestAgent: a, id: a.txn.connections}, nil
		}
	}

	It("sends the claims of every existing object and the claims a deleted object drops, and reports the ownership", func() {
		const name = "delivery-leaf-own-a"
		_, vrfs, a, r := setup(name, "192.0.2.211")
		r.Delivery.Ownership = true
		owner := &ownershipTestAgent{switchConfigTestAgent: a}
		r.Delivery.Network.NewAgentClient = func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
			return owner, nil
		}
		reconcile(r, name)
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(1))
		o := a.deliveries[0].Ownership
		Expect(o).NotTo(BeNil())
		for _, vrf := range vrfs {
			Expect(o.Claims).To(ContainElement(agent.ClaimID("VRF", string(vrf.UID))))
		}
		Expect(o.Claims).To(ContainElement(agent.KindClaim("ACLPolicy")), "a kind behind a closed manager gate is never deleted")
		Expect(o.Claims).NotTo(ContainElement(agent.KindClaim("VRF")))
		Expect(o.Claims).To(ContainElements(agent.KindClaim("MLAG"), agent.KindClaim("EVPN"), agent.KindClaim("EVPNPeer")), "kinds the agent never deletes")
		Expect(o.Claims).To(ContainElements(agent.KindClaim("Management"), agent.KindClaim("System")), "host configuration stays when its object goes")
		Expect(o.ConfirmedGeneration).To(BeZero())

		By("dropping the claim of a deleted object, in a delivery without entries")
		Expect(k8sClient.Delete(ctx, vrfs[1])).To(Succeed())
		owner.report = &agent.SwitchConfigReport{Ownership: agent.OwnershipKnown, Deleted: []string{agent.ClaimID("VRF", string(vrfs[1].UID))}}
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(2))
		last := a.deliveries[1]
		Expect(last.Entries).To(BeEmpty())
		Expect(last.Ownership.Claims).To(ContainElement(agent.ClaimID("VRF", string(vrfs[0].UID))))
		Expect(last.Ownership.Claims).NotTo(ContainElement(agent.ClaimID("VRF", string(vrfs[1].UID))))
		sc := switchConfig(name)
		Expect(last.Generation).To(Equal(sc.Generation))
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(2), "a generation's ownership is sent once")

		addVRF := func(n string) {
			GinkgoHelper()
			vrf := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: name + "-" + strings.ToLower(n)}, Spec: api.SwitchVRFSpec{
				NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: name}, ManagementPolicy: api.NetworkManagementPolicyManage},
				Name:                n,
			}}
			Expect(k8sClient.Create(ctx, vrf)).To(Succeed())
		}

		By("reporting a lost ownership record and passing an operator's confirmation")
		owner.report = &agent.SwitchConfigReport{Ownership: agent.OwnershipUnknown}
		addVRF("VrfC")
		reconcile(r, name)
		reconcile(r, name)
		sc = switchConfig(name)
		c := meta.FindStatusCondition(sc.Status.Conditions, api.SwitchConfigConditionConfigured)
		Expect(c).NotTo(BeNil())
		Expect(c.Reason).To(Equal(api.SwitchConfigReasonOwnershipUnknown))
		Expect(c.Message).To(ContainSubstring(switchConfigConfirmOwnershipAnnotation))

		By("sending an operator's confirmation of the applied generation once")
		sent := len(a.deliveries)
		owner.report = &agent.SwitchConfigReport{Ownership: agent.OwnershipKnown}
		if sc.Annotations == nil {
			sc.Annotations = map[string]string{}
		}
		sc.Annotations[switchConfigConfirmOwnershipAnnotation] = strconv.FormatInt(sc.Generation, 10)
		Expect(k8sClient.Update(ctx, sc)).To(Succeed())
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(sent + 1))
		last = a.deliveries[sent]
		Expect(last.Entries).To(BeEmpty())
		Expect(last.Ownership.ConfirmedGeneration).To(Equal(sc.Generation))
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(sent+1), "a confirmation is sent once")
		sc = switchConfig(name)
		c = meta.FindStatusCondition(sc.Status.Conditions, api.SwitchConfigConditionConfigured)
		Expect(c.Reason).To(Equal(switchConfigReasonApplied))

		By("reporting deletes the switch refused")
		owner.report = &agent.SwitchConfigReport{Ownership: agent.OwnershipKnown, DeleteBlocked: []string{"VRF/x: still referenced"}}
		addVRF("VrfD")
		reconcile(r, name)
		reconcile(r, name)
		sc = switchConfig(name)
		c = meta.FindStatusCondition(sc.Status.Conditions, api.SwitchConfigConditionConfigured)
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal(switchConfigReasonDeleteBlocked))
		Expect(c.Message).To(ContainSubstring("still referenced"))
	})

	It("sends no ownership without the flag", func() {
		const name = "delivery-leaf-own-b"
		_, _, a, r := setup(name, "192.0.2.212")
		reconcile(r, name)
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(1))
		Expect(a.deliveries[0].Ownership).To(BeNil())
	})

	It("confirms a transactional generation by sending it again over a new connection", func() {
		const name = "delivery-leaf-txn-a"
		_, vrfs, a, r := setup(name, "192.0.2.205")
		transactional(a, r)
		reconcile(r, name)
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(2), "apply, then the confirmation")
		Expect(a.txn.connsSeen).To(HaveLen(2))
		Expect(a.txn.connsSeen[0]).NotTo(Equal(a.txn.connsSeen[1]), "the confirmation must use a new connection")
		Expect(a.deliveries[1]).To(Equal(a.deliveries[0]), "the confirmation repeats the same generation")
		sc := switchConfig(name)
		Expect(sc.Status.AppliedGeneration).To(Equal(sc.Generation))
		Expect(sc.Status.FailedGeneration).To(BeZero())
		for _, vrf := range vrfs {
			Expect(applied(vrf)).To(HaveField("Status", metav1.ConditionTrue))
		}
	})

	It("repeats a confirmation the agent refuses as too early, over a new connection each time", func() {
		const name = "delivery-leaf-txn-c"
		_, vrfs, a, r := setup(name, "192.0.2.207")
		transactional(a, r)
		a.txn.early = 2
		reconcile(r, name)
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(4), "apply, two early confirmations, the confirmation")
		Expect(a.txn.connsSeen).To(HaveLen(4))
		seen := map[int]bool{}
		for _, id := range a.txn.connsSeen {
			Expect(seen).NotTo(HaveKey(id), "every confirmation uses a new connection")
			seen[id] = true
		}
		sc := switchConfig(name)
		Expect(sc.Status.AppliedGeneration).To(Equal(sc.Generation))
		for _, vrf := range vrfs {
			Expect(applied(vrf)).To(HaveField("Status", metav1.ConditionTrue))
		}
	})

	It("reports a rolled back generation as failed and does not send it again", func() {
		const name = "delivery-leaf-txn-b"
		_, vrfs, a, r := setup(name, "192.0.2.206")
		transactional(a, r)
		a.txn.rollBack = true
		reconcile(r, name)
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(1))
		sc := switchConfig(name)
		Expect(sc.Status.FailedGeneration).To(Equal(sc.Generation))
		Expect(sc.Status.AppliedGeneration).To(BeZero())
		for _, vrf := range vrfs {
			c := applied(vrf)
			Expect(c.Status).To(Equal(metav1.ConditionFalse))
			Expect(c.Reason).To(Equal(appliedReasonRolledBack))
		}
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(1), "a latched generation is not sent again")
	})

	recoveryOnSwitch := func(a *switchConfigTestAgent, r *SwitchConfigReconciler, report *agent.SwitchConfigReport, err error) *reportTestAgent {
		r.Delivery.Network.RecoveryOnSwitch = true
		ra := &reportTestAgent{switchConfigTestAgent: a, report: report, err: err}
		r.Delivery.Network.NewAgentClient = func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
			return ra, nil
		}
		return ra
	}

	It("leaves recovery to the switch: binds no recovery state, calls no recovery RPC and requires the transaction engine", func() {
		const name = "delivery-leaf-rec-a"
		_, vrfs, a, r := setup(name, "192.0.2.221")
		recoveryOnSwitch(a, r, &agent.SwitchConfigReport{Transactional: true}, nil)
		reconcile(r, name)
		for _, vrf := range vrfs {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vrf), vrf)).To(Succeed())
			Expect(vrf.Annotations).To(HaveKey(networkTargetAnnotation))
			Expect(vrf.Annotations).NotTo(HaveKey(networkRequestAnnotation))
			Expect(vrf.Finalizers).NotTo(ContainElement(networkRecoveryFinalizer))
		}
		reconcile(r, name)
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(1))
		Expect(a.deliveries[0].RequireTransaction).To(BeTrue())
		Expect(a.deliveries[0].Entries).To(HaveLen(2))
		Expect(a.recoveries).To(BeEmpty(), "no recovery RPC")
		Expect(a.requests).To(BeEmpty(), "no direct Ensure")
		sc := switchConfig(name)
		Expect(sc.Status.AppliedGeneration).To(Equal(sc.Generation))
		for _, vrf := range vrfs {
			Expect(applied(vrf)).To(HaveField("Status", metav1.ConditionTrue))
		}
	})

	It("reports an agent that refuses the requirement, and sends again", func() {
		const name = "delivery-leaf-rec-b"
		_, vrfs, a, r := setup(name, "192.0.2.222")
		ra := recoveryOnSwitch(a, r, &agent.SwitchConfigReport{}, &agentclient.SwitchConfigStatusError{Code: agenterrors.TRANSACTION_REQUIRED, Message: "start the agent with --switchconfig-transactions"})
		reconcile(r, name)
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(1))
		for _, vrf := range vrfs {
			c := applied(vrf)
			Expect(c.Status).To(Equal(metav1.ConditionFalse))
			Expect(c.Reason).To(Equal(appliedReasonNotTransactional))
			Expect(c.Message).To(ContainSubstring("--switchconfig-transactions"))
		}
		Expect(switchConfig(name).Status.AppliedGeneration).To(BeZero())

		By("sending the same generation again: a refusal wrote nothing and does not block the switch")
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(2))
		Expect(a.deliveries[1].Generation).To(Equal(a.deliveries[0].Generation))
		Expect(a.deliveries[1].RequireTransaction).To(BeTrue())

		By("applying it once the agent runs its transaction engine")
		ra.err, ra.report = nil, &agent.SwitchConfigReport{Transactional: true}
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(3))
		sc := switchConfig(name)
		Expect(sc.Status.AppliedGeneration).To(Equal(sc.Generation))
		for _, vrf := range vrfs {
			Expect(applied(vrf)).To(HaveField("Status", metav1.ConditionTrue))
		}
	})

	It("reports a pending network operation the delivery may not complete, and sends again", func() {
		const name = "delivery-leaf-rec-p"
		_, vrfs, a, r := setup(name, "192.0.2.224")
		message := "pending network operations block the transaction; nothing was written: MLAG/m: its kind is not delivered through SwitchConfig; the controller's recovery of the object completes it"
		ra := recoveryOnSwitch(a, r, &agent.SwitchConfigReport{Transactional: true}, &agentclient.SwitchConfigStatusError{Code: agenterrors.NETWORK_OPERATION_PENDING, Message: message})
		reconcile(r, name)
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(1))
		for _, vrf := range vrfs {
			c := applied(vrf)
			Expect(c.Status).To(Equal(metav1.ConditionFalse))
			Expect(c.Reason).To(Equal(appliedReasonOperationPending))
			Expect(c.Message).To(ContainSubstring("MLAG/m"))
		}
		Expect(switchConfig(name).Status.AppliedGeneration).To(BeZero())

		By("sending the same generation again: nothing was written and the switch is not marked")
		ra.err = nil
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(2))
		Expect(a.deliveries[1].Generation).To(Equal(a.deliveries[0].Generation))
		sc := switchConfig(name)
		Expect(sc.Status.AppliedGeneration).To(Equal(sc.Generation))
		for _, vrf := range vrfs {
			Expect(applied(vrf)).To(HaveField("Status", metav1.ConditionTrue))
		}
	})

	It("does not report an unconfirmed generation as applied and confirms it after a controller restart", func() {
		const name = "delivery-leaf-txn-d"
		_, vrfs, a, r := setup(name, "192.0.2.208")
		transactional(a, r)
		a.txn.dropConfirmations = 1
		reconcile(r, name)
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(1), "applied; the confirmation was lost")
		sc := switchConfig(name)
		Expect(sc.Status.AppliedGeneration).To(BeZero(), "an unconfirmed generation is not applied")
		for _, vrf := range vrfs {
			Expect(applied(vrf)).NotTo(HaveField("Status", metav1.ConditionTrue))
		}

		By("a restarted controller re-sending the same entries, which confirms the transaction")
		restarted := &SwitchConfigReconciler{Client: r.Client, APIReader: r.APIReader, Delivery: &SwitchConfigDelivery{Network: r.Delivery.Network, ConfirmInterval: time.Millisecond}}
		reconcile(restarted, name)
		Expect(a.deliveries).To(HaveLen(2))
		Expect(a.deliveries[1]).To(Equal(a.deliveries[0]), "the confirmation carries the in-flight entries")
		Expect(a.txn.inflight).To(BeNil())
		sc = switchConfig(name)
		Expect(sc.Status.AppliedGeneration).To(Equal(sc.Generation))
		Expect(sc.Status.FailedGeneration).To(BeZero())
		for _, vrf := range vrfs {
			Expect(applied(vrf)).To(HaveField("Status", metav1.ConditionTrue))
		}
	})

	It("records a rollback it did not see when a restarted controller sends the generation again", func() {
		const name = "delivery-leaf-txn-f"
		_, vrfs, a, r := setup(name, "192.0.2.210")
		transactional(a, r)
		a.txn.dropConfirmations = 100
		reconcile(r, name)
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(1), "applied; every confirmation was lost, like a cut management path")
		sc := switchConfig(name)
		Expect(sc.Status.FailedGeneration).To(BeZero(), "the controller did not see the rollback")
		Expect(sc.Status.AppliedGeneration).To(BeZero())

		By("the switch rolling the generation back at the deadline and latching its number")
		a.txn.dropConfirmations, a.txn.inflight, a.txn.rollBack = 0, nil, true
		a.txn.applied = map[string]bool{}

		By("a restarted controller sending the generation again and recording the answer")
		restarted := &SwitchConfigReconciler{Client: r.Client, APIReader: r.APIReader, Delivery: &SwitchConfigDelivery{Network: r.Delivery.Network, ConfirmInterval: time.Millisecond}}
		reconcile(restarted, name)
		Expect(a.deliveries).To(HaveLen(2))
		sc = switchConfig(name)
		Expect(sc.Status.FailedGeneration).To(Equal(sc.Generation))
		Expect(sc.Status.AppliedGeneration).To(BeZero())
		for _, vrf := range vrfs {
			c := applied(vrf)
			Expect(c.Status).To(Equal(metav1.ConditionFalse))
			Expect(c.Reason).To(Equal(appliedReasonRolledBack))
		}
		reconcile(restarted, name)
		Expect(a.deliveries).To(HaveLen(2), "a latched generation is not sent again")
	})

	It("confirms a partial in-flight transaction when a restarted controller sends more entries", func() {
		const name = "delivery-leaf-txn-e"
		_, vrfs, a, r := setup(name, "192.0.2.209")
		transactional(a, r)
		reconcile(r, name)
		// After binding, VrfB is found applied and saved; only VrfA is not
		// in sync.
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vrfs[1]), vrfs[1])).To(Succeed())
		a.txn.applied[string(vrfs[1].UID)], a.txn.saved[string(vrfs[1].UID)] = true, true
		a.txn.dropConfirmations = 1
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(1))
		Expect(a.deliveries[0].Entries).To(HaveLen(1), "only the entry that is not in sync")
		Expect(switchConfig(name).Status.AppliedGeneration).To(BeZero())

		By("the restarted controller seeing nothing persisted while the transaction is in flight")
		restarted := &SwitchConfigReconciler{Client: r.Client, APIReader: r.APIReader, Delivery: &SwitchConfigDelivery{Network: r.Delivery.Network, ConfirmInterval: time.Millisecond}}
		reconcile(restarted, name)
		Expect(a.deliveries).To(HaveLen(3), "a superset that confirms the first transaction, then its confirmation")
		Expect(a.deliveries[1].Entries).To(HaveLen(2))
		Expect(a.deliveries[2]).To(Equal(a.deliveries[1]))
		Expect(a.txn.inflight).To(BeNil())
		sc := switchConfig(name)
		Expect(sc.Status.AppliedGeneration).To(Equal(sc.Generation))
		for _, vrf := range vrfs {
			Expect(applied(vrf)).To(HaveField("Status", metav1.ConditionTrue))
		}
	})

	It("stops sending to an agent that applies without the transaction engine", func() {
		const name = "delivery-leaf-rec-c"
		_, vrfs, a, r := setup(name, "192.0.2.223")
		recoveryOnSwitch(a, r, &agent.SwitchConfigReport{}, nil)
		reconcile(r, name)
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(1))
		for _, vrf := range vrfs {
			c := applied(vrf)
			Expect(c.Status).To(Equal(metav1.ConditionFalse))
			Expect(c.Reason).To(Equal(appliedReasonNotTransactional))
		}
		Expect(switchConfig(name).Status.AppliedGeneration).To(BeZero())
		By("not sending again, also with a new generation")
		vrfc := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: name + "-vrfc"}, Spec: api.SwitchVRFSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: name}, ManagementPolicy: api.NetworkManagementPolicyManage},
			Name:                "VrfC",
		}}
		Expect(k8sClient.Create(ctx, vrfc)).To(Succeed())
		// The test agent now observes every VRF as present, so make VrfC
		// absent again: it must be staged, and then refused before sending.
		a.current = &agent.NetworkResult{Observed: json.RawMessage(`{"present":false}`)}
		reconcile(r, name)
		reconcile(r, name)
		Expect(a.deliveries).To(HaveLen(1))
		c := applied(vrfc)
		Expect(c.Reason).To(Equal(appliedReasonNotTransactional))
		Expect(c.Message).To(ContainSubstring("until the manager restarts"))
	})

	It("keeps the manager write gates: nothing is sent while writes are disabled", func() {
		const name = "delivery-leaf-c"
		_, vrfs, a, r := setup(name, "192.0.2.203")
		r.Delivery.Network.AllowNetworkConfig = false
		reconcile(r, name)
		reconcile(r, name)
		Expect(a.deliveries).To(BeEmpty())
		Expect(a.requests).To(BeEmpty())
		for _, vrf := range vrfs {
			Expect(applied(vrf)).To(HaveField("Reason", "WritesDisabled"))
		}
		sc := switchConfig(name)
		Expect(sc.Status.AppliedGeneration).To(BeZero())
		Expect(sc.Status.AttemptedGeneration).To(BeZero(), "a gated round attempts nothing")
	})

	It("does not deliver an object whose claim conflicts", func() {
		const name = "delivery-leaf-d"
		_, vrfs, a, r := setup(name, "192.0.2.204")
		// A second Switch with the same endpoint makes another VRF of the same
		// name a conflicting claim on the same device.
		alias := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name + "-alias"}, Spec: api.SwitchSpec{Management: api.Management{Host: "192.0.2.204", Port: "50051"}}}
		Expect(k8sClient.Create(ctx, alias)).To(Succeed())
		other := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: name + "-alias-vrfa"}, Spec: api.SwitchVRFSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: alias.Name}, ManagementPolicy: api.NetworkManagementPolicyManage},
			Name:                "VrfA",
		}}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		reconcile(r, name)
		reconcile(r, name)
		Expect(applied(vrfs[0])).To(HaveField("Reason", "ConflictingClaim"))
		for _, d := range a.deliveries {
			for _, e := range d.Entries {
				Expect(e.Source).NotTo(Equal(sourceID("VRF", vrfs[0].Name)))
			}
		}
		Expect(switchConfig(name).Status.AppliedGeneration).To(BeZero())
	})
})

// Objects that keep their per-kind write path count as applied only when
// their own reconciler reports them verified for the current generation.
func TestPerKindApply(t *testing.T) {
	t.Parallel()
	system := &api.SwitchSystem{ObjectMeta: metav1.ObjectMeta{Name: "v", Generation: 2}}
	if perKindApply(compileSource{Kind: compileKindSystem, Obj: system}).applied {
		t.Fatal("System without Ready applied")
	}
	system.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: 1}}
	if perKindApply(compileSource{Kind: compileKindSystem, Obj: system}).applied {
		t.Fatal("Ready for an older generation counted")
	}
	system.Status.Conditions[0].ObservedGeneration = 2
	if !perKindApply(compileSource{Kind: compileKindSystem, Obj: system}).applied {
		t.Fatal("Ready System not applied")
	}

	mlag := &api.SwitchMLAG{ObjectMeta: metav1.ObjectMeta{Name: "m", Generation: 3}}
	mlag.Status.ObservedGeneration = 3
	mlag.Status.Exists, mlag.Status.ConfigurationVerified = true, true
	if s := perKindApply(compileSource{Kind: "MLAG", Obj: mlag}); s.applied || s.status != metav1.ConditionUnknown {
		t.Fatalf("unsaved MLAG applied: %+v", s)
	}
	mlag.Status.PersistenceVerified = true
	if !perKindApply(compileSource{Kind: "MLAG", Obj: mlag}).applied {
		t.Fatal("verified MLAG not applied")
	}

	// A managed admin state is delivered with the generation, not written
	// by the SwitchInterface reconciler (#146).
	port := &api.SwitchInterface{ObjectMeta: metav1.ObjectMeta{Name: "p", Generation: 1, Annotations: map[string]string{interfaceManageAdminAnnotation: "true"}}}
	if !deliversSource(compileSource{Kind: "Port", Obj: port}) {
		t.Fatal("a managed admin state is not delivered")
	}
	port.Annotations = nil
	port.Spec.MTU = ptrTo(uint32(9100))
	if deliversSource(compileSource{Kind: "Port", Obj: port}) {
		t.Fatal("an observed port without a managed admin state is delivered")
	}
}

func TestDeliveryReportSummarize(t *testing.T) {
	t.Parallel()
	st := &api.SwitchConfigStatus{AppliedGeneration: 4}
	r := &deliveryReport{sources: map[string]sourceApply{
		"VRF/a": {applied: true, configured: true, running: true, persisted: true},
		"VRF/b": pendingApply("waiting"),
	}}
	r.summarize(5, st)
	if r.applied || st.AppliedGeneration != 4 || st.AttemptedGeneration != 0 {
		t.Fatalf("pending generation reported applied or attempted: %+v", st)
	}
	if c := meta.FindStatusCondition(st.Conditions, api.SwitchConfigConditionConfigured); c == nil || c.Reason != switchConfigReasonPending || c.ObservedGeneration != 5 {
		t.Fatalf("Configured: %+v", c)
	}
	r.sources["VRF/b"] = failedApply(appliedReasonFailed, "boom")
	r.summarize(5, st)
	if c := meta.FindStatusCondition(st.Conditions, api.SwitchConfigConditionConfigured); c == nil || c.Reason != switchConfigReasonFailed || !strings.Contains(c.Message, "VRF/b") {
		t.Fatalf("Configured: %+v", c)
	}
	r.sources["VRF/b"] = r.sources["VRF/a"]
	r.summarize(5, st)
	if !r.applied || st.AppliedGeneration != 5 || st.AttemptedGeneration != 5 || !meta.IsStatusConditionTrue(st.Conditions, api.SwitchConfigConditionPersisted) {
		t.Fatalf("applied generation not reported: %+v", st)
	}
}

// Unapplied rounds of one generation back off; a new or applied generation
// starts again at the first retry.
func TestSwitchConfigDeliveryRetryBackoff(t *testing.T) {
	t.Parallel()
	d := &SwitchConfigDelivery{}
	want := []time.Duration{15 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5 * time.Minute}
	for i, w := range want {
		if got := d.retryAfter("leaf", 3, false, false); got != w {
			t.Fatalf("round %d: got %v, want %v", i+1, got, w)
		}
	}
	if got := d.retryAfter("other", 3, false, false); got != switchConfigDeliveryRetry {
		t.Fatalf("backoff leaked to another switch: %v", got)
	}
	if got := d.retryAfter("leaf", 4, false, false); got != switchConfigDeliveryRetry {
		t.Fatalf("new generation must restart the backoff: %v", got)
	}
	if got := d.retryAfter("leaf", 4, true, false); got != 0 {
		t.Fatalf("applied generation must not retry: %v", got)
	}
	if got := d.retryAfter("leaf", 4, false, false); got != switchConfigDeliveryRetry {
		t.Fatalf("backoff must restart after an applied round: %v", got)
	}
}

// With delivery enabled, an object the compiler left out is reported as not
// written instead of awaiting a delivery that never comes.
func TestAwaitSwitchConfigReportsObjectsLeftOut(t *testing.T) {
	t.Parallel()
	vrf := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: "v", Generation: 2}}
	run := func() (string, string) { return awaitSwitchConfig.run(vrf, nil, "", nil, nil) }
	if reason, message := run(); reason != networkReasonAwaitingSwitchConfig || !strings.Contains(message, "compile generation 2") {
		t.Fatalf("not yet compiled: %s %s", reason, message)
	}
	vrf.Status.Conditions = []metav1.Condition{{Type: ConditionCompiled, Status: metav1.ConditionFalse, Reason: compiledReasonTooLarge, Message: "over budget", ObservedGeneration: 1}}
	if reason, _ := run(); reason != networkReasonAwaitingSwitchConfig {
		t.Fatalf("Compiled for an older generation must not count: %s", reason)
	}
	vrf.Status.Conditions[0].ObservedGeneration = 2
	if reason, message := run(); reason != networkReasonNotInSwitchConfig || !strings.Contains(message, compiledReasonTooLarge) || !strings.Contains(message, "Not written") {
		t.Fatalf("left out: %s %s", reason, message)
	}
	vrf.Status.Conditions[0].Status, vrf.Status.Conditions[0].Reason = metav1.ConditionTrue, compiledReasonCompiled
	if reason, message := run(); reason != networkReasonAwaitingSwitchConfig || !strings.Contains(message, "delivered") {
		t.Fatalf("compiled: %s %s", reason, message)
	}
}

// An operator's ownership confirmation changes only an annotation; it must
// retrigger the delivery, which sends it. Other annotations and status do
// not.
func TestSwitchConfigConfirmOwnershipRetriggers(t *testing.T) {
	old := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "s", Generation: 3}}
	update := func(mutate func(*api.SwitchConfig)) bool {
		n := old.DeepCopy()
		mutate(n)
		return switchConfigCompileInputChanged.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: n})
	}
	if !update(func(n *api.SwitchConfig) {
		n.Annotations = map[string]string{switchConfigConfirmOwnershipAnnotation: "3"}
	}) {
		t.Fatal("a confirmation does not retrigger the delivery")
	}
	if update(func(n *api.SwitchConfig) { n.Annotations = map[string]string{"other": "x"} }) {
		t.Fatal("another annotation retriggers the delivery")
	}
	if update(func(n *api.SwitchConfig) { n.Status.AppliedGeneration = 3 }) {
		t.Fatal("status retriggers the delivery")
	}
}

// The switchlet's refusal is a property of the round that was refused: a
// later round that applies, or that fails for another reason, retries with
// the ordinary backoff.
func TestSwitchConfigDeliveryRefusalIsPerRound(t *testing.T) {
	t.Parallel()
	d := &SwitchConfigDelivery{}
	if got := d.retryAfter("leaf", 1, false, true); got != switchletRefusalRetry {
		t.Fatalf("refused round: %s, want %s", got, switchletRefusalRetry)
	}
	// The operator switched the agent back to push and the round applied.
	if got := d.retryAfter("leaf", 2, true, false); got != 0 {
		t.Fatalf("applied round: %s", got)
	}
	if got := d.retryAfter("leaf", 3, false, false); got != switchConfigDeliveryRetry {
		t.Fatalf("an ordinary failure after a successful round waits %s, want %s", got, switchConfigDeliveryRetry)
	}
	// A refusal of an ownership-only send for a generation that is
	// already applied does not delay anything either.
	if got := d.retryAfter("leaf", 4, true, true); got != 0 {
		t.Fatalf("applied generation: %s", got)
	}
	if got := d.retryAfter("leaf", 5, false, false); got != switchConfigDeliveryRetry {
		t.Fatalf("an ordinary failure after an applied, refused round waits %s, want %s", got, switchConfigDeliveryRetry)
	}
}

// deliveryRefusalFixture is one VRF of switch leaf, compiled into generation
// 1 of its SwitchConfig, delivered to an agent that refuses as switchlet.
// failFinal makes every SwitchConfig status write after the first send fail.
func deliveryRefusalFixture(t *testing.T) (d *SwitchConfigDelivery, a *reportTestAgent, c client.Client, sources []compileSource, result compileResult, failFinal *bool) {
	t.Helper()
	obj, sw, base, network, _ := networkFixture(t, "VRF", `{"name":"VrfBlue"}`)
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf", UID: "sc-uid", Generation: 1}}
	fc := fake.NewClientBuilder().WithScheme(network.Scheme()).WithStatusSubresource(obj, sc).WithObjects(obj, sw, sc).Build()
	a = &reportTestAgent{switchConfigTestAgent: &switchConfigTestAgent{networkTestAgent: base}, err: switchletRefusalError()}
	failFinal = new(bool)
	c = interceptor.NewClient(fc, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, cl client.Client, sub string, o client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
		if _, ok := o.(*api.SwitchConfig); ok && *failFinal && len(a.deliveries) > 0 {
			return errors.New("injected status write failure")
		}
		return cl.SubResource(sub).Patch(ctx, o, patch, opts...)
	}})
	d = &SwitchConfigDelivery{ConfirmInterval: time.Millisecond, Network: NetworkReconciler{Client: c, APIReader: c, AllowNetworkConfig: true,
		NewAgentClient: func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
			return a, nil
		}}}
	sources = []compileSource{{Kind: "VRF", Obj: obj}}
	result = compileResult{Outcomes: map[string]compileOutcome{sourceID("VRF", obj.GetName()): {Compiled: true}}}
	return d, a, c, sources, result, failFinal
}

// deliverRound runs delivery rounds of the current SwitchConfig until one
// sends, as the reconciler does after binding.
func deliverRound(t *testing.T, d *SwitchConfigDelivery, a *reportTestAgent, c client.Client, sources []compileSource, result compileResult) (*deliveryReport, error) {
	t.Helper()
	sent := len(a.deliveries)
	for range 5 {
		sc := &api.SwitchConfig{}
		if err := c.Get(t.Context(), client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, sc); err != nil {
			t.Fatal(err)
		}
		// Each round reads the source objects again, as the compiler does.
		for _, s := range sources {
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(s.Obj), s.Obj); err != nil {
				t.Fatal(err)
			}
		}
		report, err := d.deliver(t.Context(), sc, sources, result)
		if err != nil || len(a.deliveries) > sent {
			return report, err
		}
	}
	t.Fatal("no round sent the generation")
	return nil, nil
}

// A refused round applies nothing and reports the refusal for its retry.
// attemptedGeneration counts the refused send: the manager never lowers it,
// and the refusal is reported through the conditions only.
func TestSwitchConfigDeliveryRefusedRoundCountsAsAttempted(t *testing.T) {
	t.Parallel()
	d, a, c, sources, result, _ := deliveryRefusalFixture(t)
	report, err := deliverRound(t, d, a, c, sources, result)
	if err != nil {
		t.Fatal(err)
	}
	if !report.switchletRefused || report.applied {
		t.Fatalf("report: refused %t applied %t", report.switchletRefused, report.applied)
	}
	if got := d.retryAfter("leaf", 1, report.applied, report.switchletRefused); got != switchletRefusalRetry {
		t.Fatalf("retry %s", got)
	}
	sc := &api.SwitchConfig{}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, sc); err != nil {
		t.Fatal(err)
	}
	if sc.Status.AttemptedGeneration != 1 || sc.Status.AppliedGeneration != 0 {
		t.Fatalf("a refused generation: want attempted 1 and not applied, got %+v", sc.Status)
	}
	expectNotApplied(t, report, sc, networkReasonSwitchletRefusesPush)
}

// A refused round whose final status write fails leaves nothing behind that
// makes a later, ordinary failure wait the slow switchlet retry.
func TestSwitchConfigDeliveryRefusalNotKeptByAFailedRound(t *testing.T) {
	t.Parallel()
	d, a, c, sources, result, failFinal := deliveryRefusalFixture(t)
	*failFinal = true
	if _, err := deliverRound(t, d, a, c, sources, result); err == nil {
		t.Fatal("the injected status write failure was not returned")
	}
	// The operator switched the agent back to push; the next round fails
	// for another reason.
	*failFinal = false
	a.err = grpcstatus.Error(codes.Unavailable, "connection reset")
	report, err := deliverRound(t, d, a, c, sources, result)
	if err != nil {
		t.Fatal(err)
	}
	if report.switchletRefused || report.applied {
		t.Fatalf("report: refused %t applied %t", report.switchletRefused, report.applied)
	}
	if got := d.retryAfter("leaf", 1, report.applied, report.switchletRefused); got != switchConfigDeliveryRetry {
		t.Fatalf("an ordinary failure after a refused round waits %s, want %s", got, switchConfigDeliveryRetry)
	}
}

// getLeafConfig reads the fixture's SwitchConfig.
func getLeafConfig(t *testing.T, c client.Client) *api.SwitchConfig {
	t.Helper()
	sc := &api.SwitchConfig{}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, sc); err != nil {
		t.Fatal(err)
	}
	return sc
}

// expectNotApplied checks a round that must not report its generation as
// applied: no applied report, no appliedGeneration, no condition True.
func expectNotApplied(t *testing.T, report *deliveryReport, sc *api.SwitchConfig, reason string) {
	t.Helper()
	if report.applied || sc.Status.AppliedGeneration == sc.Generation {
		t.Fatalf("reported applied: report.applied=%t status %+v", report.applied, sc.Status)
	}
	for _, typ := range []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
		c := meta.FindStatusCondition(sc.Status.Conditions, typ)
		if c == nil || c.Status == metav1.ConditionTrue || (reason != "" && c.Reason != reason) {
			t.Fatalf("%s: %+v, want not True with reason %q", typ, c, reason)
		}
	}
}

// An ownership-only delivery (no staged entries, only the claims that tell
// the switch what it may delete) that a switchlet refuses fails the round:
// the switch deleted nothing. It is not reported applied, records no
// accepted ownership and retries slowly; attemptedGeneration counts the
// refused send.
func TestSwitchConfigDeliveryOwnershipOnlyRefusalIsNotApplied(t *testing.T) {
	t.Parallel()
	d, a, c, _, _, _ := deliveryRefusalFixture(t)
	d.Ownership = true
	sc := getLeafConfig(t, c)
	// The generation dropped every delivered object (the last SwitchVRF was
	// deleted): only the ownership claims are sent, for the deletes.
	report, err := d.deliver(t.Context(), sc, nil, compileResult{Outcomes: map[string]compileOutcome{}})
	if err != nil {
		t.Fatal(err)
	}
	if len(a.deliveries) != 1 || a.deliveries[0].Ownership == nil || len(a.deliveries[0].Entries) != 0 {
		t.Fatalf("expected exactly one ownership-only send, got %+v", a.deliveries)
	}
	if !report.switchletRefused {
		t.Fatalf("the refusal is not reported: %+v", report)
	}
	sc = getLeafConfig(t, c)
	expectNotApplied(t, report, sc, networkReasonSwitchletRefusesPush)
	if sc.Status.AttemptedGeneration != 1 {
		t.Fatalf("the refused send is not counted as attempted: %+v", sc.Status)
	}
	if !d.sendOwnershipOnly(sc) {
		t.Fatal("the refused ownership is recorded as accepted")
	}
	if got := d.retryAfter("leaf", sc.Generation, report.applied, report.switchletRefused); got != switchletRefusalRetry {
		t.Fatalf("retry after %s, want %s", got, switchletRefusalRetry)
	}
}

// A round of the ownership only, or one that sends nothing although it
// owes the generation's deletes, is applied only once the switch accepted
// the ownership: not after an unknown outcome, an unconfirmed or failed
// generation, an agent without ApplySwitchConfig, a missing Switch, or
// claims that could not be listed. The answered rows reach the paths of an
// answer: confirm() repeats an unconfirmed generation, and recordAnswer
// fails a generation the switch failed.
func TestSwitchConfigDeliveryOwnershipOnlyRoundIsNotAppliedWithoutTheSwitchsAnswer(t *testing.T) {
	t.Parallel()
	configured := func(t *testing.T, sc *api.SwitchConfig) *metav1.Condition {
		t.Helper()
		c := meta.FindStatusCondition(sc.Status.Conditions, api.SwitchConfigConditionConfigured)
		if c == nil {
			t.Fatal("no Configured condition")
		}
		return c
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, d *SwitchConfigDelivery, a *reportTestAgent, c client.Client)
		// sends is the least number of sends.
		sends int
		check func(t *testing.T, sc *api.SwitchConfig)
	}{
		{"unknown outcome", func(_ *testing.T, _ *SwitchConfigDelivery, a *reportTestAgent, _ client.Client) {
			a.err = grpcstatus.Error(codes.Unavailable, "connection reset")
		}, 1, func(t *testing.T, sc *api.SwitchConfig) {
			if c := configured(t, sc); !strings.Contains(c.Message, appliedReasonOutcomeUnknown) {
				t.Fatalf("Configured: %+v", c)
			}
		}},
		{"unconfirmed", func(_ *testing.T, d *SwitchConfigDelivery, a *reportTestAgent, _ client.Client) {
			d.ConfirmTimeout = 20 * time.Millisecond
			a.err = &agentclient.SwitchConfigStatusError{Code: agenterrors.CONFIRMATION_REQUIRED, Message: "confirm over a new connection"}
		}, 2, func(t *testing.T, sc *api.SwitchConfig) {
			// confirm() sent the generation again; the switch never
			// confirmed it.
			if c := configured(t, sc); c.Reason != switchConfigReasonPending || !strings.Contains(c.Message, "not confirmed") {
				t.Fatalf("Configured: %+v", c)
			}
		}},
		{"generation failed", func(_ *testing.T, _ *SwitchConfigDelivery, a *reportTestAgent, _ client.Client) {
			a.err = &agentclient.SwitchConfigStatusError{Code: 2, Message: "delete failed"}
		}, 1, func(t *testing.T, sc *api.SwitchConfig) {
			// recordAnswer's failed-generation branch: the switch answered
			// and failed the generation.
			if c := configured(t, sc); c.Reason != switchConfigReasonFailed || !strings.Contains(c.Message, "delete failed") || strings.Contains(c.Message, appliedReasonOutcomeUnknown) {
				t.Fatalf("Configured: %+v", c)
			}
		}},
		{"agent without ApplySwitchConfig", func(_ *testing.T, _ *SwitchConfigDelivery, a *reportTestAgent, _ client.Client) {
			a.err = grpcstatus.Error(codes.Unimplemented, "unknown method ApplySwitchConfig")
		}, 1, func(t *testing.T, sc *api.SwitchConfig) {
			if c := configured(t, sc); c.Reason != appliedReasonAgentUnsupported {
				t.Fatalf("Configured: %+v", c)
			}
		}},
		{"switch missing", func(t *testing.T, _ *SwitchConfigDelivery, _ *reportTestAgent, c client.Client) {
			if err := c.Delete(t.Context(), &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf"}}); err != nil {
				t.Fatal(err)
			}
		}, 0, nil},
		{"claims not listed", func(_ *testing.T, d *SwitchConfigDelivery, _ *reportTestAgent, c client.Client) {
			d.Network.APIReader = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return errors.New("list refused")
			}})
		}, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, a, c, _, _, _ := deliveryRefusalFixture(t)
			d.Ownership, a.err = true, nil
			tc.setup(t, d, a, c)
			report, err := d.deliver(t.Context(), getLeafConfig(t, c), nil, compileResult{Outcomes: map[string]compileOutcome{}})
			if err != nil {
				t.Fatal(err)
			}
			if len(a.deliveries) < tc.sends || (tc.sends == 0 && len(a.deliveries) != 0) {
				t.Fatalf("%d sends, want at least %d", len(a.deliveries), tc.sends)
			}
			sc := getLeafConfig(t, c)
			expectNotApplied(t, report, sc, "")
			if !d.sendOwnershipOnly(sc) {
				t.Fatal("the ownership is recorded as accepted")
			}
			if tc.check != nil {
				tc.check(t, sc)
			}
		})
	}
	// The same round, answered: applied.
	d, a, c, _, _, _ := deliveryRefusalFixture(t)
	d.Ownership, a.err = true, nil
	report, err := d.deliver(t.Context(), getLeafConfig(t, c), nil, compileResult{Outcomes: map[string]compileOutcome{}})
	if err != nil || !report.applied || getLeafConfig(t, c).Status.AppliedGeneration != 1 {
		t.Fatalf("an answered ownership-only round: err %v applied %t", err, report != nil && report.applied)
	}
}

// attemptedGeneration is never lowered by the manager: a refused round
// after a round whose final status write failed, or after a manager that
// stopped between the write before a send and the write of its outcome,
// keeps the generation recorded as attempted. The send before may have
// reached the switch.
func TestSwitchConfigDeliveryRefusalNeverLowersAttempted(t *testing.T) {
	t.Parallel()
	t.Run("after a failed status write", func(t *testing.T) {
		t.Parallel()
		d, a, c, sources, result, failFinal := deliveryRefusalFixture(t)
		*failFinal = true
		if _, err := deliverRound(t, d, a, c, sources, result); err == nil {
			t.Fatal("the injected status write failure was not returned")
		}
		if sc := getLeafConfig(t, c); sc.Status.AttemptedGeneration != 1 {
			t.Fatalf("the send was not recorded before it was made: %+v", sc.Status)
		}
		*failFinal = false
		report, err := deliverRound(t, d, a, c, sources, result)
		if err != nil || !report.switchletRefused {
			t.Fatalf("err %v report %+v", err, report)
		}
		sc := getLeafConfig(t, c)
		if sc.Status.AttemptedGeneration != 1 {
			t.Fatalf("a refusal lowered attemptedGeneration: %+v", sc.Status)
		}
		expectNotApplied(t, report, sc, networkReasonSwitchletRefusesPush)
	})
	t.Run("after a stop between the writes", func(t *testing.T) {
		t.Parallel()
		d, a, c, sources, result, _ := deliveryRefusalFixture(t)
		sc := getLeafConfig(t, c)
		if err := d.writeStatus(t.Context(), sc, func(st *api.SwitchConfigStatus) { recordSend(st, sc.Generation) }); err != nil {
			t.Fatal(err)
		}
		report, err := deliverRound(t, d, a, c, sources, result)
		if err != nil || !report.switchletRefused {
			t.Fatalf("err %v report %+v", err, report)
		}
		if sc = getLeafConfig(t, c); sc.Status.AttemptedGeneration != 1 {
			t.Fatalf("a refusal lowered attemptedGeneration: %+v", sc.Status)
		}
	})
}

// What was attempted stays attempted: a send of the generation that a
// non-switchlet agent answered (here with an unknown outcome), and a
// generation the switchlet recorded itself, are not taken back by a later
// refusal of the same generation.
func TestSwitchConfigDeliveryRefusalKeepsWhatWasAttempted(t *testing.T) {
	t.Parallel()
	t.Run("answered push", func(t *testing.T) {
		t.Parallel()
		d, a, c, sources, result, _ := deliveryRefusalFixture(t)
		refusal := a.err
		a.err = grpcstatus.Error(codes.Unavailable, "connection reset")
		if _, err := deliverRound(t, d, a, c, sources, result); err != nil {
			t.Fatal(err)
		}
		if sc := getLeafConfig(t, c); sc.Status.AttemptedGeneration != 1 {
			t.Fatalf("an answered send: %+v", sc.Status)
		}
		// The agent was restarted as switchlet.
		a.err = refusal
		report, err := deliverRound(t, d, a, c, sources, result)
		if err != nil || !report.switchletRefused {
			t.Fatalf("err %v report %+v", err, report)
		}
		if sc := getLeafConfig(t, c); sc.Status.AttemptedGeneration != 1 {
			t.Fatalf("a refusal took back a send that reached the switch: %+v", sc.Status)
		}
	})
	t.Run("written by the switchlet", func(t *testing.T) {
		t.Parallel()
		d, a, c, sources, result, _ := deliveryRefusalFixture(t)
		sc := getLeafConfig(t, c)
		if err := d.writeStatus(t.Context(), sc, func(st *api.SwitchConfigStatus) { st.AttemptedGeneration = sc.Generation }); err != nil {
			t.Fatal(err)
		}
		report, err := deliverRound(t, d, a, c, sources, result)
		if err != nil || !report.switchletRefused {
			t.Fatalf("err %v report %+v", err, report)
		}
		if sc := getLeafConfig(t, c); sc.Status.AttemptedGeneration != 1 {
			t.Fatalf("a refusal took back what the switchlet recorded: %+v", sc.Status)
		}
	})
}
