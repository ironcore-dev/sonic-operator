// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// Port ownership between Subnets, Subnets that went without their finalizer,
// the bound of the member record and the ProductPolicy condition.
var _ = Describe("Intent port ownership", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	manage := func(sw string) api.NetworkResourceSpec {
		return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
	}
	fabric := func(sw, ip string, vpcs ...string) {
		GinkgoHelper()
		labels := map[string]string{}
		for _, v := range vpcs {
			labels[v] = "y"
		}
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: labels}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"},
			Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage(sw), Name: "vtep", SourceAddress: api.RedundancyIPv4(ip), EVPNNVO: "nvo"}})).To(Succeed())
		for _, v := range vpcs {
			Expect(k8sClient.Create(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: v}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{v: "y"}}}})).To(Succeed())
		}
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
	getVLAN := func(name string) *api.SwitchVLAN {
		GinkgoHelper()
		v := &api.SwitchVLAN{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, v)).To(Succeed())
		return v
	}
	compiled := func(name string) *metav1.Condition {
		return meta.FindStatusCondition(getSubnet(name).Status.Conditions, api.IntentConditionCompiled)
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

	for _, order := range [][]string{{"own1-a1", "own1-b1"}, {"own1-b1", "own1-a1"}} {
		It("gives a port that two new Subnets of different VPCs ask for to the older one, in either reconcile order ("+order[0]+" first)", func() {
			sw := "own1-leaf-" + order[0][5:]
			vpcA, vpcB := "own1-a-"+order[0][5:], "own1-b-"+order[0][5:]
			fabric(sw, "10.255.110.1", vpcA, vpcB)
			names := map[string]string{"own1-a1": "own1-a1-" + order[0][5:], "own1-b1": "own1-b1-" + order[0][5:]}
			port := api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet1"}
			Expect(k8sClient.Create(ctx, subnet(names["own1-b1"], vpcB, "10.110.2.0/24", port))).To(Succeed())
			time.Sleep(1100 * time.Millisecond) // creation timestamps have seconds
			Expect(k8sClient.Create(ctx, subnet(names["own1-a1"], vpcA, "10.110.1.0/24", port))).To(Succeed())
			c := compiler(3800)
			reconcileVPC(c, vpcA)
			reconcileVPC(c, vpcB)
			for range 2 {
				for _, n := range order {
					reconcileSubnet(c, names[n])
				}
			}
			older, newer := names["own1-b1"], names["own1-a1"]
			Expect(recordedVLANMembers(getSubnet(older))[sw]).To(ConsistOf(api.SwitchVLANMember{InterfaceName: "Ethernet1", TaggingMode: "untagged"}))
			Expect(recordedVLANMembers(getSubnet(newer))[sw]).To(BeEmpty(), "the newer Subnet of another VPC took the port")
			Expect(getVLAN(subnetProductName(older, sw)).Spec.Members).To(ContainElement(HaveField("InterfaceName", "Ethernet1")))
			for _, v := range vlansOn(sw) {
				if v.Name != subnetProductName(older, sw) {
					Expect(v.Spec.Members).NotTo(ContainElement(HaveField("InterfaceName", "Ethernet1")), "%s has the port", v.Name)
				}
			}
			cond := compiled(newer)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Message).To(ContainSubstring(older))
		})
	}

	// A Subnet that went without its finalizer (an administrator or the
	// tenant removed it): its product SwitchVLAN would stay Terminating
	// forever on the intent-vlan finalizer, or be deleted with the ports
	// still in the VLAN. The orphan sweeper releases it to Observe, or holds
	// it with a placeholder.
	sweep := func(name string) {
		GinkgoHelper()
		_, err := (&IntentOrphanReconciler{Client: k8sClient, APIReader: k8sClient, Kind: compileKindVLAN}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(err).NotTo(HaveOccurred())
	}
	It("releases the SwitchVLAN of a Subnet that is gone without its finalizer, and holds one that is being deleted, also after a crash at each step", func() {
		const sw = "own2-leaf"
		fabric(sw, "10.255.111.1", "own2-a")
		Expect(k8sClient.Create(ctx, subnet("own2-a1", "own2-a", "10.111.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet1"}))).To(Succeed())
		Expect(k8sClient.Create(ctx, subnet("own2-a2", "own2-a", "10.111.2.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet2"}))).To(Succeed())
		c := compiler(3810)
		reconcileVPC(c, "own2-a")
		for range 2 {
			reconcileSubnet(c, "own2-a1")
			reconcileSubnet(c, "own2-a2")
		}
		gone := func(name string) *api.Subnet {
			GinkgoHelper()
			s := getSubnet(name)
			s.Finalizers = nil
			Expect(k8sClient.Update(ctx, s)).To(Succeed())
			Expect(k8sClient.Delete(ctx, s)).To(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &api.Subnet{}))
			}).Should(BeTrue())
			return s
		}

		By("own2-a1 is gone, its SwitchVLAN is not being deleted: it is released")
		a1 := gone("own2-a1")
		sweep(subnetProductName("own2-a1", sw))
		released := getVLAN(subnetProductName("own2-a1", sw))
		Expect(metav1.GetControllerOf(released)).To(BeNil())
		Expect(released.Finalizers).NotTo(ContainElement(intentVLANFinalizer))
		Expect(released.Spec.ManagementPolicy).To(Equal(api.VLANManagementPolicyObserve))
		Expect(released.Spec.Members).To(ContainElement(api.SwitchVLANMember{InterfaceName: "Ethernet1", TaggingMode: "untagged"}))
		Expect(released.Annotations[IntentReleasedByAnnotation]).To(Equal(releasedBy(intentKindSubnet, a1)))
		By("a new Subnet of the same name does not take it over, and compiles on the switch all the same")
		// What the garbage collector does with the predecessor's SwitchVLANVNI
		// (there is no garbage collector in envtest).
		Expect(k8sClient.Delete(ctx, &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: subnetProductName("own2-a1", sw)}})).To(Succeed())
		Expect(k8sClient.Create(ctx, subnet("own2-a1", "own2-a", "10.111.1.0/24"))).To(Succeed())
		reconcileSubnet(c, "own2-a1")
		reconcileSubnet(c, "own2-a1")
		Expect(metav1.GetControllerOf(getVLAN(subnetProductName("own2-a1", sw)))).To(BeNil())
		renewed := getSubnet("own2-a1")
		Expect(renewed.Status.VLANID).NotTo(Equal(released.Spec.VLANID), "the held VLAN ID is handed out again")
		kinds := map[string]string{}
		for _, d := range renewed.Status.DeviceObjects {
			kinds[d.Kind] = d.Name
		}
		Expect(kinds).To(HaveKey("SwitchVLAN"))
		Expect(kinds).To(HaveKey("SwitchVLANVNI"))
		Expect(kinds["SwitchVLAN"]).To(HavePrefix(productGenerateName(subnetProductName("own2-a1", sw))))
		Expect(getVLAN(kinds["SwitchVLAN"]).Spec.VLANID).To(Equal(renewed.Status.VLANID))
		Expect(compiled("own2-a1").Message).NotTo(ContainSubstring("released"))

		By("own2-a2 is gone while the garbage collector deletes its SwitchVLAN: it is held")
		a2Name := subnetProductName("own2-a2", sw)
		a2 := gone("own2-a2")
		Expect(k8sClient.Delete(ctx, &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: a2Name}})).To(Succeed())
		product := getVLAN(a2Name)
		Expect(product.DeletionTimestamp).NotTo(BeNil())
		By("crash after the placeholder is created, before the finalizer is removed")
		_, err := (&SubnetReconciler{c}).holdVLAN(ctx, intentOwner{kind: intentKindSubnet, obj: a2}, sw, product.Spec.VLANID, product.Spec.Members, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(getVLAN(a2Name).Finalizers).To(ContainElement(intentVLANFinalizer))
		sweep(a2Name)
		sweep(a2Name)
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: a2Name}, &api.SwitchVLAN{}))
		}).Should(BeTrue())
		holds := 0
		for _, v := range vlansOn(sw) {
			if holdsVLAN(a2, sw, product.Spec.VLANID, product.Spec.Members, &v) {
				holds++
			}
		}
		Expect(holds).To(Equal(1), "exactly one placeholder holds VLAN %d", product.Spec.VLANID)
		Expect(getVLAN(heldVLANName(a2, sw)).Spec.Members).To(ContainElement(api.SwitchVLANMember{InterfaceName: "Ethernet2", TaggingMode: "untagged"}))
	})

	// A forged object with the intent finalizer and a controller reference to
	// a gone Subnet: nothing proves it was the Subnet's, so nothing of it is
	// recorded. But its VLAN may be on the switch with its members (whoever
	// created it may write device objects), so its VLAN ID and members are
	// held before its finalizer goes; holding only keeps them from other
	// tenants. One without members just loses the finalizer.
	It("holds, never records, a forged dependent of a gone Subnet, and lets one without members go", func() {
		const sw = "own3-leaf"
		fabric(sw, "10.255.112.1", "own3-a")
		Expect(k8sClient.Create(ctx, subnet("own3-a1", "own3-a", "10.112.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet1"}))).To(Succeed())
		c := compiler(3820)
		reconcileVPC(c, "own3-a")
		reconcileSubnet(c, "own3-a1")
		reconcileSubnet(c, "own3-a1")
		a1 := getSubnet("own3-a1")
		forge := func(name string, members ...api.SwitchVLANMember) *api.SwitchVLAN {
			GinkgoHelper()
			f := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{intentVLANFinalizer},
				OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: intentKindSubnet, Name: a1.Name, UID: a1.UID, Controller: ptrTo(true)}}},
				Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: 4000, ManagementPolicy: api.VLANManagementPolicyManage,
					ReconcilePolicy: api.VLANReconcilePolicyAdditive, DeletionPolicy: api.VLANDeletionPolicyOrphan, Members: members}}
			Expect(k8sClient.Create(ctx, f)).To(Succeed())
			return f
		}
		forged := forge("zz-own3-forged", api.SwitchVLANMember{InterfaceName: "Ethernet9", TaggingMode: "untagged"})
		empty := forge("zz-own3-empty")
		a1.Finalizers = nil
		Expect(k8sClient.Update(ctx, a1)).To(Succeed())
		Expect(k8sClient.Delete(ctx, a1)).To(Succeed())
		Expect(k8sClient.Delete(ctx, forged)).To(Succeed())
		Expect(k8sClient.Delete(ctx, empty)).To(Succeed())
		sweep(forged.Name)
		sweep(empty.Name)
		for _, name := range []string{forged.Name, empty.Name} {
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &api.SwitchVLAN{}))
			}).Should(BeTrue(), "%s stays Terminating", name)
		}
		var holds []api.SwitchVLAN
		for _, v := range vlansOn(sw) {
			if v.Spec.VLANID == 4000 {
				holds = append(holds, v)
			}
		}
		Expect(holds).To(HaveLen(1), "exactly one placeholder holds the forged VLAN ID")
		Expect(holds[0].Spec.Members).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet9", TaggingMode: "untagged"}}))
		Expect(holds[0].Spec.ManagementPolicy).To(Equal(api.VLANManagementPolicyObserve))
		Expect(metav1.GetControllerOf(&holds[0])).To(BeNil())
		Expect(holds[0].Finalizers).To(BeEmpty())
		Expect(holds[0].Annotations[IntentReleasedByAnnotation]).To(Equal(releasedBy(intentKindSubnet, a1)))
	})

	// kubermatic-labs/sonic-operator#132: a forged dependent of a Subnet that
	// carries a port another VPC's Subnet records. The forged VLAN may be on
	// the switch with the port, so the placeholder holds every member,
	// including that port: the release group removes it from the held VLAN.
	// The hold does not refuse the port to the VPC whose Subnet records it
	// (that VPC is in the held VLAN with it anyway), but it refuses it to every
	// other VPC once no Subnet of that VPC records it any more.
	It("holds every member of a forged dependent, and does not refuse a held port to the VPC that records it", func() {
		const sw = "own6-leaf"
		fabric(sw, "10.255.115.1", "own6-a", "own6-b", "own6-c")
		tagged := func(port string) api.SubnetAttachment {
			return api.SubnetAttachment{Switch: sw, InterfaceName: port, Tagged: true}
		}
		Expect(k8sClient.Create(ctx, subnet("own6-b1", "own6-b", "10.115.2.0/24", tagged("Ethernet5")))).To(Succeed())
		Expect(k8sClient.Create(ctx, subnet("own6-a1", "own6-a", "10.115.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet1"}))).To(Succeed())
		c := compiler(3850)
		reconcileVPC(c, "own6-a")
		reconcileVPC(c, "own6-b")
		reconcileVPC(c, "own6-c")
		for range 2 {
			reconcileSubnet(c, "own6-b1")
			reconcileSubnet(c, "own6-a1")
		}
		Expect(recordedVLANMembers(getSubnet("own6-b1"))[sw]).To(ConsistOf(HaveField("InterfaceName", "Ethernet5")))
		a1 := getSubnet("own6-a1")

		By("someone who may write device objects forges a dependent of own6-a1 with own6-b1's port and a free one")
		forged := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: "zz-own6-forged", Finalizers: []string{intentVLANFinalizer},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: intentKindSubnet, Name: a1.Name, UID: a1.UID, Controller: ptrTo(true)}}},
			Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: 4003, ManagementPolicy: api.VLANManagementPolicyManage,
				ReconcilePolicy: api.VLANReconcilePolicyAdditive, DeletionPolicy: api.VLANDeletionPolicyOrphan,
				Members: []api.SwitchVLANMember{{InterfaceName: "Ethernet5", TaggingMode: "tagged"}, {InterfaceName: "Ethernet9", TaggingMode: "untagged"}}}}
		Expect(k8sClient.Create(ctx, forged)).To(Succeed())

		By("own6-a1 is deleted; the garbage collector deletes its dependents")
		Expect(k8sClient.Delete(ctx, forged)).To(Succeed())
		Expect(k8sClient.Delete(ctx, getSubnet("own6-a1"))).To(Succeed())
		for range 3 {
			_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "own6-a1"}})
			Expect(err).NotTo(HaveOccurred())
		}
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: forged.Name}, &api.SwitchVLAN{}))
		}).Should(BeTrue(), "the forged SwitchVLAN stays Terminating")

		held := func() api.SwitchVLAN {
			GinkgoHelper()
			var holds []api.SwitchVLAN
			for _, v := range vlansOn(sw) {
				if v.Spec.VLANID == 4003 {
					holds = append(holds, v)
				}
			}
			Expect(holds).To(HaveLen(1), "exactly one placeholder holds the forged VLAN ID")
			return holds[0]
		}
		hold := held()
		Expect(hold.Spec.ManagementPolicy).To(Equal(api.VLANManagementPolicyObserve))
		Expect(hold.Spec.Members).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet5", TaggingMode: "tagged"}, {InterfaceName: "Ethernet9", TaggingMode: "untagged"}}),
			"a port the forged VLAN may still carry on the switch is not held, so the release group would not remove it")

		By("another Subnet of own6-b gets the port: its VPC records it")
		Expect(k8sClient.Create(ctx, subnet("own6-b2", "own6-b", "10.115.3.0/24", tagged("Ethernet5")))).To(Succeed())
		reconcileSubnet(c, "own6-b2")
		reconcileSubnet(c, "own6-b2")
		Expect(recordedVLANMembers(getSubnet("own6-b2"))[sw]).To(ConsistOf(HaveField("InterfaceName", "Ethernet5")), "%v", compiled("own6-b2"))
		Expect(recordedVLANMembers(getSubnet("own6-b1"))[sw]).To(ConsistOf(HaveField("InterfaceName", "Ethernet5")))

		By("a Subnet of own6-c is refused the port while own6-b records it")
		Expect(k8sClient.Create(ctx, subnet("own6-c1", "own6-c", "10.115.4.0/24", tagged("Ethernet5")))).To(Succeed())
		reconcileSubnet(c, "own6-c1")
		reconcileSubnet(c, "own6-c1")
		Expect(recordedVLANMembers(getSubnet("own6-c1"))[sw]).To(BeEmpty())

		By("own6-b's Subnets let the port go and their records are pruned (simulated: proven off the switch)")
		for _, name := range []string{"own6-b1", "own6-b2"} {
			s := getSubnet(name)
			s.Spec.Attachments = nil
			Expect(k8sClient.Update(ctx, s)).To(Succeed())
			v := getVLAN(subnetProductName(name, sw))
			v.Spec.Members = nil
			Expect(k8sClient.Update(ctx, v)).To(Succeed())
			s = getSubnet(name)
			s.Status.VLANMembers = nil
			Expect(k8sClient.Status().Update(ctx, s)).To(Succeed())
		}

		By("the hold still lists the port and refuses it to own6-c, whose port would be in the held VLAN on the switch")
		reconcileSubnet(c, "own6-c1")
		reconcileSubnet(c, "own6-c1")
		Expect(recordedVLANMembers(getSubnet("own6-c1"))[sw]).To(BeEmpty(), "own6-c1 got a port that is still in held VLAN 4003")
		Expect(compiled("own6-c1").Message).To(ContainSubstring(hold.Name))
		Expect(held().Spec.Members).To(ContainElement(api.SwitchVLANMember{InterfaceName: "Ethernet5", TaggingMode: "tagged"}))
	})

	It("leaves out and reports an attachment beyond the bound of the member record, and keeps the recorded ones", func() {
		const sw = "own4-leaf"
		fabric(sw, "10.255.113.1", "own4-a")
		defer func(perSwitch, all int) { maxRecordedMembersPerSwitch, maxRecordedMembers = perSwitch, all }(maxRecordedMembersPerSwitch, maxRecordedMembers)
		maxRecordedMembersPerSwitch = 2
		att := func(port string) api.SubnetAttachment {
			return api.SubnetAttachment{Switch: sw, InterfaceName: port, Tagged: true}
		}
		Expect(k8sClient.Create(ctx, subnet("own4-a1", "own4-a", "10.113.1.0/24", att("Ethernet1"), att("Ethernet2"), att("Ethernet3")))).To(Succeed())
		c := compiler(3830)
		reconcileVPC(c, "own4-a")
		reconcileSubnet(c, "own4-a1")
		reconcileSubnet(c, "own4-a1")
		Expect(recordedVLANMembers(getSubnet("own4-a1"))[sw]).To(HaveLen(2))
		Expect(getVLAN(subnetProductName("own4-a1", sw)).Spec.Members).To(HaveLen(2))
		cond := compiled("own4-a1")
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(intentReasonNotRepresentable))
		Expect(cond.Message).To(ContainSubstring("Ethernet3 is left out"))
	})

	It("reports ProductPolicy=False on every intent object when the admission policy is not in force", func() {
		const sw = "own5-leaf"
		fabric(sw, "10.255.114.1", "own5-a")
		Expect(k8sClient.Create(ctx, subnet("own5-a1", "own5-a", "10.114.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet1"}))).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.External{ObjectMeta: metav1.ObjectMeta{Name: "own5-e"}, Spec: api.ExternalSpec{VPC: "own5-a", Switch: sw, InterfaceName: "Ethernet48",
			Address: "192.0.2.51/31", Peer: api.ExternalPeer{Address: "192.0.2.50", ASN: 64999}}})).To(Succeed())
		c := compiler(3840)
		c.ProductPolicy = NewProductPolicyState("no ValidatingAdmissionPolicy labelled sonic.k8c.io/policy=intent-products is installed")
		reconcileVPC(c, "own5-a")
		reconcileSubnet(c, "own5-a1")
		_, err := (&ExternalReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "own5-e"}})
		Expect(err).NotTo(HaveOccurred())
		vpc, ext := &api.VPC{}, &api.External{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "own5-a"}, vpc)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "own5-e"}, ext)).To(Succeed())
		for _, conds := range [][]metav1.Condition{vpc.Status.Conditions, getSubnet("own5-a1").Status.Conditions, ext.Status.Conditions} {
			cond := meta.FindStatusCondition(conds, api.IntentConditionProductPolicy)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Message).To(ContainSubstring("intent-products"))
		}
		By("and drops the condition once it is")
		c.ProductPolicy.Set("")
		reconcileSubnet(c, "own5-a1")
		Expect(meta.FindStatusCondition(getSubnet("own5-a1").Status.Conditions, api.IntentConditionProductPolicy)).To(BeNil())
		Expect(controllerutil.ContainsFinalizer(getSubnet("own5-a1"), intentSubnetFinalizer)).To(BeTrue())
	})
})
