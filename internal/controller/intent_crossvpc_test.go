// SPDX-License-Identifier: Apache-2.0

package controller

// A direct isolation check: a tagged port of one VPC is never given to
// another VPC's Subnet (it fails when the cross-VPC checks of
// portUse.conflict are removed).

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

var _ = Describe("Intent cross-VPC ports", func() {
	BeforeEach(ensureSwitchConfigNamespace)
	It("never records a tagged port of VPC a for VPC b", func() {
		const sw = "zzm-leaf"
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: map[string]string{"zzm-a": "y", "zzm-b": "y"}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"},
			Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage},
				Name: "vtep", SourceAddress: "10.255.251.1", EVPNNVO: "nvo"}})).To(Succeed())
		c := &IntentCompiler{Client: k8sClient, APIReader: k8sClient, VLANMin: 3670, VLANMax: 3679, VNIMin: 7803670, VNIMax: 7803679, RouteTargetASN: 65000}
		Expect(c.Validate()).To(Succeed())
		for _, v := range []string{"zzm-a", "zzm-b"} {
			Expect(k8sClient.Create(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: v}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{v: "y"}}}})).To(Succeed())
			_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: v}})
			Expect(err).NotTo(HaveOccurred())
		}
		att := []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet1", Tagged: true}}
		for i, v := range []string{"zzm-a", "zzm-b"} {
			name := v + "1"
			Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SubnetSpec{VPC: v, Prefix: api.NetworkPrefix([]string{"10.251.1.0/24", "10.251.2.0/24"}[i]), Attachments: att}})).To(Succeed())
			for range 2 {
				_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
				Expect(err).NotTo(HaveOccurred())
			}
		}
		b := &api.Subnet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zzm-b1"}, b)).To(Succeed())
		Expect(recordedVLANMembers(b)[sw]).To(BeEmpty(), "Ethernet1 of VPC zzm-a is recorded in VPC zzm-b's VLAN")
	})
})
