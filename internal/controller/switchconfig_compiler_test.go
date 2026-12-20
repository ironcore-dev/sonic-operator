// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

var updateGolden = flag.Bool("update-golden", false, "rewrite the SwitchConfig compiler golden files")

// compileFixture builds device objects for one switch. Every object gets a
// UID and a creation time in declaration order.
type compileFixture struct {
	switchName string
	sources    []compileSource
}

func (f *compileFixture) add(kind string, obj client.Object) {
	obj.SetUID(types.UID("uid-" + obj.GetName()))
	obj.SetGeneration(1)
	obj.SetCreationTimestamp(metav1.NewTime(time.Date(2026, 12, 1, 0, 0, len(f.sources), 0, time.UTC)))
	f.sources = append(f.sources, compileSource{Kind: kind, Obj: obj})
}

func (f *compileFixture) common(policy api.NetworkManagementPolicy) api.NetworkResourceSpec {
	return api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: f.switchName}, ManagementPolicy: policy}
}

func om(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name} }

var fixtureSecrets = map[string][]byte{
	"snmp/community": []byte("public-ro-1"),
	"snmp/auth":      []byte("auth-passphrase-1"),
	"snmp/priv":      []byte("priv-passphrase-1"),
}

func fixtureResolver(ref api.HostSecretKeyReference) ([]byte, error) {
	value, ok := fixtureSecrets[ref.Name+"/"+ref.Key]
	if !ok {
		return nil, fmt.Errorf("not found")
	}
	return value, nil
}

func secretRef(key string) api.HostSecretKeyReference {
	return api.HostSecretKeyReference{Namespace: "default", Name: "snmp", Key: key}
}

const fixtureFRRDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// frrPreflight publishes an observed FRR migration preflight for generation 1.
func frrPreflight(m *api.SwitchFRRMigration, eligible bool, classification string) *api.SwitchFRRMigration {
	raw, _ := json.Marshal(map[string]any{"mode": m.Spec.Mode, "preflightEligible": eligible, "adoptionDigest": fixtureFRRDigest, "classification": classification})
	m.Status.ObservedGeneration = 1
	m.Status.Observed.Raw = raw
	return m
}

// approvedFRRMigration approves the published eligible preflight.
func approvedFRRMigration(m *api.SwitchFRRMigration) *api.SwitchFRRMigration {
	m.Spec.ApprovedDigest = fixtureFRRDigest
	return frrPreflight(m, true, "eligible-empty-traditional")
}

