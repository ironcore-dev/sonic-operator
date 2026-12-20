// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

var _ = Describe("Intent allocation evidence", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	manage := func(sw string) api.NetworkResourceSpec {
		return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
	}
	get := func(obj client.Object, name string) client.Object {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, obj)).To(Succeed())
		return obj
	}
	compiledOf := func(conditions []metav1.Condition) *metav1.Condition {
		return meta.FindStatusCondition(conditions, api.IntentConditionCompiled)
	}
	// forgedRef is the controller reference that anyone who can create a
	// device object can write.
	forgedRef := func(kind, name string, uid types.UID) []metav1.OwnerReference {
		return []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: kind, Name: name, UID: uid, Controller: ptrTo(true)}}
	}
	forgedLabels := func(kind, name string) map[string]string {
		return map[string]string{api.IntentKindLabel: kind, api.IntentNameLabel: name}
	}

	It("never re-learns a lost VRF from SwitchVRFs, never hands one a device object uses to another VPC, and freezes the switches of forged ones", func() {
		const sw, swE = "vrf-leaf", "vrf-leaf-e"
		labels := map[string]string{"intent-test": "vrf"}
		labelsE := map[string]string{"intent-test": "vrf-e"}
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: labels}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: swE, Labels: labelsE}})).To(Succeed())
		c := &IntentCompiler{Client: k8sClient, APIReader: k8sClient}
		Expect(c.Validate()).To(Succeed())
		newVPC := func(name string, l map[string]string) {
			GinkgoHelper()
			Expect(k8sClient.Create(ctx, &api.VPC{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: l}}})).To(Succeed())
		}
		reconcile := func(name string) {
			GinkgoHelper()
			_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
			Expect(err).NotTo(HaveOccurred())
		}
		vpc := func(name string) *api.VPC {
			GinkgoHelper()
			return get(&api.VPC{}, name).(*api.VPC)
		}
		newVPC("vrf-a", labels)
		reconcile("vrf-a")
		vrfA := vpc("vrf-a").Status.VRF
		Expect(vrfA).NotTo(BeEmpty())
		productA := get(&api.SwitchVRF{}, intentObjectName("vpc", "vrf-a", sw)).(*api.SwitchVRF)

		By("not handing another VPC the VRF of a VPC whose status was lost")
		v := vpc("vrf-a")
		v.Status = api.VPCStatus{}
		Expect(k8sClient.Status().Update(ctx, v)).To(Succeed())
		newVPC("vrf-b", labels)
		reconcile("vrf-b")
		vrfB := vpc("vrf-b").Status.VRF
		Expect(vrfB).NotTo(BeEmpty())
		Expect(vrfB).NotTo(Equal(vrfA), "vrf-a's SwitchVRF still uses it")

		By("not re-learning the VPC's VRF from the SwitchVRF that claims to be its product: a new name, and the switch frozen")
		reconcile("vrf-a")
		got := vpc("vrf-a")
		Expect(got.Status.VRF).NotTo(BeElementOf(vrfA, vrfB, ""))
		Expect(compiledOf(got.Status.Conditions).Reason).To(Equal(intentReasonConflict))
		Expect(compiledOf(got.Status.Conditions).Message).To(ContainSubstring("or the status was lost"))
		Expect(get(&api.SwitchVRF{}, productA.Name).GetResourceVersion()).To(Equal(productA.ResourceVersion), "the old product runs unchanged")

		By("forged SwitchVRFs of a VPC without status: never its values, left as they are, and their switch frozen")
		newVPC("vrf-e", labelsE)
		e := vpc("vrf-e")
		Expect(k8sClient.Create(ctx, &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: "vrf-foreign"}, Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage("vrf-foreign-leaf"), Name: "VrfVpc999990"}})).To(Succeed())
		for _, forged := range []struct{ what, sw, name string }{
			{"another VPC's VRF", swE, vrfB},
			{"a VRF a foreign object uses", swE, "VrfVpc999990"},
			{"a name outside the range", swE, "VrfTenant1"},
			{"a switch outside the VPC", sw, "VrfVpc999991"},
		} {
			obj := &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: intentObjectName("vpc", "vrf-e", forged.sw), Labels: forgedLabels("VPC", "vrf-e"), OwnerReferences: forgedRef("VPC", "vrf-e", e.UID)},
				Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage(forged.sw), Name: forged.name}}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			reconcile("vrf-e")
			got := vpc("vrf-e")
			Expect(got.Status.VRF).NotTo(BeElementOf(vrfA, vrfB, "VrfVpc999990", forged.name), forged.what)
			Expect(got.Status.DeviceObjects).NotTo(ContainElement(HaveField("Name", obj.Name)), forged.what)
			if forged.sw == swE {
				Expect(compiledOf(got.Status.Conditions)).To(HaveField("Reason", intentReasonConflict), forged.what)
			}
			Expect(get(&api.SwitchVRF{}, obj.Name).GetResourceVersion()).To(Equal(obj.ResourceVersion), "%s: left as it is", forged.what)
			Expect(k8sClient.Delete(ctx, obj)).To(Succeed())
		}
		reconcile("vrf-e")
		got = vpc("vrf-e")
		Expect(got.Status.VRF).NotTo(BeElementOf(vrfA, vrfB, "VrfVpc999990", ""))
		Expect(compiledOf(got.Status.Conditions).Reason).NotTo(Equal(intentReasonConflict))
		Expect(get(&api.SwitchVRF{}, intentObjectName("vpc", "vrf-e", swE)).(*api.SwitchVRF).Spec.Name).To(Equal(got.Status.VRF))
	})

	It("never moves a Subnet onto another tenant's or a foreign object's values, or a port nobody asked for, through forged products", func() {
		const sw, other = "forge-leaf", "forge-other-leaf"
		labels := map[string]string{"intent-test": "forge"}
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: labels}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: other}})).To(Succeed())
		for _, obj := range []client.Object{
			&api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"}, Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage(sw), Name: "vtep", SourceAddress: "10.255.8.1", EVPNNVO: "nvo"}},
			&api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "forge-a"}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: labels}}},
			&api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "forge-b"}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: labels}}},
			&api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "forge-x"}, Spec: api.SubnetSpec{VPC: "forge-a", Prefix: "10.60.1.0/24", Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet0"}}}},
			&api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "forge-y"}, Spec: api.SubnetSpec{VPC: "forge-b", Prefix: "10.61.1.0/24", Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet4"}}}},
			// A device object outside the intent layer.
			&api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: "forge-foreign"}, Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage("forge-foreign-leaf"), Tunnel: "vtep",
				VLANID: 3541, VNI: 7340001, RouteDistinguisher: "10.255.8.9:3541", ImportRouteTargets: []api.RouteIdentifier{"65000:7340001"}, ExportRouteTargets: []api.RouteIdentifier{"65000:7340001"}}},
		} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}
		c := &IntentCompiler{Client: k8sClient, APIReader: k8sClient, VLANMin: 3540, VLANMax: 3542, VNIMin: 7340000, VNIMax: 7340009, RouteTargetASN: 65000}
		Expect(c.Validate()).To(Succeed())
		reconcileVPC := func(name string) {
			GinkgoHelper()
			_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
			Expect(err).NotTo(HaveOccurred())
		}
		reconcile := func(name string) {
			GinkgoHelper()
			_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
			Expect(err).NotTo(HaveOccurred())
		}
		subnet := func(name string) *api.Subnet {
			GinkgoHelper()
			return get(&api.Subnet{}, name).(*api.Subnet)
		}
		reconcileVPC("forge-a")
		reconcileVPC("forge-b")
		reconcile("forge-y")
		reconcile("forge-y")
		y := subnet("forge-y").Status
		Expect(y.VLANID).To(Equal(uint32(3540)))
		Expect(compiledOf(y.Conditions).Reason).NotTo(Equal(intentReasonConflict))
		x := subnet("forge-x")
		name := intentObjectName("subnet", "forge-x", sw)

		forgedMapping := func(on string, vlan, vni uint32, rt api.RouteIdentifier) *api.SwitchVLANVNI {
			return &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: intentObjectName("subnet", "forge-x", on), Labels: forgedLabels("Subnet", "forge-x"), OwnerReferences: forgedRef("Subnet", "forge-x", x.UID)},
				Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage(on), Tunnel: "vtep", VLANID: vlan, VNI: vni, RouteDistinguisher: api.RouteIdentifier(fmt.Sprintf("10.255.8.1:%d", vlan)),
					ImportRouteTargets: []api.RouteIdentifier{rt}, ExportRouteTargets: []api.RouteIdentifier{rt}}}
		}
		forgedVLAN := func(on string, vlan uint32) *api.SwitchVLAN {
			return &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: intentObjectName("subnet", "forge-x", on), Labels: forgedLabels("Subnet", "forge-x"), OwnerReferences: forgedRef("Subnet", "forge-x", x.UID)},
				Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: on}, VLANID: vlan, ManagementPolicy: api.VLANManagementPolicyManage,
					ReconcilePolicy: api.VLANReconcilePolicyAdditive, DeletionPolicy: api.VLANDeletionPolicyOrphan,
					// A port nobody asked for.
					Members: []api.SwitchVLANMember{{InterfaceName: "Ethernet9", TaggingMode: "untagged"}}}}
		}
		var xValues *api.SubnetStatus
		for _, tc := range []struct {
			what   string
			forged []client.Object
		}{
			{"another tenant's values", []client.Object{forgedVLAN(sw, y.VLANID), forgedMapping(sw, y.VLANID, y.VNI, y.RouteTarget)}},
			{"another tenant's VNI alone", []client.Object{forgedMapping(sw, y.VLANID, y.VNI, y.RouteTarget)}},
			{"a foreign object's values", []client.Object{forgedVLAN(sw, 3541), forgedMapping(sw, 3541, 7340001, "65000:7340001")}},
			{"values outside the ranges", []client.Object{forgedVLAN(sw, 3600), forgedMapping(sw, 3600, 7340005, "65000:7340005")}},
			{"a route target of another ASN", []client.Object{forgedVLAN(sw, 3542), forgedMapping(sw, 3542, 7340002, "65001:7340002")}},
			{"a switch outside the Subnet's VPC", []client.Object{forgedVLAN(other, 3542), forgedMapping(other, 3542, 7340002, "65000:7340002")}},
		} {
			what, forged := tc.what, tc.forged
			for _, obj := range forged {
				Expect(k8sClient.Create(ctx, obj)).To(Succeed(), what)
			}
			reconcile("forge-x")
			got := subnet("forge-x")
			Expect(got.Status.VLANID).NotTo(BeElementOf(y.VLANID, uint32(3541)), what)
			Expect(got.Status.VNI).NotTo(BeElementOf(y.VNI, uint32(7340001)), what)
			Expect(got.Status.RouteTarget).NotTo(Equal(y.RouteTarget), what)
			if xValues == nil {
				xValues = got.Status.DeepCopy()
			}
			Expect(got.Status.VLANID).To(Equal(xValues.VLANID), "%s: the allocation never changes", what)
			Expect(got.Status.VNI).To(Equal(xValues.VNI), "%s: the allocation never changes", what)
			Expect(recordedVLANMembers(got)[sw]).NotTo(ContainElement(HaveField("InterfaceName", "Ethernet9")), what)
			if compileSourceSwitch(forged[0]) == sw {
				Expect(compiledOf(got.Status.Conditions)).To(HaveField("Reason", intentReasonConflict), what)
			}
			for _, obj := range forged {
				current := obj.DeepCopyObject().(client.Object)
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), current)).To(Succeed())
				Expect(current.GetResourceVersion()).To(Equal(obj.GetResourceVersion()), "%s: %s is left as it is", what, obj.GetName())
				Expect(got.Status.DeviceObjects).NotTo(ContainElement(HaveField("UID", current.GetUID())), what)
				Expect(k8sClient.Delete(ctx, obj)).To(Succeed())
			}

			By("leaving the tenant that holds the values untouched: " + what)
			reconcile("forge-y")
			now := subnet("forge-y").Status
			Expect(now.VLANID).To(Equal(y.VLANID))
			Expect(now.VNI).To(Equal(y.VNI))
			Expect(compiledOf(now.Conditions).Reason).NotTo(Equal(intentReasonConflict), compiledOf(now.Conditions).Message)
			Expect(get(&api.SwitchVLANVNI{}, intentObjectName("subnet", "forge-y", sw)).(*api.SwitchVLANVNI).Spec.VNI).To(Equal(y.VNI))
		}

		By("compiling the Subnet with its own values once nothing claims to be its product")
		reconcile("forge-x")
		got := subnet("forge-x").Status
		Expect(got.VLANID).To(Equal(xValues.VLANID))
		Expect(get(&api.SwitchVLAN{}, name).(*api.SwitchVLAN).Spec.VLANID).To(Equal(got.VLANID))
		Expect(get(&api.SwitchVLAN{}, name).(*api.SwitchVLAN).Spec.Members).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet0", TaggingMode: "untagged"}}))
		Expect(get(&api.SwitchVLANVNI{}, name).(*api.SwitchVLANVNI).Spec.VNI).To(Equal(got.VNI))
	})
})

