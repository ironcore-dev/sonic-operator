// SPDX-License-Identifier: Apache-2.0

package controller

// A guard for the member rule of ownCreation. Without the policy, a
// device-object writer adds another VPC's port to an announced, not yet
// recorded SwitchVLAN of a Subnet; the compiler must not take it (that port
// may be in the VLAN on the switch, and the per-kind VLAN path never removes
// a member).

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

var _ = Describe("Intent write-ahead: member rule of an announced SwitchVLAN", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	It("does not take an announced SwitchVLAN that carries another VPC's port", func() {
		const sw = "zzr3-leaf"
		manage := api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
		mk := func(cl client.Client) *IntentCompiler {
			c := &IntentCompiler{Client: cl, APIReader: k8sClient, VLANMin: 3830, VLANMax: 3839, VNIMin: 7803830, VNIMax: 7803839, RouteTargetASN: 65000}
			Expect(c.Validate()).To(Succeed())
			return c
		}
		c := mk(k8sClient)
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: map[string]string{"zzr3-a": "y", "zzr3-b": "y"}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"},
			Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage, Name: "vtep", SourceAddress: "10.255.253.1", EVPNNVO: "nvo"}})).To(Succeed())
		for _, v := range []string{"zzr3-a", "zzr3-b"} {
			Expect(k8sClient.Create(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: v},
				Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{v: "y"}}}})).To(Succeed())
			_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: v}})
			Expect(err).NotTo(HaveOccurred())
		}
		By("Subnet b1 of VPC b records Ethernet5")
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "zzr3-b1"}, Spec: api.SubnetSpec{VPC: "zzr3-b", Prefix: "10.253.2.0/24",
			Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet5"}}}})).To(Succeed())
		for range 2 {
			_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzr3-b1"}})
			Expect(err).NotTo(HaveOccurred())
		}
		By("Subnet a1 of VPC a: its products are created, the status write that records them fails")
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "zzr3-a1"}, Spec: api.SubnetSpec{VPC: "zzr3-a", Prefix: "10.253.1.0/24",
			Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet1"}}}})).To(Succeed())
		w, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		_, err = (&SubnetReconciler{mk(failingRecordClient(w))}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzr3-a1"}})
		Expect(err).To(HaveOccurred())
		a1 := &api.Subnet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zzr3-a1"}, a1)).To(Succeed())
		Expect(a1.Status.Creating).NotTo(BeEmpty())
		name := subnetProductName("zzr3-a1", sw)
		v := &api.SwitchVLAN{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, v)).To(Succeed())

		By("without the policy, somebody adds VPC b's Ethernet5 to the announced SwitchVLAN")
		v.Spec.Members = append(v.Spec.Members, api.SwitchVLANMember{InterfaceName: "Ethernet5", TaggingMode: "tagged"})
		Expect(k8sClient.Update(ctx, v)).To(Succeed())
		for range 2 {
			_, _ = (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzr3-a1"}})
		}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zzr3-a1"}, a1)).To(Succeed())
		Expect(a1.Status.DeviceObjects).NotTo(ContainElement(HaveField("UID", v.UID)),
			"Subnet a1 took the SwitchVLAN that carried VPC b's Ethernet5 (the port may be in a1's VLAN on the switch, now out of sight)")
	})
})