// leafFixture covers every device kind the compiler reads, plus objects that
// must be excluded without blocking the others.
//
//nolint:funlen // One declaration per fixture object.
func leafFixture() *compileFixture {
	f := &compileFixture{switchName: "leaf1"}
	manage, observe := f.common(api.NetworkManagementPolicyManage), f.common(api.NetworkManagementPolicyObserve)
	u32 := func(v uint32) *uint32 { return &v }
	u64 := func(v uint64) *uint64 { return &v }
	i32 := func(v int32) *int32 { return &v }
	swRef := &corev1.LocalObjectReference{Name: f.switchName}

	f.add("FRRMigration", approvedFRRMigration(&api.SwitchFRRMigration{ObjectMeta: om("leaf1-frr"), Spec: api.SwitchFRRMigrationSpec{NetworkResourceSpec: manage, Mode: "Unified"}}))
	f.add(compileKindSystem, &api.SwitchSystem{ObjectMeta: om("leaf1-system"), Spec: api.SwitchSystemSpec{
		NetworkResourceSpec: manage,
		NTP: &api.SystemNTP{AdminState: "enabled", DHCP: "disabled", ServerRole: "disabled", SourceInterface: "eth0",
			Servers: []string{"192.0.2.124", "192.0.2.123"}, MakeStep: &api.NTPMakeStep{ThresholdSeconds: 1, Limit: 3}},
		SNMP: &api.SystemSNMP{Location: "vlab rack 1", Contact: "noc", CommunitySecretRef: ptrTo(secretRef("community")),
			Users: []api.SystemSNMPUser{{Name: "monitor", AuthPasswordSecretRef: secretRef("auth"), PrivPasswordSecretRef: ptrTo(secretRef("priv"))}}},
	}})
	f.add(compileKindManagement, &api.SwitchManagement{ObjectMeta: om("leaf1-mgmt"), Spec: api.SwitchManagementSpec{
		NetworkResourceSpec: observe, Interface: "eth0", Addresses: []api.ManagementAddress{{Prefix: "172.20.0.11/24", Gateway: "172.20.0.1"}},
	}})
	f.add(compileKindBreakout, &api.SwitchPortBreakout{ObjectMeta: om("leaf1-ethernet12"), Spec: api.SwitchPortBreakoutSpec{
		SwitchRef: api.SwitchPortBreakoutReference{Name: f.switchName}, Port: "Ethernet12", Mode: "4x25G", ManagementPolicy: api.BreakoutManagementPolicyManage, ChildAdminState: api.AdminStateUp,
	}})
	admin := &api.SwitchInterface{ObjectMeta: om("leaf1-ethernet0"), Spec: api.SwitchInterfaceSpec{
		Handle: "eth0", NativeName: "Ethernet0", SwitchRef: swRef, AdminState: api.AdminStateUp, ManagementPolicy: api.NetworkManagementPolicyManage, MTU: u32(9100),
	}}
	admin.Annotations = map[string]string{interfaceManageAdminAnnotation: "true"}
	f.add("Port", admin)
	f.add("Port", &api.SwitchInterface{ObjectMeta: om("leaf1-ethernet4"), Spec: api.SwitchInterfaceSpec{
		Handle: "eth4", NativeName: "Ethernet4", SwitchRef: swRef, ManagementPolicy: api.NetworkManagementPolicyManage, MTU: u32(9100), FEC: "rs",
	}})
	f.add("Port", &api.SwitchInterface{ObjectMeta: om("leaf1-ethernet8"), Spec: api.SwitchInterfaceSpec{Handle: "eth8", NativeName: "Ethernet8", SwitchRef: swRef}})
	f.add("Port", &api.SwitchInterface{ObjectMeta: om("leaf1-ethernet16"), Spec: api.SwitchInterfaceSpec{
		Handle: "eth16", NativeName: "Ethernet16", SwitchRef: swRef, ManagementPolicy: api.NetworkManagementPolicyObserve, Speed: u32(100000),
	}})
	f.add("PortChannel", &api.SwitchPortChannel{ObjectMeta: om("leaf1-portchannel1"), Spec: api.SwitchPortChannelSpec{
		NetworkResourceSpec: manage, Name: "PortChannel1", Members: []string{"Ethernet24", "Ethernet20"},
	}})
	vlan := func(name string, id uint32, policy api.VLANManagementPolicy, members ...api.SwitchVLANMember) {
		f.add(compileKindVLAN, &api.SwitchVLAN{ObjectMeta: om(name), Spec: api.SwitchVLANSpec{
			SwitchRef: api.SwitchVLANReference{Name: f.switchName}, VLANID: id, ManagementPolicy: policy, Members: members,
		}})
	}
	vlan("leaf1-vlan10", 10, api.VLANManagementPolicyManage, api.SwitchVLANMember{InterfaceName: "Ethernet8", TaggingMode: "untagged"}, api.SwitchVLANMember{InterfaceName: "PortChannel1", TaggingMode: "tagged"})
	vlan("leaf1-vlan20", 20, api.VLANManagementPolicyManage, api.SwitchVLANMember{InterfaceName: "Ethernet8", TaggingMode: "tagged"}, api.SwitchVLANMember{InterfaceName: "PortChannel1", TaggingMode: "tagged"})
	vlan("leaf1-vlan21", 21, api.VLANManagementPolicyManage, api.SwitchVLANMember{InterfaceName: "Ethernet8", TaggingMode: "tagged"}, api.SwitchVLANMember{InterfaceName: "PortChannel1", TaggingMode: "tagged"})
	vlan("leaf1-vlan22", 22, api.VLANManagementPolicyObserve)
	f.add("VRF", &api.SwitchVRF{ObjectMeta: om("leaf1-vrf-tenant"), Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage, Name: "VrfTenant"}})
	l3 := func(name, iface string, vrf api.NetworkVRFName, addresses ...api.NetworkInterfaceAddress) {
		f.add("L3Interface", &api.SwitchL3Interface{ObjectMeta: om(name), Spec: api.SwitchL3InterfaceSpec{NetworkResourceSpec: manage, Name: iface, VRF: vrf, Addresses: addresses}})
	}
	l3("leaf1-loopback0", "Loopback0", "", "10.0.0.11/32")
	l3("leaf1-ethernet0-l3", "Ethernet0", "default", "10.1.1.1/31")
	l3("leaf1-vlan10-svi", "Vlan10", "VrfTenant", "192.168.10.1/24")
	f.add("StaticRoute", &api.SwitchStaticRoute{ObjectMeta: om("leaf1-tenant-default"), Spec: api.SwitchStaticRouteSpec{
		NetworkResourceSpec: manage, VRF: "VrfTenant", Prefix: "0.0.0.0/0", NextHops: []api.StaticRouteNextHop{{Address: "192.168.10.254"}},
	}})
	f.add("BGP", &api.SwitchBGP{ObjectMeta: om("leaf1-bgp"), Spec: api.SwitchBGPSpec{
		NetworkResourceSpec: manage, LocalASN: 65101, RouterID: "10.0.0.11", Prefixes: []api.NetworkPrefix{"10.0.0.11/32"},
	}})
	f.add("BGPPeer", &api.SwitchBGPPeer{ObjectMeta: om("leaf1-spine1"), Spec: api.SwitchBGPPeerSpec{
		NetworkResourceSpec: manage, Address: "10.1.1.0", RemoteASN: 65000, LocalAddress: "10.1.1.1",
		AddressFamilies: []string{"ipv4Unicast"}, AdminState: api.AdminStateUp, ImportPrefixes: []api.NetworkPrefix{"10.0.0.12/32"},
	}})
	f.add("BGPPeer", &api.SwitchBGPPeer{ObjectMeta: om("leaf1-invalid-peer"), Spec: api.SwitchBGPPeerSpec{
		NetworkResourceSpec: manage, Address: "not-an-address", RemoteASN: 65000, AddressFamilies: []string{"ipv4Unicast"},
	}})
	f.add("VXLANTunnel", &api.SwitchVXLANTunnel{ObjectMeta: om("leaf1-vtep"), Spec: api.SwitchVXLANTunnelSpec{
		NetworkResourceSpec: manage, Name: "vtep", SourceAddress: "10.0.0.11", EVPNNVO: "nvo",
	}})
	f.add("VLANVNI", &api.SwitchVLANVNI{ObjectMeta: om("leaf1-vni10"), Spec: api.SwitchVLANVNISpec{
		NetworkResourceSpec: manage, Tunnel: "vtep", VLANID: 10, VNI: 10010, RouteDistinguisher: "10.0.0.11:10",
		ImportRouteTargets: []api.RouteIdentifier{"65000:10010"}, ExportRouteTargets: []api.RouteIdentifier{"65000:10010"},
	}})
	f.add("VLANVNI", &api.SwitchVLANVNI{ObjectMeta: om("leaf1-vni20-wrong-tunnel"), Spec: api.SwitchVLANVNISpec{
		NetworkResourceSpec: manage, Tunnel: "other", VLANID: 20, VNI: 10020, RouteDistinguisher: "10.0.0.11:20",
		ImportRouteTargets: []api.RouteIdentifier{"65000:10020"}, ExportRouteTargets: []api.RouteIdentifier{"65000:10020"},
	}})
	f.add("EVPN", &api.SwitchEVPN{ObjectMeta: om("leaf1-evpn"), Spec: api.SwitchEVPNSpec{
		NetworkResourceSpec: manage, Tunnel: "vtep", AdminState: api.AdminStateUp, MappingRefs: []api.NetworkSwitchReference{{Name: "leaf1-vni10"}},
	}})
	f.add("EVPNPeer", &api.SwitchEVPNPeer{ObjectMeta: om("leaf1-evpn-spine1"), Spec: api.SwitchEVPNPeerSpec{
		NetworkResourceSpec: manage, Address: "10.1.1.0", RemoteASN: 65000, LocalAddress: "10.1.1.1", AdminState: api.AdminStateUp,
		MappingRefs: []api.NetworkSwitchReference{{Name: "leaf1-vni10"}},
	}})
	f.add("DHCPRelay", &api.SwitchDHCPRelay{ObjectMeta: om("leaf1-relay10"), Spec: api.SwitchDHCPRelaySpec{
		NetworkResourceSpec: manage, VLANID: 10, VRF: "VrfTenant", IPv4Servers: []string{"192.168.100.11", "192.168.100.10"},
	}})
	f.add("MLAG", &api.SwitchMLAG{ObjectMeta: om("leaf1-mlag"), Spec: api.SwitchMLAGSpec{
		NetworkResourceSpec: manage, DomainID: 1, PeerSwitchRef: api.NetworkSwitchReference{Name: "leaf2"},
		LocalAddress: "10.255.0.1", PeerAddress: "10.255.0.2", PeerLink: "PortChannel100", Members: []api.MLAGPortChannel{"PortChannel1"},
	}})
	f.add("ACLPolicy", &api.SwitchACLPolicy{ObjectMeta: om("leaf1-acl-edge"), Spec: api.SwitchACLPolicySpec{
		NetworkResourceSpec: manage, Name: "EDGE", Family: "IPv4", DefaultAction: "Drop",
		Rules: []api.ACLRule{
			{Name: "allow-ssh", Priority: 100, Action: "Permit", Destination: "10.0.0.0/8", Protocol: u32(6), DestinationPort: u32(22)},
			{Name: "allow-icmp", Priority: 90, Action: "Permit", Protocol: u32(1)},
		},
	}})
	f.add("ACLBinding", &api.SwitchACLBinding{ObjectMeta: om("leaf1-acl-edge-binding"), Spec: api.SwitchACLBindingSpec{
		NetworkResourceSpec: manage, Policy: "EDGE", Interfaces: []string{"Ethernet8", "Ethernet0"},
	}})
	f.add("ACLBinding", &api.SwitchACLBinding{ObjectMeta: om("leaf1-acl-missing-binding"), Spec: api.SwitchACLBindingSpec{
		NetworkResourceSpec: manage, Policy: "MISSING", Interfaces: []string{"Ethernet4"},
	}})
	f.add("QoSMap", &api.SwitchQoSMap{ObjectMeta: om("leaf1-dscp"), Spec: api.SwitchQoSMapSpec{
		NetworkResourceSpec: manage, Name: "AZURE", Type: "DSCPToTC", Entries: []api.QoSMapEntry{{From: 46, To: 5}, {From: 0, To: 0}},
	}})
	f.add("Scheduler", &api.SwitchScheduler{ObjectMeta: om("leaf1-scheduler"), Spec: api.SwitchSchedulerSpec{
		NetworkResourceSpec: manage, Name: "SCHED-DWRR", Algorithm: "DWRR", Weight: u32(20), CommittedRate: u64(1000000),
	}})
	f.add("QoSBinding", &api.SwitchQoSBinding{ObjectMeta: om("leaf1-ethernet0-qos"), Spec: api.SwitchQoSBindingSpec{
		NetworkResourceSpec: manage, InterfaceName: "Ethernet0", DSCPToTC: "AZURE", Queues: []api.QoSQueueBinding{{Index: 5, Scheduler: "SCHED-DWRR"}},
	}})
	f.add("BufferPool", &api.SwitchBufferPool{ObjectMeta: om("leaf1-ingress-pool"), Spec: api.SwitchBufferPoolSpec{
		NetworkResourceSpec: manage, Name: "ingress_lossless_pool", Type: "ingress", Mode: "dynamic", Size: u64(1000000),
	}})
	f.add("BufferProfile", &api.SwitchBufferProfile{ObjectMeta: om("leaf1-pg-lossless"), Spec: api.SwitchBufferProfileSpec{
		NetworkResourceSpec: manage, Name: "pg_lossless", Pool: "ingress_lossless_pool", Size: u64(0), DynamicThreshold: i32(-3),
	}})
	f.add("BufferPG", &api.SwitchBufferPG{ObjectMeta: om("leaf1-ethernet0-pg"), Spec: api.SwitchBufferPGSpec{
		NetworkResourceSpec: manage, InterfaceName: "Ethernet0", Range: "3-4", Profile: "pg_lossless",
	}})
	f.add("BufferQueue", &api.SwitchBufferQueue{ObjectMeta: om("leaf1-ethernet0-queue"), Spec: api.SwitchBufferQueueSpec{
		NetworkResourceSpec: observe, InterfaceName: "Ethernet0", Range: "0-2", Profile: "pg_lossless",
	}})
	// Conflicts: a target claimed by two objects is written by neither.
	vlan("leaf1-vlan999-duplicate-a", 999, api.VLANManagementPolicyManage, api.SwitchVLANMember{InterfaceName: "Ethernet4", TaggingMode: "tagged"})
	vlan("leaf1-vlan999-duplicate-b", 999, api.VLANManagementPolicyManage)
	f.add("VRF", &api.SwitchVRF{ObjectMeta: om("leaf1-vrf-duplicate-a"), Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage, Name: "VrfDuplicate"}})
	f.add("VRF", &api.SwitchVRF{ObjectMeta: om("leaf1-vrf-duplicate-b"), Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage, Name: "VrfDuplicate"}})
	return f
}

