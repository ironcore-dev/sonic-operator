// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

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
)

// pauseTestAgent models the agent's transaction engine for one switch: a
// new generation is applied and awaits confirmation; the same entries sent
// again confirm it; a confirm-only send confirms only the transaction in
// flight it contains, and is answered NOT_IN_FLIGHT, with nothing written,
// otherwise. It reports confirm-only support, as every agent with the
// transaction engine does.
type pauseTestAgent struct {
	*networkTestAgent
	sent     []agent.SwitchConfigDelivery
	inflight *agent.SwitchConfigDelivery
	// tooEarly answers every confirmation CONFIRMATION_REQUIRED, as an
	// agent does before its confirm window opens, so that the round ends
	// with the generation still in flight.
	tooEarly       bool
	applied, saved map[string]bool
}

func newPauseTestAgent() *pauseTestAgent {
	return &pauseTestAgent{networkTestAgent: &networkTestAgent{}, applied: map[string]bool{}, saved: map[string]bool{}}
}

func (a *pauseTestAgent) Close() error { return nil }

func (a *pauseTestAgent) GetNetworkResource(_ context.Context, r *agent.NetworkRequest) (*agent.NetworkResult, error) {
	if !a.applied[r.OwnerID] {
		return &agent.NetworkResult{Observed: json.RawMessage(`{"present":false}`)}, nil
	}
	return &agent.NetworkResult{Exists: true, ConfigurationVerified: true, RuntimeVerified: true, PersistenceVerified: a.saved[r.OwnerID] && a.inflight == nil, Observed: json.RawMessage(`{}`)}, nil
}

func (a *pauseTestAgent) ApplySwitchConfig(ctx context.Context, d *agent.SwitchConfigDelivery) ([]agent.SwitchConfigEntryResult, error) {
	out, _, err := a.ApplySwitchConfigReport(ctx, d)
	return out, err
}

func (a *pauseTestAgent) results(d *agent.SwitchConfigDelivery, code uint32) []agent.SwitchConfigEntryResult {
	out := make([]agent.SwitchConfigEntryResult, 0, len(d.Entries))
	for _, e := range d.Entries {
		r, _ := a.GetNetworkResource(context.Background(), e.Network)
		out = append(out, agent.SwitchConfigEntryResult{Source: e.Source, Attempted: code != agenterrors.NOT_IN_FLIGHT, Status: &agent.Status{Code: code}, Network: r})
	}
	return out
}

// contains reports whether d carries every entry of the transaction in
// flight unchanged.
func (a *pauseTestAgent) contains(d *agent.SwitchConfigDelivery) bool {
	if a.inflight == nil || d.SwitchConfigUID != a.inflight.SwitchConfigUID || d.Generation != a.inflight.Generation {
		return false
	}
	for _, want := range a.inflight.Entries {
		if !slices.ContainsFunc(d.Entries, func(e agent.SwitchConfigEntry) bool { return reflect.DeepEqual(e, want) }) {
			return false
		}
	}
	return true
}

func (a *pauseTestAgent) ApplySwitchConfigReport(_ context.Context, d *agent.SwitchConfigDelivery) ([]agent.SwitchConfigEntryResult, *agent.SwitchConfigReport, error) {
	a.sent = append(a.sent, *d)
	report := &agent.SwitchConfigReport{Transactional: true, ConfirmOnlySupported: true}
	awaiting := &agentclient.SwitchConfigStatusError{Code: agenterrors.CONFIRMATION_REQUIRED, Message: "confirm over a new connection"}
	if a.contains(d) {
		if a.tooEarly {
			return a.results(d, agenterrors.CONFIRMATION_REQUIRED), report, awaiting
		}
		for _, e := range a.inflight.Entries {
			a.saved[e.Network.OwnerID] = true
		}
		a.inflight = nil
		return a.results(d, 0), report, nil
	}
	if d.ConfirmOnly {
		return a.results(d, agenterrors.NOT_IN_FLIGHT), report, &agentclient.SwitchConfigStatusError{Code: agenterrors.NOT_IN_FLIGHT, Message: "not in flight"}
	}
	for _, e := range d.Entries {
		a.applied[e.Network.OwnerID] = true
	}
	inflight := *d
	a.inflight = &inflight
	return a.results(d, agenterrors.CONFIRMATION_REQUIRED), report, awaiting
}

