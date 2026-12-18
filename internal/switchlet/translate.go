// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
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
var supportedKinds = []string{"PortChannel", "VRF", "L3Interface", "StaticRoute", "BGP", "BGPPeer"}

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
	if err := agent.ValidateSwitchConfigDelivery(d); err != nil {
		return nil, err
	}
	d.Ownership = ownership(spec, d.Entries, confirmedOwnership)
	return d, agent.ValidateSwitchConfigDelivery(d)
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
	check(len(spec.Ports) > 0, "ports")
	check(len(spec.VLANs) > 0, "vlans")
	check(spec.VXLAN != nil, "vxlan")
	check(len(spec.EVPNPeers) > 0, "evpnPeers")
	check(spec.MLAG != nil, "mlag")
	check(len(spec.ACLTables) > 0, "aclTables")
	check(spec.QoS != nil, "qos")
	check(spec.Buffers != nil, "buffers")
	for _, pc := range spec.PortChannels {
		if pc.VLANs != nil {
			parts = append(parts, "portChannels["+pc.Name+"].vlans")
		}
	}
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
