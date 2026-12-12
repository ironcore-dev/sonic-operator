// SPDX-License-Identifier: Apache-2.0

package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

var _ = Describe("Compile inputs of selected Subnet mappings", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	It("covers the verification of selected mappings, so that the rollout's compile check sees a change of it", func() {
		const sw = "inputs-leaf"
		labels := map[string]string{"intent-test": "inputs"}
		manage := api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
		selector := &metav1.LabelSelector{MatchLabels: map[string]string{api.IntentKindLabel: "Subnet"}}
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: labels}})).To(Succeed())
		for _, obj := range []client.Object{
			&api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"}, Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage, Name: "vtep", SourceAddress: "10.255.7.1", EVPNNVO: "nvo"}},
			&api.SwitchEVPN{ObjectMeta: metav1.ObjectMeta{Name: sw + "-evpn"}, Spec: api.SwitchEVPNSpec{NetworkResourceSpec: manage, Tunnel: "vtep", AdminState: api.AdminStateUp, MappingSelector: selector}},
			&api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "inputs-a"}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: labels}}},
			&api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "inputs-1"}, Spec: api.SubnetSpec{VPC: "inputs-a", Prefix: "10.70.1.0/24"}},
		} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}
		c := &IntentCompiler{Client: k8sClient, APIReader: k8sClient, VLANMin: 3520, VLANMax: 3529, VNIMin: 7320000, VNIMax: 7320009, RouteTargetASN: 65000}
		Expect(c.Validate()).To(Succeed())
		for range 2 {
			_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "inputs-a"}})
			Expect(err).NotTo(HaveOccurred())
			_, err = (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "inputs-1"}})
			Expect(err).NotTo(HaveOccurred())
		}
		name := intentObjectName("subnet", "inputs-1", sw)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &api.SwitchVLANVNI{})).To(Succeed())

		// What the staged rollout computes, and what the compiler records.
		rollout := func() (string, bool) {
			GinkgoHelper()
			sources, err := listCompileSources(ctx, k8sClient, k8sClient, func(s string) bool { return s == sw })
			Expect(err).NotTo(HaveOccurred())
			verified := false
			for _, s := range sources[sw] {
				if s.Kind == "VLANVNI" && s.Obj.GetName() == name {
					verified = s.SubnetProduct
				}
			}
			return compileInputs(1, sources[sw]), verified
		}
		compiler := func() string {
			GinkgoHelper()
			sources, err := (&SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}).listSources(ctx, sw)
			Expect(err).NotTo(HaveOccurred())
			return compileInputs(1, sources)
		}
		before, verified := rollout()
		Expect(verified).To(BeTrue(), "the rollout verifies selected mappings like the compiler")
		Expect(compiler()).To(Equal(before))

		By("changing the digest when a label of a verified mapping changes, which selection reads and no generation records")
		m := &api.SwitchVLANVNI{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, m)).To(Succeed())
		m.Labels["tier"] = "gold"
		Expect(k8sClient.Update(ctx, m)).To(Succeed())
		labelled, _ := rollout()
		Expect(labelled).NotTo(Equal(before))
		Expect(compiler()).To(Equal(labelled))

		By("changing the digest when the Subnet's status no longer verifies the mapping")
		s := &api.Subnet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "inputs-1"}, s)).To(Succeed())
		s.Status = api.SubnetStatus{}
		Expect(k8sClient.Status().Update(ctx, s)).To(Succeed())
		lost, verified := rollout()
		Expect(verified).To(BeFalse())
		Expect(lost).NotTo(Equal(labelled))
		Expect(compiler()).To(Equal(lost))
	})

	It("recompiles a switch when a mapping's labels or owner references change", func() {
		old := &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: "m", Generation: 1, Labels: map[string]string{"a": "b"}}}
		relabelled := old.DeepCopy()
		relabelled.Labels["a"] = "c"
		reowned := old.DeepCopy()
		reowned.OwnerReferences = []metav1.OwnerReference{{Kind: "Subnet", Name: "x", UID: "u", Controller: ptrTo(true)}}
		statusOnly := old.DeepCopy()
		statusOnly.Status.Conditions = []metav1.Condition{{Type: "Compiled", Status: metav1.ConditionTrue}}
		Expect(mappingSelectionChanged.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: relabelled})).To(BeTrue())
		Expect(mappingSelectionChanged.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: reowned})).To(BeTrue())
		Expect(mappingSelectionChanged.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: statusOnly})).To(BeFalse())
	})
})

var _ = Describe("Subnet CRD detection", func() {
	It("tells whether the API server serves Subnets", func() {
		installed, err := SubnetCRDInstalled(k8sClient.RESTMapper())
		Expect(err).NotTo(HaveOccurred())
		Expect(installed).To(BeTrue())
		installed, err = SubnetCRDInstalled(meta.NewDefaultRESTMapper(nil))
		Expect(err).NotTo(HaveOccurred())
		Expect(installed).To(BeFalse(), "a manager without the intent CRDs skips what watches Subnets")
	})
})

var _ = Describe("Intent controller registration", func() {
	It("registers the intent controllers and the Subnet watches with their predicates", func() {
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:                 k8sClient.Scheme(),
			Metrics:                metricsserver.Options{BindAddress: "0"},
			HealthProbeBindAddress: "0",
			Controller:             ctrlconfig.Controller{SkipNameValidation: ptrTo(true)},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect((&IntentCompiler{Client: mgr.GetClient()}).SetupWithManager(mgr)).To(Succeed())
		Expect((&SwitchConfigReconciler{Client: mgr.GetClient(), WatchSubnets: true}).SetupWithManager(mgr)).To(Succeed())
		Expect((&IntentDisabledSubnetReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr)).To(Succeed())
	})
})