func TestIntentPrecedence(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	later := metav1.NewTime(at.Add(time.Second))
	produced := []api.IntentDeviceObject{{Kind: "SwitchVLAN", Name: "p", Switch: "s"}}
	subnet := func(name, uid string, created metav1.Time, products bool) api.Subnet {
		s := api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid), CreationTimestamp: created}, Spec: api.SubnetSpec{VPC: "v", Prefix: "10.0.0.0/24"}}
		s.Status.VLANID, s.Status.VNI, s.Status.RouteTarget = 1000, 100000, "65000:100000"
		if products {
			s.Status.DeviceObjects = produced
		}
		return s
	}

	// An older Subnet without products never displaces a newer one that
	// has them, whether by the same values or an overlapping prefix.
	older, running := subnet("a-older", "u2", at, false), subnet("b-running", "u1", later, true)
	list := []api.Subnet{older, running}
	if subnetDuplicate(list, &running) != "" || subnetOverlap(list, &running) != "" {
		t.Fatalf("the running Subnet must keep its values and prefix")
	}
	if subnetDuplicate(list, &older) == "" || subnetOverlap(list, &older) == "" {
		t.Fatalf("the Subnet without products must be refused")
	}
	if subnetRefused(list, &running) || !subnetRefused(list, &older) {
		t.Fatalf("subnetRefused must agree")
	}

	// Two Subnets without products in the same second: the UID decides,
	// not the name an attacker chooses.
	for _, names := range [][2]string{{"a", "z"}, {"z", "a"}} {
		first, second := subnet(names[0], "uid-1", at, false), subnet(names[1], "uid-2", at, false)
		list := []api.Subnet{first, second}
		if subnetDuplicate(list, &first) != "" || subnetDuplicate(list, &second) == "" {
			t.Fatalf("names %v: the lower UID must win", names)
		}
	}

	// An External with products is never torn down for a newer one created in
	// the same second with a lexically smaller name, on the same port.
	ext := func(name, uid, vpc string, products bool) api.External {
		e := api.External{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid), CreationTimestamp: at},
			Spec: api.ExternalSpec{VPC: vpc, Switch: "border", InterfaceName: "Ethernet48"}}
		if products {
			e.Status.DeviceObjects = produced
		}
		return e
	}
	victim, attacker := ext("victim", "uid-0", "tenant-a", true), ext("aaa", "uid-9", "tenant-b", false)
	externals := []api.External{victim, attacker}
	if externalDuplicate(externals, &victim) != "" {
		t.Fatalf("the External with products must stay")
	}
	if externalDuplicate(externals, &attacker) == "" {
		t.Fatalf("the newer External without products must be refused")
	}

	// A VPC that records a VRF and has products keeps it.
	vpcOld := api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "1", CreationTimestamp: at}}
	vpcRunning := api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "b", UID: "2", CreationTimestamp: later}}
	vpcOld.Status.VRF, vpcRunning.Status.VRF = "VrfVpc1", "VrfVpc1"
	vpcRunning.Status.DeviceObjects = produced
	vpcs := []api.VPC{vpcOld, vpcRunning}
	if vpcDuplicate(vpcs, &vpcRunning) != "" || vpcDuplicate(vpcs, &vpcOld) == "" {
		t.Fatalf("the VPC with products must keep its VRF")
	}
}

