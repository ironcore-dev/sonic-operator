// SPDX-License-Identifier: Apache-2.0

// Package ceiling is the agent's local write ceiling: the one switch-local
// setting that bounds what the agent writes, whatever the controller asks.
// It is either observe-only or a list of permitted table groups. It replaces
// --read-only and the --allow-* write flags, which remain accepted as
// deprecated aliases that map onto it.
package ceiling

import (
	"fmt"
	"slices"
	"strings"
)

// Group is a table group that the ceiling may permit.
type Group string

const (
	// Base covers the ungated writes: interface admin state and alias, plain
	// VLANs and config save. --read-only=false permitted them.
	Base Group = "base"
	// Network covers the network kinds written through EnsureNetworkResource
	// and SwitchConfig generations (--allow-network-config).
	Network Group = "network"
	// TrafficPolicy covers ACL, QoS and buffer kinds (--allow-traffic-policy).
	// It requires Network.
	TrafficPolicy Group = "traffic-policy"
	// Redundancy covers MLAG and EVPN/VXLAN kinds (--allow-redundancy). It
	// requires Network.
	Redundancy Group = "redundancy"
	// FRRMigration covers the FRR migration (--allow-frr-migration). It
	// requires Network.
	FRRMigration Group = "frr-migration"
	// AuthoritativeVLANs covers authoritative VLAN reconciliation and release
	// (--allow-authoritative-vlans).
	AuthoritativeVLANs Group = "authoritative-vlans"
	// Breakout covers port breakout (--allow-breakout).
	Breakout Group = "breakout"
	// Host covers management and system configuration (--allow-host-config).
	Host Group = "host"
	// Artifacts covers declared site artifacts (--allow-artifacts).
	Artifacts Group = "artifacts"
	// Reboot covers the Reboot command of a SwitchCommand. No deprecated
	// flag maps onto it, so only --write-ceiling can permit it.
	Reboot Group = "reboot"
)

// ObserveOnly is the ceiling that permits no writes.
const ObserveOnly = "observe-only"

// All lists every group in canonical order.
var All = []Group{Base, Network, TrafficPolicy, Redundancy, FRRMigration, AuthoritativeVLANs, Breakout, Host, Artifacts, Reboot}

// requires lists the groups a group depends on: the old flags required
// --allow-network-config for these.
var requires = map[Group]Group{TrafficPolicy: Network, Redundancy: Network, FRRMigration: Network}

// Ceiling is a set of permitted groups. The zero value is observe-only.
type Ceiling struct {
	groups map[Group]bool
}

// Parse reads "observe-only" or a comma-separated list of groups. Unknown
// groups, duplicates, an empty value and a group without the group it
// requires are rejected, so that a typo never widens or silently narrows
// the ceiling.
func Parse(s string) (Ceiling, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Ceiling{}, fmt.Errorf("write ceiling is empty; use %q or a list of groups (%s)", ObserveOnly, groupList())
	}
	if s == ObserveOnly {
		return Ceiling{}, nil
	}
	c := Ceiling{groups: map[Group]bool{}}
	for _, part := range strings.Split(s, ",") {
		g := Group(strings.TrimSpace(part))
		if g == ObserveOnly {
			return Ceiling{}, fmt.Errorf("%q cannot be combined with groups", ObserveOnly)
		}
		if !slices.Contains(All, g) {
			return Ceiling{}, fmt.Errorf("unknown write ceiling group %q; known groups: %s", g, groupList())
		}
		if c.groups[g] {
			return Ceiling{}, fmt.Errorf("duplicate write ceiling group %q", g)
		}
		c.groups[g] = true
	}
	for g := range c.groups {
		if need, ok := requires[g]; ok && !c.groups[need] {
			return Ceiling{}, fmt.Errorf("write ceiling group %q requires %q", g, need)
		}
	}
	return c, nil
}

// Legacy are the deprecated write flags.
type Legacy struct {
	ReadOnly           bool
	AuthoritativeVLANs bool
	Breakout           bool
	Network            bool
	FRRMigration       bool
	TrafficPolicy      bool
	Redundancy         bool
	Host               bool
	Artifacts          bool
}

