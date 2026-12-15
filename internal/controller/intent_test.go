// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// listHookReader runs hook once, when the reader lists Subnets: the last
// read of portUse, after the ports in use were read.
type listHookReader struct {
	client.Reader
	armed atomic.Bool
	hook  func()
}

func (h *listHookReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*api.SubnetList); ok && h.armed.CompareAndSwap(true, false) {
		h.hook()
	}
	return h.Reader.List(ctx, list, opts...)
}

var _ = Describe("Intent compiler", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	// earlier are the intent objects that other specs left in the cluster.
	// reconcileAll leaves them alone: they are on other switches, their own
	// specs reconciled them, and reconciling every one of them on every
	// pass made these specs slower with every spec added to the suite.
	var earlier map[types.UID]bool
	BeforeEach(func() {
		earlier = map[types.UID]bool{}
		for _, list := range []client.ObjectList{&api.VPCList{}, &api.SubnetList{}, &api.ExternalList{}, &api.VPCPeeringList{}} {
			Expect(k8sClient.List(ctx, list)).To(Succeed())
			Expect(meta.EachListItem(list, func(o runtime.Object) error {
				earlier[o.(client.Object).GetUID()] = true
				return nil
			})).To(Succeed())
		}
	})

	const (
		leaf1 = "intent-leaf1"
		leaf2 = "intent-leaf2"
	)
	leafLabels := map[string]string{"intent-test": "leaf"}
	manage := func(sw string) api.NetworkResourceSpec {
		return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw}, ManagementPolicy: api.NetworkManagementPolicyManage}
	}
	newCompiler := func() *IntentCompiler {
		c := &IntentCompiler{Client: k8sClient, APIReader: k8sClient, VLANMin: 3900, VLANMax: 3999, VNIMin: 7700000, VNIMax: 7700999, RouteTargetASN: 65000}
		Expect(c.Validate()).To(Succeed())
		return c
	}
	reconcileAll := func(c *IntentCompiler) {
		GinkgoHelper()
		// Twice, so that dependents see what their dependencies recorded.
		for range 2 {
			vpcs := &api.VPCList{}
			Expect(k8sClient.List(ctx, vpcs)).To(Succeed())
			for _, v := range vpcs.Items {
				if earlier[v.UID] {
					continue
				}
				_, err := (&VPCReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: v.Name}})
				Expect(err).NotTo(HaveOccurred())
			}
			subnets := &api.SubnetList{}
			Expect(k8sClient.List(ctx, subnets)).To(Succeed())
			for _, s := range subnets.Items {
				if earlier[s.UID] {
					continue
				}
				_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: s.Name}})
				Expect(err).NotTo(HaveOccurred())
			}
			externals := &api.ExternalList{}
			Expect(k8sClient.List(ctx, externals)).To(Succeed())
			for _, e := range externals.Items {
				if earlier[e.UID] {
					continue
				}
				_, err := (&ExternalReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: e.Name}})
				Expect(err).NotTo(HaveOccurred())
			}
			peerings := &api.VPCPeeringList{}
			Expect(k8sClient.List(ctx, peerings)).To(Succeed())
			for _, p := range peerings.Items {
				if earlier[p.UID] {
					continue
				}
				_, err := (&VPCPeeringReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: p.Name}})
				Expect(err).NotTo(HaveOccurred())
			}
		}
	}
	compile := func(sw string) {
		GinkgoHelper()
		_, err := (&SwitchConfigReconciler{Client: k8sClient, APIReader: k8sClient}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: sw}})
		Expect(err).NotTo(HaveOccurred())
	}
	switchConfig := func(sw string) *api.SwitchConfig {
		GinkgoHelper()
		sc := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: sw}, sc)).To(Succeed())
		return sc
	}
	get := func(obj client.Object, name string) client.Object {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, obj)).To(Succeed())
		return obj
	}
	condition := func(conditions []metav1.Condition, t string) *metav1.Condition {
		return meta.FindStatusCondition(conditions, t)
	}

	It("builds a two-tenant EVPN fabric from intent objects alone, keeps allocations across restarts and never adopts foreign objects", func() {
		By("providing the fabric underlay once, as a platform team does")
		for i, sw := range []string{leaf1, leaf2} {
			n := i + 1
			Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: leafLabels}})).To(Succeed())
			loopback := fmt.Sprintf("10.255.0.%d", n)
			uplink, spine := fmt.Sprintf("10.1.%d.1", n), fmt.Sprintf("10.1.%d.0", n)
			selector := &metav1.LabelSelector{MatchLabels: map[string]string{api.IntentKindLabel: "Subnet"}}
			for _, obj := range []client.Object{
				&api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"}, Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage(sw), Name: "vtep", SourceAddress: api.RedundancyIPv4(loopback), EVPNNVO: "nvo"}},
				&api.SwitchBGP{ObjectMeta: metav1.ObjectMeta{Name: sw + "-bgp"}, Spec: api.SwitchBGPSpec{NetworkResourceSpec: manage(sw), LocalASN: uint32(65100 + n), RouterID: loopback, Prefixes: []api.NetworkPrefix{api.NetworkPrefix(loopback + "/32")}}},
				&api.SwitchBGPPeer{ObjectMeta: metav1.ObjectMeta{Name: sw + "-spine"}, Spec: api.SwitchBGPPeerSpec{NetworkResourceSpec: manage(sw), Address: api.NetworkIP(spine), RemoteASN: 65000, LocalAddress: api.NetworkIP(uplink), AddressFamilies: []string{"ipv4Unicast"}, AdminState: api.AdminStateUp}},
				&api.SwitchEVPNPeer{ObjectMeta: metav1.ObjectMeta{Name: sw + "-spine-evpn"}, Spec: api.SwitchEVPNPeerSpec{NetworkResourceSpec: manage(sw), Role: "Leaf", Address: api.NetworkIP(spine), RemoteASN: 65000, LocalAddress: api.NetworkIP(uplink), AdminState: api.AdminStateUp, MappingSelector: selector}},
				&api.SwitchEVPN{ObjectMeta: metav1.ObjectMeta{Name: sw + "-evpn"}, Spec: api.SwitchEVPNSpec{NetworkResourceSpec: manage(sw), Tunnel: "vtep", AdminState: api.AdminStateUp, MappingSelector: selector}},
			} {
				Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			}
		}

		By("describing two tenants with intent objects")
		leaves := metav1.LabelSelector{MatchLabels: leafLabels}
		for _, obj := range []client.Object{
			&api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "tenant-a"}, Spec: api.VPCSpec{SwitchSelector: leaves}},
			&api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "tenant-b"}, Spec: api.VPCSpec{SwitchSelector: leaves}},
			&api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "a-web"}, Spec: api.SubnetSpec{VPC: "tenant-a", Prefix: "10.10.1.0/24", Attachments: []api.SubnetAttachment{
				{Switch: leaf1, InterfaceName: "Ethernet0"}, {Switch: leaf2, InterfaceName: "Ethernet0"},
			}}},
			&api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "a-db"}, Spec: api.SubnetSpec{VPC: "tenant-a", Prefix: "10.10.2.0/24", Gateway: "10.10.2.254"}},
			&api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "b-web"}, Spec: api.SubnetSpec{VPC: "tenant-b", Prefix: "10.20.1.0/24", Attachments: []api.SubnetAttachment{
				{Switch: leaf1, InterfaceName: "Ethernet4"}, {Switch: leaf2, InterfaceName: "Ethernet4", Tagged: true},
			}}},
			&api.External{ObjectMeta: metav1.ObjectMeta{Name: "a-internet"}, Spec: api.ExternalSpec{VPC: "tenant-a", Switch: leaf1, InterfaceName: "Ethernet48",
				Address: "192.0.2.1/31", Peer: api.ExternalPeer{Address: "192.0.2.0", ASN: 64999}, ImportPrefixes: []api.NetworkPrefix{"0.0.0.0/0"}}},
			&api.VPCPeering{ObjectMeta: metav1.ObjectMeta{Name: "a-b"}, Spec: api.VPCPeeringSpec{VPCs: []string{"tenant-a", "tenant-b"}}},
		} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}
		c := newCompiler()
		reconcileAll(c)

		By("allocating distinct VRFs, VLANs, VNIs and route targets in the configured ranges")
		vpcA, vpcB := get(&api.VPC{}, "tenant-a").(*api.VPC), get(&api.VPC{}, "tenant-b").(*api.VPC)
		Expect(vpcA.Status.VRF).To(MatchRegexp(`^VrfVpc[0-9]+$`))
		Expect(vpcB.Status.VRF).To(MatchRegexp(`^VrfVpc[0-9]+$`))
		Expect(vpcA.Status.VRF).NotTo(Equal(vpcB.Status.VRF))
		subnets := map[string]*api.Subnet{}
		vlans, vnis := map[uint32]bool{}, map[uint32]bool{}
		for _, name := range []string{"a-web", "a-db", "b-web"} {
			s := get(&api.Subnet{}, name).(*api.Subnet)
			subnets[name] = s
			Expect(s.Status.VLANID).To(BeNumerically(">=", 3900))
			Expect(s.Status.VLANID).To(BeNumerically("<=", 3999))
			Expect(s.Status.VNI).To(BeNumerically(">=", 7700000))
			Expect(s.Status.RouteTarget).To(Equal(api.RouteIdentifier(fmt.Sprintf("65000:%d", s.Status.VNI))))
			vlans[s.Status.VLANID], vnis[s.Status.VNI] = true, true
		}
		Expect(vlans).To(HaveLen(3))
		Expect(vnis).To(HaveLen(3))

		By("producing Manage device objects owned by their intent object")
		web := subnets["a-web"]
		webName := intentObjectName("subnet", "a-web", leaf1)
		vlan := get(&api.SwitchVLAN{}, webName).(*api.SwitchVLAN)
		Expect(vlan.Spec.ManagementPolicy).To(Equal(api.VLANManagementPolicyManage))
		Expect(vlan.Spec.VLANID).To(Equal(web.Status.VLANID))
		Expect(vlan.Spec.Members).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet0", TaggingMode: "untagged"}}))
		Expect(vlan.Labels).To(HaveKeyWithValue(api.IntentKindLabel, "Subnet"))
		owner := metav1.GetControllerOf(vlan)
		Expect(owner).NotTo(BeNil())
		Expect(owner.Kind).To(Equal("Subnet"))
		Expect(owner.UID).To(Equal(web.UID))
		Expect(*owner.BlockOwnerDeletion).To(BeTrue())
		mapping := get(&api.SwitchVLANVNI{}, webName).(*api.SwitchVLANVNI)
		Expect(mapping.Spec.ManagementPolicy).To(Equal(api.NetworkManagementPolicyManage))
		Expect(mapping.Spec.RouteDistinguisher).To(Equal(api.RouteIdentifier(fmt.Sprintf("10.255.0.1:%d", web.Status.VLANID))))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: webName}, &api.SwitchL3Interface{})).NotTo(Succeed(),
			"no gateway SVI: the agent refuses a VLAN interface on a VLAN with an L2VNI")
		gw := condition(web.Status.Conditions, api.SubnetConditionGateway)
		Expect(gw).NotTo(BeNil())
		Expect(gw.Status).To(Equal(metav1.ConditionFalse))
		Expect(gw.Reason).To(Equal(intentReasonIRBNotSupported))
		Expect(gw.Message).To(ContainSubstring("10.10.1.1/24 is not configured"))
		vrf := get(&api.SwitchVRF{}, intentObjectName("vpc", "tenant-a", leaf2)).(*api.SwitchVRF)
		Expect(vrf.Spec.Name).To(Equal(vpcA.Status.VRF))
		Expect(metav1.GetControllerOf(vrf).UID).To(Equal(vpcA.UID))
		Expect(condition(subnets["a-db"].Status.Conditions, api.SubnetConditionGateway).Message).To(ContainSubstring("10.10.2.254/24"))
		ext := get(&api.External{}, "a-internet").(*api.External)
		extBGP := get(&api.SwitchBGP{}, intentObjectName("external", "a-internet")).(*api.SwitchBGP)
		Expect(extBGP.Spec.VRF).To(Equal(api.NetworkVRFName(vpcA.Status.VRF)))
		Expect(extBGP.Spec.LocalASN).To(Equal(uint32(65101)))
		Expect(extBGP.Spec.Prefixes).To(Equal([]api.NetworkPrefix{"10.10.1.0/24", "10.10.2.0/24"}))
		Expect(metav1.GetControllerOf(extBGP).UID).To(Equal(ext.UID))
		Expect(ext.Status.DeviceObjects).To(HaveLen(3))

		By("compiling the produced objects into each leaf's SwitchConfig")
		compile(leaf1)
		compile(leaf2)
		for i, sw := range []string{leaf1, leaf2} {
			spec := switchConfig(sw).Spec
			Expect(spec.VRFs).To(ContainElements(api.SwitchConfigVRF{Name: vpcA.Status.VRF}, api.SwitchConfigVRF{Name: vpcB.Status.VRF}))
			Expect(spec.VXLAN).NotTo(BeNil())
			Expect(spec.VXLAN.EVPNAdminState).To(Equal(api.AdminStateUp))
			var rts []api.RouteIdentifier
			for _, name := range []string{"a-web", "a-db", "b-web"} {
				s := subnets[name]
				rts = append(rts, s.Status.RouteTarget)
				Expect(spec.VLANs).To(ContainElement(api.SwitchConfigVLAN{ID: s.Status.VLANID, L2VNI: &api.SwitchConfigL2VNI{
					VNI: s.Status.VNI, RouteDistinguisher: api.RouteIdentifier(fmt.Sprintf("10.255.0.%d:%d", i+1, s.Status.VLANID)),
					ImportRouteTargets: []api.RouteIdentifier{s.Status.RouteTarget}, ExportRouteTargets: []api.RouteIdentifier{s.Status.RouteTarget}, Advertise: true,
				}}), "Subnet %s on %s", name, sw)
			}
			// The agent refuses a VLAN interface on a VLAN with an L2VNI, in
			// either order: no generation may contain both.
			for _, v := range spec.VLANs {
				if v.L2VNI != nil {
					Expect(spec.L3Interfaces).NotTo(ContainElement(HaveField("Name", fmt.Sprintf("Vlan%d", v.ID))), "VLAN %d on %s", v.ID, sw)
				}
			}
			Expect(spec.EVPNPeers).To(HaveLen(1))
			Expect(spec.EVPNPeers[0].ImportRouteTargets).To(ConsistOf(rts))
			Expect(spec.EVPNPeers[0].ExportRouteTargets).To(ConsistOf(rts))
			ports := map[string]api.SwitchConfigPort{}
			for _, p := range spec.Ports {
				ports[p.Name] = p
			}
			Expect(ports["Ethernet0"].VLANs).To(Equal(&api.SwitchConfigVLANMembership{Untagged: ptrTo(web.Status.VLANID)}))
			if sw == leaf1 {
				Expect(ports["Ethernet4"].VLANs).To(Equal(&api.SwitchConfigVLANMembership{Untagged: ptrTo(subnets["b-web"].Status.VLANID)}))
				Expect(spec.BGP).To(ContainElement(api.SwitchConfigBGP{VRF: api.NetworkVRFName(vpcA.Status.VRF), LocalASN: 65101, RouterID: "10.255.0.1", Prefixes: []api.NetworkPrefix{"10.10.1.0/24", "10.10.2.0/24"}}))
				Expect(spec.BGPPeers).To(ContainElement(api.SwitchConfigBGPPeer{VRF: api.NetworkVRFName(vpcA.Status.VRF), Address: "192.0.2.0", RemoteASN: 64999, LocalAddress: "192.0.2.1",
					AddressFamilies: []string{"ipv4Unicast"}, AdminState: api.AdminStateUp, MaxPrefixes: ptrTo(uint32(1000)), ImportPrefixes: []api.NetworkPrefix{"0.0.0.0/0"}}))
				Expect(spec.L3Interfaces).To(ContainElement(api.SwitchConfigL3Interface{Name: "Ethernet48", VRF: api.NetworkVRFName(vpcA.Status.VRF), Addresses: []api.NetworkInterfaceAddress{"192.0.2.1/31"}}))
			} else {
				Expect(ports["Ethernet4"].VLANs).To(Equal(&api.SwitchConfigVLANMembership{Tagged: []api.VLANRange{api.VLANRange(fmt.Sprint(subnets["b-web"].Status.VLANID))}}))
				Expect(spec.BGP).To(HaveLen(1), "the External is on leaf1 only")
			}
		}

		By("selecting only mappings that are verified products of a Subnet")
		peerRTs := switchConfig(leaf1).Spec.EVPNPeers[0].ImportRouteTargets
		forged := &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: "intent-forged-mapping",
			Labels:          map[string]string{api.IntentKindLabel: "Subnet", api.IntentNameLabel: "a-web"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Subnet", Name: "a-web", UID: web.UID, Controller: ptrTo(true)}},
		}, Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage(leaf1), Tunnel: "vtep", VLANID: 3800, VNI: 7709999, RouteDistinguisher: "10.255.0.1:3800",
			ImportRouteTargets: []api.RouteIdentifier{"65000:7709999"}, ExportRouteTargets: []api.RouteIdentifier{"65000:7709999"}}}
		Expect(k8sClient.Create(ctx, forged)).To(Succeed())
		compile(leaf1)
		Expect(switchConfig(leaf1).Spec.EVPNPeers[0].ImportRouteTargets).To(Equal(peerRTs), "a label and an owner reference do not add a mapping to the platform's peer")
		for _, v := range switchConfig(leaf1).Spec.VLANs {
			if v.ID == 3800 && v.L2VNI != nil {
				Expect(v.L2VNI.Advertise).To(BeFalse(), "a label and an owner reference do not advertise a mapping")
			}
		}
		Expect(k8sClient.Delete(ctx, forged)).To(Succeed())
		compile(leaf1)

		By("deleting a gateway SVI that an earlier version produced")
		stale := &api.SwitchL3Interface{ObjectMeta: metav1.ObjectMeta{Name: webName,
			Labels:          map[string]string{api.IntentKindLabel: "Subnet", api.IntentNameLabel: "a-web"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Subnet", Name: "a-web", UID: web.UID, Controller: ptrTo(true)}},
		}, Spec: api.SwitchL3InterfaceSpec{NetworkResourceSpec: manage(leaf1), Name: fmt.Sprintf("Vlan%d", web.Status.VLANID), VRF: api.NetworkVRFName(vpcA.Status.VRF),
			Addresses: []api.NetworkInterfaceAddress{"10.10.1.1/24"}}}
		Expect(k8sClient.Create(ctx, stale)).To(Succeed())
		// The earlier version recorded it in the Subnet's status, without UID.
		withSVI := get(&api.Subnet{}, "a-web").(*api.Subnet)
		withSVI.Status.DeviceObjects = append(withSVI.Status.DeviceObjects, api.IntentDeviceObject{Kind: "SwitchL3Interface", Name: webName, Switch: leaf1})
		Expect(k8sClient.Status().Update(ctx, withSVI)).To(Succeed())
		_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "a-web"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: webName}, &api.SwitchL3Interface{})).NotTo(Succeed())

		By("aggregating Compiled and Applied onto the intent objects")
		reconcileAll(c)
		for _, name := range []string{"a-web", "a-db", "b-web"} {
			s := get(&api.Subnet{}, name).(*api.Subnet)
			Expect(condition(s.Status.Conditions, api.IntentConditionCompiled)).To(HaveField("Status", metav1.ConditionTrue), name)
			Expect(condition(s.Status.Conditions, api.IntentConditionApplied)).To(HaveField("Status", metav1.ConditionUnknown), name)
			Expect(s.Status.DeviceObjects).To(HaveLen(4))
			Expect(s.Status.Switches).To(Equal([]string{leaf1, leaf2}))
		}
		Expect(condition(get(&api.External{}, "a-internet").(*api.External).Status.Conditions, api.IntentConditionCompiled)).To(HaveField("Status", metav1.ConditionTrue))
		Expect(condition(get(&api.VPC{}, "tenant-b").(*api.VPC).Status.Conditions, api.IntentConditionCompiled)).To(HaveField("Status", metav1.ConditionTrue))
		peering := get(&api.VPCPeering{}, "a-b").(*api.VPCPeering)
		Expect(condition(peering.Status.Conditions, api.IntentConditionCompiled)).To(And(HaveField("Status", metav1.ConditionFalse), HaveField("Reason", intentReasonNotRepresentable)))

		for _, sw := range []string{leaf1, leaf2} {
			sc := switchConfig(sw)
			sc.Status.AppliedGeneration, sc.Status.AttemptedGeneration = sc.Generation, sc.Generation
			Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
			compile(sw)
		}
		reconcileAll(c)
		for _, name := range []string{"a-web", "a-db", "b-web"} {
			s := get(&api.Subnet{}, name).(*api.Subnet)
			Expect(condition(s.Status.Conditions, api.IntentConditionApplied)).To(HaveField("Status", metav1.ConditionTrue), name)
		}
		Expect(condition(get(&api.VPC{}, "tenant-a").(*api.VPC).Status.Conditions, api.IntentConditionApplied)).To(HaveField("Status", metav1.ConditionTrue))

		By("keeping every allocation and device object unchanged after a manager restart")
		productVersions := func() map[string]string {
			versions := map[string]string{}
			var all []api.IntentDeviceObject
			for _, name := range []string{"a-web", "a-db", "b-web"} {
				all = append(all, get(&api.Subnet{}, name).(*api.Subnet).Status.DeviceObjects...)
			}
			for _, name := range []string{"tenant-a", "tenant-b"} {
				all = append(all, get(&api.VPC{}, name).(*api.VPC).Status.DeviceObjects...)
			}
			all = append(all, get(&api.External{}, "a-internet").(*api.External).Status.DeviceObjects...)
			for _, d := range all {
				kind := map[string]string{"SwitchVRF": "VRF", "SwitchVLAN": compileKindVLAN, "SwitchVLANVNI": "VLANVNI", "SwitchL3Interface": "L3Interface", "SwitchBGP": "BGP", "SwitchBGPPeer": "BGPPeer"}[d.Kind]
				obj, _ := compileObjects(kind)
				versions[d.Kind+"/"+d.Name] = get(obj, d.Name).GetResourceVersion()
			}
			return versions
		}
		before := productVersions()
		Expect(before).To(HaveLen(2*3*2 + 2*2 + 3))
		restarted := newCompiler()
		reconcileAll(restarted)
		for _, name := range []string{"a-web", "a-db", "b-web"} {
			s := get(&api.Subnet{}, name).(*api.Subnet)
			Expect(s.Status.VLANID).To(Equal(subnets[name].Status.VLANID))
			Expect(s.Status.VNI).To(Equal(subnets[name].Status.VNI))
		}
		Expect(productVersions()).To(Equal(before), "an unchanged intent rewrites no device object")
		Expect(get(&api.VPC{}, "tenant-a").(*api.VPC).Status.VRF).To(Equal(vpcA.Status.VRF))
		generation := switchConfig(leaf1).Generation
		compile(leaf1)
		Expect(switchConfig(leaf1).Generation).To(Equal(generation), "unchanged intent produces no new generation")

		By("updating only the spec of a produced object, keeping what other controllers added")
		kept := get(&api.SwitchVLAN{}, intentObjectName("subnet", "b-web", leaf1)).(*api.SwitchVLAN)
		kept.Finalizers = append(kept.Finalizers, "example.com/keep")
		kept.Annotations = map[string]string{"example.com/binding": "kept"}
		Expect(k8sClient.Update(ctx, kept)).To(Succeed())
		bweb := get(&api.Subnet{}, "b-web").(*api.Subnet)
		bweb.Spec.Attachments = append(bweb.Spec.Attachments, api.SubnetAttachment{Switch: leaf1, InterfaceName: "Ethernet8", Tagged: true})
		Expect(k8sClient.Update(ctx, bweb)).To(Succeed())
		reconcileAll(c)
		kept = get(&api.SwitchVLAN{}, kept.Name).(*api.SwitchVLAN)
		Expect(kept.Spec.Members).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet4", TaggingMode: "untagged"}, {InterfaceName: "Ethernet8", TaggingMode: "tagged"}}))
		Expect(kept.Finalizers).To(ContainElement("example.com/keep"))
		Expect(kept.Annotations).To(HaveKeyWithValue("example.com/binding", "kept"))
		kept.Finalizers = nil
		Expect(k8sClient.Update(ctx, kept)).To(Succeed())

		By("skipping values that device objects outside the intent layer use")
		next := uint32(0)
		for v := uint32(3900); v <= 3999; v++ {
			if !vlans[v] {
				next = v
				break
			}
		}
		Expect(k8sClient.Create(ctx, &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: "intent-foreign-vlan"}, Spec: api.SwitchVLANSpec{
			SwitchRef: api.SwitchVLANReference{Name: "intent-other-switch"}, VLANID: next,
		}})).To(Succeed())

		By("never adopting a device object that the intent compiler did not create")
		foreign := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: intentObjectName("subnet", "a-new", leaf1)}, Spec: api.SwitchVLANSpec{
			SwitchRef: api.SwitchVLANReference{Name: leaf1}, VLANID: 17,
		}}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "a-new"}, Spec: api.SubnetSpec{VPC: "tenant-a", Prefix: "10.10.3.0/24"}})).To(Succeed())
		reconcileAll(c)
		fresh := get(&api.Subnet{}, "a-new").(*api.Subnet)
		Expect(fresh.Status.VLANID).NotTo(Equal(next))
		Expect(vlans).NotTo(HaveKey(fresh.Status.VLANID))
		// The foreign object squats the product's name: it is left as it
		// is, and the product is created under a generated name instead, so
		// a squatter never wedges a Subnet.
		compiled := condition(fresh.Status.Conditions, api.IntentConditionCompiled)
		Expect(compiled.Reason).NotTo(Equal(intentReasonConflict), compiled.Message)
		unchanged := get(&api.SwitchVLAN{}, foreign.Name).(*api.SwitchVLAN)
		Expect(unchanged.ResourceVersion).To(Equal(foreign.ResourceVersion))
		Expect(unchanged.OwnerReferences).To(BeEmpty())
		var onLeaf1 []api.IntentDeviceObject
		for _, d := range fresh.Status.DeviceObjects {
			if d.Kind == "SwitchVLAN" && d.Switch == leaf1 {
				onLeaf1 = append(onLeaf1, d)
			}
		}
		Expect(onLeaf1).To(HaveLen(1))
		Expect(onLeaf1[0].Name).NotTo(Equal(foreign.Name))
		Expect(onLeaf1[0].Name).To(HavePrefix(productGenerateName(foreign.Name)))
		Expect(onLeaf1[0].UID).NotTo(Equal(unchanged.UID))
		Expect(get(&api.SwitchVLAN{}, onLeaf1[0].Name).(*api.SwitchVLAN).Spec.VLANID).To(Equal(fresh.Status.VLANID))
		Expect(get(&api.SwitchVLAN{}, intentObjectName("subnet", "a-new", leaf2)).(*api.SwitchVLAN).Spec.VLANID).To(Equal(fresh.Status.VLANID), "the other switch is not blocked")

		By("not claiming a target that a foreign device object holds on the same switch")
		Expect(k8sClient.Create(ctx, &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: "intent-foreign-vrf"}, Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage("intent-leaf3"), Name: vpcB.Status.VRF}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "intent-leaf3", Labels: leafLabels}})).To(Succeed())
		reconcileAll(c)
		vpcB = get(&api.VPC{}, "tenant-b").(*api.VPC)
		Expect(condition(vpcB.Status.Conditions, api.IntentConditionCompiled)).To(HaveField("Reason", intentReasonConflict))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: intentObjectName("vpc", "tenant-b", "intent-leaf3")}, &api.SwitchVRF{})).NotTo(Succeed())

		By("removing the device objects of a switch that leaves the VPC")
		sw3 := get(&api.Switch{}, "intent-leaf3").(*api.Switch)
		sw3.Labels = nil
		Expect(k8sClient.Update(ctx, sw3)).To(Succeed())
		sw2 := get(&api.Switch{}, leaf2).(*api.Switch)
		sw2.Labels = nil
		Expect(k8sClient.Update(ctx, sw2)).To(Succeed())
		reconcileAll(c)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: intentObjectName("vpc", "tenant-b", leaf2)}, &api.SwitchVRF{})).NotTo(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: intentObjectName("subnet", "a-db", leaf2)}, &api.SwitchVLAN{})).NotTo(Succeed(), "a SwitchVLAN without members is deleted")
		released := get(&api.SwitchVLAN{}, intentObjectName("subnet", "b-web", leaf2)).(*api.SwitchVLAN)
		Expect(metav1.GetControllerOf(released)).To(BeNil(), "a SwitchVLAN with members is released, not deleted: its members stay on the switch")
		Expect(released.Labels).NotTo(HaveKey(api.IntentKindLabel))
		Expect(released.Spec.ManagementPolicy).To(Equal(api.VLANManagementPolicyObserve))
		Expect(released.Spec.Members).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet4", TaggingMode: "tagged"}}))
		Expect(released.Annotations).To(HaveKeyWithValue(IntentReleasedAnnotation, ContainSubstring("Remove the VLAN from the switch")))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: intentObjectName("subnet", "b-web", leaf2)}, &api.SwitchVLANVNI{})).NotTo(Succeed())
		Expect(get(&api.Subnet{}, "b-web").(*api.Subnet).Status.Switches).To(Equal([]string{leaf1}))
		Expect(condition(get(&api.Subnet{}, "b-web").(*api.Subnet).Status.Conditions, api.IntentConditionCompiled)).To(HaveField("Reason", intentReasonInvalid), "the leaf2 attachment is no longer in the VPC")
	})

	It("keeps tenant ports isolated on the per-kind VLAN write path", func() {
		const sw = "isolation-leaf"
		labels := map[string]string{"intent-test": "isolation"}
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: labels}})).To(Succeed())
		for _, obj := range []client.Object{
			&api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"}, Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage(sw), Name: "vtep", SourceAddress: "10.255.9.1", EVPNNVO: "nvo"}},
			&api.SwitchPortChannel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-uplink"}, Spec: api.SwitchPortChannelSpec{NetworkResourceSpec: manage(sw), Name: "PortChannel1", Members: []string{"Ethernet8"}}},
			&api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: sw + "-platform-vlan"}, Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: 10,
				Members: []api.SwitchVLANMember{{InterfaceName: "Ethernet12", TaggingMode: "tagged"}}}},
			&api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "iso-a"}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: labels}}},
			&api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "iso-b"}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: labels}}},
			&api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "iso-a1"}, Spec: api.SubnetSpec{VPC: "iso-a", Prefix: "10.30.1.0/24", Attachments: []api.SubnetAttachment{
				{Switch: sw, InterfaceName: "Ethernet0"},
			}}},
		} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}
		c := newCompiler()
		reconcileSubnet := func(name string) {
			GinkgoHelper()
			_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
			Expect(err).NotTo(HaveOccurred())
		}
		reconcileAll(c)
		a1 := get(&api.Subnet{}, "iso-a1").(*api.Subnet)
		Expect(a1.Finalizers).To(ContainElement(intentSubnetFinalizer))
		a1VLAN := intentObjectName("subnet", "iso-a1", sw)
		Expect(get(&api.SwitchVLAN{}, a1VLAN).(*api.SwitchVLAN).Spec.Members).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet0", TaggingMode: "untagged"}}))

		By("refusing another tenant's attachment of a port that is in a VLAN of this tenant")
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "iso-b1"}, Spec: api.SubnetSpec{VPC: "iso-b", Prefix: "10.30.1.0/24", Attachments: []api.SubnetAttachment{
			{Switch: sw, InterfaceName: "Ethernet0", Tagged: true}, {Switch: sw, InterfaceName: "Ethernet4", Tagged: true},
		}}})).To(Succeed())
		reconcileAll(c)
		b1 := get(&api.Subnet{}, "iso-b1").(*api.Subnet)
		Expect(get(&api.SwitchVLAN{}, intentObjectName("subnet", "iso-b1", sw)).(*api.SwitchVLAN).Spec.Members).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet4", TaggingMode: "tagged"}}))
		compiled := condition(b1.Status.Conditions, api.IntentConditionCompiled)
		Expect(compiled.Status).To(Equal(metav1.ConditionFalse))
		Expect(compiled.Reason).To(Equal(intentReasonConflict))
		Expect(compiled.Message).To(ContainSubstring("Ethernet0 is a member of VLAN %d", a1.Status.VLANID))
		Expect(compiled.Message).To(ContainSubstring("of another VPC"))

		By("keeping a removed attachment, because the per-kind VLAN path cannot remove it")
		a1 = get(&api.Subnet{}, "iso-a1").(*api.Subnet)
		a1.Spec.Attachments = nil
		Expect(k8sClient.Update(ctx, a1)).To(Succeed())
		reconcileAll(c)
		Expect(get(&api.SwitchVLAN{}, a1VLAN).(*api.SwitchVLAN).Spec.Members).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet0", TaggingMode: "untagged"}}))
		compiled = condition(get(&api.Subnet{}, "iso-a1").(*api.Subnet).Status.Conditions, api.IntentConditionCompiled)
		Expect(compiled.Status).To(Equal(metav1.ConditionFalse))
		Expect(compiled.Reason).To(Equal(intentReasonNotRepresentable))
		Expect(compiled.Message).To(ContainSubstring("cannot remove a VLAN member"))
		reconcileSubnet("iso-b1")
		Expect(get(&api.SwitchVLAN{}, intentObjectName("subnet", "iso-b1", sw)).(*api.SwitchVLAN).Spec.Members).NotTo(ContainElement(HaveField("InterfaceName", "Ethernet0")),
			"the port is still in tenant A's VLAN on the switch")

		By("refusing ports of port channels, of VLANs outside the intent layer and routed ports")
		a1 = get(&api.Subnet{}, "iso-a1").(*api.Subnet)
		a1.Spec.Attachments = []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet8", Tagged: true}, {Switch: sw, InterfaceName: "Ethernet12", Tagged: true}}
		Expect(k8sClient.Update(ctx, a1)).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.External{ObjectMeta: metav1.ObjectMeta{Name: "iso-a-ext"}, Spec: api.ExternalSpec{VPC: "iso-a", Switch: sw, InterfaceName: "Ethernet0",
			Address: "192.0.2.9/31", Peer: api.ExternalPeer{Address: "192.0.2.8", ASN: 64999}}})).To(Succeed())
		reconcileAll(c)
		Expect(get(&api.SwitchVLAN{}, a1VLAN).(*api.SwitchVLAN).Spec.Members).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet0", TaggingMode: "untagged"}}))
		compiled = condition(get(&api.Subnet{}, "iso-a1").(*api.Subnet).Status.Conditions, api.IntentConditionCompiled)
		Expect(compiled.Message).To(ContainSubstring("Ethernet8 is a member of PortChannel1"))
		Expect(compiled.Message).To(ContainSubstring("Ethernet12 is a member of VLAN 10"))
		ext := condition(get(&api.External{}, "iso-a-ext").(*api.External).Status.Conditions, api.IntentConditionCompiled)
		Expect(ext.Reason).To(Equal(intentReasonConflict))
		Expect(ext.Message).To(ContainSubstring("Ethernet0 is a member of VLAN %d", a1.Status.VLANID))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: intentObjectName("external", "iso-a-ext")}, &api.SwitchL3Interface{})).NotTo(Succeed())

		By("refusing a Subnet whose prefix overlaps an older one of the same VPC")
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "iso-a2"}, Spec: api.SubnetSpec{VPC: "iso-a", Prefix: "10.30.0.0/16"}})).To(Succeed())
		reconcileAll(c)
		compiled = condition(get(&api.Subnet{}, "iso-a2").(*api.Subnet).Status.Conditions, api.IntentConditionCompiled)
		Expect(compiled.Reason).To(Equal(intentReasonConflict))
		Expect(compiled.Message).To(ContainSubstring("overlaps prefix 10.30.1.0/24 of Subnet iso-a1 in the same VPC, which keeps it"))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: intentObjectName("subnet", "iso-a2", sw)}, &api.SwitchVLAN{})).NotTo(Succeed())
		Expect(condition(get(&api.Subnet{}, "iso-b1").(*api.Subnet).Status.Conditions, api.IntentConditionCompiled).Message).NotTo(ContainSubstring("overlaps"), "the same prefix in another VPC is fine")

		By("releasing, not deleting, the VLAN of a deleted Subnet, so its ID and ports are not handed to another tenant")
		Expect(k8sClient.Delete(ctx, get(&api.Subnet{}, "iso-a1"))).To(Succeed())
		reconcileSubnet("iso-a1")
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "iso-a1"}, &api.Subnet{})).NotTo(Succeed(), "the finalizer is removed")
		released := get(&api.SwitchVLAN{}, a1VLAN).(*api.SwitchVLAN)
		Expect(metav1.GetControllerOf(released)).To(BeNil())
		Expect(released.Spec.ManagementPolicy).To(Equal(api.VLANManagementPolicyObserve))
		Expect(released.Annotations).To(HaveKeyWithValue(IntentReleasedAnnotation, ContainSubstring("released by Subnet iso-a1")))
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "iso-b2"}, Spec: api.SubnetSpec{VPC: "iso-b", Prefix: "10.40.1.0/24", Attachments: []api.SubnetAttachment{
			{Switch: sw, InterfaceName: "Ethernet0"},
		}}})).To(Succeed())
		reconcileAll(c)
		b2 := get(&api.Subnet{}, "iso-b2").(*api.Subnet)
		Expect(b2.Status.VLANID).NotTo(BeZero())
		Expect(b2.Status.VLANID).NotTo(Equal(a1.Status.VLANID), "the released VLAN ID is not allocated again")
		Expect(get(&api.SwitchVLAN{}, intentObjectName("subnet", "iso-b2", sw)).(*api.SwitchVLAN).Spec.Members).To(BeEmpty())
		Expect(condition(b2.Status.Conditions, api.IntentConditionCompiled).Message).To(ContainSubstring("which the intent layer does not manage"))
	})

	It("checks and writes ports of Subnets and Externals one at a time", func() {
		const sw = "race-leaf"
		labels := map[string]string{"intent-test": "race"}
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: labels}})).To(Succeed())
		for _, obj := range []client.Object{
			&api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"}, Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage(sw), Name: "vtep", SourceAddress: "10.255.8.1", EVPNNVO: "nvo"}},
			&api.SwitchBGP{ObjectMeta: metav1.ObjectMeta{Name: sw + "-bgp"}, Spec: api.SwitchBGPSpec{NetworkResourceSpec: manage(sw), LocalASN: 65180, RouterID: "10.255.8.1"}},
			&api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "race-a"}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: labels}}},
			&api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "race-b"}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: labels}}},
		} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}
		c := newCompiler()
		reconcileAll(c)

		By("attaching Ethernet8 to tenant B's Subnet while tenant A's External claims it")
		Expect(k8sClient.Create(ctx, &api.External{ObjectMeta: metav1.ObjectMeta{Name: "race-a-ext"}, Spec: api.ExternalSpec{VPC: "race-a", Switch: sw, InterfaceName: "Ethernet8",
			Address: "192.0.2.21/31", Peer: api.ExternalPeer{Address: "192.0.2.20", ASN: 64999}}})).To(Succeed())
		// The Subnet is newer than the External, so that it does not precede
		// it (an attachment of a Subnet that precedes refuses the port to the
		// External before it reads anything else; see portUse.conflict), and
		// only the lock decides. Creation times have one-second resolution.
		time.Sleep(1100 * time.Millisecond)
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "race-b1"}, Spec: api.SubnetSpec{VPC: "race-b", Prefix: "10.50.1.0/24",
			Attachments: []api.SubnetAttachment{{Switch: sw, InterfaceName: "Ethernet8"}}}})).To(Succeed())

		// The Subnet is reconciled by its own worker after the External has
		// read which ports are in use, and before it writes its products.
		subnetDone := make(chan error, 1)
		hook := &listHookReader{Reader: k8sClient}
		hook.armed.Store(true)
		hook.hook = func() {
			go func() {
				_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "race-b1"}})
				subnetDone <- err
			}()
			select {
			case err := <-subnetDone:
				subnetDone <- err
			case <-time.After(time.Second):
			}
		}
		c.APIReader = hook
		_, err := (&ExternalReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "race-a-ext"}})
		Expect(err).NotTo(HaveOccurred())
		Eventually(subnetDone).WithTimeout(10 * time.Second).Should(Receive(BeNil()))
		c.APIReader = k8sClient

		routed := k8sClient.Get(ctx, client.ObjectKey{Name: intentObjectName("external", "race-a-ext")}, &api.SwitchL3Interface{}) == nil
		members := get(&api.SwitchVLAN{}, intentObjectName("subnet", "race-b1", sw)).(*api.SwitchVLAN).Spec.Members
		Expect(routed && len(members) > 0).To(BeFalse(), "Ethernet8 is both routed in VPC race-a and a member of VPC race-b's VLAN")
		Expect(routed).To(BeTrue(), "the External read first and keeps the port")
		Expect(condition(get(&api.Subnet{}, "race-b1").(*api.Subnet).Status.Conditions, api.IntentConditionCompiled).Message).To(ContainSubstring("Ethernet8 is a routed interface"))
	})

	It("keeps a switch's products unchanged while its VXLAN tunnel is missing or ambiguous", func() {
		const sw = "tunnel-leaf"
		labels := map[string]string{"intent-test": "tunnel"}
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: labels}})).To(Succeed())
		vtep := func(name string) *api.SwitchVXLANTunnel {
			return &api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage(sw), Name: "vtep", SourceAddress: "10.255.7.1", EVPNNVO: "nvo"}}
		}
		for _, obj := range []client.Object{
			vtep(sw + "-vtep"),
			&api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "tunnel-a"}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: labels}}},
			&api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "tunnel-a1"}, Spec: api.SubnetSpec{VPC: "tunnel-a", Prefix: "10.60.1.0/24", Attachments: []api.SubnetAttachment{
				{Switch: sw, InterfaceName: "Ethernet0"},
			}}},
		} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}
		c := newCompiler()
		reconcileSubnet := func() {
			GinkgoHelper()
			_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "tunnel-a1"}})
			Expect(err).NotTo(HaveOccurred())
		}
		reconcileAll(c)
		name := intentObjectName("subnet", "tunnel-a1", sw)
		vlan := get(&api.SwitchVLAN{}, name).(*api.SwitchVLAN)
		mapping := get(&api.SwitchVLANVNI{}, name).(*api.SwitchVLANVNI)
		Expect(vlan.Spec.Members).To(Equal([]api.SwitchVLANMember{{InterfaceName: "Ethernet0", TaggingMode: "untagged"}}))
		expectUnchanged := func(why string) {
			GinkgoHelper()
			v := get(&api.SwitchVLAN{}, name).(*api.SwitchVLAN)
			Expect(v.ResourceVersion).To(Equal(vlan.ResourceVersion), "SwitchVLAN %s", why)
			Expect(v.Annotations).NotTo(HaveKey(IntentReleasedAnnotation), why)
			Expect(v.Spec.ManagementPolicy).To(Equal(api.VLANManagementPolicyManage), why)
			Expect(metav1.GetControllerOf(v)).NotTo(BeNil(), why)
			Expect(get(&api.SwitchVLANVNI{}, name).GetResourceVersion()).To(Equal(mapping.ResourceVersion), "SwitchVLANVNI %s", why)
			s := get(&api.Subnet{}, "tunnel-a1").(*api.Subnet)
			Expect(s.Status.DeviceObjects).To(HaveLen(2), why)
			Expect(s.Status.Switches).To(Equal([]string{sw}), why)
		}
		expectCompiles := func() {
			GinkgoHelper()
			compile(sw)
			reconcileSubnet()
			compiled := condition(get(&api.Subnet{}, "tunnel-a1").(*api.Subnet).Status.Conditions, api.IntentConditionCompiled)
			Expect(compiled).To(HaveField("Status", metav1.ConditionTrue), compiled.Message)
			Expect(metav1.GetControllerOf(get(&api.SwitchVLAN{}, name))).NotTo(BeNil())
		}
		expectCompiles()
		vlan = get(&api.SwitchVLAN{}, name).(*api.SwitchVLAN)
		mapping = get(&api.SwitchVLANVNI{}, name).(*api.SwitchVLANVNI)

		By("keeping the products while the tunnel is deleted and being replaced")
		Expect(k8sClient.Delete(ctx, get(&api.SwitchVXLANTunnel{}, sw+"-vtep"))).To(Succeed())
		reconcileSubnet()
		reconcileSubnet()
		expectUnchanged("after the tunnel was deleted")
		compiled := condition(get(&api.Subnet{}, "tunnel-a1").(*api.Subnet).Status.Conditions, api.IntentConditionCompiled)
		Expect(compiled.Status).To(Equal(metav1.ConditionFalse))
		Expect(compiled.Reason).To(Equal(intentReasonDependencyMissing))
		Expect(compiled.Message).To(ContainSubstring("switch %s has no managed SwitchVXLANTunnel", sw))
		Expect(compiled.Message).To(ContainSubstring("kept unchanged"))

		By("compiling cleanly again once the tunnel is back")
		Expect(k8sClient.Create(ctx, vtep(sw+"-vtep"))).To(Succeed())
		reconcileSubnet()
		expectUnchanged("after the tunnel came back")
		expectCompiles()

		By("keeping the products while a second Manage tunnel exists")
		Expect(k8sClient.Create(ctx, vtep(sw+"-vtep2"))).To(Succeed())
		reconcileSubnet()
		expectUnchanged("while two tunnels exist")
		compiled = condition(get(&api.Subnet{}, "tunnel-a1").(*api.Subnet).Status.Conditions, api.IntentConditionCompiled)
		Expect(compiled.Status).To(Equal(metav1.ConditionFalse))
		Expect(compiled.Message).To(ContainSubstring("switch %s has 2 managed SwitchVXLANTunnels", sw))
		Expect(k8sClient.Delete(ctx, get(&api.SwitchVXLANTunnel{}, sw+"-vtep2"))).To(Succeed())
		reconcileSubnet()
		expectUnchanged("after the second tunnel was removed")
		expectCompiles()
	})

	It("never re-learns a lost allocation from the Subnet's products, and never hands out values a device object uses", func() {
		const sw = "restore-leaf"
		labels := map[string]string{"intent-test": "restore"}
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: labels}})).To(Succeed())
		for _, obj := range []client.Object{
			&api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"}, Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage(sw), Name: "vtep", SourceAddress: "10.255.6.1", EVPNNVO: "nvo"}},
			&api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "restore-a"}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: labels}}},
			&api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "restore-1"}, Spec: api.SubnetSpec{VPC: "restore-a", Prefix: "10.80.1.0/24", Attachments: []api.SubnetAttachment{
				{Switch: sw, InterfaceName: "Ethernet0"},
			}}},
			&api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "restore-2"}, Spec: api.SubnetSpec{VPC: "restore-a", Prefix: "10.80.2.0/24", Attachments: []api.SubnetAttachment{
				{Switch: sw, InterfaceName: "Ethernet4"},
			}}},
		} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}
		// A range of its own, so that other tests' Subnets do not matter.
		c := &IntentCompiler{Client: k8sClient, APIReader: k8sClient, VLANMin: 3600, VLANMax: 3609, VNIMin: 7600000, VNIMax: 7600009, RouteTargetASN: 65000}
		Expect(c.Validate()).To(Succeed())
		reconcileSubnet := func(name string) {
			GinkgoHelper()
			_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
			Expect(err).NotTo(HaveOccurred())
		}
		reconcileAll(c)
		first := get(&api.Subnet{}, "restore-1").(*api.Subnet).Status
		second := get(&api.Subnet{}, "restore-2").(*api.Subnet).Status
		Expect(first.VLANID).NotTo(BeZero())
		Expect(second.VLANID).NotTo(BeZero())
		loseStatus := func(name string) {
			GinkgoHelper()
			s := get(&api.Subnet{}, name).(*api.Subnet)
			s.Status = api.SubnetStatus{}
			Expect(k8sClient.Status().Update(ctx, s)).To(Succeed())
		}

		By("not handing a new Subnet the values of a Subnet whose status was lost")
		loseStatus("restore-1")
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "restore-3"}, Spec: api.SubnetSpec{VPC: "restore-a", Prefix: "10.80.3.0/24"}})).To(Succeed())
		reconcileSubnet("restore-3")
		third := get(&api.Subnet{}, "restore-3").(*api.Subnet).Status
		Expect(third.VLANID).NotTo(BeZero())
		Expect(third.VLANID).NotTo(Equal(first.VLANID), "restore-1's SwitchVLAN still uses it")
		Expect(third.VNI).NotTo(Equal(first.VNI), "restore-1's SwitchVLANVNI still uses it")
		Expect(third.RouteTarget).NotTo(Equal(first.RouteTarget))

		By("never re-learning a lost status from the Subnet's products: new values, the switch frozen, the products unchanged")
		vlanName := intentObjectName("subnet", "restore-1", sw)
		vlanBefore := get(&api.SwitchVLAN{}, vlanName).GetResourceVersion()
		vniBefore := get(&api.SwitchVLANVNI{}, vlanName).GetResourceVersion()
		reconcileSubnet("restore-1")
		reconcileSubnet("restore-1")
		got := get(&api.Subnet{}, "restore-1").(*api.Subnet)
		for _, used := range []api.SubnetStatus{first, second, third} {
			Expect(got.Status.VLANID).NotTo(Equal(used.VLANID))
			Expect(got.Status.VNI).NotTo(Equal(used.VNI))
		}
		Expect(got.Status.DeviceObjects).To(BeEmpty())
		compiled := condition(got.Status.Conditions, api.IntentConditionCompiled)
		Expect(compiled.Reason).To(Equal(intentReasonConflict))
		Expect(compiled.Message).To(ContainSubstring("or the status was lost"))
		Expect(get(&api.SwitchVLAN{}, vlanName).GetResourceVersion()).To(Equal(vlanBefore), "the products are kept as they are")
		Expect(get(&api.SwitchVLANVNI{}, vlanName).GetResourceVersion()).To(Equal(vniBefore), "the products are kept as they are")
		By("restore-2 keeps its values")
		reconcileSubnet("restore-2")
		Expect(get(&api.Subnet{}, "restore-2").(*api.Subnet).Status.VLANID).To(Equal(second.VLANID))

		By("once the old products are gone, the switch is compiled with the new values")
		old := get(&api.SwitchVLAN{}, vlanName).(*api.SwitchVLAN)
		old.Finalizers = nil
		Expect(k8sClient.Update(ctx, old)).To(Succeed())
		Expect(k8sClient.Delete(ctx, old)).To(Succeed())
		Expect(k8sClient.Delete(ctx, get(&api.SwitchVLANVNI{}, vlanName))).To(Succeed())
		reconcileSubnet("restore-1")
		got = get(&api.Subnet{}, "restore-1").(*api.Subnet)
		Expect(get(&api.SwitchVLANVNI{}, vlanName).(*api.SwitchVLANVNI).Spec.VNI).To(Equal(got.Status.VNI))
		Expect(got.Status.DeviceObjects).To(HaveLen(2))
	})

	It("advertises only the prefixes of Subnets that the intent layer does not refuse", func() {
		const sw = "prefix-leaf"
		labels := map[string]string{"intent-test": "prefix"}
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: labels}})).To(Succeed())
		for _, obj := range []client.Object{
			&api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"}, Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage(sw), Name: "vtep", SourceAddress: "10.255.5.1", EVPNNVO: "nvo"}},
			&api.SwitchBGP{ObjectMeta: metav1.ObjectMeta{Name: sw + "-bgp"}, Spec: api.SwitchBGPSpec{NetworkResourceSpec: manage(sw), LocalASN: 65150, RouterID: "10.255.5.1"}},
			&api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "prefix-a"}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: labels}}},
			&api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "prefix-1"}, Spec: api.SubnetSpec{VPC: "prefix-a", Prefix: "10.90.1.0/24"}},
			&api.External{ObjectMeta: metav1.ObjectMeta{Name: "prefix-ext"}, Spec: api.ExternalSpec{VPC: "prefix-a", Switch: sw, InterfaceName: "Ethernet48",
				Address: "192.0.2.41/31", Peer: api.ExternalPeer{Address: "192.0.2.40", ASN: 64999}}},
		} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}
		// Two VLAN IDs only, so that a third Subnet finds none.
		c := &IntentCompiler{Client: k8sClient, APIReader: k8sClient, VLANMin: 3700, VLANMax: 3701, VNIMin: 7500000, VNIMax: 7500009, RouteTargetASN: 65000}
		Expect(c.Validate()).To(Succeed())
		reconcileAll(c)
		advertised := func() []api.NetworkPrefix {
			GinkgoHelper()
			return get(&api.SwitchBGP{}, intentObjectName("external", "prefix-ext")).(*api.SwitchBGP).Spec.Prefixes
		}
		Expect(advertised()).To(Equal([]api.NetworkPrefix{"10.90.1.0/24"}))

		By("leaving out an overlapping Subnet and one that found no free VLAN ID")
		for _, obj := range []client.Object{
			&api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "prefix-2-overlap"}, Spec: api.SubnetSpec{VPC: "prefix-a", Prefix: "10.90.0.0/16"}},
			&api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "prefix-3-exhausted"}, Spec: api.SubnetSpec{VPC: "prefix-a", Prefix: "10.91.0.0/24"}},
		} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}
		reconcileAll(c)
		Expect(condition(get(&api.Subnet{}, "prefix-2-overlap").(*api.Subnet).Status.Conditions, api.IntentConditionCompiled)).To(HaveField("Reason", intentReasonConflict))
		Expect(condition(get(&api.Subnet{}, "prefix-3-exhausted").(*api.Subnet).Status.Conditions, api.IntentConditionCompiled)).To(HaveField("Reason", intentReasonAllocationExhausted))
		Expect(advertised()).To(Equal([]api.NetworkPrefix{"10.90.1.0/24"}))

		By("keeping the prefix of a working Subnet while it is transiently not compiled")
		Expect(k8sClient.Delete(ctx, get(&api.SwitchVXLANTunnel{}, sw+"-vtep"))).To(Succeed())
		reconcileAll(c)
		Expect(condition(get(&api.Subnet{}, "prefix-1").(*api.Subnet).Status.Conditions, api.IntentConditionCompiled)).To(HaveField("Reason", intentReasonDependencyMissing))
		Expect(advertised()).To(Equal([]api.NetworkPrefix{"10.90.1.0/24"}))

		By("advertising a Subnet once it is no longer refused")
		Expect(k8sClient.Delete(ctx, get(&api.Subnet{}, "prefix-1"))).To(Succeed())
		reconcileAll(c)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "prefix-1"}, &api.Subnet{})).NotTo(Succeed())
		reconcileAll(c)
		// prefix-1's finalizer deleted its SwitchVLAN without members and its
		// SwitchVLANVNI, which frees its VLAN ID for the exhausted Subnet.
		Expect(advertised()).To(ConsistOf(api.NetworkPrefix("10.90.0.0/16"), api.NetworkPrefix("10.91.0.0/24")), "the overlap is gone, and the exhausted Subnet got prefix-1's VLAN ID")
	})

	It("finalizes a Subnet with the intent compiler disabled as the compiler does: releases its SwitchVLANs with members, deletes the rest", func() {
		By("a Subnet that the intent compiler finalized and produced a VLAN with members for, as its status records")
		subnet := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "disabled-1", Finalizers: []string{intentSubnetFinalizer}}, Spec: api.SubnetSpec{VPC: "disabled-a", Prefix: "10.95.1.0/24"}}
		Expect(k8sClient.Create(ctx, subnet)).To(Succeed())
		ref := metav1.OwnerReference{APIVersion: api.GroupVersion.String(), Kind: "Subnet", Name: subnet.Name, UID: subnet.UID, Controller: ptrTo(true)}
		withMembers := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: intentObjectName("subnet", subnet.Name, "disabled-leaf"), OwnerReferences: []metav1.OwnerReference{ref}, Finalizers: []string{intentVLANFinalizer}},
			Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: "disabled-leaf"}, VLANID: 3650, Members: []api.SwitchVLANMember{{InterfaceName: "Ethernet0", TaggingMode: "untagged"}}}}
		empty := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: intentObjectName("subnet", subnet.Name, "disabled-leaf2"), OwnerReferences: []metav1.OwnerReference{ref}, Finalizers: []string{intentVLANFinalizer}},
			Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: "disabled-leaf2"}, VLANID: 3650}}
		vni := &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: withMembers.Name, OwnerReferences: []metav1.OwnerReference{ref}},
			Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage("disabled-leaf"), Tunnel: "vtep", VLANID: 3650, VNI: 7650000, RouteDistinguisher: "10.255.9.1:3650",
				ImportRouteTargets: []api.RouteIdentifier{"65000:7650000"}, ExportRouteTargets: []api.RouteIdentifier{"65000:7650000"}}}
		// Names the Subnet, but its status does not record it: not the
		// Subnet's, left alone (it has no intent finalizer).
		foreign := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: "zz-disabled-foreign", OwnerReferences: []metav1.OwnerReference{ref}},
			Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: "disabled-leaf"}, VLANID: 3651, Members: []api.SwitchVLANMember{{InterfaceName: "Ethernet1", TaggingMode: "untagged"}}}}
		for _, obj := range []client.Object{withMembers, empty, vni, foreign} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}
		subnet = get(&api.Subnet{}, subnet.Name).(*api.Subnet)
		subnet.Status.VLANID, subnet.Status.VNI, subnet.Status.RouteTarget = 3650, 7650000, "65000:7650000"
		subnet.Status.VLANMembersRecorded = true
		subnet.Status.VLANMembers = []api.SubnetVLANMembers{{Switch: "disabled-leaf", Members: withMembers.Spec.Members}, {Switch: "disabled-leaf2"}}
		subnet.Status.DeviceObjects = []api.IntentDeviceObject{
			{Kind: "SwitchVLAN", Name: withMembers.Name, Switch: "disabled-leaf", UID: withMembers.UID},
			{Kind: "SwitchVLAN", Name: empty.Name, Switch: "disabled-leaf2", UID: empty.UID},
			{Kind: "SwitchVLANVNI", Name: vni.Name, Switch: "disabled-leaf", UID: vni.UID},
		}
		Expect(k8sClient.Status().Update(ctx, subnet)).To(Succeed())
		foreignBefore := get(&api.SwitchVLAN{}, foreign.Name).GetResourceVersion()
		r := &IntentDisabledSubnetReconciler{Client: k8sClient, APIReader: k8sClient}
		reconcile := func() ctrl.Result {
			GinkgoHelper()
			res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: subnet.Name}})
			Expect(err).NotTo(HaveOccurred())
			return res
		}

		By("doing nothing for a Subnet that is not being deleted")
		reconcile()
		Expect(get(&api.Subnet{}, subnet.Name).GetFinalizers()).To(ContainElement(intentSubnetFinalizer))
		Expect(metav1.GetControllerOf(get(&api.SwitchVLAN{}, withMembers.Name))).NotTo(BeNil())

		By("releasing, deleting and letting the Subnet go once it is deleted")
		Expect(k8sClient.Delete(ctx, get(&api.Subnet{}, subnet.Name))).To(Succeed())
		Expect(reconcile().RequeueAfter).To(BeZero())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: subnet.Name}, &api.Subnet{})).NotTo(Succeed())
		released := get(&api.SwitchVLAN{}, withMembers.Name).(*api.SwitchVLAN)
		Expect(metav1.GetControllerOf(released)).To(BeNil())
		Expect(released.Finalizers).To(BeEmpty())
		Expect(released.Spec.ManagementPolicy).To(Equal(api.VLANManagementPolicyObserve))
		Expect(released.Spec.Members).To(Equal(withMembers.Spec.Members))
		Expect(released.Annotations[IntentReleasedAnnotation]).To(ContainSubstring(DefaultIntentReleaseGroup))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: empty.Name}, &api.SwitchVLAN{})).NotTo(Succeed(), "a SwitchVLAN without members is deleted")
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: vni.Name}, &api.SwitchVLANVNI{})).NotTo(Succeed(), "the SwitchVLANVNI is deleted")
		Expect(get(&api.SwitchVLAN{}, foreign.Name).GetResourceVersion()).To(Equal(foreignBefore), "an object the status does not record is not touched")
	})

	It("takes back a SwitchVLAN that the Subnet itself released, and nothing else", func() {
		const sw = "reclaim-leaf"
		labels := map[string]string{"intent-test": "reclaim"}
		Expect(k8sClient.Create(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: sw, Labels: labels}})).To(Succeed())
		for _, obj := range []client.Object{
			&api.SwitchVXLANTunnel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-vtep"}, Spec: api.SwitchVXLANTunnelSpec{NetworkResourceSpec: manage(sw), Name: "vtep", SourceAddress: "10.255.4.1", EVPNNVO: "nvo"}},
			&api.VPC{ObjectMeta: metav1.ObjectMeta{Name: "reclaim-a"}, Spec: api.VPCSpec{SwitchSelector: metav1.LabelSelector{MatchLabels: labels}}},
			&api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "reclaim-1"}, Spec: api.SubnetSpec{VPC: "reclaim-a", Prefix: "10.85.1.0/24", Attachments: []api.SubnetAttachment{
				{Switch: sw, InterfaceName: "Ethernet0"}, {Switch: sw, InterfaceName: "Ethernet4", Tagged: true},
			}}},
		} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}
		c := &IntentCompiler{Client: k8sClient, APIReader: k8sClient, VLANMin: 3660, VLANMax: 3669, VNIMin: 7400000, VNIMax: 7400009, RouteTargetASN: 65000}
		Expect(c.Validate()).To(Succeed())
		reconcileSubnet := func() {
			GinkgoHelper()
			_, err := (&SubnetReconciler{c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "reclaim-1"}})
			Expect(err).NotTo(HaveOccurred())
		}
		setLabels := func(l map[string]string) {
			GinkgoHelper()
			s := get(&api.Switch{}, sw).(*api.Switch)
			s.Labels = l
			Expect(k8sClient.Update(ctx, s)).To(Succeed())
		}
		reconcileAll(c)
		name := intentObjectName("subnet", "reclaim-1", sw)
		subnet := get(&api.Subnet{}, "reclaim-1").(*api.Subnet)
		members := []api.SwitchVLANMember{{InterfaceName: "Ethernet0", TaggingMode: "untagged"}, {InterfaceName: "Ethernet4", TaggingMode: "tagged"}}
		Expect(get(&api.SwitchVLAN{}, name).(*api.SwitchVLAN).Spec.Members).To(Equal(members))
		release := func() *api.SwitchVLAN {
			GinkgoHelper()
			setLabels(nil)
			reconcileSubnet()
			v := get(&api.SwitchVLAN{}, name).(*api.SwitchVLAN)
			Expect(metav1.GetControllerOf(v)).To(BeNil())
			Expect(v.Annotations).To(HaveKeyWithValue(IntentReleasedByAnnotation, "Subnet/reclaim-1/"+string(subnet.UID)))
			Expect(get(&api.Subnet{}, "reclaim-1").(*api.Subnet).Status.ReleasedVLANs).To(Equal([]api.SubnetReleasedVLAN{{
				Name: name, UID: v.UID, Switch: sw, VLANID: subnet.Status.VLANID, Members: members}}))
			return v
		}
		expectRefused := func(why string) {
			GinkgoHelper()
			before := get(&api.SwitchVLAN{}, name).GetResourceVersion()
			setLabels(labels)
			reconcileSubnet()
			v := get(&api.SwitchVLAN{}, name).(*api.SwitchVLAN)
			Expect(v.ResourceVersion).To(Equal(before), why)
			Expect(metav1.GetControllerOf(v)).To(BeNil(), why)
			compiled := condition(get(&api.Subnet{}, "reclaim-1").(*api.Subnet).Status.Conditions, api.IntentConditionCompiled)
			Expect(compiled.Reason).To(Equal(intentReasonConflict), why)
			Expect(compiled.Message).To(ContainSubstring("is not taken back"), why)
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &api.SwitchVLANVNI{})).NotTo(Succeed(), "%s: the VLAN is mapped into the VNI", why)
		}

		By("releasing the SwitchVLAN when the switch leaves the VPC, and taking it back when it returns")
		v := release()
		setLabels(labels)
		reconcileSubnet()
		back := get(&api.SwitchVLAN{}, name).(*api.SwitchVLAN)
		Expect(back.UID).To(Equal(v.UID), "the same object, not a new one")
		Expect(metav1.GetControllerOf(back).UID).To(Equal(subnet.UID))
		Expect(back.Labels).To(HaveKeyWithValue(api.IntentKindLabel, "Subnet"))
		Expect(back.Annotations).NotTo(HaveKey(IntentReleasedAnnotation))
		Expect(back.Annotations).NotTo(HaveKey(IntentReleasedByAnnotation))
		Expect(back.Spec.ManagementPolicy).To(Equal(api.VLANManagementPolicyManage))
		Expect(back.Spec.Members).To(Equal(members))
		got := get(&api.Subnet{}, "reclaim-1").(*api.Subnet)
		Expect(got.Status.ReleasedVLANs).To(BeEmpty())
		Expect(condition(got.Status.Conditions, api.IntentConditionCompiled).Message).NotTo(ContainSubstring("not taken back"))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &api.SwitchVLANVNI{})).To(Succeed())

		By("refusing a released SwitchVLAN whose annotation names another UID")
		v = release()
		v.Annotations[IntentReleasedByAnnotation] = "Subnet/reclaim-1/00000000-0000-0000-0000-000000000000"
		Expect(k8sClient.Update(ctx, v)).To(Succeed())
		expectRefused("annotation with another UID")
		Expect(condition(get(&api.Subnet{}, "reclaim-1").(*api.Subnet).Status.Conditions, api.IntentConditionCompiled).Message).To(ContainSubstring("does not name this Subnet"))
		v = get(&api.SwitchVLAN{}, name).(*api.SwitchVLAN)
		v.Annotations[IntentReleasedByAnnotation] = "Subnet/reclaim-1/" + string(subnet.UID)
		Expect(k8sClient.Update(ctx, v)).To(Succeed())
		setLabels(labels)
		reconcileSubnet()
		Expect(metav1.GetControllerOf(get(&api.SwitchVLAN{}, name))).NotTo(BeNil(), "taken back once the annotation is the Subnet's again")

		By("refusing a released SwitchVLAN whose members were changed")
		v = release()
		v.Spec.Members = append(v.Spec.Members, api.SwitchVLANMember{InterfaceName: "Ethernet8", TaggingMode: "tagged"})
		Expect(k8sClient.Update(ctx, v)).To(Succeed())
		expectRefused("members changed")
		Expect(condition(get(&api.Subnet{}, "reclaim-1").(*api.Subnet).Status.Conditions, api.IntentConditionCompiled).Message).To(ContainSubstring("members were changed"))

		By("refusing a foreign SwitchVLAN with the same name and a forged annotation")
		Expect(k8sClient.Delete(ctx, get(&api.SwitchVLAN{}, name))).To(Succeed())
		setLabels(nil)
		reconcileSubnet()
		Expect(get(&api.Subnet{}, "reclaim-1").(*api.Subnet).Status.ReleasedVLANs).To(BeEmpty(), "the record of a deleted SwitchVLAN is dropped")
		forged := &api.SwitchVLAN{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{IntentReleasedByAnnotation: "Subnet/reclaim-1/" + string(subnet.UID)}},
			Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: subnet.Status.VLANID, ManagementPolicy: api.VLANManagementPolicyObserve, Members: members}}
		Expect(k8sClient.Create(ctx, forged)).To(Succeed())
		// Even with a forged record of an earlier object of that name.
		s := get(&api.Subnet{}, "reclaim-1").(*api.Subnet)
		s.Status.ReleasedVLANs = []api.SubnetReleasedVLAN{{Name: name, UID: v.UID, Switch: sw, VLANID: subnet.Status.VLANID, Members: members}}
		Expect(k8sClient.Status().Update(ctx, s)).To(Succeed())
		expectRefused("forged annotation on a foreign SwitchVLAN")
		Expect(condition(get(&api.Subnet{}, "reclaim-1").(*api.Subnet).Status.Conditions, api.IntentConditionCompiled).Message).To(ContainSubstring("records no release"))
		Expect(k8sClient.Delete(ctx, forged)).To(Succeed())

		By("refusing to take back a SwitchVLAN whose port another object claimed in the meantime")
		reconcileSubnet()
		Expect(metav1.GetControllerOf(get(&api.SwitchVLAN{}, name))).NotTo(BeNil(), "a new SwitchVLAN once the foreign one is gone")
		release()
		Expect(k8sClient.Create(ctx, &api.SwitchPortChannel{ObjectMeta: metav1.ObjectMeta{Name: sw + "-pc"}, Spec: api.SwitchPortChannelSpec{NetworkResourceSpec: manage(sw), Name: "PortChannel5", Members: []string{"Ethernet4"}}})).To(Succeed())
		expectRefused("port claimed by a port channel")
		Expect(condition(get(&api.Subnet{}, "reclaim-1").(*api.Subnet).Status.Conditions, api.IntentConditionCompiled).Message).To(ContainSubstring("Ethernet4 is a member of PortChannel5"))
	})

	It("accepts the sample intent objects", func() {
		data, err := os.ReadFile(filepath.Join("..", "..", "config", "samples", "sonic_v1alpha1_intent.yaml"))
		Expect(err).NotTo(HaveOccurred())
		kinds := map[string]int{}
		for _, doc := range strings.Split(string(data), "\n---\n") {
			var tm metav1.TypeMeta
			Expect(yaml.Unmarshal([]byte(doc), &tm)).To(Succeed())
			var obj client.Object
			switch tm.Kind {
			case "VPC":
				obj = &api.VPC{}
			case "Subnet":
				obj = &api.Subnet{}
			case "External":
				obj = &api.External{}
			default:
				Fail("unexpected kind " + tm.Kind)
			}
			Expect(yaml.UnmarshalStrict([]byte(doc), obj)).To(Succeed())
			obj.SetName("sample-" + obj.GetName())
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			kinds[tm.Kind]++
		}
		Expect(kinds).To(Equal(map[string]int{"VPC": 2, "Subnet": 2, "External": 1}))
	})

	It("rejects invalid intent objects at admission", func() {
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "bad-gateway"}, Spec: api.SubnetSpec{VPC: "x", Prefix: "10.0.0.0/24", Gateway: "10.0.1.1"}})).NotTo(Succeed())
		Expect(k8sClient.Create(ctx, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "bad-prefix"}, Spec: api.SubnetSpec{VPC: "x", Prefix: "10.0.0.1/24"}})).NotTo(Succeed())
		Expect(k8sClient.Create(ctx, &api.VPCPeering{ObjectMeta: metav1.ObjectMeta{Name: "self"}, Spec: api.VPCPeeringSpec{VPCs: []string{"x", "x"}}})).NotTo(Succeed())
		Expect(k8sClient.Create(ctx, &api.External{ObjectMeta: metav1.ObjectMeta{Name: "off-link"}, Spec: api.ExternalSpec{VPC: "x", Switch: "s", InterfaceName: "Ethernet0",
			Address: "192.0.2.1/31", Peer: api.ExternalPeer{Address: "192.0.2.9", ASN: 1}}})).NotTo(Succeed())
		Expect(k8sClient.Create(ctx, &api.External{ObjectMeta: metav1.ObjectMeta{Name: "on-link"}, Spec: api.ExternalSpec{VPC: "x", Switch: "s", InterfaceName: "Ethernet0",
			Address: "192.0.2.1/31", Peer: api.ExternalPeer{Address: "192.0.2.0", ASN: 1}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchEVPNPeer{ObjectMeta: metav1.ObjectMeta{Name: "transit-selector"}, Spec: api.SwitchEVPNPeerSpec{
			NetworkResourceSpec: manage("s"), Role: "Transit", Address: "10.0.0.1", LocalAddress: "10.0.0.2", RemoteASN: 1,
			ImportRouteTargets: []api.RouteIdentifier{"1:1"}, ExportRouteTargets: []api.RouteIdentifier{"1:1"},
			MappingSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}},
		}})).NotTo(Succeed())
		Expect(k8sClient.Create(ctx, &api.SwitchEVPN{ObjectMeta: metav1.ObjectMeta{Name: "up-selector"}, Spec: api.SwitchEVPNSpec{
			NetworkResourceSpec: manage("s"), Tunnel: "vtep", AdminState: api.AdminStateUp,
			MappingSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}},
		}})).To(Succeed())
	})
})