// rollBack plays the switch's watchdog rolling back the transaction in
// flight at its deadline.
func (a *pauseTestAgent) rollBack() {
	if a.inflight == nil {
		return
	}
	for _, e := range a.inflight.Entries {
		if !a.saved[e.Network.OwnerID] {
			a.applied[e.Network.OwnerID] = false
		}
	}
	a.inflight = nil
}

func setPaused(name string, paused bool) {
	GinkgoHelper()
	sw := &api.Switch{}
	Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, sw)).To(Succeed())
	sw.Spec.Paused, sw.Spec.PauseReason = paused, ""
	if paused {
		sw.Spec.PauseReason = "CHG-7"
	}
	Expect(k8sClient.Update(ctx, sw)).To(Succeed())
}

var _ = Describe("Switch pause", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	setup := func(name, host string) (*pauseTestAgent, *SwitchConfigReconciler) {
		GinkgoHelper()
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{Management: api.Management{Host: host, Port: "50051"}}}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		a := newPauseTestAgent()
		r := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, Delivery: &SwitchConfigDelivery{
			ConfirmInterval: time.Millisecond, ConfirmTimeout: 500 * time.Millisecond,
			Network: NetworkReconciler{Client: k8sClient, APIReader: k8sClient, AllowNetworkConfig: true,
				NewAgentClient: func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
					return a, nil
				}},
		}}
		return a, r
	}
	addVRF := func(sw, vrf string) *api.SwitchVRF {
		GinkgoHelper()
		obj := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: sw + "-" + strings.ToLower(vrf)}, Spec: api.SwitchVRFSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage},
			Name:                vrf,
		}}
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		return obj
	}
	reconcile := func(r *SwitchConfigReconciler, name string) {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(err).NotTo(HaveOccurred())
	}
	// settle reconciles until the switch applied its current generation;
	// how many rounds that takes depends on how long the confirmations
	// take on a loaded machine.
	settle := func(r *SwitchConfigReconciler, name string) {
		GinkgoHelper()
		for range 10 {
			reconcile(r, name)
			sc := &api.SwitchConfig{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, sc)).To(Succeed())
			if sc.Generation > 0 && sc.Status.AppliedGeneration == sc.Generation {
				return
			}
		}
	}
	switchConfig := func(name string) *api.SwitchConfig {
		GinkgoHelper()
		sc := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, sc)).To(Succeed())
		return sc
	}
	condition := func(obj client.Object, typ string) *metav1.Condition {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		return meta.FindStatusCondition(*compileSourceConditions(obj), typ)
	}
	compiled := func(name string) *metav1.Condition {
		GinkgoHelper()
		sw := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, sw)).To(Succeed())
		return meta.FindStatusCondition(sw.Status.Conditions, ConditionCompiled)
	}

	It("sends nothing new to a paused switch, and the held generation exactly once after the resume", func() {
		const name = "pause-leaf-a"
		a, r := setup(name, "198.51.100.241")
		vrf := addVRF(name, "VrfA")

		By("writing a generation, binding its object, and pausing before it is sent")
		reconcile(r, name) // binds target, request and finalizer; nothing is sent
		Expect(a.sent).To(BeEmpty())
		sc := switchConfig(name)
		Expect(sc.Status.AttemptedGeneration).To(BeZero())
		setPaused(name, true)

		By("not sending the written generation while paused")
		reconcile(r, name)
		reconcile(r, name)
		Expect(a.sent).To(BeEmpty(), "a generation reached a paused switch")
		sc = switchConfig(name)
		Expect(sc.Status.AttemptedGeneration).To(BeZero(), "nothing was sent, so nothing was attempted")
		configured := meta.FindStatusCondition(sc.Status.Conditions, api.SwitchConfigConditionConfigured)
		Expect(configured).NotTo(BeNil())
		Expect(configured.Reason).To(Equal(api.SwitchReasonPaused))
		Expect(configured.Message).To(ContainSubstring("spec.paused"))
		applied := condition(vrf, ConditionApplied)
		Expect(applied.Status).To(Equal(metav1.ConditionUnknown))
		Expect(applied.Reason).To(Equal(api.SwitchReasonPaused))
		Expect(applied.Message).To(ContainSubstring("CHG-7"))

		By("holding a change as well: the compiler writes no new generation")
		addVRF(name, "VrfB")
		reconcile(r, name)
		Expect(switchConfig(name).Generation).To(Equal(sc.Generation))
		Expect(switchConfig(name).Spec.VRFs).To(HaveLen(1))
		c := compiled(name)
		Expect(c.Reason).To(Equal(api.SwitchReasonPaused))
		Expect(c.Message).To(ContainSubstring("keeps generation"))
		Expect(a.sent).To(BeEmpty())

		By("writing and sending the held change once after the resume")
		setPaused(name, false)
		settle(r, name)
		sc = switchConfig(name)
		Expect(sc.Spec.VRFs).To(HaveLen(2))
		Expect(sc.Status.AppliedGeneration).To(Equal(sc.Generation))
		// The generation written before the pause was superseded by the held
		// change and never sent; each object of the newest generation
		// started exactly one transaction.
		starts := map[string]int{}
		for _, d := range a.sent {
			if d.ConfirmOnly {
				continue
			}
			Expect(d.Generation).To(Equal(sc.Generation), "a generation other than the newest was sent")
			for _, e := range d.Entries {
				starts[e.Source]++
			}
		}
		Expect(starts).To(Equal(map[string]int{sourceID("VRF", vrf.Name): 1, sourceID("VRF", name+"-vrfb"): 1}))
		Expect(compiled(name).Reason).To(Equal(compiledReasonCompiled))
	})

	It("still confirms a generation the switch applied before the pause, confirm-only and unchanged", func() {
		const name = "pause-leaf-b"
		a, r := setup(name, "198.51.100.242")
		addVRF(name, "VrfA")
		reconcile(r, name) // binds

		By("sending the generation; the round ends before the switch accepts the confirmation")
		a.tooEarly = true
		reconcile(r, name)
		Expect(a.inflight).NotTo(BeNil())
		first := a.sent[0]
		Expect(first.ConfirmOnly).To(BeFalse())

		By("pausing while the generation is in flight")
		setPaused(name, true)
		a.tooEarly = false
		sent := len(a.sent)
		reconcile(r, name)
		Expect(a.inflight).To(BeNil(), "the in-flight generation was not confirmed while paused")
		Expect(a.sent).To(HaveLen(sent + 1))
		confirm := a.sent[sent]
		Expect(confirm.ConfirmOnly).To(BeTrue(), "a paused switch only gets confirm-only sends")
		Expect(confirm.Generation).To(Equal(first.Generation))
		Expect(confirm.Entries).To(Equal(first.Entries))
		sc := switchConfig(name)
		Expect(sc.Status.AppliedGeneration).To(Equal(sc.Generation))

		By("sending nothing more while paused")
		reconcile(r, name)
		Expect(a.sent).To(HaveLen(sent + 1))
	})

	It("never starts a new transaction while paused when the confirmation is gone", func() {
		const name = "pause-leaf-c"
		a, r := setup(name, "198.51.100.243")
		addVRF(name, "VrfA")
		reconcile(r, name)
		a.tooEarly = true
		reconcile(r, name)
		Expect(a.inflight).NotTo(BeNil())
		setPaused(name, true)

		By("a restarted manager, which no longer knows the delivery in flight, sends nothing")
		restarted := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, Delivery: &SwitchConfigDelivery{
			ConfirmInterval: time.Millisecond, ConfirmTimeout: 500 * time.Millisecond, Network: r.Delivery.Network,
		}}
		sent := len(a.sent)
		reconcile(restarted, name)
		Expect(a.sent).To(HaveLen(sent), "an unknown in-flight generation is not sent again while paused")

		By("the switch rolls the generation back at its deadline; nothing is sent while paused")
		a.rollBack()
		a.tooEarly = false
		reconcile(r, name) // the original manager still remembers it: confirm-only
		Expect(a.sent).To(HaveLen(sent + 1))
		Expect(a.sent[sent].ConfirmOnly).To(BeTrue())
		Expect(a.applied).NotTo(ContainElement(true), "the confirm-only send started a transaction")

		By("sending the generation again after the resume")
		setPaused(name, false)
		settle(r, name)
		sc := switchConfig(name)
		Expect(sc.Status.AppliedGeneration).To(Equal(sc.Generation))
	})

	It("keeps a deleted object's configuration on a paused switch until the resume", func() {
		const name = "pause-leaf-d"
		a, r := setup(name, "198.51.100.244")
		r.Delivery.Ownership = true
		addVRF(name, "VrfA")
		gone := addVRF(name, "VrfB")
		settle(r, name)
		sc := switchConfig(name)
		Expect(sc.Status.AppliedGeneration).To(Equal(sc.Generation))
		setPaused(name, true)

		By("holding the generation that drops the deleted object's claim")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gone), gone)).To(Succeed())
		gone.Finalizers = nil
		Expect(k8sClient.Update(ctx, gone)).To(Succeed())
		Expect(k8sClient.Delete(ctx, gone)).To(Succeed())
		sent := len(a.sent)
		reconcile(r, name)
		reconcile(r, name)
		Expect(a.sent).To(HaveLen(sent), "the delete reached a paused switch")
		Expect(switchConfig(name).Generation).To(Equal(sc.Generation))
		Expect(compiled(name).Reason).To(Equal(api.SwitchReasonPaused))

		By("sending the drop once after the resume")
		setPaused(name, false)
		settle(r, name)
		after := switchConfig(name)
		Expect(after.Generation).To(BeNumerically(">", sc.Generation))
		Expect(after.Spec.VRFs).To(HaveLen(1))
		Expect(after.Status.AppliedGeneration).To(Equal(after.Generation))
		Expect(a.sent[len(a.sent)-1].Ownership.Claims).NotTo(ContainElement(agent.ClaimID("VRF", string(gone.UID))))
	})

	It("halts a staged rollout at the deadline on a released switch that stays paused", func() {
		const fabric = "pause-fabric"
		names := []string{"pause-roll-a", "pause-roll-b"}
		now := time.Now().Add(time.Hour)
		Expect(k8sClient.Create(ctx, &api.Fabric{ObjectMeta: metav1.ObjectMeta{Name: fabric}, Spec: api.FabricSpec{Rollout: &api.FabricRollout{BatchSize: 2, ProgressDeadlineSeconds: 60}}})).To(Succeed())
		compiler := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, StagedRollout: true}
		rollout := &FabricRolloutReconciler{Client: k8sClient, Now: func() time.Time { return now }}
		step := func() *api.FabricRolloutStatus {
			GinkgoHelper()
			_, err := rollout.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: fabric}})
			Expect(err).NotTo(HaveOccurred())
			f := &api.Fabric{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: fabric}, f)).To(Succeed())
			return f.Status.Rollout
		}
		apply := func(name string) {
			GinkgoHelper()
			sc := switchConfig(name)
			sc.Status.AttemptedGeneration, sc.Status.AppliedGeneration = sc.Generation, sc.Generation
			for _, t := range []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
				meta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{Type: t, Status: metav1.ConditionTrue, Reason: "Applied", ObservedGeneration: sc.Generation})
			}
			Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
		}
		for _, n := range names {
			Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: n, Labels: map[string]string{api.FabricLabel: fabric}}})).To(Succeed())
			addVRF(n, "VrfA")
			reconcile(compiler, n)
			apply(n)
		}
		step()
		setPaused(names[0], true)
		for _, n := range names {
			addVRF(n, "VrfB")
			reconcile(compiler, n)
		}
		before := switchConfig(names[0]).Generation

		By("releasing both switches; the paused one keeps its revision pending")
		st := step()
		Expect(releaseNames(st.Batch)).To(ConsistOf(names[0], names[1]))
		for _, n := range names {
			reconcile(compiler, n)
		}
		Expect(switchConfig(names[0]).Generation).To(Equal(before), "the compiler wrote a released revision for a paused switch")
		sw := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: names[0]}, sw)).To(Succeed())
		Expect(sw.Status.PendingSwitchConfig).NotTo(BeNil(), "the held revision must stay pending for the rollout")
		Expect(meta.FindStatusCondition(sw.Status.Conditions, ConditionCompiled).Reason).To(Equal(api.SwitchReasonPaused))
		apply(names[1])
		st = step()
		Expect(st.Message).To(ContainSubstring("paused by spec.paused"))

		By("halting at the progress deadline, naming the paused switch")
		now = now.Add(2 * time.Minute)
		st = step()
		Expect(st.Phase).To(Equal(api.FabricRolloutPaused))
		Expect(st.Reason).To(Equal(api.FabricRolloutReasonDeadlineExceeded))
		Expect(st.Stalled).To(ContainElement(names[0]))
		Expect(st.Message).To(ContainSubstring("Paused by spec.paused: " + names[0]))

		By("writing the released revision once the switch is resumed")
		setPaused(names[0], false)
		reconcile(compiler, names[0])
		Expect(switchConfig(names[0]).Generation).To(BeNumerically(">", before))
	})
})