// FromLegacy maps the deprecated flags onto a ceiling that permits exactly
// what they permitted: nothing when read-only, otherwise the base writes
// and each enabled group. As before, the traffic policy, redundancy and FRR
// migration flags have no effect without the network flag.
func FromLegacy(l Legacy) Ceiling {
	if l.ReadOnly {
		return Ceiling{}
	}
	c := Ceiling{groups: map[Group]bool{Base: true}}
	set := func(g Group, on bool) {
		if on {
			c.groups[g] = true
		}
	}
	set(AuthoritativeVLANs, l.AuthoritativeVLANs)
	set(Breakout, l.Breakout)
	set(Network, l.Network)
	set(FRRMigration, l.Network && l.FRRMigration)
	set(TrafficPolicy, l.Network && l.TrafficPolicy)
	set(Redundancy, l.Network && l.Redundancy)
	set(Host, l.Host)
	set(Artifacts, l.Artifacts)
	return c
}

// Intersect returns the groups both ceilings permit.
func (c Ceiling) Intersect(o Ceiling) Ceiling {
	out := Ceiling{groups: map[Group]bool{}}
	for g := range c.groups {
		if o.groups[g] {
			out.groups[g] = true
		}
	}
	return out
}

// Allows reports whether the ceiling permits writes of group g. A group
// whose required group is missing is not permitted.
func (c Ceiling) Allows(g Group) bool {
	if !c.groups[g] {
		return false
	}
	if need, ok := requires[g]; ok {
		return c.groups[need]
	}
	return true
}

// ObserveOnly reports whether the ceiling permits no configuration writes.
// Reboot is not a configuration write: a ceiling of only "reboot" stays
// observe-only for every table and gRPC write path.
func (c Ceiling) ObserveOnly() bool {
	for _, g := range All {
		if g != Reboot && c.Allows(g) {
			return false
		}
	}
	return true
}

// Equal reports whether both ceilings permit the same groups.
func (c Ceiling) Equal(o Ceiling) bool {
	for _, g := range All {
		if c.Allows(g) != o.Allows(g) {
			return false
		}
	}
	return true
}

// String renders the ceiling in the form Parse reads.
func (c Ceiling) String() string {
	var parts []string
	for _, g := range All {
		if c.Allows(g) {
			parts = append(parts, string(g))
		}
	}
	if len(parts) == 0 {
		return ObserveOnly
	}
	return strings.Join(parts, ",")
}

// NetworkKindGroup returns the group of a network kind: Network, or the
// group the kind's former --allow-* flag stood for.
func NetworkKindGroup(kind string) Group {
	switch kind {
	case "VLAN":
		// Plain VLANs stay under the group that EnsureVLAN needs.
		return Base
	case "FRRMigration":
		return FRRMigration
	case "MLAG", "VXLANTunnel", "VLANVNI", "EVPNPeer", "EVPN":
		return Redundancy
	case "BufferPool", "BufferProfile", "BufferPG", "BufferQueue", "ACLPolicy", "ACLBinding", "QoSMap", "Scheduler", "QoSBinding":
		return TrafficPolicy
	}
	return Network
}

// AllowsNetworkKind reports whether the ceiling permits writes of a network
// kind: the network group and the kind's own group.
func (c Ceiling) AllowsNetworkKind(kind string) bool {
	return c.Allows(Network) && c.Allows(NetworkKindGroup(kind))
}

func groupList() string {
	parts := make([]string, len(All))
	for i, g := range All {
		parts[i] = string(g)
	}
	return strings.Join(parts, ", ")
}

// Resolve returns the effective ceiling from the --write-ceiling value and
// the deprecated flags. ceilingSet and legacySet report which of them were
// given on the command line.
//
//   - Neither given: the deprecated flags' defaults, which are observe-only.
//   - Only the deprecated flags: exactly what they permitted.
//   - Only --write-ceiling: the ceiling.
//   - Both: the groups both permit. The ceiling never permits more than the
//     deprecated flags given alongside it did.
//
// The returned warning is non-empty when both are given and they differ.
func Resolve(value string, ceilingSet bool, legacy Legacy, legacySet bool) (Ceiling, string, error) {
	fromLegacy := FromLegacy(legacy)
	if !ceilingSet {
		return fromLegacy, "", nil
	}
	c, err := Parse(value)
	if err != nil {
		return Ceiling{}, "", err
	}
	if !legacySet {
		return c, "", nil
	}
	effective := c.Intersect(fromLegacy)
	warning := ""
	if !effective.Equal(c) || !effective.Equal(fromLegacy) {
		warning = fmt.Sprintf("--write-ceiling=%s and the deprecated --read-only/--allow-* flags (%s) differ; the stricter of both applies: %s", c, fromLegacy, effective)
	}
	return effective, warning, nil
}
