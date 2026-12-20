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

// isolationFaultClient injects failures into Create and Update.
type isolationFaultClient struct {
	client.Client
	create func(context.Context, client.Client, client.Object, ...client.CreateOption) error
	update func(context.Context, client.Client, client.Object, ...client.UpdateOption) error
}

func (c *isolationFaultClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if c.create != nil {
		return c.create(ctx, c.Client, obj, opts...)
	}
	return c.Client.Create(ctx, obj, opts...)
}

func (c *isolationFaultClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if c.update != nil {
		return c.update(ctx, c.Client, obj, opts...)
	}
	return c.Client.Update(ctx, obj, opts...)
}

// Tenant isolation of the intent layer: no sequence of events puts a port of
// one VPC into a VLAN or VNI of another VPC, or gives a VLAN ID on a switch to
// another tenant while ports of the first are still in it.
var _ = Describe("Intent tenant isolation", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	manage := func(sw string) api.NetworkResourceSpec {
		return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
	}
	// fabric creates the switches with their labels and a VXLAN tunnel each,
	// and the other objects.
	fabric := func(switches map[string]map[string]string, objs ...client.Object) {
		GinkgoHelper()
		n := 0
		for sw, labels := range switches {
			n++
			Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: labels}})).To(Succeed())
			Expect(k8sClient.Create(ctx, &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"},
				Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage(sw), Name: "vtep", SourceAddress: api.RedundancyIPv4("10.255.30." + string(rune('0'+n))), EVPNNVO: "nvo"}})).To(Succeed())
		}
		for _, obj := range objs {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}
	}
	vpc := func(name string) *api.VPC {
		return &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{name: "y"}}}}
	}
	subnet := func(name, vpcName, prefix string, attachments ...api.SubnetAttachment) *api.Subnet {
		return &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SubnetSpec{VPC: vpcName, Prefix: api.NetworkPrefix(prefix), Attachments: attachments}}
	}
	compiler := func(cl client.Client, vlanMin uint32) *IntentCompiler {
		GinkgoHelper()
		c := &IntentCompiler{Client: cl, APIReader: k8sClient, VLANMin: vlanMin, VLANMax: vlanMin + 9, VNIMin: 7800000 + vlanMin, VNIMax: 7800009 + vlanMin, RouteTargetASN: 65000}
		Expect(c.Validate()).To(Succeed())
		return c
	}
	reconcileVPC := func(c *IntentCompiler, name string) {
		GinkgoHelper()
		_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(err).NotTo(HaveOccurred())
	}
	subnetReconcile := func(c *IntentCompiler, name string) error {
		_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		return err
	}
	reconcileSubnet := func(c *IntentCompiler, name string) {
		GinkgoHelper()
		Expect(subnetReconcile(c, name)).To(Succeed())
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
	gone := func(obj client.Object, name string) bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: name}, obj))
	}
	compiled := func(name string) *metav1.Condition {
		return meta.FindStatusCondition(getSubnet(name).Status.Conditions, api.IntentConditionCompiled)
	}
	recorded := func(name, sw string) []api.SwitchVLANMember {
		GinkgoHelper()
		members, ok := recordedVLANMembers(getSubnet(name))[sw]
		Expect(ok).To(BeTrue(), "the status of Subnet %s records switch %s", name, sw)
		return members
	}
	// gcForeground does what the garbage collector does for a foreground
	// deletion of a Subnet: it deletes the dependents first.
	gcForeground := func(s *api.Subnet, sw string) {
		GinkgoHelper()
		Expect(k8sClient.Delete(ctx, s, client.PropagationPolicy(metav1.DeletePropagationForeground))).To(Succeed())
		name := intentObjectName("subnet", s.Name, sw)
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: name}}))).To(Succeed())
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: name}}))).To(Succeed())
	}
	// gcFinish removes the garbage collector's own finalizer once our
	// finalizer is gone, as the garbage collector would.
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

	It("never puts a port of another VPC into a Subnet's VLAN through a forged product", func() {
		const sw, sw2 = "iso1-leaf1", "iso1-leaf2"
		fabric(map[string]map[string]string{sw: {"iso1-a": "y"}, sw2: {"iso1-b": "y"}},
			vpc("iso1-a"), vpc("iso1-b"),
			subnet("iso1-a1", "iso1-a", "10.60.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet1"}),
			subnet("iso1-b1", "iso1-b", "10.70.1.0/24"))
		c := compiler(k8sClient, 3580)
		reconcileVPC(c, "iso1-a")
		reconcileVPC(c, "iso1-b")
		for range 2 {
			reconcileSubnet(c, "iso1-a1")
			reconcileSubnet(c, "iso1-b1")
		}
		a1 := getVLAN(intentObjectName("subnet", "iso1-a1", sw))
		Expect(a1.Spec.Members).To(ContainElement(api.SwitchVLANMember{InterfaceName: "Ethernet1", TaggingMode: "untagged"}))
		Expect(a1.Finalizers).To(ContainElement(intentVLANFinalizer))
		Expect(recorded("iso1-a1", sw)).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet1", TaggingMode: "untagged"}}), "recorded before the SwitchVLAN carries it")
		b1 := getSubnet("iso1-b1")
		Expect(b1.Status.VLANID).NotTo(BeZero())

		By("the platform team adds leaf1 to VPC iso1-b")
		s := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: sw}, s)).To(Succeed())
		s.Labels["iso1-b"] = "y"
		Expect(k8sClient.Update(ctx, s)).To(Succeed())

		By("a user who can only create device objects creates iso1-b1's product on leaf1 first, with iso1-a's port")
		forged := &api.SwitchVLAN{
			ObjectMeta: metav1.ObjectMeta{
				Name:   intentObjectName("subnet", "iso1-b1", sw),
				Labels: map[string]string{api.IntentKindLabel: intentKindSubnet, api.IntentNameLabel: "iso1-b1"},
				// No blockOwnerDeletion: needs no permission on subnets/finalizers.
				OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: intentKindSubnet, Name: "iso1-b1", UID: b1.UID, Controller: ptrTo(true)}},
			},
			Spec: api.SwitchVLANSpec{
				SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: b1.Status.VLANID,
				ManagementPolicy: api.VLANManagementPolicyManage, ReconcilePolicy: api.VLANReconcilePolicyAdditive, DeletionPolicy: api.VLANDeletionPolicyOrphan,
				Members: []api.SwitchVLANMember{{InterfaceName: "Ethernet1", TaggingMode: "tagged"}},
			},
		}
		Expect(k8sClient.Create(ctx, forged)).To(Succeed())

		reconcileSubnet(c, "iso1-b1")
		reconcileSubnet(c, "iso1-b1")
		// The forged object is not iso1-b1's product: its status does not
		// record it. It is neither recorded, nor mapped into iso1-b1's VNI,
		// nor changed; the switch is frozen for iso1-b1 until it is gone.
		Expect(recordedVLANMembers(getSubnet("iso1-b1"))[sw]).To(BeEmpty(), "Ethernet1 is iso1-a's untagged port; iso1-b1 (another VPC) must not get it")
		Expect(gone(&api.SwitchVLANVNI{}, forged.Name)).To(BeTrue(), "the VLAN with iso1-a's port is mapped into iso1-b's VNI")
		Expect(getSubnet("iso1-b1").Status.DeviceObjects).NotTo(ContainElement(HaveField("Name", forged.Name)))
		Expect(getVLAN(forged.Name).Spec).To(Equal(forged.Spec), "the compiler changed an object it does not own")
		Expect(compiled("iso1-b1").Message).To(ContainSubstring("does not record it as its product"))
		Expect(getVLAN(a1.Name).Spec.Members).To(Equal(a1.Spec.Members), "iso1-a1 keeps its port")

		By("once the forged object is gone, iso1-b1 compiles on leaf1 without the port")
		Expect(k8sClient.Delete(ctx, getVLAN(forged.Name))).To(Succeed())
		reconcileSubnet(c, "iso1-b1")
		reconcileSubnet(c, "iso1-b1")
		var vlans []string
		for _, d := range getSubnet("iso1-b1").Status.DeviceObjects {
			if d.Kind == "SwitchVLAN" && d.Switch == sw {
				vlans = append(vlans, d.Name)
				Expect(getVLAN(d.Name).Spec.Members).To(BeEmpty())
			}
		}
		Expect(vlans).To(HaveLen(1))
		Expect(recorded("iso1-b1", sw)).To(BeEmpty())
	})

	It("keeps a switch unchanged when a forged product meets a Subnet whose status records nothing", func() {
		const sw = "iso2-leaf"
		fabric(map[string]map[string]string{sw: {"iso2-a": "y"}},
			vpc("iso2-a"), vpc("iso2-b"),
			subnet("iso2-a1", "iso2-a", "10.61.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet2"}),
			subnet("iso2-b1", "iso2-b", "10.71.1.0/24"))
		c := compiler(k8sClient, 3610)
		reconcileVPC(c, "iso2-a")
		reconcileVPC(c, "iso2-b")
		for range 2 {
			reconcileSubnet(c, "iso2-a1")
			reconcileSubnet(c, "iso2-b1")
		}
		b1 := getSubnet("iso2-b1")
		Expect(b1.Status.VLANID).NotTo(BeZero())
		Expect(b1.Status.DeviceObjects).To(BeEmpty(), "iso2-b has no switch yet")

		By("a forged product of iso2-b1 with iso2-a's port, before iso2-b1 has any product")
		name := intentObjectName("subnet", "iso2-b1", sw)
		forged := &api.SwitchVLAN{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{api.IntentKindLabel: intentKindSubnet, api.IntentNameLabel: "iso2-b1"},
				OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: intentKindSubnet, Name: "iso2-b1", UID: b1.UID, Controller: ptrTo(true)}}},
			Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: b1.Status.VLANID,
				ManagementPolicy: api.VLANManagementPolicyManage, ReconcilePolicy: api.VLANReconcilePolicyAdditive, DeletionPolicy: api.VLANDeletionPolicyOrphan,
				Members: []api.SwitchVLANMember{{InterfaceName: "Ethernet2", TaggingMode: "tagged"}}},
		}
		Expect(k8sClient.Create(ctx, forged)).To(Succeed())
		s := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: sw}, s)).To(Succeed())
		s.Labels["iso2-b"] = "y"
		Expect(k8sClient.Update(ctx, s)).To(Succeed())
		reconcileSubnet(c, "iso2-b1")
		reconcileSubnet(c, "iso2-b1")

		Expect(gone(&api.SwitchVLANVNI{}, name)).To(BeTrue(), "the VLAN with iso2-a's port is never mapped into iso2-b's VNI")
		Expect(getVLAN(name).Spec.Members).To(Equal(forged.Spec.Members), "members that cannot be verified are neither kept on trust nor guessed at")
		Expect(compiled("iso2-b1").Reason).To(Equal(intentReasonConflict))
		Expect(compiled("iso2-b1").Message).To(ContainSubstring("does not record"))
	})

	It("never re-learns the members of a Subnet whose status was lost, freezes its switch, and holds its old ports when it is deleted", func() {
		const sw = "iso3-leaf"
		fabric(map[string]map[string]string{sw: {"iso3-a": "y"}},
			vpc("iso3-a"), vpc("iso3-b"),
			subnet("iso3-a1", "iso3-a", "10.62.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet3"}, api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet4", Tagged: true}))
		c := compiler(k8sClient, 3620)
		reconcileVPC(c, "iso3-a")
		reconcileSubnet(c, "iso3-a1")
		reconcileSubnet(c, "iso3-a1")
		name := intentObjectName("subnet", "iso3-a1", sw)
		want := []api.SwitchVLANMember{{InterfaceName: "Ethernet3", TaggingMode: "untagged"}, {InterfaceName: "Ethernet4", TaggingMode: "tagged"}}
		Expect(getVLAN(name).Spec.Members).To(Equal(want))
		oldVLAN := getSubnet("iso3-a1").Status.VLANID

		By("removing the attachment of Ethernet4: the port stays in the VLAN on the switch")
		a1 := getSubnet("iso3-a1")
		a1.Spec.Attachments = a1.Spec.Attachments[:1]
		Expect(k8sClient.Update(ctx, a1)).To(Succeed())
		reconcileSubnet(c, "iso3-a1")
		Expect(getVLAN(name).Spec.Members).To(Equal(want))

		By("losing the Subnet's status: nothing is re-learned; the switch is frozen and its products run unchanged")
		a1 = getSubnet("iso3-a1")
		a1.Status = api.SubnetStatus{}
		Expect(k8sClient.Status().Update(ctx, a1)).To(Succeed())
		reconcileSubnet(c, "iso3-a1")
		reconcileSubnet(c, "iso3-a1")
		a1 = getSubnet("iso3-a1")
		Expect(a1.Status.VLANID).NotTo(Equal(oldVLAN), "the old products' VLAN ID counts as used")
		Expect(getVLAN(name).Spec.Members).To(Equal(want))
		Expect(recordedVLANMembers(a1)).NotTo(HaveKey(sw))
		Expect(a1.Status.DeviceObjects).To(BeEmpty())
		Expect(compiled("iso3-a1").Reason).To(Equal(intentReasonConflict))
		Expect(compiled("iso3-a1").Message).To(ContainSubstring("or the status was lost"))

		By("never giving the removed attachment's port to another VPC")
		s := &api.Switch{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: sw}, s)).To(Succeed())
		s.Labels["iso3-b"] = "y"
		Expect(k8sClient.Update(ctx, s)).To(Succeed())
		Expect(k8sClient.Create(ctx, subnet("iso3-b1", "iso3-b", "10.72.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet4", Tagged: true}))).To(Succeed())
		reconcileVPC(c, "iso3-b")
		reconcileSubnet(c, "iso3-b1")
		reconcileSubnet(c, "iso3-b1")
		Expect(getVLAN(intentObjectName("subnet", "iso3-b1", sw)).Spec.Members).To(BeEmpty())
		Expect(compiled("iso3-b1").Message).To(ContainSubstring("Ethernet4 is left out"))

		By("the documented procedure: deleting the Subnet holds the old VLAN ID and ports before it goes")
		Expect(k8sClient.Delete(ctx, a1)).To(Succeed())
		reconcileSubnet(c, "iso3-a1")
		Expect(gone(&api.Subnet{}, "iso3-a1")).To(BeTrue())
		held := getVLAN(heldVLANNameFor(a1, sw, oldVLAN))
		Expect(held.Spec.VLANID).To(Equal(oldVLAN))
		Expect(held.Spec.Members).To(Equal(want))
		Expect(held.Spec.ManagementPolicy).To(Equal(api.VLANManagementPolicyObserve))
		Expect(getVLAN(name).Finalizers).NotTo(ContainElement(intentVLANFinalizer), "the garbage collector can delete the old product")
	})

	It("holds the VLAN ID and ports of a Subnet deleted in the foreground, also across a crash at each step", func() {
		const sw = "iso4-leaf"
		fabric(map[string]map[string]string{sw: {"iso4-c": "y", "iso4-d": "y"}},
			vpc("iso4-c"), vpc("iso4-d"),
			subnet("iso4-c1", "iso4-c", "10.80.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet3"}))
		c := compiler(k8sClient, 3590)
		reconcileVPC(c, "iso4-c")
		reconcileVPC(c, "iso4-d")
		reconcileSubnet(c, "iso4-c1")
		reconcileSubnet(c, "iso4-c1")
		c1 := getSubnet("iso4-c1")
		product := getVLAN(intentObjectName("subnet", "iso4-c1", sw))
		Expect(product.Spec.Members).NotTo(BeEmpty())

		By("kubectl delete --cascade=foreground (or a GitOps prune): the garbage collector deletes the dependents first")
		gcForeground(c1, sw)
		Expect(getVLAN(product.Name).DeletionTimestamp).NotTo(BeNil(), "the finalizer holds the SwitchVLAN")

		By("a crash before the placeholder is written")
		var failCreate, failUpdate atomic.Int32
		faulty := (&isolationFaultClient{Client: k8sClient,
			create: func(ctx context.Context, cl client.Client, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*api.SwitchVLAN); ok && failCreate.Add(-1) >= 0 {
					return errors.New("injected crash")
				}
				return cl.Create(ctx, obj, opts...)
			},
			update: func(ctx context.Context, cl client.Client, obj client.Object, opts ...client.UpdateOption) error {
				if failUpdate.Add(-1) >= 0 {
					return errors.New("injected crash")
				}
				return cl.Update(ctx, obj, opts...)
			},
		})
		fc := compiler(faulty, 3590)
		failCreate.Store(1)
		Expect(subnetReconcile(fc, "iso4-c1")).NotTo(Succeed())
		Expect(getSubnet("iso4-c1").Finalizers).To(ContainElement(intentSubnetFinalizer))
		Expect(getVLAN(product.Name).Finalizers).To(ContainElement(intentVLANFinalizer))

		By("a crash after the placeholder is written, before the SwitchVLAN's finalizer is removed")
		failUpdate.Store(1)
		Expect(subnetReconcile(fc, "iso4-c1")).NotTo(Succeed())
		held := getVLAN(heldVLANName(c1, sw))
		Expect(held.Spec.Members).To(Equal(product.Spec.Members))
		Expect(held.Spec.VLANID).To(Equal(c1.Status.VLANID))
		Expect(held.Spec.ManagementPolicy).To(Equal(api.VLANManagementPolicyObserve))
		Expect(metav1.GetControllerOf(held)).To(BeNil())

		By("a crash after the SwitchVLAN's finalizer is removed, before the Subnet's")
		faulty2 := (&isolationFaultClient{Client: k8sClient,
			update: func(ctx context.Context, cl client.Client, obj client.Object, opts ...client.UpdateOption) error {
				if _, ok := obj.(*api.Subnet); ok {
					return errors.New("injected crash")
				}
				return cl.Update(ctx, obj, opts...)
			},
		})
		Expect(subnetReconcile(compiler(faulty2, 3590), "iso4-c1")).NotTo(Succeed())
		Expect(gone(&api.SwitchVLAN{}, product.Name)).To(BeTrue())
		Expect(getSubnet("iso4-c1").Finalizers).To(ContainElement(intentSubnetFinalizer))

		By("completing the deletion; the placeholder that holds the ports is found, not written twice")
		reconcileSubnet(c, "iso4-c1")
		gcFinish("iso4-c1")
		Expect(getVLAN(held.Name).ResourceVersion).To(Equal(held.ResourceVersion))

		By("another tenant's Subnet on the same switch")
		Expect(k8sClient.Create(ctx, subnet("iso4-d1", "iso4-d", "10.90.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet3"}))).To(Succeed())
		reconcileSubnet(c, "iso4-d1")
		reconcileSubnet(c, "iso4-d1")
		d1 := getSubnet("iso4-d1")
		Expect(d1.Status.VLANID).NotTo(Equal(c1.Status.VLANID), "VLAN %d still has iso4-c1's Ethernet3 on %s (deletion policy Orphan)", c1.Status.VLANID, sw)
		Expect(getVLAN(intentObjectName("subnet", "iso4-d1", sw)).Spec.Members).To(BeEmpty(), "Ethernet3 is still in iso4-c1's VLAN on the switch")
	})

	It("holds the ports of a Subnet deleted in the background, also across a crash after the release", func() {
		const sw = "iso5-leaf"
		fabric(map[string]map[string]string{sw: {"iso5-a": "y"}},
			vpc("iso5-a"),
			subnet("iso5-a1", "iso5-a", "10.63.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet5"}))
		c := compiler(k8sClient, 3630)
		reconcileVPC(c, "iso5-a")
		reconcileSubnet(c, "iso5-a1")
		reconcileSubnet(c, "iso5-a1")
		a1 := getSubnet("iso5-a1")
		name := intentObjectName("subnet", "iso5-a1", sw)
		Expect(k8sClient.Delete(ctx, a1)).To(Succeed())
		faulty := (&isolationFaultClient{Client: k8sClient,
			update: func(ctx context.Context, cl client.Client, obj client.Object, opts ...client.UpdateOption) error {
				if _, ok := obj.(*api.Subnet); ok {
					return errors.New("injected crash")
				}
				return cl.Update(ctx, obj, opts...)
			},
		})
		Expect(subnetReconcile(compiler(faulty, 3630), "iso5-a1")).NotTo(Succeed())
		released := getVLAN(name)
		Expect(metav1.GetControllerOf(released)).To(BeNil())
		Expect(released.Finalizers).NotTo(ContainElement(intentVLANFinalizer), "a released SwitchVLAN is deleted by the administrator once the switch is clean")
		reconcileSubnet(c, "iso5-a1")
		Expect(gone(&api.Subnet{}, "iso5-a1")).To(BeTrue())
		Expect(gone(&api.SwitchVLAN{}, heldVLANName(a1, sw))).To(BeTrue(), "the released SwitchVLAN holds the ports; no placeholder")
		Expect(getVLAN(name).ResourceVersion).To(Equal(released.ResourceVersion))
	})

	It("keeps the ports of a SwitchVLAN that someone deletes while its Subnet exists", func() {
		const sw = "iso6-leaf"
		fabric(map[string]map[string]string{sw: {"iso6-a": "y", "iso6-b": "y"}},
			vpc("iso6-a"), vpc("iso6-b"),
			subnet("iso6-a1", "iso6-a", "10.64.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet6"}, api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet7"}))
		c := compiler(k8sClient, 3640)
		reconcileVPC(c, "iso6-a")
		reconcileVPC(c, "iso6-b")
		reconcileSubnet(c, "iso6-a1")
		reconcileSubnet(c, "iso6-a1")
		name := intentObjectName("subnet", "iso6-a1", sw)
		want := []api.SwitchVLANMember{{InterfaceName: "Ethernet6", TaggingMode: "untagged"}, {InterfaceName: "Ethernet7", TaggingMode: "untagged"}}

		By("removing the attachment of Ethernet7, then deleting the SwitchVLAN")
		a1 := getSubnet("iso6-a1")
		a1.Spec.Attachments = a1.Spec.Attachments[:1]
		Expect(k8sClient.Update(ctx, a1)).To(Succeed())
		reconcileSubnet(c, "iso6-a1")
		before := getVLAN(name)
		Expect(k8sClient.Delete(ctx, before)).To(Succeed())
		Expect(getVLAN(name).DeletionTimestamp).NotTo(BeNil(), "held by the finalizer")
		// The SwitchVLAN cannot be written again in this reconcile, so that
		// the record alone holds the ports for a while.
		noCreate := (&isolationFaultClient{Client: k8sClient,
			create: func(ctx context.Context, cl client.Client, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*api.SwitchVLAN); ok {
					return errors.New("injected crash")
				}
				return cl.Create(ctx, obj, opts...)
			},
		})
		Expect(subnetReconcile(compiler(noCreate, 3640), "iso6-a1")).NotTo(Succeed())
		Expect(gone(&api.SwitchVLAN{}, name)).To(BeTrue(), "let go once the members are recorded")
		Expect(recorded("iso6-a1", sw)).To(Equal(want))

		By("another VPC's Subnet asking for Ethernet7 while the SwitchVLAN does not exist")
		Expect(k8sClient.Create(ctx, subnet("iso6-b1", "iso6-b", "10.74.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet7"}))).To(Succeed())
		reconcileSubnet(c, "iso6-b1")
		reconcileSubnet(c, "iso6-b1")
		Expect(getVLAN(intentObjectName("subnet", "iso6-b1", sw)).Spec.Members).To(BeEmpty())
		Expect(compiled("iso6-b1").Message).To(ContainSubstring("Ethernet7 is left out"))

		By("writing the SwitchVLAN again from the record, with the removed attachment's port")
		reconcileSubnet(c, "iso6-a1")
		after := getVLAN(name)
		Expect(after.UID).NotTo(Equal(before.UID))
		Expect(after.Spec.Members).To(Equal(want))
	})

	It("records a new member before the SwitchVLAN carries it", func() {
		const sw = "iso7-leaf"
		fabric(map[string]map[string]string{sw: {"iso7-a": "y", "iso7-b": "y"}},
			vpc("iso7-a"), vpc("iso7-b"),
			subnet("iso7-a1", "iso7-a", "10.65.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet8"}))
		c := compiler(k8sClient, 3650)
		reconcileVPC(c, "iso7-a")
		reconcileVPC(c, "iso7-b")
		name := intentObjectName("subnet", "iso7-a1", sw)

		By("a crash after the record, before the SwitchVLAN is created")
		faulty := (&isolationFaultClient{Client: k8sClient,
			create: func(ctx context.Context, cl client.Client, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*api.SwitchVLAN); ok {
					return errors.New("injected crash")
				}
				return cl.Create(ctx, obj, opts...)
			},
		})
		Expect(subnetReconcile(compiler(faulty, 3650), "iso7-a1")).NotTo(Succeed())
		Expect(gone(&api.SwitchVLAN{}, name)).To(BeTrue())
		Expect(recorded("iso7-a1", sw)).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet8", TaggingMode: "untagged"}}))

		By("the recorded port is held against another VPC")
		Expect(k8sClient.Create(ctx, subnet("iso7-b1", "iso7-b", "10.75.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet8", Tagged: true}))).To(Succeed())
		reconcileSubnet(c, "iso7-b1")
		reconcileSubnet(c, "iso7-b1")
		Expect(getVLAN(intentObjectName("subnet", "iso7-b1", sw)).Spec.Members).To(BeEmpty())

		By("the next reconcile creates the SwitchVLAN")
		reconcileSubnet(c, "iso7-a1")
		Expect(getVLAN(name).Spec.Members).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet8", TaggingMode: "untagged"}}))
	})

	It("never tears down a running Subnet when another running one records the same VLAN", func() {
		const sw = "iso8-leaf"
		fabric(map[string]map[string]string{sw: {"iso8-a": "y"}},
			vpc("iso8-a"),
			subnet("iso8-old", "iso8-a", "10.66.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet10"}))
		c := compiler(k8sClient, 3660)
		reconcileVPC(c, "iso8-a")
		reconcileSubnet(c, "iso8-old")
		reconcileSubnet(c, "iso8-old")
		Expect(k8sClient.Create(ctx, subnet("iso8-new", "iso8-a", "10.66.2.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet11"}))).To(Succeed())
		reconcileSubnet(c, "iso8-new")
		reconcileSubnet(c, "iso8-new")
		oldVLAN := getVLAN(intentObjectName("subnet", "iso8-old", sw))
		newVLAN := getVLAN(intentObjectName("subnet", "iso8-new", sw))
		oldVNI := &api.SwitchVLANVNI{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: oldVLAN.Name}, oldVNI)).To(Succeed())
		Expect(oldVLAN.Spec.VLANID).NotTo(Equal(newVLAN.Spec.VLANID))

		By("an edited status: the older Subnet now records the newer one's VLAN")
		old := getSubnet("iso8-old")
		old.Status.VLANID = newVLAN.Spec.VLANID
		Expect(k8sClient.Status().Update(ctx, old)).To(Succeed())
		for range 2 {
			reconcileSubnet(c, "iso8-new")
			reconcileSubnet(c, "iso8-old")
		}
		for _, v := range []*api.SwitchVLAN{oldVLAN, newVLAN} {
			got := getVLAN(v.Name)
			Expect(metav1.GetControllerOf(got)).NotTo(BeNil(), "%s is not released", v.Name)
			Expect(got.Spec.ManagementPolicy).To(Equal(api.VLANManagementPolicyManage), v.Name)
			Expect(got.Spec.Members).To(Equal(v.Spec.Members), v.Name)
			vni := &api.SwitchVLANVNI{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: v.Name}, vni)).To(Succeed(), "%s keeps its L2VNI", v.Name)
			Expect(vni.Spec.VLANID).To(Equal(v.Spec.VLANID), "%s: no SwitchVLANVNI maps another Subnet's VLAN", v.Name)
		}
		// Whichever keeps the value (creation times of the same second are
		// ordered by UID), the edited Subnet reports the conflict.
		Expect(compiled("iso8-old").Reason).To(Equal(intentReasonConflict))
	})

	It("offers a safe way out for a Subnet whose status was lost, also after the allocator flags changed", func() {
		const sw = "iso9-leaf"
		fabric(map[string]map[string]string{sw: {"iso9-a": "y", "iso9-b": "y"}},
			vpc("iso9-a"), vpc("iso9-b"),
			subnet("iso9-a1", "iso9-a", "10.67.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet20"}))
		c := compiler(k8sClient, 3670)
		reconcileVPC(c, "iso9-a")
		reconcileVPC(c, "iso9-b")
		reconcileSubnet(c, "iso9-a1")
		reconcileSubnet(c, "iso9-a1")
		a1 := getSubnet("iso9-a1")
		vlan := a1.Status.VLANID
		name := intentObjectName("subnet", "iso9-a1", sw)

		By("losing the status and changing the VLAN range")
		a1.Status = api.SubnetStatus{}
		Expect(k8sClient.Status().Update(ctx, a1)).To(Succeed())
		moved := compiler(k8sClient, 3680)
		reconcileSubnet(moved, "iso9-a1")
		Expect(compiled("iso9-a1").Reason).To(Equal(intentReasonConflict))
		Expect(compiled("iso9-a1").Message).To(ContainSubstring("A lost status"))
		lost := getSubnet("iso9-a1")
		Expect(lost.Status.VLANID).NotTo(Equal(vlan), "nothing is re-learned from the old products")
		Expect(getVLAN(name).Spec.VLANID).To(Equal(vlan), "the old products run unchanged")

		By("deleting the Subnet's own SwitchVLAN does not free it")
		Expect(k8sClient.Delete(ctx, getVLAN(name))).To(Succeed())
		reconcileSubnet(moved, "iso9-a1")
		Expect(getVLAN(name).Finalizers).To(ContainElement(intentVLANFinalizer))

		By("the documented way out: deleting the Subnet, in the foreground")
		gcForeground(getSubnet("iso9-a1"), sw)
		reconcileSubnet(moved, "iso9-a1")
		gcFinish("iso9-a1")
		Expect(gone(&api.SwitchVLAN{}, name)).To(BeTrue())
		held := getVLAN(heldVLANNameFor(lost, sw, vlan))
		Expect(held.Spec.VLANID).To(Equal(vlan))
		Expect(held.Spec.Members).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet20", TaggingMode: "untagged"}}))

		By("the VLAN ID and the port are not handed to another tenant")
		Expect(k8sClient.Create(ctx, subnet("iso9-b1", "iso9-b", "10.77.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet20"}))).To(Succeed())
		reconcileSubnet(c, "iso9-b1")
		reconcileSubnet(c, "iso9-b1")
		Expect(getSubnet("iso9-b1").Status.VLANID).NotTo(Equal(vlan))
		Expect(getVLAN(intentObjectName("subnet", "iso9-b1", sw)).Spec.Members).To(BeEmpty())
	})

	It("selects a Subnet's SwitchVLANVNI only on a switch of the Subnet", func() {
		const sw, other = "iso10-leaf", "iso10-other"
		fabric(map[string]map[string]string{sw: {"iso10-a": "y"}, other: {}},
			vpc("iso10-a"),
			subnet("iso10-a1", "iso10-a", "10.68.1.0/24"))
		c := compiler(k8sClient, 3690)
		reconcileVPC(c, "iso10-a")
		reconcileSubnet(c, "iso10-a1")
		reconcileSubnet(c, "iso10-a1")
		a1 := getSubnet("iso10-a1")
		Expect(a1.Status.Switches).To(Equal([]string{sw}))
		own := &api.SwitchVLANVNI{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: intentObjectName("subnet", "iso10-a1", sw)}, own)).To(Succeed())
		Expect(verifySubnetMapping(ctx, k8sClient, sw, own)).To(BeTrue())

		By("a forged copy on a switch outside the Subnet's VPC")
		forged := own.DeepCopy()
		forged.ObjectMeta = metav1.ObjectMeta{Name: intentObjectName("subnet", "iso10-a1", other), Labels: own.Labels, OwnerReferences: own.OwnerReferences}
		forged.Spec.SwitchRef.Name = other
		Expect(k8sClient.Create(ctx, forged)).To(Succeed())
		Expect(verifySubnetMapping(ctx, k8sClient, other, forged)).To(BeFalse())
		Expect(verifySubnetMapping(ctx, k8sClient, sw, forged)).To(BeFalse(), "it is not on the switch being compiled")
	})
})