type goldenOutput struct {
	Spec       api.SwitchConfigSpec      `json:"spec"`
	SecretKeys []string                  `json:"secretKeys"`
	Outcomes   map[string]compileOutcome `json:"outcomes"`
}

func goldenBytes(t *testing.T, r compileResult) []byte {
	t.Helper()
	out := goldenOutput{Spec: r.Spec, Outcomes: r.Outcomes}
	for k := range r.Secret {
		out.SecretKeys = append(out.SecretKeys, k)
	}
	sort.Strings(out.SecretKeys)
	data, err := yaml.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	return append([]byte("# Generated by TestSwitchConfigCompileGolden; rerun with -update-golden.\n"), data...)
}

func TestSwitchConfigCompileGolden(t *testing.T) {
	path := filepath.Join("testdata", "switchconfig", "leaf1.golden.yaml")
	got := goldenBytes(t, compileSwitchConfig(1, leafFixture().sources, fixtureResolver))
	if *updateGolden {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden file (run with -update-golden to create it): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("compiled SwitchConfig differs from %s; rerun with -update-golden and review the diff\n%s", path, got)
	}
}

func TestSwitchConfigCompileDeterministic(t *testing.T) {
	sources := leafFixture().sources
	want, err := json.Marshal(compileSwitchConfig(1, sources, fixtureResolver))
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 50; i++ {
		shuffled := append([]compileSource(nil), sources...)
		rng.Shuffle(len(shuffled), func(a, b int) { shuffled[a], shuffled[b] = shuffled[b], shuffled[a] })
		got, err := json.Marshal(compileSwitchConfig(1, shuffled, fixtureResolver))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("compilation %d of shuffled input differs:\n%s\n%s", i, got, want)
		}
	}
}

