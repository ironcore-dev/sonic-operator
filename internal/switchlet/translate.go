// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"reflect"
	"sort"
	"strconv"
	"strings"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// SupportedSchemaVersions are the spec.schemaVersion values this switchlet
// applies. It is reported in status.supportedSchemaVersions, and the compiler
// never emits a version that is not listed there.
var SupportedSchemaVersions = []int32{1}

// supportedKinds are the network kinds the switchlet derives from a
// SwitchConfig spec. Every other section of the spec is refused as a whole
// (ErrUnsupported): nothing of such a generation is applied.
var supportedKinds = []string{"PortChannel", "VRF", "L3Interface", "StaticRoute", "BGP", "BGPPeer", "VLAN"}

// OwnerPrefix starts every owner ID the switchlet derives. The manager's push
// delivery uses source object UIDs instead; a switch whose journals hold
// those is not taken over by the switchlet (see PushDeliveryClaims).
const OwnerPrefix = "switchlet-"

// OwnerID is the owner of the object of kind with target in the network
// journal. It depends only on what the object configures, not on a
// Kubernetes object, so the same configuration keeps its owner across
// generations and SwitchConfig objects.
func OwnerID(kind, target string) string {
	sum := sha256.Sum256([]byte(kind + "|" + target))
	return OwnerPrefix + hex.EncodeToString(sum[:])[:40]
}

// SupportedKind reports whether the switchlet derives entries of kind.
func SupportedKind(kind string) bool {
	for _, k := range supportedKinds {
		if k == kind {
			return true
		}
	}
	return false
}

// UnsupportedError lists the parts of a spec that this switchlet cannot
// apply. A generation with any of them is not applied at all.
type UnsupportedError struct{ Parts []string }

func (e *UnsupportedError) Error() string {
	return fmt.Sprintf("this switchlet does not apply %s yet; nothing of the generation was applied", strings.Join(e.Parts, ", "))
}

// SchemaSupported reports whether version is in SupportedSchemaVersions.
func SchemaSupported(version int32) bool {
	for _, v := range SupportedSchemaVersions {
		if v == version {
			return true
		}
	}
	return false
}

// ownershipFieldShared mirrors the manager's delivery: the observed keys of
// these tables are not sent, because delivered kinds own fields of them.
var ownershipFieldShared = map[string]bool{"VLAN": true, "ACL_TABLE": true}

