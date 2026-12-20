// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// releaseFaultClient fails the next failVLANUpdates SwitchVLAN updates, and,
// when failStatusAfterRelease is set, the first Subnet status update after a
// SwitchVLAN update succeeded.
type releaseFaultClient struct {
	client.Client
	failVLANUpdates        atomic.Int32
	failStatusAfterRelease atomic.Bool
	released               atomic.Bool
}

func (c *releaseFaultClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, ok := obj.(*api.SwitchVLAN); ok {
		if c.failVLANUpdates.Load() > 0 {
			c.failVLANUpdates.Add(-1)
			return errors.New("injected SwitchVLAN update failure")
		}
		if err := c.Client.Update(ctx, obj, opts...); err != nil {
			return err
		}
		c.released.Store(true)
		return nil
	}
	return c.Client.Update(ctx, obj, opts...)
}

func (c *releaseFaultClient) Status() client.SubResourceWriter {
	return &releaseFaultStatus{SubResourceWriter: c.Client.Status(), c: c}
}

type releaseFaultStatus struct {
	client.SubResourceWriter
	c *releaseFaultClient
}

func (s *releaseFaultStatus) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if _, ok := obj.(*api.Subnet); ok && s.c.released.Load() && s.c.failStatusAfterRelease.CompareAndSwap(true, false) {
		return errors.New("injected Subnet status update failure")
	}
	return s.SubResourceWriter.Update(ctx, obj, opts...)
}

var _ = Describe("Intent release records", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	It("records a release before it happens, so that a failed status write never loses it", func() {
		const sw = "wal-leaf"
		labels := map[string]string{"intent-test": "wal"}
		manage := api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: labels}})).To(Succeed())
		for _, obj := range []client.Object{
			&api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"}, Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage, Name: "vtep", SourceAddress: "10.255.10.1", EVPNNVO: "nvo"}},
			&api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "wal-a"}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: labels}}},
			&api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "wal-1"}, Spec: api.SubnetSpec{VPC: "wal-a", Prefix: "10.50.1.0/24", Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet0"}}}},
		} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}
		compilerWith := func(cl client.Client) *IntentCompiler {
			c := &IntentCompiler{Client: cl, APIReader: k8sClient, VLANMin: 3560, VLANMax: 3569, VNIMin: 7360000, VNIMax: 7360009, RouteTargetASN: 65000}
			Expect(c.Validate()).To(Succeed())
			return c
		}
		c := compilerWith(k8sClient)
		reconcile := func(c *IntentCompiler) error {
			_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "wal-1"}})
			return err
		}
		_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "wal-a"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(reconcile(c)).To(Succeed())
		Expect(reconcile(c)).To(Succeed())
		name := intentObjectName("subnet", "wal-1", sw)
		subnet := &api.Subnet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "wal-1"}, subnet)).To(Succeed())
		vlan := func() *api.SwitchVLAN {
			GinkgoHelper()
			v := &api.SwitchVLAN{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, v)).To(Succeed())
			return v
		}
		records := func() []api.SubnetReleasedVLAN {
			GinkgoHelper()
			s := &api.Subnet{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "wal-1"}, s)).To(Succeed())
			return s.Status.ReleasedVLANs
		}
		setLabels := func(l map[string]string) {
			GinkgoHelper()
			s := &api.Switch{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: sw}, s)).To(Succeed())
			s.Labels = l
			Expect(k8sClient.Update(ctx, s)).To(Succeed())
		}
		original := vlan()
		Expect(metav1.GetControllerOf(original).UID).To(Equal(subnet.UID))
		members := []api.SwitchVLANMember{{InterfaceName: "Ethernet0", TaggingMode: "untagged"}}
		record := []api.SubnetReleasedVLAN{{Name: name, UID: original.UID, Switch: sw, VLANID: subnet.Status.VLANID, Members: members}}

		By("keeping the record when the status write after the release fails")
		faulty := &releaseFaultClient{Client: k8sClient}
		faulty.failStatusAfterRelease.Store(true)
		setLabels(nil)
		Expect(reconcile(compilerWith(faulty))).NotTo(Succeed(), "the injected status failure")
		Expect(metav1.GetControllerOf(vlan())).To(BeNil(), "released")
		Expect(records()).To(Equal(record))

		By("taking the SwitchVLAN back when the switch returns")
		setLabels(labels)
		Expect(reconcile(c)).To(Succeed())
		back := vlan()
		Expect(back.UID).To(Equal(original.UID))
		Expect(metav1.GetControllerOf(back)).NotTo(BeNil())
		Expect(metav1.GetControllerOf(back).UID).To(Equal(subnet.UID))
		Expect(records()).To(BeEmpty())

		By("completing a recorded release that did not happen, on the next reconcile")
		faulty = &releaseFaultClient{Client: k8sClient}
		faulty.failVLANUpdates.Store(1)
		setLabels(nil)
		Expect(reconcile(compilerWith(faulty))).NotTo(Succeed(), "the injected SwitchVLAN failure")
		Expect(metav1.GetControllerOf(vlan())).NotTo(BeNil(), "not released yet")
		Expect(records()).To(Equal(record), "recorded before the release")
		Expect(reconcile(c)).To(Succeed())
		Expect(metav1.GetControllerOf(vlan())).To(BeNil(), "released now")
		Expect(records()).To(Equal(record))
		setLabels(labels)
		Expect(reconcile(c)).To(Succeed())
		Expect(metav1.GetControllerOf(vlan())).NotTo(BeNil())
		Expect(records()).To(BeEmpty())

		By("dropping the record of a release that never happened once the switch is back")
		faulty = &releaseFaultClient{Client: k8sClient}
		faulty.failVLANUpdates.Store(1)
		setLabels(nil)
		Expect(reconcile(compilerWith(faulty))).NotTo(Succeed())
		Expect(records()).To(Equal(record))
		setLabels(labels)
		Expect(reconcile(c)).To(Succeed())
		Expect(metav1.GetControllerOf(vlan()).UID).To(Equal(subnet.UID))
		Expect(records()).To(BeEmpty())

		By("never taking over another object under the name of a recorded release that never happened")
		faulty = &releaseFaultClient{Client: k8sClient}
		faulty.failVLANUpdates.Store(1)
		setLabels(nil)
		Expect(reconcile(compilerWith(faulty))).NotTo(Succeed())
		Expect(records()).To(Equal(record))
		Expect(k8sClient.Delete(ctx, vlan())).To(Succeed())
		// The finalizer holds the deletion until the compiler has recorded
		// the members, which then hold the ports.
		Expect(reconcile(c)).To(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &api.SwitchVLAN{}))).To(BeTrue())
		forged := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{IntentReleasedByAnnotation: releasedBy(intentKindSubnet, subnet)}},
			Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: subnet.Status.VLANID, ManagementPolicy: api.VLANManagementPolicyObserve, Members: members}}
		Expect(k8sClient.Create(ctx, forged)).To(Succeed())
		setLabels(labels)
		Expect(reconcile(c)).To(Succeed())
		Expect(metav1.GetControllerOf(vlan())).To(BeNil(), "never adopted")
		s := &api.Subnet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "wal-1"}, s)).To(Succeed())
		Expect(meta.FindStatusCondition(s.Status.Conditions, api.IntentConditionCompiled)).To(HaveField("Reason", intentReasonConflict))
		Expect(s.Status.ReleasedVLANs).To(BeEmpty(), "the record names another UID and is dropped")
	})
})