func TestSwitchConfigCompileExcludesInvalidWithoutBlocking(t *testing.T) {
	r := compileSwitchConfig(1, leafFixture().sources, fixtureResolver)
	for id, reason := range map[string]string{
		"BGPPeer/leaf1-invalid-peer":           compiledReasonInvalid,
		"VLANVNI/leaf1-vni20-wrong-tunnel":     compiledReasonDependencyMissing,
		"ACLBinding/leaf1-acl-missing-binding": compiledReasonDependencyMissing,
		"VLAN/leaf1-vlan999-duplicate-a":       compiledReasonConflict,
		"VLAN/leaf1-vlan999-duplicate-b":       compiledReasonConflict,
		"VRF/leaf1-vrf-duplicate-a":            compiledReasonConflict,
		"VRF/leaf1-vrf-duplicate-b":            compiledReasonConflict,
	} {
		o, ok := r.Outcomes[id]
		if !ok || o.Compiled || o.Reason != reason || o.Message == "" {
			t.Errorf("%s: got %+v, want excluded with reason %s", id, o, reason)
		}
	}
	for id, o := range r.Outcomes {
		if strings.Contains(id, "invalid") || strings.Contains(id, "duplicate") || strings.Contains(id, "wrong") || strings.Contains(id, "missing") {
			continue
		}
		if !o.Compiled {
			t.Errorf("%s was not compiled: %s: %s", id, o.Reason, o.Message)
		}
	}
	if _, ok := r.Outcomes["Port/leaf1-ethernet8"]; ok {
		t.Errorf("an inventory-only SwitchInterface must not be reported as a source")
	}
	if len(r.Spec.BGPPeers) != 1 || len(r.Spec.VRFs) != 1 || len(r.Spec.EVPNPeers) != 1 {
		t.Errorf("valid objects of the same kinds must still compile: %+v %+v %+v", r.Spec.BGPPeers, r.Spec.VRFs, r.Spec.EVPNPeers)
	}
	// Without its tunnel the excluded mapping must not leave an L2VNI behind.
	for _, v := range r.Spec.VLANs {
		if v.ID == 20 && v.L2VNI != nil {
			t.Errorf("VLAN 20 must not carry the excluded mapping")
		}
	}
}