func TestSubnetsSharingAllocation(t *testing.T) {
	s := func(name, uid string, vlan, vni uint32, vpc, prefix string) api.Subnet {
		out := api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid)}, Spec: api.SubnetSpec{VPC: vpc, Prefix: api.NetworkPrefix(prefix)}}
		out.Status.VLANID, out.Status.VNI = vlan, vni
		if vni != 0 {
			out.Status.RouteTarget = api.RouteIdentifier(fmt.Sprintf("65000:%d", vni))
		}
		return out
	}
	list := []api.Subnet{
		s("recorder", "1", 1000, 100000, "a", "10.0.0.0/24"),
		s("same-vlan", "2", 1000, 100001, "b", "10.1.0.0/24"),
		s("same-vni", "3", 1001, 100000, "b", "10.2.0.0/24"),
		s("overlap", "4", 1002, 100002, "a", "10.0.0.0/16"),
		s("unrelated", "5", 1003, 100003, "a", "10.9.0.0/24"),
		s("unallocated", "6", 0, 0, "b", "10.3.0.0/24"),
	}
	var names []string
	for _, r := range subnetsSharing(list, &list[0]) {
		names = append(names, r.Name)
	}
	want := []string{"overlap", "same-vlan", "same-vni"}
	if fmt.Sprint(names) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", names, want)
	}
}