// A per-kind object of a paused switch keeps its recovery finalizer when it
// is deleted: recovering the recorded operation writes to the switch. It is
// recovered and released after the resume.
func TestNetworkDeletionHeldWhilePaused(t *testing.T) {
	t.Parallel()
	obj, sw, a, c, r := networkFixture(t, "VRF", `{"name":"VrfBlue"}`)
	key := client.ObjectKeyFromObject(obj)
	request := ctrl.Request{NamespacedName: key}
	if _, err := r.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	setFixturePause := func(paused bool) {
		t.Helper()
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(sw), sw); err != nil {
			t.Fatal(err)
		}
		sw.Spec.Paused = paused
		if err := c.Update(t.Context(), sw); err != nil {
			t.Fatal(err)
		}
	}
	setFixturePause(true)
	if _, err := r.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if len(a.requests) != 0 || len(a.recoveries) != 0 {
		t.Fatalf("a paused switch was written: ensure %d, recover %d", len(a.requests), len(a.recoveries))
	}
	if err := c.Get(t.Context(), key, obj); err != nil {
		t.Fatal(err)
	}
	_, status, _ := networkFields(obj)
	if ready := meta.FindStatusCondition(status.Conditions, "Ready"); ready == nil || ready.Reason != api.SwitchReasonPaused || !strings.Contains(ready.Message, "spec.paused") {
		t.Fatalf("Ready does not report the pause: %+v", ready)
	}
	if err := c.Delete(t.Context(), obj); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := r.Reconcile(t.Context(), request); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Get(t.Context(), key, obj); err != nil {
		t.Fatalf("the finalizer was dropped while the switch is paused: %v", err)
	}
	if !slices.Contains(obj.GetFinalizers(), networkRecoveryFinalizer) || len(a.recoveries) != 0 {
		t.Fatalf("finalizers %v, recoveries %d", obj.GetFinalizers(), len(a.recoveries))
	}
	_, status, _ = networkFields(obj)
	if ready := meta.FindStatusCondition(status.Conditions, "Ready"); ready == nil || ready.Reason != api.SwitchReasonPaused {
		t.Fatalf("the held deletion is not reported: %+v", ready)
	}
	setFixturePause(false)
	if _, err := r.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if len(a.recoveries) != 1 {
		t.Fatalf("recoveries after the resume: %d", len(a.recoveries))
	}
	if err := c.Get(t.Context(), key, obj); err == nil {
		t.Fatalf("the deletion did not complete after the resume: finalizers %v", obj.GetFinalizers())
	}
}