func TestSwitchConfigCompileNeverInlinesSecrets(t *testing.T) {
	r := compileSwitchConfig(1, leafFixture().sources, fixtureResolver)
	data, err := json.Marshal(r.Spec)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range fixtureSecrets {
		if bytes.Contains(data, v) {
			t.Fatalf("SwitchConfig spec contains a Secret value")
		}
	}
	for key, want := range map[string]string{"snmp-community": "public-ro-1", "snmp-monitor-auth": "auth-passphrase-1", "snmp-monitor-priv": "priv-passphrase-1"} {
		if string(r.Secret[key]) != want {
			t.Errorf("per-switch Secret key %s = %q", key, r.Secret[key])
		}
	}
	// An unresolvable reference excludes the object, not the switch.
	r = compileSwitchConfig(1, leafFixture().sources, func(api.HostSecretKeyReference) ([]byte, error) { return nil, fmt.Errorf("gone") })
	if o := r.Outcomes["System/leaf1-system"]; o.Compiled || o.Reason != compiledReasonSecretUnavailable {
		t.Errorf("unresolvable Secret: got %+v", o)
	}
	if r.Spec.System == nil || r.Spec.System.SNMP != nil || r.Spec.System.FRRMode != "Unified" || len(r.Secret) != 0 {
		t.Errorf("the rest of the switch must still compile without the SNMP Secret: %+v", r.Spec.System)
	}
}

