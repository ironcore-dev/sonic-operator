// SPDX-License-Identifier: Apache-2.0

package controller

// A deleted Subnet that another finalizer (the tenant's own) keeps in
// Terminating is finalized once. After the release group cleaned the switch
// and deleted the released SwitchVLAN, a later event of the Subnet must not
// hold the VLAN and the port again.

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

var _ = Describe("Intent finalize: a deleted Subnet kept by another finalizer", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	It("does not hold the VLAN and port again after the release group freed them", func() {
		const sw = "zzr2-leaf"
		const keep = "tenant.example.com/keep"
		manage := api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
		c := &IntentCompiler{Client: k8sClient, APIReader: k8sClient, VLANMin: 3820, VLANMax: 3829, VNIMin: 7803820, VNIMax: 7803829, RouteTargetASN: 65000,
			ProductPolicy: NewProductPolicyState("")}
		Expect(c.Validate()).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: map[string]string{"zzr2-a": "y"}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"},
			Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage, Name: "vtep", SourceAddress: "10.255.252.1", EVPNNVO: "nvo"}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "zzr2-a"},
			Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{"zzr2-a": "y"}}}})).To(Succeed())
		_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzr2-a"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "zzr2-a1", Finalizers: []string{keep}}, Spec: api.SubnetSpec{VPC: "zzr2-a", Prefix: "10.252.1.0/24",
			Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet1"}}}})).To(Succeed())
		reconcile := func() {
			GinkgoHelper()
			_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzr2-a1"}})
			Expect(err).NotTo(HaveOccurred())
		}
		for range 2 {
			reconcile()
		}
		s := &api.Subnet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zzr2-a1"}, s)).To(Succeed())
		Expect(s.Status.DeviceObjects).NotTo(BeEmpty())
		DeferCleanup(func() {
			if k8sClient.Get(ctx, client.ObjectKey{Name: "zzr2-a1"}, s) == nil {
				s.Finalizers = nil
				_ = k8sClient.Update(ctx, s)
			}
		})

		By("the tenant deletes its Subnet; its own finalizer keeps it Terminating")
		Expect(k8sClient.Delete(ctx, s)).To(Succeed())
		reconcile()
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zzr2-a1"}, s)).To(Succeed())
		Expect(controllerutil.ContainsFinalizer(s, intentSubnetFinalizer)).To(BeFalse())
		holders := func() []string {
			GinkgoHelper()
			list := &api.SwitchVLANList{}
			Expect(k8sClient.List(ctx, list)).To(Succeed())
			var out []string
			for _, v := range list.Items {
				if v.Spec.SwitchRef.Name == sw && v.DeletionTimestamp.IsZero() {
					for _, m := range v.Spec.Members {
						if m.InterfaceName == "Ethernet1" {
							out = append(out, v.Name)
						}
					}
				}
			}
			return out
		}
		held := holders()
		Expect(held).To(HaveLen(1), "the released SwitchVLAN holds VLAN %d and Ethernet1", s.Status.VLANID)

		By("the release group removes the VLAN from the switch and deletes the released SwitchVLAN")
		Expect(k8sClient.Delete(ctx, &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: held[0]}})).To(Succeed())
		Eventually(holders).Should(BeEmpty())

		By("a later event of the Terminating Subnet (the tenant edits it)")
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zzr2-a1"}, s)).To(Succeed())
		s.Spec.Attachments = append(s.Spec.Attachments, api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet2"})
		Expect(k8sClient.Update(ctx, s)).To(Succeed())
		reconcile()
		Expect(holders()).To(BeEmpty(), "the deleted Subnet holds VLAN %d and Ethernet1 again after the release group freed them (the hold is recreated on every event of the Terminating Subnet)", s.Status.VLANID)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zzr2-a1"}, s)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(s.Status.Conditions, api.SubnetConditionFinalized)).To(BeTrue())

		By("the same with the intent compiler disabled")
		Expect(finalizing(s)).To(BeFalse())
		_, err = (&IntentDisabledSubnetReconciler{Client: k8sClient, APIReader: k8sClient}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzr2-a1"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(holders()).To(BeEmpty())
	})
})
