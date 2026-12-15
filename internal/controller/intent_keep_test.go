// SPDX-License-Identifier: Apache-2.0

package controller

// An External that is Pending because its VPC's status records no SwitchVRF
// on its switch keeps its products as they are, and its status keeps their
// records. A cache that has not seen the products yet must not drop them:
// they would then be neither recorded nor announced (status.creating was
// cleared when they were recorded), and once the desired spec differs they
// would freeze the switch, or refuse the External its own port.

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

var _ = Describe("Intent keep path: External Pending on a lagging cache", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	It("keeps its recorded products while Pending and records them again after the VPC recovers", func() {
		const sw = "zzr1-leaf"
		manage := api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
		mk := func(cl client.Client) *IntentCompiler {
			c := &IntentCompiler{Client: cl, APIReader: k8sClient, VLANMin: 3810, VLANMax: 3819, VNIMin: 7803810, VNIMax: 7803819, RouteTargetASN: 65000,
				ProductPolicy: NewProductPolicyState("")}
			Expect(c.Validate()).To(Succeed())
			return c
		}
		c := mk(k8sClient)
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: map[string]string{"zzr1-a": "y"}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"},
			Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage, Name: "vtep", SourceAddress: "10.255.251.1", EVPNNVO: "nvo"}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchBGP{ObjectMeta: metav1.ObjectMeta{Name: sw + "-bgp"}, Spec: api.SwitchBGPSpec{NetworkResourceSpec: manage, LocalASN: 65100, RouterID: "10.253.251.1"}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "zzr1-a"},
			Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{"zzr1-a": "y"}}}})).To(Succeed())
		reconcileVPC := func() {
			GinkgoHelper()
			_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzr1-a"}})
			Expect(err).NotTo(HaveOccurred())
		}
		reconcileExternal := func(cc *IntentCompiler) {
			GinkgoHelper()
			_, err := (&ExternalReconciler{cc}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzr1-e"}})
			Expect(err).NotTo(HaveOccurred())
		}
		reconcileVPC()
		Expect(k8sClient.Create(ctx, &api.External{ObjectMeta: metav1.ObjectMeta{Name: "zzr1-e"}, Spec: api.ExternalSpec{VPC: "zzr1-a", Switch: sw, InterfaceName: "Ethernet9",
			Address: "192.0.2.50/31", Peer: api.ExternalPeer{Address: "192.0.2.51", ASN: 64999}}})).To(Succeed())
		reconcileExternal(c)
		ext := &api.External{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zzr1-e"}, ext)).To(Succeed())
		Expect(ext.Status.DeviceObjects).To(HaveLen(3))
		hidden := map[types.UID]bool{}
		for _, d := range ext.Status.DeviceObjects {
			hidden[d.UID] = true
		}

		By("the VPC's status write after a create failed: its SwitchVRF is announced, not recorded (the state status.creating exists for)")
		vpc := &api.VPC{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zzr1-a"}, vpc)).To(Succeed())
		var vrf api.IntentDeviceObject
		for _, d := range vpc.Status.DeviceObjects {
			if d.Switch == sw {
				vrf = d
			}
		}
		Expect(vrf.Name).NotTo(BeEmpty())
		vpc.Status.DeviceObjects = nil
		vpc.Status.Creating = []api.IntentCreation{{Kind: "SwitchVRF", Switch: sw, Name: vrf.Name}}
		Expect(k8sClient.Status().Update(ctx, vpc)).To(Succeed())

		By("the External runs on the VPC event, on a cache that has not delivered its products' creates yet")
		w, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		reconcileExternal(mk(laggingCache(w, hidden)))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zzr1-e"}, ext)).To(Succeed())
		GinkgoWriter.Printf("after the Pending run: deviceObjects %v creating %v\n", ext.Status.DeviceObjects, ext.Status.Creating)

		By("the tenant changes its import prefixes; the VPC recovers")
		ext.Spec.ImportPrefixes = []api.NetworkPrefix{"0.0.0.0/0"}
		Expect(k8sClient.Update(ctx, ext)).To(Succeed())
		reconcileVPC()
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zzr1-a"}, vpc)).To(Succeed())
		Expect(vpcRecordsVRF(vpc, sw)).To(BeTrue())
		for range 3 {
			reconcileExternal(c)
		}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zzr1-e"}, ext)).To(Succeed())
		cond := meta.FindStatusCondition(ext.Status.Conditions, api.IntentConditionCompiled)
		for uid := range hidden {
			Expect(ext.Status.DeviceObjects).To(ContainElement(HaveField("UID", uid)),
				"the External's own product %s is no longer recorded nor announced; switch %s is frozen for it (with the policy nobody but the manager may delete it): Compiled %v", uid, sw, cond)
		}
	})
})