func TestSwitchConfigVLANRanges(t *testing.T) {
	ids := map[uint32]bool{}
	for _, id := range []uint32{100, 101, 102, 7, 4094, 200, 201} {
		ids[id] = true
	}
	got := vlanRanges(ids)
	want := []api.VLANRange{"7", "100-102", "200-201", "4094"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("vlanRanges = %v, want %v", got, want)
	}
}

func TestSelectSchemaVersion(t *testing.T) {
	for _, tc := range []struct {
		supported []int32
		want      int32
		ok        bool
	}{
		{nil, 1, true},
		{[]int32{1}, 1, true},
		{[]int32{1, 2, 3}, api.SwitchConfigSchemaVersion, true},
		{[]int32{2, 3}, 0, false},
	} {
		got, ok := selectSchemaVersion(tc.supported)
		if got != tc.want || ok != tc.ok {
			t.Errorf("selectSchemaVersion(%v) = %d, %v; want %d, %v", tc.supported, got, ok, tc.want, tc.ok)
		}
	}
}

// TestSwitchConfigBudgetEstimate checks that a large but legal configuration
// can exceed the 512 KiB budget, so the budget check is reachable in practice.
func TestSwitchConfigBudgetEstimate(t *testing.T) {
	f := &compileFixture{switchName: "big"}
	manage := f.common(api.NetworkManagementPolicyManage)
	for table := 0; table < 64; table++ {
		policy := &api.SwitchACLPolicy{ObjectMeta: om(fmt.Sprintf("acl-%d", table)), Spec: api.SwitchACLPolicySpec{
			NetworkResourceSpec: manage, Name: api.TrafficPolicyName(fmt.Sprintf("TABLE%d", table)), Family: "IPv4", DefaultAction: "Drop",
		}}
		for rule := 0; rule < 96; rule++ {
			policy.Spec.Rules = append(policy.Spec.Rules, api.ACLRule{
				Name: api.TrafficPolicyName(fmt.Sprintf("rule-%d", rule)), Priority: uint32(rule + 2), Action: "Permit",
				Source: api.NetworkPrefix(fmt.Sprintf("10.%d.%d.0/24", table, rule)), Destination: "192.168.0.0/16",
			})
		}
		f.add("ACLPolicy", policy)
	}
	r := compileSwitchConfig(1, f.sources, nil)
	sc := (&SwitchConfigReconciler{}).desiredSwitchConfig(&api.Switch{ObjectMeta: om("big")}, r.Spec)
	size, err := encodedSize(sc)
	if err != nil {
		t.Fatal(err)
	}
	if size <= api.SwitchConfigSizeBudget {
		t.Fatalf("6144 ACL rules compiled to %d bytes; expected more than the %d byte budget", size, api.SwitchConfigSizeBudget)
	}
	if err := checkSwitchConfigLimits(&sc.Spec); err != nil {
		t.Fatalf("the configuration is within schema limits: %v", err)
	}
}

func TestSwitchConfigCompileManagementRollback(t *testing.T) {
	for _, tc := range []struct {
		name     string
		seconds  int
		want     int32
		compiled bool
	}{
		{"default", 0, 120, true},
		{"explicit", 300, 300, true},
		{"too short", 10, 0, false},
		{"too long", 601, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &compileFixture{switchName: "leaf1"}
			f.add(compileKindManagement, &api.SwitchManagement{ObjectMeta: om("leaf1-mgmt"), Spec: api.SwitchManagementSpec{
				NetworkResourceSpec: f.common(api.NetworkManagementPolicyManage), Interface: "eth0",
				Addresses: []api.ManagementAddress{{Prefix: "172.20.0.11/24", Gateway: "172.20.0.1"}}, RollbackSeconds: tc.seconds,
			}})
			r := compileSwitchConfig(1, f.sources, nil)
			o := r.Outcomes["Management/leaf1-mgmt"]
			if o.Compiled != tc.compiled {
				t.Fatalf("outcome %+v, want compiled=%v", o, tc.compiled)
			}
			if !tc.compiled {
				if r.Spec.Management != nil || o.Reason != compiledReasonInvalid {
					t.Fatalf("an invalid rollback deadline must exclude the object: %+v %+v", o, r.Spec.Management)
				}
				return
			}
			if r.Spec.Management == nil || r.Spec.Management.RollbackSeconds != tc.want {
				t.Fatalf("management = %+v, want rollbackSeconds %d", r.Spec.Management, tc.want)
			}
		})
	}
}