// ReferencedSecretKeys returns the keys of the switch's Secret that spec
// refers to.
func ReferencedSecretKeys(spec *api.SwitchConfigSpec) []string {
	keys := map[string]bool{}
	add := func(k api.SwitchSecretKey) {
		if k != "" {
			keys[string(k)] = true
		}
	}
	if s := spec.System; s != nil && s.SNMP != nil {
		add(s.SNMP.CommunitySecretKey)
		for _, u := range s.SNMP.Users {
			add(u.AuthPasswordSecretKey)
			add(u.PrivPasswordSecretKey)
		}
	}
	for _, p := range spec.BGPPeers {
		add(p.PasswordSecretKey)
	}
	out := make([]string, 0, len(keys))
	for k := range keys {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Translate derives the delivery of one SwitchConfig generation: one network
// request per object of a supported kind, with the same spec the manager's
// per-kind write path sends for an equivalent device object, and the
// ownership section. secrets holds the values of ReferencedSecretKeys.
//
// The claims list every entry and, for each delivered kind the switchlet
// does not derive, the kind claim, so that a switchlet generation never
// deletes configuration of a kind it cannot write.
func Translate(sc *api.SwitchConfig, confirmedOwnership int64, secrets map[string][]byte) (*agent.SwitchConfigDelivery, error) {
	spec := &sc.Spec
	if !SchemaSupported(spec.SchemaVersion) {
		return nil, fmt.Errorf("spec.schemaVersion %d is not supported; supported: %v", spec.SchemaVersion, SupportedSchemaVersions)
	}
	if parts := unsupportedParts(spec); len(parts) > 0 {
		return nil, &UnsupportedError{Parts: parts}
	}
	d := &agent.SwitchConfigDelivery{SwitchConfigUID: string(sc.UID), Generation: sc.Generation, RequireTransaction: true}
	common := api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sc.Name}, ManagementPolicy: api.NetworkManagementPolicyManage}
	add := func(kind, target string, s any) error {
		raw, err := json.Marshal(s)
		if err != nil {
			return err
		}
		d.Entries = append(d.Entries, agent.SwitchConfigEntry{
			Source:  kind + "/" + target,
			Network: &agent.NetworkRequest{Kind: kind, OwnerID: OwnerID(kind, target), Spec: raw},
		})
		return nil
	}
	for _, pc := range spec.PortChannels {
		s := &api.SwitchPortChannelSpec{NetworkResourceSpec: common, Name: pc.Name, Members: append([]string(nil), pc.Members...), LACPMode: pc.LACPMode, AdminState: pc.AdminState}
		if pc.MinLinks != nil {
			s.MinLinks = *pc.MinLinks
		}
		if pc.FastRate != nil {
			s.FastRate = *pc.FastRate
		}
		if pc.MTU != nil {
			s.MTU = *pc.MTU
		}
		if err := add("PortChannel", pc.Name, s); err != nil {
			return nil, err
		}
	}
	for _, v := range spec.VRFs {
		if err := add("VRF", v.Name, &api.SwitchVRFSpec{NetworkResourceSpec: common, Name: v.Name}); err != nil {
			return nil, err
		}
	}
	for _, l := range spec.L3Interfaces {
		s := &api.SwitchL3InterfaceSpec{NetworkResourceSpec: common, Name: l.Name, VRF: vrfOrDefault(l.VRF), Addresses: append([]api.NetworkInterfaceAddress(nil), l.Addresses...)}
		if err := add("L3Interface", l.Name, s); err != nil {
			return nil, err
		}
	}
	for _, r := range spec.StaticRoutes {
		hops := append([]api.StaticRouteNextHop(nil), r.NextHops...)
		for i := range hops {
			if hops[i].Distance == 0 {
				hops[i].Distance = 1
			}
		}
		vrf := vrfOrDefault(r.VRF)
		s := &api.SwitchStaticRouteSpec{NetworkResourceSpec: common, VRF: vrf, Prefix: r.Prefix, NextHops: hops}
		if err := add("StaticRoute", string(vrf)+"/"+string(r.Prefix), s); err != nil {
			return nil, err
		}
	}
	for _, b := range spec.BGP {
		vrf := vrfOrDefault(b.VRF)
		// The default backend keeps its original wire shape: no mode.
		s := &api.SwitchBGPSpec{NetworkResourceSpec: common, VRF: vrf, LocalASN: b.LocalASN, RouterID: b.RouterID, Prefixes: append([]api.NetworkPrefix(nil), b.Prefixes...)}
		if err := add("BGP", string(vrf), s); err != nil {
			return nil, err
		}
	}
	for _, p := range spec.BGPPeers {
		vrf := vrfOrDefault(p.VRF)
		addr, err := netip.ParseAddr(string(p.Address))
		if err != nil {
			return nil, fmt.Errorf("BGP peer %q: invalid address", p.Address)
		}
		s := &api.SwitchBGPPeerSpec{NetworkResourceSpec: common, VRF: vrf, Address: p.Address, RemoteASN: p.RemoteASN, LocalAddress: p.LocalAddress,
			AddressFamilies: append([]string(nil), p.AddressFamilies...), AdminState: p.AdminState, ImportPrefixes: append([]api.NetworkPrefix(nil), p.ImportPrefixes...)}
		if p.MaxPrefixes != nil {
			s.MaxPrefixes = *p.MaxPrefixes
		}
		if err := add("BGPPeer", string(vrf)+"/"+addr.String(), s); err != nil {
			return nil, err
		}
	}
	vlans, err := vlanRequests(spec)
	if err != nil {
		return nil, err
	}
	for _, v := range vlans {
		target := strconv.FormatUint(uint64(v.VLANID), 10)
		// The owner is keyed by the VLAN ID, not by the object that asked
		// for the VLAN: push delivery uses the SwitchVLAN UID, which the
		// SwitchConfig does not carry. Every SwitchVLAN that is ever
		// compiled to this VLAN ID therefore shares one record and one set
		// of owned members. That is safe only while every VLAN is Additive
		// (vlanReconcilePolicy), because the record then never removes
		// anything. Before Owned removal is enabled, the owner key must be
		// decided: with this key, an Owned generation would remove members
		// that an earlier, different SwitchVLAN of the same ID added.
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		d.Entries = append(d.Entries, agent.SwitchConfigEntry{
			Source:  "VLAN/" + target,
			Network: &agent.NetworkRequest{Kind: "VLAN", OwnerID: OwnerID("VLAN", target), Spec: raw},
		})
	}
	if err := agent.ValidateSwitchConfigDelivery(d); err != nil {
		return nil, err
	}
	d.Ownership = ownership(spec, d.Entries, confirmedOwnership)
	return d, agent.ValidateSwitchConfigDelivery(d)
}

