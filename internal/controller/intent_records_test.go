// SPDX-License-Identifier: Apache-2.0

package controller

// Records of an intent object's products: they are kept while a cache lags,
// recovered with the policy's evidence, never point at somebody else's
// object, and a product never moves to another target in place. Each spec is
// small and runs the reconcilers directly; together they pin down rules that
// the property test does not exercise reliably.

import (
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

var _ = Describe("Intent records", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	manage := func(sw string) api.NetworkResourceSpec {
		return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
	}
	compilerOn := func(cl client.Client, vlanMin uint32, policy *ProductPolicyState) *IntentCompiler {
		GinkgoHelper()
		c := &IntentCompiler{Client: cl, APIReader: k8sClient, VLANMin: vlanMin, VLANMax: vlanMin + 9, VNIMin: 7900000 + vlanMin, VNIMax: 7900009 + vlanMin, RouteTargetASN: 65000,
			ProductPolicy: policy}
		Expect(c.Validate()).To(Succeed())
		return c
	}
	withWatch := func() client.WithWatch {
		GinkgoHelper()
		w, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		return w
	}
	// fabric creates a switch selected by the VPCs, with a tunnel and an
	// underlay SwitchBGP, and compiles the VPCs.
	fabric := func(c *IntentCompiler, sw, ip string, vpcs ...string) {
		GinkgoHelper()
		labels := map[string]string{}
		for _, v := range vpcs {
			labels[v] = "y"
		}
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: labels}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"},
			Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage(sw), Name: "vtep", SourceAddress: api.RedundancyIPv4(ip), EVPNNVO: "nvo"}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchBGP{ObjectMeta: metav1.ObjectMeta{Name: sw + "-bgp"}, Spec: api.SwitchBGPSpec{NetworkResourceSpec: manage(sw), LocalASN: 65100, RouterID: ip}})).To(Succeed())
		for _, v := range vpcs {
			Expect(k8sClient.Create(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: v}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{v: "y"}}}})).To(Succeed())
			_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: v}})
			Expect(err).NotTo(HaveOccurred())
		}
	}
	external := func(name, vpc, sw string) *api.External {
		return &api.External{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.ExternalSpec{VPC: vpc, Switch: sw, InterfaceName: "Ethernet9",
			Address: "192.0.2.80/31", Peer: api.ExternalPeer{Address: "192.0.2.81", ASN: 64999}}}
	}
	reconcileExternal := func(c *IntentCompiler, name string) error {
		_, err := (&ExternalReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		return err
	}
	reconcileSubnet := func(c *IntentCompiler, name string) error {
		_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		return err
	}
	getExternal := func(name string) *api.External {
		GinkgoHelper()
		e := &api.External{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, e)).To(Succeed())
		return e
	}
	getSubnet := func(name string) *api.Subnet {
		GinkgoHelper()
		s := &api.Subnet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, s)).To(Succeed())
		return s
	}
	uids := func(status *api.IntentStatus) []types.UID {
		var out []types.UID
		for _, d := range status.DeviceObjects {
			out = append(out, d.UID)
		}
		return out
	}
	compiledOf := func(conditions []metav1.Condition) metav1.Condition {
		GinkgoHelper()
		c := meta.FindStatusCondition(conditions, api.IntentConditionCompiled)
		Expect(c).NotTo(BeNil())
		return *c
	}

	It("keeps a Subnet's records on its keep paths when the cache does not show its products", func() {
		const sw = "rec1-leaf"
		c := compilerOn(k8sClient, 3950, nil)
		fabric(c, sw, "10.250.1.1", "rec1-a")
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "rec1-a1"}, Spec: api.SubnetSpec{VPC: "rec1-a", Prefix: "10.250.10.0/24",
			Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet1"}}}})).To(Succeed())
		for range 2 {
			Expect(reconcileSubnet(c, "rec1-a1")).To(Succeed())
		}
		s := getSubnet("rec1-a1")
		recorded := uids(&s.Status.IntentStatus)
		Expect(recorded).To(HaveLen(2))
		hidden := map[types.UID]bool{}
		for _, uid := range recorded {
			hidden[uid] = true
		}
		lagging := compilerOn(laggingCache(withWatch(), hidden), 3950, nil)

		By("a VPC without a VRF keeps the Subnet's products as they are")
		vpc := &api.VPC{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "rec1-a"}, vpc)).To(Succeed())
		vrf := vpc.Status.VRF
		vpc.Status.VRF = ""
		Expect(k8sClient.Status().Update(ctx, vpc)).To(Succeed())
		Expect(reconcileSubnet(lagging, "rec1-a1")).To(Succeed())
		s = getSubnet("rec1-a1")
		Expect(uids(&s.Status.IntentStatus)).To(ConsistOf(recorded))
		Expect(compiledOf(s.Status.Conditions).Message).To(ContainSubstring("has no VRF yet"))
		vpc.Status.VRF = vrf
		Expect(k8sClient.Status().Update(ctx, vpc)).To(Succeed())

		By("a switch without a tunnel keeps its products as they are")
		Expect(k8sClient.Delete(ctx, &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"}})).To(Succeed())
		Expect(reconcileSubnet(lagging, "rec1-a1")).To(Succeed())
		s = getSubnet("rec1-a1")
		Expect(uids(&s.Status.IntentStatus)).To(ConsistOf(recorded))
		Expect(compiledOf(s.Status.Conditions).Message).To(ContainSubstring("no managed SwitchVXLANTunnel"))
	})

	It("takes back an External's own products whose record was dropped only with the policy in force", func() {
		for i, policy := range []bool{true, false} {
			state := NewProductPolicyState("no ValidatingAdmissionPolicy labelled sonic.k8c.io/policy=intent-products is installed")
			name, sw, vpc := "rec2-e-nopolicy", "rec2-leaf-nopolicy", "rec2-nopolicy"
			if policy {
				state, name, sw, vpc = NewProductPolicyState(""), "rec2-e-policy", "rec2-leaf-policy", "rec2-policy"
			}
			c := compilerOn(k8sClient, 3960, state)
			fabric(c, sw, fmt.Sprintf("10.250.2.%d", i+1), vpc)
			Expect(k8sClient.Create(ctx, external(name, vpc, sw))).To(Succeed())
			Expect(reconcileExternal(c, name)).To(Succeed())
			e := getExternal(name)
			products := uids(&e.Status)
			Expect(products).To(HaveLen(3))

			By("the state an earlier version left: the External's status records none of its products, and announces none")
			e.Status.DeviceObjects, e.Status.Creating = nil, nil
			Expect(k8sClient.Status().Update(ctx, e)).To(Succeed())
			e = getExternal(name)
			e.Spec.ImportPrefixes = []api.NetworkPrefix{"0.0.0.0/0"} // not takeable as they are
			Expect(k8sClient.Update(ctx, e)).To(Succeed())
			Expect(reconcileExternal(c, name)).To(Succeed())
			e = getExternal(name)
			if policy {
				Expect(uids(&e.Status)).To(ConsistOf(products), "with the policy in force, only the manager can have created objects that name the External as their controller")
				Expect(compiledOf(e.Status.Conditions).Reason).NotTo(Equal(intentReasonConflict))
				peer := &api.SwitchBGPPeer{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{Name: externalProductName(name)}, peer)).To(Succeed())
				Expect(peer.Spec.ImportPrefixes).To(ConsistOf(api.NetworkPrefix("0.0.0.0/0")))
				Expect(k8sClient.Delete(ctx, e)).To(Succeed())
				continue
			}
			Expect(e.Status.DeviceObjects).To(BeEmpty(), "without the policy the objects prove nothing")
			Expect(compiledOf(e.Status.Conditions).Reason).To(Equal(intentReasonConflict))

			By("without the policy, the way out: delete the objects; the External creates them again")
			for _, obj := range []client.Object{&api.SwitchL3Interface{}, &api.SwitchBGP{}, &api.SwitchBGPPeer{}} {
				obj.SetName(externalProductName(name))
				Expect(k8sClient.Delete(ctx, obj)).To(Succeed())
			}
			for range 2 {
				Expect(reconcileExternal(c, name)).To(Succeed())
			}
			e = getExternal(name)
			Expect(e.Status.DeviceObjects).To(HaveLen(3))
			Expect(uids(&e.Status)).NotTo(ContainElement(BeElementOf(products)))
		}
	})

	It("replaces a product whose target changes instead of rewriting the target in place", func() {
		const sw = "rec3-leaf"
		c := compilerOn(k8sClient, 3970, nil)
		fabric(c, sw, "10.250.3.1", "rec3-a", "rec3-b")
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "rec3-a1"}, Spec: api.SubnetSpec{VPC: "rec3-a", Prefix: "10.250.30.0/24",
			Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet1"}}}})).To(Succeed())
		for range 2 {
			Expect(reconcileSubnet(c, "rec3-a1")).To(Succeed())
		}
		name := subnetProductName("rec3-a1", sw)
		old := &api.SwitchVLANVNI{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, old)).To(Succeed())
		By("the per-kind reconciler wrote the mapping to the switch: it keeps the object until the mapping is removed there")
		controllerutil.AddFinalizer(old, networkRecoveryFinalizer)
		Expect(k8sClient.Update(ctx, old)).To(Succeed())

		By("the administrator replaces the switch's tunnel by one of another name: the mapping's target changes")
		Expect(k8sClient.Delete(ctx, &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep2"},
			Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage(sw), Name: "vtep2", SourceAddress: "10.250.3.1", EVPNNVO: "nvo"}})).To(Succeed())
		Expect(reconcileSubnet(c, "rec3-a1")).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, old)).To(Succeed())
		Expect(string(old.Spec.Tunnel)).To(Equal("vtep"), "the target is never rewritten in place: the binding refuses it, and the old mapping would stay on the switch unseen")
		Expect(old.DeletionTimestamp.IsZero()).To(BeFalse())
		s := getSubnet("rec3-a1")
		Expect(uids(&s.Status.IntentStatus)).To(ContainElement(old.UID), "the old object stays recorded until it is gone")
		Expect(compiledOf(s.Status.Conditions).Message).To(ContainSubstring("is being replaced"))
		controllerutil.RemoveFinalizer(old, networkRecoveryFinalizer)
		Expect(k8sClient.Update(ctx, old)).To(Succeed())
		Expect(reconcileSubnet(c, "rec3-a1")).To(Succeed())
		mapping := &api.SwitchVLANVNI{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, mapping)).To(Succeed())
		Expect(mapping.UID).NotTo(Equal(old.UID))
		Expect(string(mapping.Spec.Tunnel)).To(Equal("vtep2"))
		Expect(uids(&getSubnet("rec3-a1").Status.IntentStatus)).To(ContainElement(mapping.UID))

		By("an External's routed interface whose port changed (the API keeps interfaceName immutable; the compiler does not rely on it)")
		Expect(k8sClient.Create(ctx, external("rec3-e", "rec3-a", sw))).To(Succeed())
		Expect(reconcileExternal(c, "rec3-e")).To(Succeed())
		l3 := &api.SwitchL3Interface{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: externalProductName("rec3-e")}, l3)).To(Succeed())
		controllerutil.AddFinalizer(l3, networkRecoveryFinalizer)
		Expect(k8sClient.Update(ctx, l3)).To(Succeed())
		e := getExternal("rec3-e")
		owner := intentOwner{kind: intentKindExternal, obj: e, status: e.Status.DeepCopy()}
		moved := c.newProduct(owner, "L3Interface", sw, l3.Name)
		moved.object.(*api.SwitchL3Interface).Spec = *l3.Spec.DeepCopy()
		moved.object.(*api.SwitchL3Interface).Spec.Name = "Ethernet10"
		results, _, problems, err := c.writeProducts(withReconcileReads(ctx), owner, []string{"L3Interface"}, []intentProduct{moved}, nil)
		Expect(err).NotTo(HaveOccurred())
		replacing := false
		for _, p := range problems {
			replacing = replacing || strings.Contains(p.message, "is being replaced")
		}
		Expect(replacing).To(BeTrue())
		held := false
		for _, r := range results {
			held = held || (r.held != nil && r.held.GetUID() == l3.UID)
		}
		Expect(held).To(BeTrue(), "the old interface stays recorded until it is gone")
		got := &api.SwitchL3Interface{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: l3.Name}, got)).To(Succeed())
		Expect(got.Spec.Name).To(Equal("Ethernet9"))
		By("another VPC's Subnet does not get Ethernet9 while the old interface exists")
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "rec3-b1"}, Spec: api.SubnetSpec{VPC: "rec3-b", Prefix: "10.250.31.0/24",
			Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet9", Tagged: true}}}})).To(Succeed())
		for range 2 {
			Expect(reconcileSubnet(c, "rec3-b1")).To(Succeed())
		}
		Expect(recordedVLANMembers(getSubnet("rec3-b1"))[sw]).To(BeEmpty())
		controllerutil.RemoveFinalizer(got, networkRecoveryFinalizer)
		Expect(k8sClient.Update(ctx, got)).To(Succeed())
	})

	It("holds an announced SwitchVLAN of a deleted Subnet with its recorded members in one placeholder", func() {
		const sw = "rec4-leaf"
		c := compilerOn(k8sClient, 3980, nil)
		fabric(c, sw, "10.250.4.1", "rec4-a")
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "rec4-a1", Finalizers: []string{"tenant.example.com/keep"}}, Spec: api.SubnetSpec{VPC: "rec4-a", Prefix: "10.250.40.0/24",
			Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet1"}}}})).To(Succeed())
		for range 2 {
			Expect(reconcileSubnet(c, "rec4-a1")).To(Succeed())
		}
		By("the status write that recorded the SwitchVLAN failed: it is announced, not recorded; its members are")
		s := getSubnet("rec4-a1")
		name := subnetProductName("rec4-a1", sw)
		var kept []api.IntentDeviceObject
		for _, d := range s.Status.DeviceObjects {
			if d.Kind != "SwitchVLAN" {
				kept = append(kept, d)
			}
		}
		s.Status.DeviceObjects = kept
		s.Status.Creating = []api.IntentCreation{{Kind: "SwitchVLAN", Switch: sw, Name: name}}
		Expect(k8sClient.Status().Update(ctx, s)).To(Succeed())
		Expect(recordedVLANMembers(getSubnet("rec4-a1"))[sw]).To(ConsistOf(api.SwitchVLANMember{InterfaceName: "Ethernet1", TaggingMode: "untagged"}))

		By("the Subnet is deleted")
		Expect(k8sClient.Delete(ctx, s)).To(Succeed())
		Expect(reconcileSubnet(c, "rec4-a1")).To(Succeed())
		list := &api.SwitchVLANList{}
		Expect(k8sClient.List(ctx, list)).To(Succeed())
		var holds []string
		for _, v := range list.Items {
			if v.Spec.SwitchRef.Name == sw && strings.HasPrefix(v.Name, productBaseSubnetHeld+"-") {
				holds = append(holds, v.Name)
				Expect(v.Spec.Members).To(ConsistOf(api.SwitchVLANMember{InterfaceName: "Ethernet1", TaggingMode: "untagged"}))
			}
		}
		Expect(holds).To(HaveLen(1), "one hold per switch and VLAN")
		announcedVLAN := &api.SwitchVLAN{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, announcedVLAN)).To(Succeed())
		Expect(announcedVLAN.Finalizers).NotTo(ContainElement(intentVLANFinalizer))
		s = getSubnet("rec4-a1")
		Expect(meta.IsStatusConditionTrue(s.Status.Conditions, api.SubnetConditionFinalized)).To(BeTrue())
		if c := meta.FindStatusCondition(s.Status.Conditions, api.IntentConditionCompiled); c != nil {
			Expect(c.Message).NotTo(ContainSubstring("does not record it"), "the Subnet's own creation is not reported as a forged product")
		}
		s.Finalizers = nil
		Expect(k8sClient.Update(ctx, s)).To(Succeed())
	})

	It("does not take an announced object that does not name the owner as its controller", func() {
		const sw = "rec5-leaf"
		c := compilerOn(k8sClient, 3990, nil)
		fabric(c, sw, "10.250.5.1", "rec5-a")
		name := externalProductName("rec5-e")
		Expect(k8sClient.Create(ctx, external("rec5-e", "rec5-a", sw))).To(Succeed())
		By("a write-ahead record of the BGP peer, and somebody else's object at its name")
		e := getExternal("rec5-e")
		e.Status.Creating = []api.IntentCreation{{Kind: "SwitchBGPPeer", Switch: sw, Name: name}}
		Expect(k8sClient.Status().Update(ctx, e)).To(Succeed())
		squatter := &api.SwitchBGPPeer{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchBGPPeerSpec{NetworkResourceSpec: manage(sw), VRF: "VrfOther",
			Address: "192.0.2.99", RemoteASN: 64998, AddressFamilies: []string{"ipv4Unicast"}, AdminState: api.AdminStateUp}}
		Expect(k8sClient.Create(ctx, squatter)).To(Succeed())
		Expect(reconcileExternal(c, "rec5-e")).To(Succeed())
		got := &api.SwitchBGPPeer{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, got)).To(Succeed())
		Expect(got.OwnerReferences).To(BeEmpty())
		Expect(got.Spec).To(Equal(squatter.Spec))
		e = getExternal("rec5-e")
		Expect(uids(&e.Status)).To(HaveLen(3))
		Expect(uids(&e.Status)).NotTo(ContainElement(squatter.UID))
		Expect(e.Status.Creating).To(BeEmpty())
	})

	It("does not take an unannounced object that names the owner as its controller", func() {
		const sw = "rec6-leaf"
		c := compilerOn(k8sClient, 3990, nil)
		fabric(c, sw, "10.250.6.1", "rec6-a")
		Expect(k8sClient.Create(ctx, external("rec6-e", "rec6-a", sw))).To(Succeed())
		Expect(reconcileExternal(c, "rec6-e")).To(Succeed())
		e := getExternal("rec6-e")
		products := uids(&e.Status)
		Expect(products).To(HaveLen(3))
		By("without the policy, somebody creates a second BGP peer that names the External as its controller")
		forged := &api.SwitchBGPPeer{ObjectMeta: metav1.ObjectMeta{Name: "rec6-forged", OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: intentKindExternal,
			Name: e.Name, UID: e.UID, Controller: ptrTo(true)}}},
			Spec: api.SwitchBGPPeerSpec{NetworkResourceSpec: manage(sw), VRF: "VrfOther", Address: "192.0.2.98", RemoteASN: 64997, AddressFamilies: []string{"ipv4Unicast"}, AdminState: api.AdminStateUp}}
		Expect(k8sClient.Create(ctx, forged)).To(Succeed())
		Expect(reconcileExternal(c, "rec6-e")).To(Succeed())
		got := &api.SwitchBGPPeer{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: forged.Name}, got)).To(Succeed(), "an object the status neither records nor announces is not the External's to delete")
		Expect(got.Spec).To(Equal(forged.Spec))
		e = getExternal("rec6-e")
		Expect(uids(&e.Status)).To(ConsistOf(products))
		Expect(compiledOf(e.Status.Conditions).Reason).To(Equal(intentReasonConflict))
	})

	It("takes its unrecorded products from the API server while it announces them, and clears the announcements", func() {
		const sw = "rec7-leaf"
		c := compilerOn(k8sClient, 3990, nil)
		fabric(c, sw, "10.250.7.1", "rec7-a")
		Expect(k8sClient.Create(ctx, external("rec7-e", "rec7-a", sw))).To(Succeed())
		By("the products are created, the status write that records them fails")
		Expect(reconcileExternal(compilerOn(failingRecordClient(withWatch()), 3990, nil), "rec7-e")).NotTo(Succeed())
		e := getExternal("rec7-e")
		Expect(e.Status.DeviceObjects).To(BeEmpty())
		Expect(e.Status.Creating).To(HaveLen(3))
		hidden := map[types.UID]bool{}
		for _, obj := range []client.Object{&api.SwitchL3Interface{}, &api.SwitchBGP{}, &api.SwitchBGPPeer{}} {
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: externalProductName("rec7-e")}, obj)).To(Succeed())
			hidden[obj.GetUID()] = true
		}
		By("the next run lists from a cache that has not seen them")
		Expect(reconcileExternal(compilerOn(laggingCache(withWatch(), hidden), 3990, nil), "rec7-e")).To(Succeed())
		e = getExternal("rec7-e")
		Expect(uids(&e.Status)).To(HaveLen(3))
		for _, uid := range uids(&e.Status) {
			Expect(hidden).To(HaveKey(uid))
		}
		Expect(e.Status.Creating).To(BeEmpty())
	})

	// kubermatic-labs/sonic-operator#131: two objects for the same product
	// that only the policy's evidence (policyCreated) accepts. One is taken;
	// the other must be deleted like any second object of the compiler, not
	// left to freeze the switch on the next reconcile.
	It("deletes a second object of a product that only the policy's evidence accepts, instead of freezing the switch", func() {
		const sw, name = "rec9-leaf", "rec9-e"
		c := compilerOn(k8sClient, 3990, NewProductPolicyState(""))
		fabric(c, sw, "10.250.9.1", "rec9-a")
		Expect(k8sClient.Create(ctx, external(name, "rec9-a", sw))).To(Succeed())
		Expect(reconcileExternal(c, name)).To(Succeed())
		e := getExternal(name)
		Expect(uids(&e.Status)).To(HaveLen(3))
		peer := &api.SwitchBGPPeer{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: externalProductName(name)}, peer)).To(Succeed())

		By("a second peer for the same product under its generated name, and a status that records and announces neither")
		second := &api.SwitchBGPPeer{ObjectMeta: metav1.ObjectMeta{Name: productGenerateName(peer.Name) + "abcde", Labels: peer.Labels, OwnerReferences: peer.OwnerReferences},
			Spec: peer.Spec}
		Expect(k8sClient.Create(ctx, second)).To(Succeed())
		e.Status.DeviceObjects, e.Status.Creating = nil, nil
		Expect(k8sClient.Status().Update(ctx, e)).To(Succeed())
		e = getExternal(name)
		e.Spec.ImportPrefixes = []api.NetworkPrefix{"0.0.0.0/0"} // neither is takeable as it is
		Expect(k8sClient.Update(ctx, e)).To(Succeed())

		for range 2 {
			Expect(reconcileExternal(c, name)).To(Succeed())
		}
		e = getExternal(name)
		Expect(compiledOf(e.Status.Conditions).Reason).NotTo(Equal(intentReasonConflict), "the switch is frozen: %s", compiledOf(e.Status.Conditions).Message)
		Expect(e.Status.DeviceObjects).To(HaveLen(3))
		peers := &api.SwitchBGPPeerList{}
		Expect(k8sClient.List(ctx, peers)).To(Succeed())
		var left []types.UID
		for _, p := range peers.Items {
			if claimsOwner(&p, e) && p.DeletionTimestamp.IsZero() {
				left = append(left, p.UID)
			}
		}
		Expect(left).To(HaveLen(1), "one peer per product")
		Expect(uids(&e.Status)).To(ContainElement(left[0]))
	})

	It("requeues the sweep of a product whose intent object is being deleted", func() {
		const sw = "rec8-leaf"
		c := compilerOn(k8sClient, 3990, nil)
		fabric(c, sw, "10.250.8.1", "rec8-a")
		e := external("rec8-e", "rec8-a", sw)
		e.Finalizers = []string{"tenant.example.com/keep"}
		Expect(k8sClient.Create(ctx, e)).To(Succeed())
		Expect(reconcileExternal(c, "rec8-e")).To(Succeed())
		sweeper := &IntentOrphanReconciler{Client: k8sClient, APIReader: k8sClient, Kind: "BGPPeer", Policy: NewProductPolicyState("")}
		req := ctrl.Request{NamespacedName: client.ObjectKey{Name: externalProductName("rec8-e")}}
		res, err := sweeper.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())
		Expect(k8sClient.Delete(ctx, getExternal("rec8-e"))).To(Succeed())
		res, err = sweeper.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(intentOrphanRecheck), "the owner is going: no event of the object may come when it is gone")
		e = getExternal("rec8-e")
		e.Finalizers = nil
		Expect(k8sClient.Update(ctx, e)).To(Succeed())
	})
})
