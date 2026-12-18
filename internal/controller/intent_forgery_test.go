// SPDX-License-Identifier: Apache-2.0

package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apimeta "k8s.io/apimachinery/pkg/api/meta"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// The intent compiler without the admission policy that reserves its
// product space (config/intent-products): a user who may write device
// objects, but not intent objects or their status, forges products of a
// Subnet. No sequence of such writes may put a port into a Subnet that no
// attachment asks for, put a port of one VPC into another VPC's VLAN, move
// the VLAN ID a deleted Subnet's ports are held with, or wedge a Subnet.
var _ = Describe("Intent compiler against forged device objects", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	manage := func(sw string) api.NetworkResourceSpec {
		return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
	}
	tunnel := func(sw, ip string) *api.SwitchVXLANTunnel {
		return &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"},
			Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage(sw), Name: "vtep", SourceAddress: api.RedundancyIPv4(ip), EVPNNVO: "nvo"}}
	}
	vpc := func(name string) *api.VPC {
		return &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{name: "y"}}}}
	}
	subnet := func(name, vpcName, prefix string, attachments ...api.SubnetAttachment) *api.Subnet {
		return &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SubnetSpec{VPC: vpcName, Prefix: api.NetworkPrefix(prefix), Attachments: attachments}}
	}
	compiler := func(vlanMin uint32) *IntentCompiler {
		GinkgoHelper()
		c := &IntentCompiler{Client: k8sClient, APIReader: k8sClient, VLANMin: vlanMin, VLANMax: vlanMin + 9, VNIMin: 7800000 + vlanMin, VNIMax: 7800009 + vlanMin, RouteTargetASN: 65000}
		Expect(c.Validate()).To(Succeed())
		return c
	}
	reconcileVPC := func(c *IntentCompiler, name string) {
		GinkgoHelper()
		_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(err).NotTo(HaveOccurred())
	}
	reconcileSubnet := func(c *IntentCompiler, name string) {
		GinkgoHelper()
		_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(err).NotTo(HaveOccurred())
	}
	getSubnet := func(name string) *api.Subnet {
		GinkgoHelper()
		s := &api.Subnet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, s)).To(Succeed())
		return s
	}
	compiledOf := func(s *api.Subnet) *metav1.Condition {
		GinkgoHelper()
		c := apimeta.FindStatusCondition(s.Status.Conditions, api.IntentConditionCompiled)
		Expect(c).NotTo(BeNil())
		return c
	}
	vlansOn := func(sw string) []api.SwitchVLAN {
		GinkgoHelper()
		list := &api.SwitchVLANList{}
		Expect(k8sClient.List(ctx, list)).To(Succeed())
		var out []api.SwitchVLAN
		for _, v := range list.Items {
			if v.Spec.SwitchRef.Name == sw {
				out = append(out, v)
			}
		}
		return out
	}
	getVLAN := func(name string) *api.SwitchVLAN {
		GinkgoHelper()
		v := &api.SwitchVLAN{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, v)).To(Succeed())
		return v
	}
	forge := func(subnetName string, uid string, sw string, vlan uint32, members ...api.SwitchVLANMember) *api.SwitchVLAN {
		return &api.SwitchVLAN{
			ObjectMeta: metav1.ObjectMeta{Name: intentObjectName("subnet", subnetName, sw), Labels: map[string]string{api.IntentKindLabel: intentKindSubnet, api.IntentNameLabel: subnetName},
				OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: intentKindSubnet, Name: subnetName, UID: types.UID(uid), Controller: ptrTo(true)}}},
			Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: vlan,
				ManagementPolicy: api.VLANManagementPolicyManage, ReconcilePolicy: api.VLANReconcilePolicyAdditive, DeletionPolicy: api.VLANDeletionPolicyOrphan,
				Members: members},
		}
	}

	It("never puts a port nobody asked for into a Subnet whose status records nothing yet", func() {
		const sw = "rv1-leaf"
		// The switch is in the VPC, but has no VXLAN tunnel yet (fabric bring-up).
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: map[string]string{"rv1-a": "y"}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, vpc("rv1-a"))).To(Succeed())
		Expect(k8sClient.Create(ctx, subnet("rv1-a1", "rv1-a", "10.91.1.0/24"))).To(Succeed())
		c := compiler(3710)
		reconcileVPC(c, "rv1-a")
		reconcileSubnet(c, "rv1-a1")
		reconcileSubnet(c, "rv1-a1")
		a1 := getSubnet("rv1-a1")
		Expect(a1.Status.VLANID).NotTo(BeZero())
		Expect(a1.Status.VLANMembers).To(BeEmpty())

		By("someone who can create device objects forges rv1-a1's product with a free port")
		forged := forge("rv1-a1", string(a1.UID), sw, a1.Status.VLANID, api.SwitchVLANMember{InterfaceName: "Ethernet99", TaggingMode: "untagged"})
		Expect(k8sClient.Create(ctx, forged)).To(Succeed())

		By("the switch gets its tunnel")
		Expect(k8sClient.Create(ctx, tunnel(sw, "10.255.91.1"))).To(Succeed())
		reconcileSubnet(c, "rv1-a1")
		reconcileSubnet(c, "rv1-a1")

		got := getSubnet("rv1-a1")
		Expect(recordedVLANMembers(got)[sw]).NotTo(ContainElement(HaveField("InterfaceName", "Ethernet99")),
			"no attachment asks for Ethernet99; it must not become a recorded member of rv1-a1")
		// The forged object is not rv1-a1's: it is neither recorded, nor
		// changed, nor mapped into rv1-a1's VNI; the switch is frozen.
		Expect(got.Status.DeviceObjects).To(BeEmpty())
		Expect(getVLAN(forged.Name).Spec.Members).To(Equal(forged.Spec.Members), "the compiler changed an object it does not own")
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: forged.Name}, &api.SwitchVLANVNI{})).NotTo(Succeed(), "the VLAN with Ethernet99 is mapped into rv1-a1's VNI")
		cond := compiledOf(got)
		Expect(cond.Reason).To(Equal(intentReasonConflict))
		Expect(cond.Message).To(ContainSubstring("does not record it as its product"))
	})

	It("never puts another tenant's not-yet-reconciled port into a Subnet's VLAN", func() {
		const sw = "rv2-leaf"
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: map[string]string{"rv2-a": "y", "rv2-b": "y"}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, vpc("rv2-a"))).To(Succeed())
		Expect(k8sClient.Create(ctx, vpc("rv2-b"))).To(Succeed())
		Expect(k8sClient.Create(ctx, subnet("rv2-a1", "rv2-a", "10.92.1.0/24"))).To(Succeed())
		c := compiler(3720)
		reconcileVPC(c, "rv2-a")
		reconcileVPC(c, "rv2-b")
		reconcileSubnet(c, "rv2-a1")
		a1 := getSubnet("rv2-a1")
		Expect(a1.Status.VLANMembers).To(BeEmpty())

		By("tenant B's Subnet asks for Ethernet5; a forged rv2-a1 product carries Ethernet5 before B reconciles")
		Expect(k8sClient.Create(ctx, subnet("rv2-b1", "rv2-b", "10.93.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet5"}))).To(Succeed())
		Expect(k8sClient.Create(ctx, forge("rv2-a1", string(a1.UID), sw, a1.Status.VLANID, api.SwitchVLANMember{InterfaceName: "Ethernet5", TaggingMode: "untagged"}))).To(Succeed())
		Expect(k8sClient.Create(ctx, tunnel(sw, "10.255.92.1"))).To(Succeed())
		// B reconciles first after the tunnel appears: no race needed.
		reconcileSubnet(c, "rv2-b1")
		reconcileSubnet(c, "rv2-a1")
		reconcileSubnet(c, "rv2-b1")
		reconcileSubnet(c, "rv2-a1")
		name := intentObjectName("subnet", "rv2-a1", sw)
		a1 = getSubnet("rv2-a1")
		Expect(recordedVLANMembers(a1)[sw]).NotTo(ContainElement(HaveField("InterfaceName", "Ethernet5")), "VPC rv2-b's port is in VPC rv2-a's VLAN")
		Expect(a1.Status.DeviceObjects).To(BeEmpty(), "the forged product is recorded as rv2-a1's")
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &api.SwitchVLANVNI{})).NotTo(Succeed(), "the forged VLAN with Ethernet5 is mapped into rv2-a's VNI")
		Expect(compiledOf(a1).Reason).To(Equal(intentReasonConflict))
		// The forged VLAN is a device object outside the intent layer: its
		// port is refused to every tenant while it exists (device write
		// access is switch access).
		Expect(recordedVLANMembers(getSubnet("rv2-b1"))[sw]).To(BeEmpty())
		Expect(compiledOf(getSubnet("rv2-b1")).Message).To(ContainSubstring("Ethernet5 is left out"))

		By("once the forged object is gone, B gets its port and A compiles without it")
		Expect(k8sClient.Delete(ctx, getVLAN(name))).To(Succeed())
		reconcileSubnet(c, "rv2-b1")
		reconcileSubnet(c, "rv2-a1")
		Expect(recordedVLANMembers(getSubnet("rv2-b1"))[sw]).To(ConsistOf(HaveField("InterfaceName", "Ethernet5")))
		Expect(recordedVLANMembers(getSubnet("rv2-a1"))[sw]).To(BeEmpty())
		Expect(getVLAN(name).Spec.Members).To(BeEmpty())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &api.SwitchVLANVNI{})).To(Succeed())
	})

	It("never adopts the member of a forged product pair that races a brand-new Subnet's first reconcile", func() {
		const sw = "rv3-leaf"
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: map[string]string{"rv3-a": "y"}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, tunnel(sw, "10.255.93.1"))).To(Succeed())
		Expect(k8sClient.Create(ctx, vpc("rv3-a"))).To(Succeed())
		c := compiler(3730)
		reconcileVPC(c, "rv3-a")
		Expect(k8sClient.Create(ctx, subnet("rv3-a1", "rv3-a", "10.94.1.0/24"))).To(Succeed())
		a1 := getSubnet("rv3-a1")
		By("racing the first reconcile with a forged SwitchVLAN and SwitchVLANVNI")
		vlan := forge("rv3-a1", string(a1.UID), sw, 3735, api.SwitchVLANMember{InterfaceName: "Ethernet77", TaggingMode: "untagged"})
		Expect(k8sClient.Create(ctx, vlan)).To(Succeed())
		rt := api.RouteIdentifier("65000:7803735")
		vni := &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: vlan.Name, Labels: vlan.Labels, OwnerReferences: vlan.OwnerReferences},
			Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage(sw), Tunnel: "vtep", VLANID: 3735, VNI: 7803735,
				RouteDistinguisher: "10.255.93.1:3735", ImportRouteTargets: []api.RouteIdentifier{rt}, ExportRouteTargets: []api.RouteIdentifier{rt}}}
		Expect(k8sClient.Create(ctx, vni)).To(Succeed())
		reconcileSubnet(c, "rv3-a1")
		reconcileSubnet(c, "rv3-a1")
		s := getSubnet("rv3-a1")
		Expect(recordedVLANMembers(s)[sw]).NotTo(ContainElement(HaveField("InterfaceName", "Ethernet77")), "a port nobody asked for joined a brand-new Subnet")
		Expect(s.Status.DeviceObjects).To(BeEmpty())
		Expect(s.Status.VLANID).NotTo(BeEquivalentTo(3735), "the forged VLAN ID counts as used")
		Expect(getVLAN(vlan.Name).Spec.Members).To(Equal(vlan.Spec.Members))
	})

	gcForeground := func(s *api.Subnet, names ...string) {
		GinkgoHelper()
		Expect(k8sClient.Delete(ctx, s, client.PropagationPolicy(metav1.DeletePropagationForeground))).To(Succeed())
		for _, name := range names {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: name}}))).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: name}}))).To(Succeed())
		}
	}
	gcFinish := func(name string) {
		GinkgoHelper()
		Eventually(func() error {
			s := &api.Subnet{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, s); err != nil {
				return client.IgnoreNotFound(err)
			}
			Expect(s.Finalizers).NotTo(ContainElement(intentSubnetFinalizer))
			s.Finalizers = nil
			return k8sClient.Update(ctx, s)
		}).Should(Succeed())
	}

	It("a forged dependent being deleted never moves the held VLAN ID of a deleted Subnet", func() {
		const sw = "rv4-leaf"
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: map[string]string{"rv4-a": "y", "rv4-b": "y"}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, tunnel(sw, "10.255.94.1"))).To(Succeed())
		Expect(k8sClient.Create(ctx, vpc("rv4-a"))).To(Succeed())
		Expect(k8sClient.Create(ctx, vpc("rv4-b"))).To(Succeed())
		Expect(k8sClient.Create(ctx, subnet("rv4-a1", "rv4-a", "10.95.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet1"}))).To(Succeed())
		c := compiler(3740)
		reconcileVPC(c, "rv4-a")
		reconcileVPC(c, "rv4-b")
		reconcileSubnet(c, "rv4-a1")
		reconcileSubnet(c, "rv4-a1")
		a1 := getSubnet("rv4-a1")
		real := intentObjectName("subnet", "rv4-a1", sw)
		Expect(getVLAN(real).Spec.Members).NotTo(BeEmpty())

		By("a create-only user adds a dependent of rv4-a1 with its own finalizer and another VLAN ID")
		forged := forge("rv4-a1", string(a1.UID), sw, 4000)
		forged.Name = "zz-rv4-forged"
		forged.Finalizers = []string{"example.com/hold"}
		Expect(k8sClient.Create(ctx, forged)).To(Succeed())

		By("the tenant deletes the Subnet in the foreground (the documented safe exit); the GC deletes the dependents first")
		gcForeground(a1, real, forged.Name)
		for range 3 {
			reconcileSubnet(c, "rv4-a1")
		}
		gcFinish("rv4-a1")

		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "rv4-a1"}, &api.Subnet{})).NotTo(Succeed())
		held := getVLAN(heldVLANName(a1, sw))
		Expect(held.DeletionTimestamp).To(BeNil())
		Expect(held.Spec.VLANID).To(Equal(a1.Status.VLANID), "nothing holds VLAN %d on %s although Ethernet1 is still in it on the switch", a1.Status.VLANID, sw)
		Expect(held.Spec.Members).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet1", TaggingMode: "untagged"}}))
		for _, v := range vlansOn(sw) {
			if v.Annotations[IntentReleasedByAnnotation] != "" {
				Expect(v.Spec.VLANID).NotTo(BeEquivalentTo(4000), "the forged VLAN ID is held by %s", v.Name)
			}
		}
		left := getVLAN(forged.Name)
		Expect(left.Finalizers).To(Equal([]string{"example.com/hold"}), "the compiler changed an object it does not own")

		By("another tenant's Subnet gets neither the held VLAN ID nor the port")
		Expect(k8sClient.Create(ctx, subnet("rv4-b1", "rv4-b", "10.96.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet1"}))).To(Succeed())
		reconcileSubnet(c, "rv4-b1")
		reconcileSubnet(c, "rv4-b1")
		b1 := getSubnet("rv4-b1")
		Expect(b1.Status.VLANID).NotTo(Equal(a1.Status.VLANID))
		Expect(recordedVLANMembers(b1)[sw]).To(BeEmpty())
	})

	It("a squatted placeholder name never wedges a Subnet deletion", func() {
		const sw = "rv5-leaf"
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: map[string]string{"rv5-a": "y"}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, tunnel(sw, "10.255.95.1"))).To(Succeed())
		Expect(k8sClient.Create(ctx, vpc("rv5-a"))).To(Succeed())
		Expect(k8sClient.Create(ctx, subnet("rv5-a1", "rv5-a", "10.97.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet1"}))).To(Succeed())
		c := compiler(3750)
		reconcileVPC(c, "rv5-a")
		reconcileSubnet(c, "rv5-a1")
		reconcileSubnet(c, "rv5-a1")
		a1 := getSubnet("rv5-a1")
		real := intentObjectName("subnet", "rv5-a1", sw)
		By("a create-only user creates an object under the predictable placeholder name")
		Expect(k8sClient.Create(ctx, &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: heldVLANName(a1, sw)},
			Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: 4001, ManagementPolicy: api.VLANManagementPolicyObserve}})).To(Succeed())
		gcForeground(a1, real)
		var err error
		for range 3 {
			_, err = (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "rv5-a1"}})
		}
		GinkgoWriter.Printf("finalize err: %v\n", err)
		Expect(err).NotTo(HaveOccurred(), "the Subnet and its SwitchVLAN stay Terminating")
		gcFinish("rv5-a1")
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: "rv5-a1"}, &api.Subnet{}))).To(BeTrue(), "the Subnet is gone")

		By("the VLAN ID and the port are still held, by a placeholder under a generated name; the squatted object is left as it is")
		Expect(getVLAN(heldVLANName(a1, sw)).Spec.VLANID).To(Equal(uint32(4001)))
		vlans := &api.SwitchVLANList{}
		Expect(k8sClient.List(ctx, vlans)).To(Succeed())
		var holds []string
		for i := range vlans.Items {
			if v := &vlans.Items[i]; holdsVLAN(a1, sw, a1.Status.VLANID, []api.SwitchVLANMember{{InterfaceName: "Ethernet1", TaggingMode: "untagged"}}, v) {
				holds = append(holds, v.Name)
			}
		}
		Expect(holds).To(ConsistOf(HavePrefix(heldVLANGenerateName(a1, sw))))
	})

	It("upgrade: a running Subnet whose port is also in a platform VLAN keeps being compiled", func() {
		const sw = "rv6-leaf"
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: map[string]string{"rv6-a": "y"}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, tunnel(sw, "10.255.96.1"))).To(Succeed())
		Expect(k8sClient.Create(ctx, vpc("rv6-a"))).To(Succeed())
		Expect(k8sClient.Create(ctx, subnet("rv6-a1", "rv6-a", "10.98.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet8", Tagged: true}))).To(Succeed())
		c := compiler(3760)
		reconcileVPC(c, "rv6-a")
		reconcileSubnet(c, "rv6-a1")
		reconcileSubnet(c, "rv6-a1")
		name := intentObjectName("subnet", "rv6-a1", sw)
		By("the platform later trunks Ethernet8 into its own VLAN too (allowed for a tagged port before the upgrade)")
		Expect(k8sClient.Create(ctx, &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: "rv6-platform"},
			Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: 4002, ManagementPolicy: api.VLANManagementPolicyManage,
				Members: []api.SwitchVLANMember{{InterfaceName: "Ethernet8", TaggingMode: "tagged"}}}})).To(Succeed())
		By("simulating objects from the previous version: no record, no SwitchVLAN finalizer")
		s := getSubnet("rv6-a1")
		s.Status.VLANMembers, s.Status.VLANMembersRecorded = nil, false
		Expect(k8sClient.Status().Update(ctx, s)).To(Succeed())
		v := getVLAN(name)
		v.Finalizers = nil
		Expect(k8sClient.Update(ctx, v)).To(Succeed())
		By("adding an attachment after the upgrade")
		s = getSubnet("rv6-a1")
		s.Spec.Attachments = append(s.Spec.Attachments, api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet9"})
		Expect(k8sClient.Update(ctx, s)).To(Succeed())
		reconcileSubnet(c, "rv6-a1")
		reconcileSubnet(c, "rv6-a1")
		v = getVLAN(name)
		cond := getSubnet("rv6-a1").Status.Conditions
		GinkgoWriter.Printf("members %v finalizers %v record %v cond %v\n", v.Spec.Members, v.Finalizers, getSubnet("rv6-a1").Status.VLANMembers, cond)
		Expect(v.Spec.Members).To(ContainElement(HaveField("InterfaceName", "Ethernet9")), "the Subnet's switch is frozen after the upgrade")
	})

	// kubermatic-labs/sonic-operator#132: a forged SwitchVLAN that names a
	// Subnet as its controller and carries a port of another VPC must not
	// turn that port into a hold of the Subnet when it is deleted.
	It("never holds, for a deleted Subnet, a port of another VPC that a forged product carried", func() {
		const sw = "rv7-leaf"
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: map[string]string{"rv7-a": "y", "rv7-b": "y"}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, tunnel(sw, "10.255.97.1"))).To(Succeed())
		Expect(k8sClient.Create(ctx, vpc("rv7-a"))).To(Succeed())
		Expect(k8sClient.Create(ctx, vpc("rv7-b"))).To(Succeed())
		Expect(k8sClient.Create(ctx, subnet("rv7-a1", "rv7-a", "10.99.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet1"}))).To(Succeed())
		Expect(k8sClient.Create(ctx, subnet("rv7-b1", "rv7-b", "10.99.2.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet5"}))).To(Succeed())
		c := compiler(3770)
		reconcileVPC(c, "rv7-a")
		reconcileVPC(c, "rv7-b")
		for range 2 {
			reconcileSubnet(c, "rv7-a1")
			reconcileSubnet(c, "rv7-b1")
		}
		a1 := getSubnet("rv7-a1")
		Expect(recordedVLANMembers(getSubnet("rv7-b1"))[sw]).To(ConsistOf(HaveField("InterfaceName", "Ethernet5")))

		By("someone who can write device objects forges a product of rv7-a1 that carries rv7-b's port, with the intent finalizer")
		forged := forge("rv7-a1", string(a1.UID), sw, a1.Status.VLANID, api.SwitchVLANMember{InterfaceName: "Ethernet5", TaggingMode: "untagged"},
			api.SwitchVLANMember{InterfaceName: "Ethernet1", TaggingMode: "untagged"})
		forged.Name = "zz-rv7-forged"
		forged.Finalizers = []string{intentVLANFinalizer}
		Expect(k8sClient.Create(ctx, forged)).To(Succeed())

		By("rv7-a1 is deleted")
		Expect(k8sClient.Delete(ctx, a1)).To(Succeed())
		for range 3 {
			reconcileSubnet(c, "rv7-a1")
		}
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: "rv7-a1"}, &api.Subnet{}))).To(BeTrue(), "the Subnet is gone")

		var heldPorts []string
		for _, v := range vlansOn(sw) {
			if v.Annotations[IntentReleasedByAnnotation] != releasedBy(intentKindSubnet, a1) {
				continue
			}
			for _, m := range v.Spec.Members {
				heldPorts = append(heldPorts, m.InterfaceName)
			}
		}
		Expect(heldPorts).To(ContainElement("Ethernet1"), "rv7-a1's own port is no longer held")
		Expect(heldPorts).NotTo(ContainElement("Ethernet5"), "rv7-b's port is held for the deleted Subnet rv7-a1, which never recorded or asked for it")
		Expect(recordedVLANMembers(getSubnet("rv7-b1"))[sw]).To(ConsistOf(HaveField("InterfaceName", "Ethernet5")))
	})

})
