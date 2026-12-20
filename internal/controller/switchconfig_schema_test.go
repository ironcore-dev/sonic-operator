// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	ac "github.com/kubermatic-labs/sonic-operator/api/v1alpha1/applyconfiguration/api/v1alpha1"
)

const switchConfigSample = "sonic_v1alpha1_switchconfig.yaml"

func loadSwitchConfigSample() *api.SwitchConfig {
	GinkgoHelper()
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "samples", switchConfigSample))
	Expect(err).NotTo(HaveOccurred())
	sc := &api.SwitchConfig{}
	Expect(yaml.UnmarshalStrict(data, sc)).To(Succeed())
	return sc
}

func ensureSwitchConfigNamespace() {
	GinkgoHelper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: api.SwitchConfigNamespace}}
	if err := k8sClient.Create(ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
		Expect(err).NotTo(HaveOccurred())
	}
}

// minimalSwitchConfig is the smallest valid object that the validation cases
// mutate. Each case adds just enough to reach the rule it tests.
func minimalSwitchConfig(name string) *api.SwitchConfig {
	return &api.SwitchConfig{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: api.SwitchConfigNamespace},
		Spec: api.SwitchConfigSpec{
			SchemaVersion: api.SwitchConfigSchemaVersion,
			Ports: []api.SwitchConfigPort{{
				Name:  "Ethernet0",
				VLANs: &api.SwitchConfigVLANMembership{Untagged: ptr.To[uint32](10), Tagged: []api.VLANRange{"100-599"}},
			}},
			VLANs: []api.SwitchConfigVLAN{{ID: 10}},
		},
	}
}

func evpnVLAN(id, vni uint32) api.SwitchConfigVLAN {
	return api.SwitchConfigVLAN{ID: id, L2VNI: &api.SwitchConfigL2VNI{
		VNI: vni, RouteDistinguisher: "10.0.0.1:1",
		ImportRouteTargets: []api.RouteIdentifier{"65000:1"}, ExportRouteTargets: []api.RouteIdentifier{"65000:1"},
	}}
}

