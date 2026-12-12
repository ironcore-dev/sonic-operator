// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

// setSwitchletDelivery sets the manager flag --enable-switchlet-delivery for
// one spec. The specs that call it are Serial.
func setSwitchletDelivery(on bool) {
	before := switchutil.SwitchletDeliveryEnabled()
	switchutil.EnableSwitchletDelivery(on)
	DeferCleanup(func() { switchutil.EnableSwitchletDelivery(before) })
}

var _ = Describe("Recovery finalizer on a switchlet switch", Serial, func() {
	// setup creates a Push switch and a SwitchPortChannel on it and lets the
	// per-kind path bind it and write it once, so the object carries the
	// recovery finalizer and the recorded request, as every object written
	// by push does.
	setup := func(name, host string) (*api.Switch, *api.SwitchPortChannel, *networkTestAgent, *NetworkReconciler, *int) {
		GinkgoHelper()
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{Management: api.Management{Host: host, Port: "50051"}}}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		pc := &api.SwitchPortChannel{ObjectMeta: metav1.ObjectMeta{Name: name + "-pc10"}, Spec: api.SwitchPortChannelSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: name}, ManagementPolicy: api.NetworkManagementPolicyManage},
			Name:                "PortChannel10",
			Members:             []string{"Ethernet0", "Ethernet4"},
		}}
		Expect(k8sClient.Create(ctx, pc)).To(Succeed())
		a := &networkTestAgent{current: &agent.NetworkResult{Observed: json.RawMessage(`{"present":false}`)}}
		dials := new(int)
		r := &NetworkReconciler{Client: k8sClient, APIReader: k8sClient, Kind: "PortChannel", AllowNetworkConfig: true,
			NewAgentClient: func(ctx context.Context, reader client.Reader, ref *corev1.LocalObjectReference, _ string) (agentclient.SwitchAgentClient, error) {
				*dials++
				current := &api.Switch{}
				if err := reader.Get(ctx, client.ObjectKey{Name: ref.Name}, current); err != nil {
					return nil, err
				}
				// As the default factory: a switchlet switch is refused.
				if switchutil.DeliveredBySwitchlet(current) {
					return switchutil.NewAgentClientForSwitch(ctx, current)
				}
				return a, nil
			}}
		reconcileNetworkObject(r, pc)
		reconcileNetworkObject(r, pc)
		Expect(a.requests).To(HaveLen(1), "written once by push")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pc), pc)).To(Succeed())
		Expect(pc.Finalizers).To(ContainElement(networkRecoveryFinalizer))
		Expect(pc.Annotations).To(HaveKey(networkRequestAnnotation))
		// The live reconcile recovers the recorded operation before each write.
		a.recoveries = nil
		return sw, pc, a, r, dials
	}
	setDelivery := func(sw *api.Switch, delivery api.ConfigDelivery) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sw), sw)).To(Succeed())
		sw.Spec.ConfigDelivery = delivery
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
	}

	It("keeps the finalizer of a deleted object without dialing, names the cause, and recovers once the switch is back on Push", func() {
		setSwitchletDelivery(true)
		sw, pc, a, r, dials := setup("slrec-leaf-a", "192.0.2.231")
		setDelivery(sw, api.ConfigDeliverySwitchlet)
		Expect(k8sClient.Delete(ctx, pc)).To(Succeed())

		By("holding the finalizer, quietly, with a condition that says how to resolve it")
		before := *dials
		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pc)})
		Expect(err).NotTo(HaveOccurred(), "the block is reported on the object, not retried as an error")
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(*dials).To(Equal(before), "the manager does not even ask for a client of a switchlet switch")
		Expect(a.recoveries).To(BeEmpty())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pc), pc)).To(Succeed())
		Expect(pc.Finalizers).To(ContainElement(networkRecoveryFinalizer), "the recorded operation may still be pending on the switch")
		Expect(pc.Annotations).To(HaveKey(networkRequestAnnotation))
		for _, t := range []string{"Ready", "Synced"} {
			c := meta.FindStatusCondition(pc.Status.Conditions, t)
			Expect(c).NotTo(BeNil())
			Expect(c.Status).To(Equal(metav1.ConditionUnknown))
			Expect(c.Reason).To(Equal(networkReasonSwitchletRecoveryPending))
			Expect(c.Message).To(And(ContainSubstring(networkRecoveryFinalizer), ContainSubstring("configDelivery"), ContainSubstring("Push"), ContainSubstring("reprovision")))
		}

		By("recovering through the agent and releasing the finalizer once the switch is delivered by push again")
		setDelivery(sw, api.ConfigDeliveryPush)
		reconcileNetworkObject(r, pc)
		Expect(a.recoveries).To(HaveLen(1))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(pc), pc))).To(BeTrue(), "the finalizer was removed and the object is gone")
	})

	It("does not recover a live object of a switchlet switch either, and keeps its finalizer", func() {
		setSwitchletDelivery(true)
		sw, pc, a, r, dials := setup("slrec-leaf-b", "192.0.2.232")
		setDelivery(sw, api.ConfigDeliverySwitchlet)
		before := *dials
		reconcileNetworkObject(r, pc)
		Expect(*dials).To(Equal(before))
		Expect(a.recoveries).To(BeEmpty())
		Expect(a.requests).To(HaveLen(1), "no write")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pc), pc)).To(Succeed())
		Expect(pc.Finalizers).To(ContainElement(networkRecoveryFinalizer))
		c := meta.FindStatusCondition(pc.Status.Conditions, "Ready")
		Expect(c).NotTo(BeNil())
		Expect(c.Reason).To(Equal(networkReasonSwitchletRecoveryPending))
	})

	It("is unchanged without --enable-switchlet-delivery: the field alone does not stop recovery", func() {
		setSwitchletDelivery(false)
		sw, pc, a, r, _ := setup("slrec-leaf-c", "192.0.2.233")
		setDelivery(sw, api.ConfigDeliverySwitchlet)
		Expect(k8sClient.Delete(ctx, pc)).To(Succeed())
		reconcileNetworkObject(r, pc)
		Expect(a.recoveries).To(HaveLen(1))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(pc), pc))).To(BeTrue())
	})
})

