// SPDX-License-Identifier: Apache-2.0

package controller

// The trust rule of the intent compiler (see the header of
// intent_controller.go): the only evidence of the compiler's past is what the
// manager wrote into intent objects' status. Each spec here reproduces a way a
// party that may write device objects (or a tenant, who may write an intent
// object's spec and metadata) got around an earlier rule, and failed before
// the rule was made the only one.

import (
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

var _ = Describe("Intent trust rule without the policy", func() {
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
	owner := func(kind, name string, uid types.UID) []metav1.OwnerReference {
		return []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: kind, Name: name, UID: uid, Controller: ptrTo(true)}}
	}

	// "Lost status" evidence manufactured by a forger: a Subnet that carried
	// its finalizer but recorded no VLAN ID was taken to have lost its status,
	// and the members of a forged product were re-learned. Nothing is learned
	// from a device object any more: the forged product freezes its switch
	// for the Subnet, and it is never recorded.
	It("never records a port nobody asked for from a forged product, whatever the Subnet's metadata says", func() {
		const sw = "zr1-leaf"
		fabric(sw, "10.255.201.1", "zr1-a")
		Expect(k8sClient.Create(ctx, vpc("zr1-a"))).To(Succeed())
		c := compiler(3910)
		reconcileVPC(c, "zr1-a")
		Expect(k8sClient.Create(ctx, subnet("zr1-a1", "zr1-a", "10.201.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet1"}))).To(Succeed())
		a1 := getSubnet("zr1-a1")
		name := subnetProductName("zr1-a1", sw)
		forged := metav1.ObjectMeta{Name: name, Labels: map[string]string{api.IntentKindLabel: intentKindSubnet, api.IntentNameLabel: "zr1-a1"}, OwnerReferences: owner(intentKindSubnet, "zr1-a1", a1.UID)}

		By("step 1: only a forged SwitchVLAN (no SwitchVLANVNI) exists at the first reconcile")
		Expect(k8sClient.Create(ctx, &api.SwitchVLAN{ObjectMeta: forged,
			Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: 3915,
				ManagementPolicy: api.VLANManagementPolicyManage, ReconcilePolicy: api.VLANReconcilePolicyAdditive, DeletionPolicy: api.VLANDeletionPolicyOrphan,
				Members: []api.SwitchVLANMember{{InterfaceName: "Ethernet77", TaggingMode: "untagged"}}}})).To(Succeed())
		reconcileSubnet(c, "zr1-a1")
		s := getSubnet("zr1-a1")
		// The forged VLAN ID counts as used; the Subnet gets another one.
		Expect(s.Status.VLANID).NotTo(BeEquivalentTo(3915))
		Expect(controllerutil.ContainsFinalizer(s, intentSubnetFinalizer)).To(BeTrue())

		By("step 2: the forger adds the matching SwitchVLANVNI (this event reconciles the Subnet through Owns)")
		rt := api.RouteIdentifier("65000:7803915")
		Expect(k8sClient.Create(ctx, &api.SwitchVLANVNI{ObjectMeta: *forged.DeepCopy(),
			Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage(sw), Tunnel: "vtep", VLANID: 3915, VNI: 7803915,
				RouteDistinguisher: "10.255.201.1:3915", ImportRouteTargets: []api.RouteIdentifier{rt}, ExportRouteTargets: []api.RouteIdentifier{rt}}})).To(Succeed())
		reconcileSubnet(c, "zr1-a1")
		reconcileSubnet(c, "zr1-a1")
		s = getSubnet("zr1-a1")
		v := &api.SwitchVLAN{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, v)).To(Succeed())
		Expect(recordedVLANMembers(s)[sw]).NotTo(ContainElement(HaveField("InterfaceName", "Ethernet77")),
			"a port nobody asked for became a recorded member of zr1-a1 (and stays in its VLAN and VNI)")
		Expect(s.Status.DeviceObjects).NotTo(ContainElement(HaveField("Name", name)), "the forged products are recorded as the Subnet's")
		Expect(v.Spec.Members).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet77", TaggingMode: "untagged"}}), "the compiler changed an object it does not own")
		cond := meta.FindStatusCondition(s.Status.Conditions, api.IntentConditionCompiled)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(intentReasonConflict))
		Expect(cond.Message).To(ContainSubstring("does not record it as its product"))

		By("the tenant sets its own finalizer and labels: still nothing is learned")
		s.Labels = map[string]string{api.IntentKindLabel: intentKindSubnet}
		Expect(k8sClient.Update(ctx, s)).To(Succeed())
		reconcileSubnet(c, "zr1-a1")
		Expect(recordedVLANMembers(getSubnet("zr1-a1"))[sw]).NotTo(ContainElement(HaveField("InterfaceName", "Ethernet77")))

		By("once the forged objects are gone, the switch is compiled with the attachment only")
		Expect(k8sClient.Delete(ctx, v)).To(Succeed())
		Expect(k8sClient.Delete(ctx, &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
		reconcileSubnet(c, "zr1-a1")
		reconcileSubnet(c, "zr1-a1")
		s = getSubnet("zr1-a1")
		Expect(recordedVLANMembers(s)[sw]).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet1", TaggingMode: "untagged"}}))
		Expect(s.Status.DeviceObjects).To(ContainElement(HaveField("Kind", "SwitchVLANVNI")))
	})

	// An External's port check was skipped when "the routed port exists",
	// which trusted any SwitchL3Interface whose controller reference names the
	// External. Only the External's status proves its routed port now.
	It("never makes another VPC's recorded Subnet port a routed port of an External via a forged SwitchL3Interface", func() {
		const sw = "zr2-leaf"
		fabric(sw, "10.255.202.1", "zr2-a", "zr2-b")
		Expect(k8sClient.Create(ctx, vpc("zr2-a"))).To(Succeed())
		Expect(k8sClient.Create(ctx, vpc("zr2-b"))).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchBGP{ObjectMeta: metav1.ObjectMeta{Name: sw + "-bgp"}, Spec: api.SwitchBGPSpec{NetworkResourceSpec: manage(sw), LocalASN: 65202, RouterID: "10.255.202.1"}})).To(Succeed())
		Expect(k8sClient.Create(ctx, subnet("zr2-a1", "zr2-a", "10.202.1.0/24", api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet7"}))).To(Succeed())
		c := compiler(3920)
		reconcileVPC(c, "zr2-a")
		reconcileVPC(c, "zr2-b")
		reconcileSubnet(c, "zr2-a1")
		reconcileSubnet(c, "zr2-a1")
		Expect(recordedVLANMembers(getSubnet("zr2-a1"))[sw]).To(ContainElement(HaveField("InterfaceName", "Ethernet7")))

		Expect(k8sClient.Create(ctx, &api.External{ObjectMeta: metav1.ObjectMeta{Name: "zr2-e"}, Spec: api.ExternalSpec{VPC: "zr2-b", Switch: sw, InterfaceName: "Ethernet7",
			Address: "192.0.2.61/31", Peer: api.ExternalPeer{Address: "192.0.2.60", ASN: 64999}}})).To(Succeed())
		ext := &api.External{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zr2-e"}, ext)).To(Succeed())

		By("a forged SwitchL3Interface under a non-product name names the External as controller")
		Expect(k8sClient.Create(ctx, &api.SwitchL3Interface{ObjectMeta: metav1.ObjectMeta{Name: "zz-zr2-forged", OwnerReferences: owner(intentKindExternal, "zr2-e", ext.UID)},
			Spec: api.SwitchL3InterfaceSpec{NetworkResourceSpec: manage(sw), Name: "Ethernet7", Addresses: []api.NetworkInterfaceAddress{"192.0.2.99/31"}}})).To(Succeed())
		for range 2 {
			_, err := (&ExternalReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zr2-e"}})
			Expect(err).NotTo(HaveOccurred())
		}
		l3 := &api.SwitchL3Interface{}
		err := k8sClient.Get(ctx, client.ObjectKey{Name: externalProductName("zr2-e")}, l3)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "External of VPC zr2-b made Ethernet7, recorded in VPC zr2-a's VLAN, its routed port (VRF %s)", l3.Spec.VRF)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zz-zr2-forged"}, &api.SwitchL3Interface{})).To(Succeed(), "the compiler deleted an object it does not own")
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zr2-e"}, ext)).To(Succeed())
		Expect(ext.Status.DeviceObjects).To(BeEmpty())
		Expect(meta.IsStatusConditionFalse(ext.Status.Conditions, api.IntentConditionCompiled)).To(BeTrue())

		By("without the forged object the port check refuses the port as well")
		Expect(k8sClient.Delete(ctx, &api.SwitchL3Interface{ObjectMeta: metav1.ObjectMeta{Name: "zz-zr2-forged"}})).To(Succeed())
		_, err = (&ExternalReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "zr2-e"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: externalProductName("zr2-e")}, l3))).To(BeTrue())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "zr2-e"}, ext)).To(Succeed())
		Expect(meta.FindStatusCondition(ext.Status.Conditions, api.IntentConditionCompiled).Message).To(ContainSubstring("Ethernet7"))
	})

	// An ask of a Subnet counted against others even when that Subnet can
	// never get the port: here the attachment is on a switch its own VPC does
	// not select (subnetMembers reports it and leaves it out). An older
	// running Subnet thus blocked a port forever for every other VPC.
	It("an attachment a Subnet can never get does not block that port for another VPC", func() {
		fabric("zr3-sa", "10.255.203.1", "zr3-a")
		fabric("zr3-sb", "10.255.203.2", "zr3-b")
		Expect(k8sClient.Create(ctx, vpc("zr3-a"))).To(Succeed())
		Expect(k8sClient.Create(ctx, vpc("zr3-b"))).To(Succeed())
		c := compiler(3940)
		reconcileVPC(c, "zr3-a")
		reconcileVPC(c, "zr3-b")
		Expect(k8sClient.Create(ctx, subnet("zr3-b1", "zr3-b", "10.203.2.0/24",
			api.SubnetAttachment{Switch: "zr3-sb", InterfaceName: "Ethernet1"}, api.SubnetAttachment{Switch: "zr3-sa", InterfaceName: "Ethernet7"}))).To(Succeed())
		reconcileSubnet(c, "zr3-b1")
		reconcileSubnet(c, "zr3-b1")
		time.Sleep(1100 * time.Millisecond) // creation timestamps have one-second resolution
		Expect(k8sClient.Create(ctx, subnet("zr3-a1", "zr3-a", "10.203.1.0/24", api.SubnetAttachment{Switch: "zr3-sa", InterfaceName: "Ethernet7"}))).To(Succeed())
		for range 4 {
			reconcileSubnet(c, "zr3-a1")
			reconcileSubnet(c, "zr3-b1")
		}
		a1 := getSubnet("zr3-a1")
		Expect(recordedVLANMembers(a1)["zr3-sa"]).To(ContainElement(HaveField("InterfaceName", "Ethernet7")),
			"zr3-a1 is refused Ethernet7 forever because zr3-b1 (VPC zr3-b, which does not select zr3-sa) lists it")
	})

	// A Subnet deleted and recreated under the same name: the predecessor's
	// SwitchVLAN is released in place under the product name, which depends
	// only on the Subnet name. The recreated Subnet creates its own under a
	// generated name instead of being blocked until the clean-up, and never
	// takes the predecessor's.
	It("a Subnet deleted through its finalizer and recreated under the same name compiles again on its switch", func() {
		const sw = "zr8-leaf"
		fabric(sw, "10.255.208.1", "zr8-a")
		Expect(k8sClient.Create(ctx, vpc("zr8-a"))).To(Succeed())
		c := compiler(3970)
		reconcileVPC(c, "zr8-a")
		att := api.SubnetAttachment{Switch: sw, InterfaceName: "Ethernet1"}
		Expect(k8sClient.Create(ctx, subnet("zr8-a1", "zr8-a", "10.208.1.0/24", att))).To(Succeed())
		reconcileSubnet(c, "zr8-a1")
		reconcileSubnet(c, "zr8-a1")
		Expect(k8sClient.Delete(ctx, getSubnet("zr8-a1"))).To(Succeed())
		reconcileSubnet(c, "zr8-a1")
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: "zr8-a1"}, &api.Subnet{}))
		}).Should(BeTrue())
		// what the garbage collector does with the predecessor's SwitchVLANVNI (no GC in envtest)
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: subnetProductName("zr8-a1", sw)}}))).To(Succeed())
		Expect(k8sClient.Create(ctx, subnet("zr8-a1", "zr8-a", "10.208.1.0/24", att))).To(Succeed())
		for range 3 {
			reconcileSubnet(c, "zr8-a1")
		}
		s := getSubnet("zr8-a1")
		m := &api.SwitchVLANVNI{}
		err := k8sClient.Get(ctx, client.ObjectKey{Name: subnetProductName("zr8-a1", sw)}, m)
		Expect(err).NotTo(HaveOccurred(), "the recreated Subnet is blocked on %s by its predecessor's released SwitchVLAN", sw)
		Expect(m.Spec.VLANID).To(Equal(s.Status.VLANID))
		released := &api.SwitchVLAN{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: subnetProductName("zr8-a1", sw)}, released)).To(Succeed())
		Expect(metav1.GetControllerOf(released)).To(BeNil(), "the recreated Subnet took its predecessor's released SwitchVLAN")
		Expect(s.Status.VLANID).NotTo(Equal(released.Spec.VLANID), "the predecessor's held VLAN ID was handed out again")
		var mine *api.SwitchVLAN
		for _, d := range s.Status.DeviceObjects {
			if d.Kind == "SwitchVLAN" {
				mine = &api.SwitchVLAN{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{Name: d.Name}, mine)).To(Succeed())
				Expect(mine.UID).To(Equal(d.UID))
			}
		}
		Expect(mine).NotTo(BeNil())
		Expect(mine.Name).To(HavePrefix(productGenerateName(subnetProductName("zr8-a1", sw))))
		By("Ethernet1 stays held by the predecessor's released SwitchVLAN until it is explicitly released")
		Expect(mine.Spec.Members).To(BeEmpty())
		Expect(meta.FindStatusCondition(s.Status.Conditions, api.IntentConditionCompiled).Message).To(ContainSubstring("Ethernet1"))
		By("deleting the released SwitchVLAN (without the policy: anybody who may delete SwitchVLANs) releases it")
		Expect(k8sClient.Delete(ctx, released)).To(Succeed())
		reconcileSubnet(c, "zr8-a1")
		s = getSubnet("zr8-a1")
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: mine.Name}, mine)).To(Succeed())
		Expect(mine.Spec.Members).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet1", TaggingMode: "untagged"}}))
		Expect(recordedVLANMembers(s)[sw]).To(Equal(mine.Spec.Members))
	})

	It("takes an unrecorded object that is exactly what it would write (a crash between create and record), and nothing else", func() {
		const sw = "zrc-leaf"
		fabric(sw, "10.255.209.1", "zrc-a")
		Expect(k8sClient.Create(ctx, vpc("zrc-a"))).To(Succeed())
		c := compiler(3980)
		reconcileVPC(c, "zrc-a")
		Expect(k8sClient.Create(ctx, subnet("zrc-a1", "zrc-a", "10.209.1.0/24"))).To(Succeed())
		reconcileSubnet(c, "zrc-a1")
		reconcileSubnet(c, "zrc-a1")
		name := subnetProductName("zrc-a1", sw)
		written := &api.SwitchVLANVNI{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, written)).To(Succeed())

		// crash simulates a manager that created the object but crashed
		// before recording it: the object is there, the status does not
		// record it.
		crash := func(obj *api.SwitchVLANVNI) *api.SwitchVLANVNI {
			GinkgoHelper()
			Expect(k8sClient.Delete(ctx, &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
			s := getSubnet("zrc-a1")
			s.Status.DeviceObjects = slices.DeleteFunc(s.Status.DeviceObjects, func(d api.IntentDeviceObject) bool { return d.Kind == "SwitchVLANVNI" })
			Expect(k8sClient.Status().Update(ctx, s)).To(Succeed())
			created := &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: obj.Labels, OwnerReferences: obj.OwnerReferences}, Spec: obj.Spec}
			Expect(k8sClient.Create(ctx, created)).To(Succeed())
			return created
		}

		By("an object equal to what the compiler writes is taken and recorded by UID, unchanged")
		same := crash(written)
		reconcileSubnet(c, "zrc-a1")
		s := getSubnet("zrc-a1")
		Expect(s.Status.DeviceObjects).To(ContainElement(And(HaveField("Name", name), HaveField("UID", same.UID))))
		now := &api.SwitchVLANVNI{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, now)).To(Succeed())
		Expect(now.Spec).To(Equal(same.Spec))

		By("an object that differs from it in any value is not taken: left as it is, and the switch frozen")
		other := written.DeepCopy()
		other.Spec.VNI = written.Spec.VNI + 1
		differs := crash(other)
		reconcileSubnet(c, "zrc-a1")
		s = getSubnet("zrc-a1")
		Expect(s.Status.DeviceObjects).NotTo(ContainElement(HaveField("UID", differs.UID)))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, now)).To(Succeed())
		Expect(now.ResourceVersion).To(Equal(differs.ResourceVersion))
		cond := meta.FindStatusCondition(s.Status.Conditions, api.IntentConditionCompiled)
		Expect(cond.Reason).To(Equal(intentReasonConflict))
		Expect(cond.Message).To(ContainSubstring("does not record it as its product"))
	})
})

