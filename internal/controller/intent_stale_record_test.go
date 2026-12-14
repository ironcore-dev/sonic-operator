// SPDX-License-Identifier: Apache-2.0

package controller

// A write-ahead record under a fixed name whose create failed because another
// object has that name (a cache that did not show the predecessor's released
// SwitchVLAN) is dropped once a listing from the API server shows that the
// only object at the name is not the owner's.

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

var _ = Describe("Intent write-ahead: record of a failed create", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	It("is dropped once the product exists under a generated name", func() {
		const sw = "zzr4-leaf"
		manage := api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
		mk := func(cl client.Client) *IntentCompiler {
			c := &IntentCompiler{Client: cl, APIReader: k8sClient, VLANMin: 3840, VLANMax: 3849, VNIMin: 7803840, VNIMax: 7803849, RouteTargetASN: 65000,
				ProductPolicy: NewProductPolicyState("")}
			Expect(c.Validate()).To(Succeed())
			return c
		}
		c := mk(k8sClient)
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: map[string]string{"zzr4-a": "y"}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"},
			Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage, Name: "vtep", SourceAddress: "10.255.254.1", EVPNNVO: "nvo"}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "zzr4-a"},
			Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{"zzr4-a": "y"}}}})).To(Succeed())
		_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzr4-a"}})
		Expect(err).NotTo(HaveOccurred())
		subnet := func() *api.Subnet {
			return &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "zzr4-a1"}, Spec: api.SubnetSpec{VPC: "zzr4-a", Prefix: "10.254.1.0/24",
				Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet1"}}}}
		}
		reconcile := func(cc *IntentCompiler) error {
			_, err := (&SubnetReconciler{cc}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zzr4-a1"}})
			return err
		}
		Expect(k8sClient.Create(ctx, subnet())).To(Succeed())
		for range 2 {
			Expect(reconcile(c)).To(Succeed())
		}
		By("the tenant deletes the Subnet: its SwitchVLAN with Ethernet1 is released under the product name")
		s := &api.Subnet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zzr4-a1"}, s)).To(Succeed())
		Expect(k8sClient.Delete(ctx, s)).To(Succeed())
		Expect(reconcile(c)).To(Succeed())
		name := subnetProductName("zzr4-a1", sw)
		released := &api.SwitchVLAN{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, released)).To(Succeed())
		Expect(released.Annotations).To(HaveKey(IntentReleasedByAnnotation))
		Eventually(func() error { return k8sClient.Get(ctx, client.ObjectKey{Name: "zzr4-a1"}, &api.Subnet{}) }).ShouldNot(Succeed())

		By("the tenant creates the Subnet again; the first run lists from a cache that has not seen the released SwitchVLAN")
		Expect(k8sClient.Create(ctx, subnet())).To(Succeed())
		w, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		Expect(reconcile(mk(laggingCache(w, map[types.UID]bool{released.UID: true})))).NotTo(Succeed(), "the create under the fixed name fails: AlreadyExists")
		for range 3 {
			Expect(reconcile(c)).To(Succeed())
		}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zzr4-a1"}, s)).To(Succeed())
		Expect(s.Status.DeviceObjects).To(ContainElement(HaveField("Kind", "SwitchVLAN")))
		Expect(s.Status.Creating).To(BeEmpty(), "a write-ahead record stays for good, matched by the predecessor's released SwitchVLAN; every run of the Subnet lists its device objects from the API server, and an object at that name naming the Subnet as controller would be taken")
	})
})