func reconcileNetworkObject(r *NetworkReconciler, obj client.Object) {
	GinkgoHelper()
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
	Expect(err).NotTo(HaveOccurred())
}

// An authoritative VLAN holds its ownership on the switch under the
// vlan-authority finalizer. The manager does not dial a switchlet switch to
// release it: the finalizer stays, and the object says why and how to
// release it.
func TestSwitchVLANAuthorityOnSwitchletSwitch(t *testing.T) {
	enableSwitchletDelivery(t, true)
	v, s, a, c, r := authorityFixture(t)
	acquireAuthority(t, r, v, a)
	dials := 0
	push := r.NewAgentClient
	r.NewAgentClient = func(ctx context.Context, reader client.Reader, ref *corev1.LocalObjectReference, ns string) (agentclient.SwitchAgentClient, error) {
		dials++
		current := &api.Switch{}
		if err := reader.Get(ctx, client.ObjectKey{Name: ref.Name}, current); err != nil {
			return nil, err
		}
		if switchutil.DeliveredBySwitchlet(current) {
			return switchutil.NewAgentClientForSwitch(ctx, current)
		}
		return push(ctx, reader, ref, ns)
	}
	setDelivery := func(delivery api.ConfigDelivery) {
		t.Helper()
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(s), s); err != nil {
			t.Fatal(err)
		}
		s.Spec.ConfigDelivery = delivery
		if err := c.Update(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	setDelivery(api.ConfigDeliverySwitchlet)
	if err := c.Delete(t.Context(), getAuthorityVLAN(t, c, v)); err != nil {
		t.Fatal(err)
	}
	if err := authorityReconcile(t, r, v); err != nil {
		t.Fatalf("the block is reported on the object, not retried as an error: %v", err)
	}
	got := getAuthorityVLAN(t, c, v)
	ready := meta.FindStatusCondition(got.Status.Conditions, "Ready")
	if dials != 0 || len(a.releases) != 0 || !slices.Contains(got.Finalizers, vlanAuthorityFinalizer) {
		t.Fatalf("dials %d releases %v finalizers %v", dials, a.releases, got.Finalizers)
	}
	if ready == nil || ready.Reason != vlanReasonSwitchletAuthorityPending || !strings.Contains(ready.Message, vlanAuthorityFinalizer) || !strings.Contains(ready.Message, "Push") || !strings.Contains(ready.Message, "reprovision") {
		t.Fatalf("Ready: %+v", ready)
	}

	// Back on Push, the manager releases the ownership and the finalizer.
	setDelivery(api.ConfigDeliveryPush)
	if err := authorityReconcile(t, r, v); err != nil {
		t.Fatal(err)
	}
	if len(a.releases) != 1 {
		t.Fatalf("releases %v", a.releases)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(v), &api.SwitchVLAN{}); !apierrors.IsNotFound(err) {
		t.Fatalf("finalizer not released: %v", err)
	}
}

var _ = Describe("SwitchConfig of a switchlet switch", Serial, func() {
	BeforeEach(ensureSwitchConfigNamespace)

	It("skips delivery, never dials and mirrors the generations the switchlet writes", func() {
		setSwitchletDelivery(true)
		const name = "switchlet-sc-leaf"
		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{
			Management:     api.Management{Host: "192.0.2.241", Port: "50051"},
			ConfigDelivery: api.ConfigDeliverySwitchlet,
		}}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		vrf := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: name + "-vrfa"}, Spec: api.SwitchVRFSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: name}, ManagementPolicy: api.NetworkManagementPolicyManage},
			Name:                "VrfA",
		}}
		Expect(k8sClient.Create(ctx, vrf)).To(Succeed())
		dials := 0
		r := &SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient, Delivery: &SwitchConfigDelivery{Network: NetworkReconciler{
			Client: k8sClient, APIReader: k8sClient, AllowNetworkConfig: true,
			NewAgentClient: func(context.Context, client.Reader, *corev1.LocalObjectReference, string) (agentclient.SwitchAgentClient, error) {
				dials++
				return nil, errors.New("the manager must not dial a switchlet switch")
			},
		}}}
		request := ctrl.Request{NamespacedName: client.ObjectKey{Name: name}}
		applied := func() *metav1.Condition {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vrf), vrf)).To(Succeed())
			return meta.FindStatusCondition(vrf.Status.Conditions, ConditionApplied)
		}

		By("compiling the SwitchConfig without delivering or binding anything")
		_, err := r.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(dials).To(BeZero())
		sc := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: name}, sc)).To(Succeed())
		Expect(sc.Spec.VRFs).To(HaveLen(1))
		Expect(sc.Status.AttemptedGeneration).To(BeZero(), "the manager attempted nothing")
		Expect(applied()).To(HaveField("Status", metav1.ConditionUnknown))
		Expect(vrf.Finalizers).NotTo(ContainElement(networkRecoveryFinalizer), "no recovery state on a switchlet switch")
		Expect(vrf.Annotations).NotTo(HaveKey(networkRequestAnnotation))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sw), sw)).To(Succeed())
		Expect(sw.Status.SwitchConfigGeneration).To(Equal(sc.Generation))
		Expect(sw.Status.AppliedSwitchConfigGeneration).To(BeZero())

		By("passing the status the switchlet writes, and only for a switchlet switch")
		before := sc.DeepCopy()
		sc.Status.AttemptedGeneration, sc.Status.AppliedGeneration = sc.Generation, sc.Generation
		meta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{Type: api.SwitchConfigConditionConfigured, Status: metav1.ConditionTrue, Reason: "Applied", ObservedGeneration: sc.Generation})
		Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
		changed := switchletStatusChanged(k8sClient)
		Expect(changed.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: sc})).To(BeTrue())
		Expect(changed.Update(event.UpdateEvent{ObjectOld: sc, ObjectNew: sc.DeepCopy()})).To(BeFalse(), "no status change")

		By("mirroring the applied generation into the Switch and the source objects")
		_, err = r.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(dials).To(BeZero())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sw), sw)).To(Succeed())
		Expect(sw.Status.AppliedSwitchConfigGeneration).To(Equal(sc.Generation))
		Expect(applied()).To(HaveField("Status", metav1.ConditionTrue))
		Expect(vrf.Finalizers).NotTo(ContainElement(networkRecoveryFinalizer))

		By("mirroring a generation the switchlet rolled back")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sc), sc)).To(Succeed())
		sc.Status.FailedGeneration = sc.Generation
		Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
		_, err = r.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(applied()).To(And(HaveField("Status", metav1.ConditionFalse), HaveField("Reason", appliedReasonRolledBack)))
		Expect(dials).To(BeZero())

		By("not passing status changes of a switch delivered by push")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sw), sw)).To(Succeed())
		sw.Spec.ConfigDelivery = api.ConfigDeliveryPush
		Expect(k8sClient.Update(ctx, sw)).To(Succeed())
		Expect(changed.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: sc})).To(BeFalse())
	})
})