var _ = Describe("SwitchConfig API", func() {
	BeforeEach(ensureSwitchConfigNamespace)

	It("keeps the VLAB leaf sample within the size budget", func() {
		sc := loadSwitchConfigSample()
		data, err := json.Marshal(sc)
		Expect(err).NotTo(HaveOccurred())
		Expect(len(data)).To(BeNumerically("<", api.SwitchConfigSizeBudget))
		Expect(sc.Namespace).To(Equal(api.SwitchConfigNamespace))
		Expect(sc.Spec.SchemaVersion).To(Equal(api.SwitchConfigSchemaVersion))
	})

	It("round-trips the VLAB leaf sample and its status", func() {
		want := loadSwitchConfigSample()
		sc := want.DeepCopy()
		Expect(k8sClient.Create(ctx, sc)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, sc))).To(Succeed()) })

		got := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sc), got)).To(Succeed())
		Expect(got.Spec).To(Equal(want.Spec))
		Expect(got.Generation).To(Equal(int64(1)))

		By("reporting status through the status subresource")
		now := metav1.Now().Rfc3339Copy()
		got.Status = api.SwitchConfigStatus{
			AppliedGeneration:       1,
			AttemptedGeneration:     1,
			SupportedSchemaVersions: []int32{1},
			Driver:                  &api.SwitchConfigDriverStatus{Name: "sonic-community", Version: "0.1.0", Capabilities: []string{"evpn-l2vni", "mlag"}},
			Conditions: []metav1.Condition{
				{Type: api.SwitchConfigConditionConfigured, Status: metav1.ConditionTrue, Reason: "Applied", ObservedGeneration: 1, LastTransitionTime: now},
				{Type: api.SwitchConfigConditionRunning, Status: metav1.ConditionTrue, Reason: "Verified", ObservedGeneration: 1, LastTransitionTime: now},
				{Type: api.SwitchConfigConditionPersisted, Status: metav1.ConditionTrue, Reason: "Saved", ObservedGeneration: 1, LastTransitionTime: now},
			},
		}
		wantStatus := got.Status.DeepCopy()
		Expect(k8sClient.Status().Update(ctx, got)).To(Succeed())

		reread := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sc), reread)).To(Succeed())
		Expect(reread.Status).To(BeComparableTo(*wantStatus), "metav1.Time compares by instant, not by location")
		Expect(reread.Spec).To(Equal(want.Spec))
		Expect(reread.Generation).To(Equal(int64(1)), "a status write must not bump the generation")

		By("bumping the generation on a spec change")
		reread.Spec.VLANs = append(reread.Spec.VLANs, api.SwitchConfigVLAN{ID: 22})
		Expect(k8sClient.Update(ctx, reread)).To(Succeed())
		Expect(reread.Generation).To(Equal(int64(2)))
		Expect(reread.Status.AppliedGeneration).To(Equal(int64(1)))
	})

	It("accepts a failed generation report through server-side apply", func() {
		sc := minimalSwitchConfig("apply-status")
		Expect(k8sClient.Create(ctx, sc)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, sc))).To(Succeed()) })

		status := ac.SwitchConfig(sc.Name, sc.Namespace).WithStatus(ac.SwitchConfigStatus().
			WithAttemptedGeneration(1).
			WithFailedGeneration(1).
			WithSupportedSchemaVersions(1))
		Expect(k8sClient.Status().Apply(ctx, status, client.FieldOwner("switchlet"), client.ForceOwnership)).To(Succeed())

		got := &api.SwitchConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sc), got)).To(Succeed())
		Expect(got.Status.FailedGeneration).To(Equal(int64(1)))
		Expect(got.Status.AppliedGeneration).To(BeZero())
		Expect(meta.FindStatusCondition(got.Status.Conditions, api.SwitchConfigConditionConfigured)).To(BeNil())
	})

	DescribeTable("accepts valid specs",
		func(name string, change func(*api.SwitchConfig)) {
			sc := minimalSwitchConfig(name)
			change(sc)
			Expect(k8sClient.Create(ctx, sc, client.DryRunAll)).To(Succeed())
		},
		Entry("minimal", "valid-minimal", func(*api.SwitchConfig) {}),
		Entry("full VLAN range", "valid-range", func(sc *api.SwitchConfig) {
			sc.Spec.Ports[0].VLANs = &api.SwitchConfigVLANMembership{Tagged: []api.VLANRange{"1-4094"}}
		}),
		Entry("L2VNI with vxlan", "valid-l2vni", func(sc *api.SwitchConfig) {
			sc.Spec.VLANs = []api.SwitchConfigVLAN{evpnVLAN(10, 10010)}
			sc.Spec.VXLAN = &api.SwitchConfigVXLAN{TunnelName: "vtep", SourceAddress: "10.0.0.1", EVPNNVO: "nvo", EVPNAdminState: api.AdminStateUp}
		}),
		Entry("observed whole table", "valid-observed", func(sc *api.SwitchConfig) {
			sc.Spec.Ownership = &api.SwitchConfigOwnership{Observed: []api.SwitchConfigObservedTable{{Table: "ACL_RULE"}}}
		}),
	)

	DescribeTable("rejects invalid specs",
		func(name, field string, change func(*api.SwitchConfig)) {
			sc := minimalSwitchConfig(name)
			change(sc)
			err := k8sClient.Create(ctx, sc, client.DryRunAll)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid, got %v", err)
			Expect(err.Error()).To(ContainSubstring(field))
		},
		Entry("schema version zero", "bad-schema", "spec.schemaVersion", func(sc *api.SwitchConfig) {
			sc.Spec.SchemaVersion = 0
		}),
		Entry("descending VLAN range", "bad-range-order", "VLAN range must be ascending", func(sc *api.SwitchConfig) {
			sc.Spec.Ports[0].VLANs.Tagged = []api.VLANRange{"599-100"}
		}),
		Entry("reserved VLAN in range", "bad-range-bound", "spec.ports[0].vlans.tagged[0]", func(sc *api.SwitchConfig) {
			sc.Spec.Ports[0].VLANs.Tagged = []api.VLANRange{"100-4095"}
		}),
		Entry("duplicate VLAN range", "bad-range-dup", "spec.ports[0].vlans.tagged[1]", func(sc *api.SwitchConfig) {
			sc.Spec.Ports[0].VLANs.Tagged = []api.VLANRange{"100", "100"}
		}),
		Entry("empty VLAN membership", "bad-membership", "at least one untagged or tagged VLAN", func(sc *api.SwitchConfig) {
			sc.Spec.Ports[0].VLANs = &api.SwitchConfigVLANMembership{}
		}),
		Entry("port alias", "bad-port-name", "spec.ports[0].name", func(sc *api.SwitchConfig) {
			sc.Spec.Ports[0].Name = "eth0"
		}),
		Entry("duplicate port", "bad-port-dup", "spec.ports[1]", func(sc *api.SwitchConfig) {
			sc.Spec.Ports = append(sc.Spec.Ports, sc.Spec.Ports[0])
		}),
		Entry("L2VNI without vxlan", "bad-l2vni", "VLANs with an L2VNI require vxlan", func(sc *api.SwitchConfig) {
			sc.Spec.VLANs = []api.SwitchConfigVLAN{evpnVLAN(10, 10010)}
		}),
		Entry("EVPN peer without vxlan", "bad-evpn-peer", "evpnPeers require vxlan", func(sc *api.SwitchConfig) {
			sc.Spec.EVPNPeers = []api.SwitchConfigEVPNPeer{{Address: "10.1.1.0", LocalAddress: "10.1.1.1", Role: "Leaf", AdminState: api.AdminStateUp}}
		}),
		Entry("inline secret value", "bad-secret-key", "spec.bgpPeers[0].passwordSecretKey", func(sc *api.SwitchConfig) {
			sc.Spec.BGPPeers = []api.SwitchConfigBGPPeer{{VRF: "default", Address: "10.1.1.0", RemoteASN: 65000, AdminState: api.AdminStateUp, PasswordSecretKey: "not a key"}}
		}),
		Entry("SNMP authPriv without privacy key", "bad-snmp", "authPriv requires privPasswordSecretKey", func(sc *api.SwitchConfig) {
			sc.Spec.System = &api.SwitchConfigSystem{SNMP: &api.SwitchConfigSNMP{Location: "rack", Users: []api.SwitchConfigSNMPUser{{
				Name: "monitor", SecurityLevel: "authPriv", AuthProtocol: "SHA", AuthPasswordSecretKey: "auth",
			}}}}
		}),
		Entry("BGP local address family", "bad-bgp-family", "localAddress must match the peer address family", func(sc *api.SwitchConfig) {
			sc.Spec.BGPPeers = []api.SwitchConfigBGPPeer{{VRF: "default", Address: "10.1.1.0", LocalAddress: "2001:db8::1", RemoteASN: 65000, AdminState: api.AdminStateUp}}
		}),
		Entry("static route family", "bad-route-family", "next hops must match the prefix address family", func(sc *api.SwitchConfig) {
			sc.Spec.StaticRoutes = []api.SwitchConfigStaticRoute{{VRF: "default", Prefix: "10.0.0.0/8", NextHops: []api.StaticRouteNextHop{{Address: "2001:db8::1", Distance: 1}}}}
		}),
		Entry("ACL source family", "bad-acl-family", "source must match table family", func(sc *api.SwitchConfig) {
			sc.Spec.ACLTables = []api.SwitchConfigACLTable{{Name: "edge", Family: "IPv4", Stage: "Ingress", DefaultAction: "Drop", Rules: []api.ACLRule{{
				Name: "allow", Priority: 10, Action: "Permit", Source: "2001:db8::/32",
			}}}}
		}),
		Entry("port channel minLinks", "bad-minlinks", "minLinks must not exceed the member count", func(sc *api.SwitchConfig) {
			sc.Spec.PortChannels = []api.SwitchConfigPortChannel{{Name: "PortChannel1", Members: []string{"Ethernet4"}, MinLinks: ptr.To[uint32](2)}}
		}),
		Entry("MLAG peer link member", "bad-mlag", "peerLink cannot be an MLAG member", func(sc *api.SwitchConfig) {
			sc.Spec.MLAG = &api.SwitchConfigMLAG{DomainID: 1, LocalAddress: "10.2.0.1", PeerAddress: "10.2.0.2", PeerLink: "PortChannel1",
				Members: []api.MLAGPortChannel{"PortChannel1"}, KeepaliveInterval: 1, SessionTimeout: 30}
		}),
		Entry("DHCP relay without servers", "bad-relay", "at least one relay server is required", func(sc *api.SwitchConfig) {
			sc.Spec.VLANs[0].DHCPRelay = &api.SwitchConfigDHCPRelay{}
		}),
		Entry("VLAN interface out of range", "bad-svi", "VLAN interface ID must be 1..4094", func(sc *api.SwitchConfig) {
			sc.Spec.L3Interfaces = []api.SwitchConfigL3Interface{{Name: "Vlan4095", VRF: "default"}}
		}),
		Entry("lowercase ownership table", "bad-owner-table", "spec.ownership.observed[0].table", func(sc *api.SwitchConfig) {
			sc.Spec.Ownership = &api.SwitchConfigOwnership{Observed: []api.SwitchConfigObservedTable{{Table: "port"}}}
		}),
		Entry("shared key without fields", "bad-owner-shared", "spec.ownership.shared[0].fields", func(sc *api.SwitchConfig) {
			sc.Spec.Ownership = &api.SwitchConfigOwnership{Shared: []api.SwitchConfigSharedKey{{Table: "PORT", Key: "Ethernet0"}}}
		}),
		Entry("duplicate shared key", "bad-owner-dup", "spec.ownership.shared[1]", func(sc *api.SwitchConfig) {
			k := api.SwitchConfigSharedKey{Table: "PORT", Key: "Ethernet0", Fields: []string{"mtu"}}
			sc.Spec.Ownership = &api.SwitchConfigOwnership{Shared: []api.SwitchConfigSharedKey{k, k}}
		}),
	)
})