// With the shipped policy installed, as the attacker of the threat model (may
// create, update and delete device objects: here a cluster administrator who
// is not in the release group) and as a member of the release group.
var _ = Describe("Intent trust rule with the shipped policy", Ordered, func() {
	var manager, gc, releaser client.Client
	var policyObjs []client.Object
	refused := func(err error) bool {
		return err != nil && strings.Contains(err.Error(), "(config/intent-products)")
	}
	refusedNamingGroup := func(err error) {
		GinkgoHelper()
		Expect(refused(err)).To(BeTrue(), "not refused by the policy: %v", err)
		Expect(err.Error()).To(ContainSubstring(DefaultIntentReleaseGroup))
	}
	newClient := func(user string, groups ...string) client.Client {
		GinkgoHelper()
		u, err := testEnv.AddUser(envtest.User{Name: user, Groups: append([]string{"system:masters"}, groups...)}, cfg)
		Expect(err).NotTo(HaveOccurred())
		c, err := client.New(u.Config(), client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		return c
	}
	manage := func(sw string) api.NetworkResourceSpec {
		return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
	}
	probe := func() *api.SwitchVLAN {
		return &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: "subnet-zr-probe"},
			Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: "zr-probe"}, VLANID: 4091, ManagementPolicy: api.VLANManagementPolicyObserve}}
	}
	var c *IntentCompiler
	reconcile := func(r intentReconciler, name string) {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(err).NotTo(HaveOccurred())
	}
	getSubnet := func(name string) *api.Subnet {
		GinkgoHelper()
		s := &api.Subnet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, s)).To(Succeed())
		return s
	}
	gone := func(name string) {
		GinkgoHelper()
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &api.Subnet{}))
		}).Should(BeTrue())
	}
	// orphanBy plays the garbage collector of a deletion with
	// propagationPolicy Orphan: it strips the owner references of the
	// dependents and then the orphan finalizer of the Subnet.
	orphanBy := func(name string, deps ...client.Object) {
		GinkgoHelper()
		for _, obj := range deps {
			Expect(gc.Get(ctx, client.ObjectKey{Name: obj.GetName()}, obj)).To(Succeed())
			obj.SetOwnerReferences(nil)
			Expect(gc.Update(ctx, obj)).To(Succeed())
		}
		Eventually(func() error {
			s := &api.Subnet{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, s); err != nil {
				return client.IgnoreNotFound(err)
			}
			controllerutil.RemoveFinalizer(s, metav1.FinalizerOrphanDependents)
			return gc.Update(ctx, s)
		}).Should(Succeed())
	}
	released := func(v *api.SwitchVLAN, members ...string) {
		GinkgoHelper()
		Expect(metav1.GetControllerOf(v)).To(BeNil())
		Expect(v.Labels).NotTo(HaveKey(api.IntentKindLabel))
		Expect(v.Finalizers).NotTo(ContainElement(intentVLANFinalizer))
		Expect(v.Spec.ManagementPolicy).To(Equal(api.VLANManagementPolicyObserve))
		Expect(v.Annotations).To(HaveKey(IntentReleasedByAnnotation))
		Expect(v.Annotations[IntentReleasedAnnotation]).To(ContainSubstring(DefaultIntentReleaseGroup))
		var ports []string
		for _, m := range v.Spec.Members {
			ports = append(ports, m.InterfaceName)
		}
		Expect(ports).To(ConsistOf(members))
	}
	const sw = "zrp-leaf"

	BeforeAll(func() {
		ensureSwitchConfigNamespace()
		manager, gc = newClient(intentManagerUser), newClient(garbageCollector)
		releaser = newClient("zrp-switch-cleaner", DefaultIntentReleaseGroup)
		policy, binding := intentProductPolicy(GinkgoT())
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())
		policyObjs = []client.Object{binding, policy}
		Eventually(func() error {
			err := k8sClient.Create(ctx, probe())
			if err == nil {
				// The garbage collector is exempt whether or not the policy
				// is in force by now.
				Expect(gc.Delete(ctx, probe())).To(Succeed())
				return errNotYet
			}
			if !refused(err) {
				return err
			}
			return nil
		}, 30*time.Second).Should(Succeed())
		for _, obj := range []client.Object{
			&api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: map[string]string{"zrp-a": "y", "zrp-b": "y"}}},
			&api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"}, Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage(sw), Name: "vtep", SourceAddress: "10.255.209.1", EVPNNVO: "nvo"}},
			&api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "zrp-a"}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{"zrp-a": "y"}}}},
			&api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "zrp-b"}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: map[string]string{"zrp-b": "y"}}}},
		} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}
		c = &IntentCompiler{Client: manager, APIReader: manager, VLANMin: 3930, VLANMax: 3939, VNIMin: 7803930, VNIMax: 7803939, RouteTargetASN: 65000,
			ProductPolicy: NewProductPolicyState("")}
		Expect(c.Validate()).To(Succeed())
		reconcile(&VPCReconciler{c}, "zrp-a")
		reconcile(&VPCReconciler{c}, "zrp-b")
	})

	AfterAll(func() {
		for _, obj := range policyObjs {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
		}
		Eventually(func() error {
			if err := k8sClient.Create(ctx, probe()); err != nil {
				return err
			}
			return k8sClient.Delete(ctx, probe())
		}, 30*time.Second).Should(Succeed())
	})

	createSubnet := func(name, prefix, port string) *api.Subnet {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SubnetSpec{VPC: "zrp-a", Prefix: api.NetworkPrefix(prefix),
			Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: port}}}})).To(Succeed())
		reconcile(&SubnetReconciler{c}, name)
		reconcile(&SubnetReconciler{c}, name)
		s := getSubnet(name)
		Expect(recordedVLANMembers(s)[sw]).To(ContainElement(HaveField("InterfaceName", port)))
		return s
	}

	// Releasing is a privilege of its own: deleting a placeholder used to be
	// admitted for anybody who may delete SwitchVLANs, and the VLAN ID then
	// went to another tenant while the first tenant's port was still in it.
	It("refuses deleting a placeholder to everybody but the release group, so a held VLAN ID is never handed to another tenant", func() {
		a1 := createSubnet("zrp-a1", "10.209.1.0/24", "Ethernet1")
		held := a1.Status.VLANID
		var vlanName string
		for _, d := range a1.Status.DeviceObjects {
			if d.Kind == "SwitchVLAN" {
				vlanName = d.Name
			}
		}
		By("tenant A deletes its Subnet in the foreground; the GC deletes the products; the finalizer holds VLAN and port with a placeholder")
		Expect(k8sClient.Delete(ctx, a1, client.PropagationPolicy(metav1.DeletePropagationForeground))).To(Succeed())
		Expect(gc.Delete(ctx, &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: vlanName}})).To(Succeed())
		reconcile(&SubnetReconciler{c}, "zrp-a1")
		Eventually(func() error {
			s := &api.Subnet{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: "zrp-a1"}, s); err != nil {
				return client.IgnoreNotFound(err)
			}
			s.Finalizers = nil
			return gc.Update(ctx, s)
		}).Should(Succeed())
		gone("zrp-a1")
		placeholder := &api.SwitchVLAN{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: heldVLANName(a1, sw)}, placeholder)).To(Succeed())
		released(placeholder, "Ethernet1")

		By("a user who may delete device objects, but is not in the release group, is refused, with a message that names the group")
		refusedNamingGroup(k8sClient.Delete(ctx, placeholder))

		By("tenant B's new Subnet on the same switch does not get the held VLAN ID or port")
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "zrp-b1"}, Spec: api.SubnetSpec{VPC: "zrp-b", Prefix: "10.209.2.0/24",
			Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet1"}, {Switch: sw, InterfaceName: "Ethernet2"}}}})).To(Succeed())
		reconcile(&SubnetReconciler{c}, "zrp-b1")
		reconcile(&SubnetReconciler{c}, "zrp-b1")
		b1 := getSubnet("zrp-b1")
		Expect(b1.Status.VLANID).NotTo(Equal(held), "VPC zrp-b's VNI maps VLAN %d, which still carries VPC zrp-a's Ethernet1 on the switch", held)
		Expect(recordedVLANMembers(b1)[sw]).To(ConsistOf(HaveField("InterfaceName", "Ethernet2")))

		By("a member of the release group deletes it once the switch is clean; then the port is free")
		Expect(releaser.Delete(ctx, placeholder)).To(Succeed())
		reconcile(&SubnetReconciler{c}, "zrp-b1")
		Expect(recordedVLANMembers(getSubnet("zrp-b1"))[sw]).To(ConsistOf(HaveField("InterfaceName", "Ethernet2"), HaveField("InterfaceName", "Ethernet1")))
	})

	// kubectl delete --cascade=orphan of a Subnet: the garbage collector
	// strips the owner references. The orphaned products kept their marks, the
	// compiler never cleaned them up and the policy refused everybody else.
	It("leaves no product that nobody may delete after a Subnet is deleted with --cascade=orphan", func() {
		a2 := createSubnet("zrp-a2", "10.209.3.0/24", "Ethernet3")
		var vlanName, vniName string
		for _, d := range a2.Status.DeviceObjects {
			switch d.Kind {
			case "SwitchVLAN":
				vlanName = d.Name
			case "SwitchVLANVNI":
				vniName = d.Name
			}
		}
		Expect(k8sClient.Delete(ctx, a2, client.PropagationPolicy(metav1.DeletePropagationOrphan))).To(Succeed())
		orphanBy("zrp-a2", &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: vlanName}}, &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: vniName}})
		reconcile(&SubnetReconciler{c}, "zrp-a2")
		gone("zrp-a2")
		By("the finalizer deleted the SwitchVLANVNI itself and released the SwitchVLAN")
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: vniName}, &api.SwitchVLANVNI{}))).To(BeTrue(), "the orphaned SwitchVLANVNI still maps the gone tenant's VLAN into its VNI")
		v := &api.SwitchVLAN{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: vlanName}, v)).To(Succeed())
		released(v, "Ethernet3")
		refusedNamingGroup(k8sClient.Delete(ctx, v))
		Expect(releaser.Delete(ctx, v)).To(Succeed())
	})

	// The same without the Subnet's finalizer (removed by an administrator
	// before the deletion): the Subnet and its status are gone, and with the
	// policy in force the intent marks can only be the manager's.
	It("sweeps the marked products of a Subnet that went without its finalizer and its status", func() {
		a4 := createSubnet("zrp-a4", "10.209.5.0/24", "Ethernet5")
		var vlanName, vniName string
		for _, d := range a4.Status.DeviceObjects {
			switch d.Kind {
			case "SwitchVLAN":
				vlanName = d.Name
			case "SwitchVLANVNI":
				vniName = d.Name
			}
		}
		controllerutil.RemoveFinalizer(a4, intentSubnetFinalizer)
		Expect(k8sClient.Update(ctx, a4)).To(Succeed())
		Expect(k8sClient.Delete(ctx, a4, client.PropagationPolicy(metav1.DeletePropagationOrphan))).To(Succeed())
		orphanBy("zrp-a4", &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: vlanName}}, &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: vniName}})
		gone("zrp-a4")
		vni := &api.SwitchVLANVNI{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: vniName}, vni)).To(Succeed())
		Expect(refused(k8sClient.Delete(ctx, vni))).To(BeTrue(), "an orphaned product with intent labels is a live product to the policy")

		sweep := func(kind, name string, policy *ProductPolicyState) {
			GinkgoHelper()
			r := &IntentOrphanReconciler{Client: manager, APIReader: manager, Kind: kind, Policy: policy, Lock: c.PortLock()}
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
			Expect(err).NotTo(HaveOccurred())
		}
		By("while the manager has not found the policy in force, the sweeper deletes nothing but releases the SwitchVLAN with the finalizer")
		sweep("VLANVNI", vniName, NewProductPolicyState("not checked"))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: vniName}, vni)).To(Succeed())
		By("with the policy in force, the orphaned SwitchVLANVNI is deleted and the SwitchVLAN released in place")
		sweep("VLANVNI", vniName, c.ProductPolicy)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: vniName}, vni))).To(BeTrue())
		sweep(compileKindVLAN, vlanName, c.ProductPolicy)
		v := &api.SwitchVLAN{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: vlanName}, v)).To(Succeed())
		released(v, "Ethernet5")
		refusedNamingGroup(k8sClient.Delete(ctx, v))
		Expect(releaser.Delete(ctx, v)).To(Succeed())
	})

	// With the intent compiler disabled, the manager kept a deleted Subnet and
	// printed remedies that the policy refuses. It finalizes the Subnet itself
	// now, and the only manual step is the release group's.
	It("finalizes a deleted Subnet itself while the intent compiler is disabled, leaving holds that only the release group deletes", func() {
		a3 := createSubnet("zrp-a3", "10.209.4.0/24", "Ethernet4")
		var vlanName, vniName string
		for _, d := range a3.Status.DeviceObjects {
			switch d.Kind {
			case "SwitchVLAN":
				vlanName = d.Name
			case "SwitchVLANVNI":
				vniName = d.Name
			}
		}
		By("the manager restarts with --enable-intent-compiler=false; the tenant deletes the Subnet")
		Expect(k8sClient.Delete(ctx, a3)).To(Succeed())
		reconcile(&IntentDisabledSubnetReconciler{Client: manager, APIReader: manager}, "zrp-a3")
		gone("zrp-a3")
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: vniName}, &api.SwitchVLANVNI{}))).To(BeTrue())
		v := &api.SwitchVLAN{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: vlanName}, v)).To(Succeed())
		released(v, "Ethernet4")
		refusedNamingGroup(k8sClient.Delete(ctx, v))
		Expect(releaser.Delete(ctx, v)).To(Succeed())
	})
})
