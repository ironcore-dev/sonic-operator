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

	// A Subnet that went without its finalizer (an administrator removed it,
	// or it was deleted while the manager ran a version without one): its
	// product SwitchVLAN would stay Terminating forever on the intent-vlan
	// finalizer, or be deleted with the ports still in the VLAN. The sweeper
	// releases it to Observe, or holds it with a placeholder.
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
		reconcileSubnet(c, "own2-a1")
		released := getVLAN(subnetProductName("own2-a1", sw))
		Expect(metav1.GetControllerOf(released)).To(BeNil())
		Expect(released.Finalizers).NotTo(ContainElement(intentVLANFinalizer))
		Expect(released.Spec.ManagementPolicy).To(Equal(api.VLANManagementPolicyObserve))
		Expect(released.Spec.Members).To(ContainElement(api.SwitchVLANMember{InterfaceName: "Ethernet1", TaggingMode: "untagged"}))
		Expect(released.Annotations[IntentReleasedByAnnotation]).To(Equal(releasedBy(intentKindSubnet, a1)))
		By("a new Subnet of the same name does not take it over")
		Expect(k8sClient.Create(ctx, subnet("own2-a1", "own2-a", "10.111.1.0/24"))).To(Succeed())
		reconcileSubnet(c, "own2-a1")
		reconcileSubnet(c, "own2-a1")
		Expect(metav1.GetControllerOf(getVLAN(subnetProductName("own2-a1", sw)))).To(BeNil())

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
		reconcileSubnet(c, "own2-a2")
		reconcileSubnet(c, "own2-a2")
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

	It("ignores, rather than holds, a forged dependent of a gone Subnet that has another name or no members", func() {
		const sw = "own3-leaf"
		fabric(sw, "10.255.112.1", "own3-a")
		Expect(k8sClient.Create(ctx, subnet("own3-a1", "own3-a", "10.112.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet1"}))).To(Succeed())
		c := compiler(3820)
		reconcileVPC(c, "own3-a")
		reconcileSubnet(c, "own3-a1")
		reconcileSubnet(c, "own3-a1")
		a1 := getSubnet("own3-a1")
		forged := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: "zz-own3-forged", Finalizers: []string{intentVLANFinalizer},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: intentKindSubnet, Name: a1.Name, UID: a1.UID, Controller: ptrTo(true)}}},
			Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: 4000, ManagementPolicy: api.VLANManagementPolicyManage,
				ReconcilePolicy: api.VLANReconcilePolicyAdditive, DeletionPolicy: api.VLANDeletionPolicyOrphan,
				Members: []api.SwitchVLANMember{{InterfaceName: "Ethernet9", TaggingMode: "untagged"}}}}
		Expect(k8sClient.Create(ctx, forged)).To(Succeed())
		a1.Finalizers = nil
		Expect(k8sClient.Update(ctx, a1)).To(Succeed())
		Expect(k8sClient.Delete(ctx, a1)).To(Succeed())
		Expect(k8sClient.Delete(ctx, forged)).To(Succeed())
		reconcileSubnet(c, "own3-a1")
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: forged.Name}, &api.SwitchVLAN{}))
		}).Should(BeTrue())
		for _, v := range vlansOn(sw) {
			Expect(v.Spec.VLANID).NotTo(Equal(uint32(4000)), "the forged VLAN ID is held by %s", v.Name)
		}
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
		c.ProductPolicyProblem = "no ValidatingAdmissionPolicy labelled sonic.k8c.io/policy=intent-products is installed"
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
		c.ProductPolicyProblem = ""
		reconcileSubnet(c, "own5-a1")
		Expect(meta.FindStatusCondition(getSubnet("own5-a1").Status.Conditions, api.IntentConditionProductPolicy)).To(BeNil())
		Expect(controllerutil.ContainsFinalizer(getSubnet("own5-a1"), intentSubnetFinalizer)).To(BeTrue())
	})
})