func TestSwitchConfigCompileAuthoritativeVLANNotRepresentable(t *testing.T) {
	f := &compileFixture{switchName: "leaf1"}
	vlan := func(name string, id uint32, policy api.VLANReconcilePolicy) {
		f.add(compileKindVLAN, &api.SwitchVLAN{ObjectMeta: om(name), Spec: api.SwitchVLANSpec{
			SwitchRef: api.SwitchVLANReference{Name: "leaf1"}, VLANID: id, ManagementPolicy: api.VLANManagementPolicyManage, ReconcilePolicy: policy,
			Members: []api.SwitchVLANMember{{InterfaceName: "Ethernet0", TaggingMode: "tagged"}},
		}})
	}
	vlan("leaf1-vlan10", 10, api.VLANReconcilePolicyAuthoritative)
	vlan("leaf1-vlan20", 20, api.VLANReconcilePolicyAdditive)
	r := compileSwitchConfig(1, f.sources, nil)
	if o := r.Outcomes["VLAN/leaf1-vlan10"]; o.Compiled || o.Reason != compiledReasonNotRepresentable {
		t.Fatalf("authoritative VLAN: got %+v, want NotRepresentable", o)
	}
	if o := r.Outcomes["VLAN/leaf1-vlan20"]; !o.Compiled {
		t.Fatalf("additive VLAN must still compile: %+v", o)
	}
	if len(r.Spec.VLANs) != 1 || r.Spec.VLANs[0].ID != 20 {
		t.Fatalf("only the additive VLAN may be compiled: %+v", r.Spec.VLANs)
	}
	if len(r.Spec.Ports) != 1 || fmt.Sprint(r.Spec.Ports[0].VLANs.Tagged) != "[20]" {
		t.Fatalf("the authoritative VLAN must not add membership: %+v", r.Spec.Ports)
	}
}

func frrModeClaimed(spec api.SwitchConfigSpec) bool {
	if spec.Ownership == nil {
		return false
	}
	for _, s := range spec.Ownership.Shared {
		if s.Table == "DEVICE_METADATA" {
			return true
		}
	}
	return false
}

func TestSwitchConfigCompileFRRMigrationApproval(t *testing.T) {
	migration := func() *api.SwitchFRRMigration {
		return &api.SwitchFRRMigration{ObjectMeta: om("leaf1-frr"), Spec: api.SwitchFRRMigrationSpec{
			NetworkResourceSpec: api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: "leaf1"}, ManagementPolicy: api.NetworkManagementPolicyManage}, Mode: "Unified",
		}}
	}
	for _, tc := range []struct {
		name     string
		obj      *api.SwitchFRRMigration
		compiled bool
	}{
		{"no preflight", migration(), false},
		{"unapproved preflight", frrPreflight(migration(), true, "eligible-empty-traditional"), false},
		{"wrong digest", func() *api.SwitchFRRMigration {
			m := frrPreflight(migration(), true, "eligible-empty-traditional")
			m.Spec.ApprovedDigest = strings.Repeat("f", 64)
			return m
		}(), false},
		{"ineligible preflight", func() *api.SwitchFRRMigration {
			m := frrPreflight(migration(), false, "unsupported-or-nonempty")
			m.Spec.ApprovedDigest = fixtureFRRDigest
			return m
		}(), false},
		{"stale preflight", func() *api.SwitchFRRMigration {
			m := approvedFRRMigration(migration())
			m.Status.ObservedGeneration = 0
			return m
		}(), false},
		{"approved", approvedFRRMigration(migration()), true},
		{"converged", func() *api.SwitchFRRMigration {
			m := frrPreflight(migration(), false, "migration-complete")
			m.Status.Exists, m.Status.ConfigurationVerified, m.Status.RuntimeVerified = true, true, true
			return m
		}(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &compileFixture{switchName: "leaf1"}
			f.add("FRRMigration", tc.obj)
			r := compileSwitchConfig(1, f.sources, nil)
			o := r.Outcomes["FRRMigration/leaf1-frr"]
			if o.Compiled != tc.compiled {
				t.Fatalf("outcome %+v, want compiled=%v", o, tc.compiled)
			}
			if !tc.compiled {
				if o.Reason != compiledReasonApprovalRequired || r.Spec.System != nil || frrModeClaimed(r.Spec) {
					t.Fatalf("an unapproved migration must not set or claim the FRR mode: %+v %+v %+v", o, r.Spec.System, r.Spec.Ownership)
				}
				return
			}
			if r.Spec.System == nil || r.Spec.System.FRRMode != "Unified" || !frrModeClaimed(r.Spec) {
				t.Fatalf("an approved migration owns the FRR mode: %+v %+v", r.Spec.System, r.Spec.Ownership)
			}
		})
	}
}