// A per-kind write that passed every check is held right before it is sent.
func TestNetworkEnsureHeldWhilePaused(t *testing.T) {
	t.Parallel()
	obj, sw, a, c, r := networkFixture(t, "VRF", `{"name":"VrfBlue"}`)
	r.RecoveryOnSwitch = true // binds without the recovery finalizer
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}
	sw.Spec.Paused = true
	if err := c.Update(t.Context(), sw); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := r.Reconcile(t.Context(), request); err != nil {
			t.Fatal(err)
		}
	}
	if len(a.requests) != 0 {
		t.Fatalf("Ensure reached a paused switch: %d", len(a.requests))
	}
	if err := c.Get(t.Context(), request.NamespacedName, obj); err != nil {
		t.Fatal(err)
	}
	_, status, _ := networkFields(obj)
	if ready := meta.FindStatusCondition(status.Conditions, "Ready"); ready == nil || ready.Reason != api.SwitchReasonPaused {
		t.Fatalf("Ready does not report the pause: %+v", ready)
	}
}

func TestPausedCondition(t *testing.T) {
	t.Parallel()
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf", Generation: 3}}
	setPausedCondition(sw)
	if len(sw.Status.Conditions) != 0 {
		t.Fatalf("a switch that was never paused got %+v", sw.Status.Conditions)
	}
	sw.Spec.Paused, sw.Spec.PauseReason = true, "CHG-9"
	setPausedCondition(sw)
	c := meta.FindStatusCondition(sw.Status.Conditions, api.SwitchConditionPaused)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != api.SwitchReasonPaused || !strings.Contains(c.Message, "CHG-9") || !strings.Contains(c.Message, "kubectl patch switch leaf") {
		t.Fatalf("Paused: %+v", c)
	}
	sw.Spec.Paused = false
	setPausedCondition(sw)
	if c := meta.FindStatusCondition(sw.Status.Conditions, api.SwitchConditionPaused); c == nil || c.Status != metav1.ConditionFalse || c.Reason != api.SwitchReasonNotPaused {
		t.Fatalf("Paused after the resume: %+v", c)
	}
}