// vlanReconcilePolicy is the reconcile policy of every VLAN the switchlet
// writes. Schema version 1 does not carry the policy of the SwitchVLAN a
// VLAN was compiled from, so the switchlet sends the push delivery's
// default: members are added, and a member that a later generation no
// longer lists stays on the switch. Additive never removes a member, so no
// foreign member can be lost. Authoritative is never sent: an authoritative
// VLAN goes through its own RPC (ReconcileVLANAuthority), which the
// switchlet does not serve, the compiler leaves such a SwitchVLAN out of the
// SwitchConfig, and the agent refuses a VLAN entry for a VLAN that holds
// authoritative ownership.
const vlanReconcilePolicy = api.VLANReconcilePolicyAdditive

// vlanRequest is the spec of a VLAN network request, field for field the
// one the manager's push delivery sends for a SwitchVLAN
// (controller.vlanNetworkRequest).
type vlanRequest struct {
	VLANID          uint32                  `json:"vlanID"`
	ReconcilePolicy api.VLANReconcilePolicy `json:"reconcilePolicy"`
	DeletionPolicy  api.VLANDeletionPolicy  `json:"deletionPolicy,omitempty"`
	Members         []api.SwitchVLANMember  `json:"members"`
}

// vlanRequests derives one VLAN request per entry of spec.vlans, with the
// members that spec.ports[].vlans and spec.portChannels[].vlans give it,
// ordered by VLAN ID and then by interface (Ethernet before PortChannel,
// by number).
func vlanRequests(spec *api.SwitchConfigSpec) ([]*vlanRequest, error) {
	byID := map[uint32]*vlanRequest{}
	var out []*vlanRequest
	for _, v := range spec.VLANs {
		if v.ID < 1 || v.ID > 4094 {
			return nil, fmt.Errorf("VLAN %d: the ID must be in 1-4094", v.ID)
		}
		if byID[v.ID] != nil {
			return nil, fmt.Errorf("VLAN %d is declared twice", v.ID)
		}
		r := &vlanRequest{VLANID: v.ID, ReconcilePolicy: vlanReconcilePolicy, Members: []api.SwitchVLANMember{}}
		byID[v.ID] = r
		out = append(out, r)
	}
	member := func(iface string, m *api.SwitchConfigVLANMembership) error {
		if m == nil {
			return nil
		}
		modes := map[uint32]string{}
		join := func(id uint32, mode string) error {
			r := byID[id]
			if r == nil {
				return fmt.Errorf("%s is a member of VLAN %d, which spec.vlans does not declare", iface, id)
			}
			if _, dup := modes[id]; dup {
				return fmt.Errorf("%s lists VLAN %d more than once", iface, id)
			}
			modes[id] = mode
			r.Members = append(r.Members, api.SwitchVLANMember{InterfaceName: iface, TaggingMode: mode})
			return nil
		}
		if m.Untagged != nil {
			if err := join(*m.Untagged, "untagged"); err != nil {
				return err
			}
		}
		for _, rg := range m.Tagged {
			first, last, err := parseVLANRange(rg)
			if err != nil {
				return fmt.Errorf("%s: %w", iface, err)
			}
			for id := first; id <= last; id++ {
				if err := join(id, "tagged"); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, p := range spec.Ports {
		if err := member(p.Name, p.VLANs); err != nil {
			return nil, err
		}
	}
	for _, pc := range spec.PortChannels {
		if err := member(pc.Name, pc.VLANs); err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VLANID < out[j].VLANID })
	for _, r := range out {
		sort.SliceStable(r.Members, func(i, j int) bool { return interfaceLess(r.Members[i].InterfaceName, r.Members[j].InterfaceName) })
	}
	return out, nil
}

// parseVLANRange parses "N" or "N-M" with 1 <= N <= M <= 4094.
func parseVLANRange(r api.VLANRange) (uint32, uint32, error) {
	lo, hi, isRange := strings.Cut(string(r), "-")
	first, err := strconv.ParseUint(lo, 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid VLAN range %q", r)
	}
	last := first
	if isRange {
		if last, err = strconv.ParseUint(hi, 10, 32); err != nil {
			return 0, 0, fmt.Errorf("invalid VLAN range %q", r)
		}
	}
	if first < 1 || last > 4094 || first > last {
		return 0, 0, fmt.Errorf("invalid VLAN range %q: IDs must be in 1-4094, in ascending order", r)
	}
	return uint32(first), uint32(last), nil
}

// interfaceLess orders Ethernet before PortChannel, and each by number.
func interfaceLess(a, b string) bool {
	split := func(s string) (string, int) {
		i := strings.IndexFunc(s, func(r rune) bool { return r >= '0' && r <= '9' })
		if i < 0 {
			return s, -1
		}
		n, err := strconv.Atoi(s[i:])
		if err != nil {
			return s, -1
		}
		return s[:i], n
	}
	pa, na := split(a)
	pb, nb := split(b)
	if pa != pb {
		return pa < pb
	}
	if na != nb {
		return na < nb
	}
	return a < b
}

func vrfOrDefault(v api.NetworkVRFName) api.NetworkVRFName {
	if v == "" {
		return "default"
	}
	return v
}

// unsupportedParts names every section of spec the switchlet cannot apply.
func unsupportedParts(spec *api.SwitchConfigSpec) []string {
	var parts []string
	check := func(present bool, name string) {
		if present {
			parts = append(parts, name)
		}
	}
	check(spec.System != nil, "system")
	check(spec.Management != nil, "management")
	check(len(spec.Breakouts) > 0, "breakouts")
	for _, p := range spec.Ports {
		// A port that is present only for its VLAN membership is
		// supported; any other field of it is the Port kind.
		rest := p
		rest.Name, rest.VLANs = "", nil
		if !reflect.DeepEqual(rest, api.SwitchConfigPort{}) {
			parts = append(parts, "ports["+p.Name+"]")
		}
	}
	for _, v := range spec.VLANs {
		id := strconv.FormatUint(uint64(v.ID), 10)
		check(v.L2VNI != nil, "vlans["+id+"].l2vni")
		check(v.DHCPRelay != nil, "vlans["+id+"].dhcpRelay")
	}
	check(spec.VXLAN != nil, "vxlan")
	check(len(spec.EVPNPeers) > 0, "evpnPeers")
	check(spec.MLAG != nil, "mlag")
	check(len(spec.ACLTables) > 0, "aclTables")
	check(spec.QoS != nil, "qos")
	check(spec.Buffers != nil, "buffers")
	for _, p := range spec.BGPPeers {
		if p.PasswordSecretKey != "" {
			parts = append(parts, "bgpPeers["+string(vrfOrDefault(p.VRF))+"/"+string(p.Address)+"].passwordSecretKey")
		}
	}
	return parts
}

// ownership builds the ownership section: a claim per entry, the kind claim
// of every delivered kind the switchlet does not derive, and the observed
// and shared keys of spec.ownership.
func ownership(spec *api.SwitchConfigSpec, entries []agent.SwitchConfigEntry, confirmed int64) *agent.SwitchConfigOwnership {
	claims := map[string]bool{}
	for _, e := range entries {
		claims[agent.ClaimID(e.Network.Kind, e.Network.OwnerID)] = true
	}
	for _, kind := range deliveredKinds() {
		if !SupportedKind(kind) {
			claims[agent.KindClaim(kind)] = true
		}
	}
	out := &agent.SwitchConfigOwnership{ConfirmedGeneration: confirmed}
	for c := range claims {
		out.Claims = append(out.Claims, c)
	}
	sort.Strings(out.Claims)
	if o := spec.Ownership; o != nil {
		for _, t := range o.Observed {
			if ownershipFieldShared[string(t.Table)] {
				continue
			}
			table := agent.SwitchConfigObservedTable{Table: string(t.Table)}
			for _, k := range t.Keys {
				table.Keys = append(table.Keys, string(k))
			}
			out.Observed = append(out.Observed, table)
		}
		for _, k := range o.Shared {
			out.Shared = append(out.Shared, agent.SwitchConfigSharedKey{Table: string(k.Table), Key: string(k.Key), Fields: append([]string(nil), k.Fields...)})
		}
	}
	return out
}

// deliveredKinds lists the kinds written through SwitchConfig delivery.
func deliveredKinds() []string {
	all := []string{"PortChannel", "VRF", "L3Interface", "StaticRoute", "BGP", "BGPPeer", "DHCPRelay",
		"ACLPolicy", "ACLBinding", "QoSMap", "Scheduler", "QoSBinding",
		"BufferPool", "BufferProfile", "BufferPG", "BufferQueue", "VXLANTunnel", "VLANVNI", "VLAN",
		"Port", "EVPN", "EVPNPeer", "MLAG", "Management", "System"}
	out := all[:0:0]
	for _, k := range all {
		if agent.SwitchConfigDeliveredKind(k) {
			out = append(out, k)
		}
	}
	return out
}

// PushDeliveryClaims returns the claims of supported kinds among claims that
// were not written by a switchlet: their owner is a Kubernetes object UID
// from the manager's push delivery. The switchlet does not take such a
// switch over: its generations would conflict with those records, and its
// deletes would remove them.
func PushDeliveryClaims(claims []string) []string {
	var out []string
	for _, c := range claims {
		kind, owner, ok := strings.Cut(c, "/")
		if !ok || owner == "*" || !SupportedKind(kind) || strings.HasPrefix(owner, OwnerPrefix) {
			continue
		}
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// confirmedOwnership returns the generation an operator confirmed with the
// annotation sonic.k8c.io/confirm-ownership, or 0.
func confirmedOwnership(sc *api.SwitchConfig) int64 {
	if v, ok := sc.Annotations[ConfirmOwnershipAnnotation]; ok {
		if g, err := strconv.ParseInt(v, 10, 64); err == nil && g > 0 {
			return g
		}
	}
	return 0
}

// ConfirmOwnershipAnnotation on a SwitchConfig confirms the claims of the
// named generation after the switch reported OwnershipUnknown. It is the
// same annotation the manager's delivery forwards.
const ConfirmOwnershipAnnotation = "sonic.k8c.io/confirm-ownership"