func TestSwitchConfigCompileTraditionalBGPClaimsNoFRRMode(t *testing.T) {
	f := &compileFixture{switchName: "leaf1"}
	f.add("BGP", &api.SwitchBGP{ObjectMeta: om("leaf1-bgp"), Spec: api.SwitchBGPSpec{
		NetworkResourceSpec: f.common(api.NetworkManagementPolicyManage), Mode: "Traditional", VRF: "default",
		LocalASN: 65101, RouterID: "10.0.0.11", Prefixes: []api.NetworkPrefix{"10.0.0.11/32"},
	}})
	r := compileSwitchConfig(1, f.sources, nil)
	if o := r.Outcomes["BGP/leaf1-bgp"]; !o.Compiled {
		t.Fatalf("traditional BGP must compile: %+v", o)
	}
	if r.Spec.System != nil || frrModeClaimed(r.Spec) {
		t.Fatalf("the BGP reconciler never writes the routing mode, so BGP must not claim it: %+v %+v", r.Spec.System, r.Spec.Ownership)
	}
}

func TestSwitchConfigCompileExcludedBufferBindingKeepsPort(t *testing.T) {
	f := &compileFixture{switchName: "leaf1"}
	manage := f.common(api.NetworkManagementPolicyManage)
	for i, r := range []string{"0", "1", "2", "3", "4", "5", "6", "7", "3-4"} {
		f.add("BufferPG", &api.SwitchBufferPG{ObjectMeta: om(fmt.Sprintf("leaf1-pg-%d", i)), Spec: api.SwitchBufferPGSpec{
			NetworkResourceSpec: manage, InterfaceName: "Ethernet0", Range: r, Profile: "pg_lossless",
		}})
	}
	r := compileSwitchConfig(1, f.sources, nil)
	if o := r.Outcomes["BufferPG/leaf1-pg-8"]; o.Compiled || o.Reason != compiledReasonNotRepresentable {
		t.Fatalf("the ninth priority group range: got %+v, want NotRepresentable", o)
	}
	if len(r.Spec.Ports) != 1 || len(r.Spec.Ports[0].Buffers.PriorityGroups) != 8 {
		t.Fatalf("the excluded binding must not change the port: %+v", r.Spec.Ports)
	}
}

func TestSwitchConfigCompileDeletingClaimStillBlocks(t *testing.T) {
	f := &compileFixture{switchName: "leaf1"}
	manage := f.common(api.NetworkManagementPolicyManage)
	deleting := &api.SwitchVRF{ObjectMeta: om("vrf-old"), Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage, Name: "VrfA"}}
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	f.add("VRF", deleting)
	f.add("VRF", &api.SwitchVRF{ObjectMeta: om("vrf-new"), Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage, Name: "VrfA"}})
	f.add("VRF", &api.SwitchVRF{ObjectMeta: om("vrf-other"), Spec: api.SwitchVRFSpec{NetworkResourceSpec: manage, Name: "VrfB"}})

	r := compileSwitchConfig(1, f.sources, fixtureResolver)
	if o := r.Outcomes["VRF/vrf-new"]; o.Compiled || o.Reason != compiledReasonConflict {
		t.Errorf("vrf-new: got %+v, want a conflict with the deleting claim", o)
	}
	if _, ok := r.Outcomes["VRF/vrf-old"]; ok {
		t.Errorf("a deleting object must not get an outcome")
	}
	if len(r.Spec.VRFs) != 1 || r.Spec.VRFs[0].Name != "VrfB" {
		t.Errorf("got VRFs %+v, want only VrfB", r.Spec.VRFs)
	}
}

func TestSwitchConfigCompileBreakoutChildAdminState(t *testing.T) {
	for _, tc := range []struct{ in, want api.AdminState }{{"", api.AdminStateDown}, {api.AdminStateDown, api.AdminStateDown}, {api.AdminStateUp, api.AdminStateUp}} {
		f := &compileFixture{switchName: "leaf1"}
		f.add(compileKindBreakout, &api.SwitchPortBreakout{ObjectMeta: om("b"), Spec: api.SwitchPortBreakoutSpec{
			SwitchRef: api.SwitchPortBreakoutReference{Name: "leaf1"}, Port: "Ethernet12", Mode: "4x25G", ManagementPolicy: api.BreakoutManagementPolicyManage, ChildAdminState: tc.in,
		}})
		r := compileSwitchConfig(1, f.sources, fixtureResolver)
		if len(r.Spec.Breakouts) != 1 || r.Spec.Breakouts[0].ChildAdminState != tc.want {
			t.Errorf("childAdminState %q: got %+v, want %s", tc.in, r.Spec.Breakouts, tc.want)
		}
	}
}