// Pausing a switch does not fail the freshness check before a confirmation;
// any other change of the spec does.
func TestSameSwitchSpecIgnoringPause(t *testing.T) {
	t.Parallel()
	a := &api.Switch{Spec: api.SwitchSpec{Management: api.Management{Host: "192.0.2.1", Port: "50051"}}}
	b := a.DeepCopy()
	b.Spec.Paused, b.Spec.PauseReason = true, "x"
	if !sameSwitchSpecIgnoringPause(a, b) {
		t.Fatal("the pause changed the spec")
	}
	b.Spec.Management.Port = "50052"
	if sameSwitchSpecIgnoringPause(a, b) {
		t.Fatal("an endpoint change was ignored")
	}
}

// A per-kind VLAN write is held while the switch is paused, and made after
// the resume.
func TestSwitchVLANEnsureHeldWhilePaused(t *testing.T) {
	t.Parallel()
	v, a, scheme := vlanFixture(t)
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf"}, Spec: api.SwitchSpec{Paused: true}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(v).WithObjects(v, sw).Build()
	r := vlanReconciler(c, a)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(v)}
	result, err := r.Reconcile(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.writes) != 0 || result.RequeueAfter != switchPausedRetry {
		t.Fatalf("writes %v, requeue %v", a.writes, result.RequeueAfter)
	}
	got := &api.SwitchVLAN{}
	if err := c.Get(t.Context(), request.NamespacedName, got); err != nil {
		t.Fatal(err)
	}
	if ready := meta.FindStatusCondition(got.Status.Conditions, "Ready"); ready == nil || ready.Reason != api.SwitchReasonPaused || ready.Status != metav1.ConditionFalse {
		t.Fatalf("Ready does not report the pause: %+v", ready)
	}
	if got.Status.Exists == nil {
		t.Fatal("the observation of a held write was dropped")
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(sw), sw); err != nil {
		t.Fatal(err)
	}
	sw.Spec.Paused = false
	if err := c.Update(t.Context(), sw); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if len(a.writes) != 1 {
		t.Fatalf("writes after the resume: %v", a.writes)
	}
}
