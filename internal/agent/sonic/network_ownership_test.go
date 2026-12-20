// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"slices"
	"testing"
)

func TestKeyReferences(t *testing.T) {
	db := vlanChangeDB{
		"PORT|Ethernet0":                            {"mtu": "9100"},
		"BUFFER_PG|Ethernet0|3-4":                   {"profile": "pg_lossless"},
		"INTERFACE|Ethernet0|10.0.0.1/31":           {"NULL": "NULL"},
		"PORTCHANNEL_MEMBER|PortChannel1|Ethernet8": {"NULL": "NULL"},
		"ACL_TABLE|DATAACL":                         {"ports@": "PortChannel2,Ethernet4"},
		"PORT_QOS_MAP|Ethernet4":                    {"dscp_to_tc_map": "[DSCP_TO_TC_MAP|AZURE]"},
		"BGP_NEIGHBOR|default|10.0.0.2":             {"asn": "65001"},
		"INTERFACE|Ethernet12":                      {"vrf_name": "VrfBlue"},
	}
	for removed, want := range map[string]string{
		"INTERFACE|Ethernet0":       "INTERFACE|Ethernet0|10.0.0.1/31",
		"INTERFACE|Ethernet4":       "",
		"PORTCHANNEL|PortChannel1":  "PORTCHANNEL_MEMBER|PortChannel1|Ethernet8",
		"PORTCHANNEL|PortChannel2":  "ACL_TABLE|DATAACL",
		"DSCP_TO_TC_MAP|AZURE":      "PORT_QOS_MAP|Ethernet4",
		"BGP_GLOBALS|default":       "BGP_NEIGHBOR|default|10.0.0.2",
		"VRF|VrfBlue":               "INTERFACE|Ethernet12",
		"VRF|VrfUnused":             "",
		"PORTCHANNEL|PortChannel10": "",
	} {
		if got := keyReferences(db, removed); got != want {
			t.Errorf("keyReferences(%s) = %q, want %q", removed, got, want)
		}
	}
}

func TestNetworkDeleteRankDeletesDependentsFirst(t *testing.T) {
	for _, pair := range [][2]string{{"ACLBinding", "ACLPolicy"}, {"QoSBinding", "QoSMap"}, {"QoSBinding", "Scheduler"}, {"VLANVNI", "VXLANTunnel"}, {"L3Interface", "PortChannel"}, {"L3Interface", "VRF"}, {"StaticRoute", "VRF"}, {"BGPPeer", "VRF"}, {"VRF", "BGP"}} {
		if NetworkDeleteRank(pair[0]) >= NetworkDeleteRank(pair[1]) {
			t.Errorf("%s must be deleted before %s", pair[0], pair[1])
		}
	}
}

// Every row that names a VLAN, by name or by number, also in a list or a
// range, counts as a reference to it (#204).
func TestVLANMentions(t *testing.T) {
	db := vlanChangeDB{
		"VLAN|Vlan10":                           {"vlanid": "10"},
		"VLAN|Vlan100":                          {"vlanid": "100"},
		"VLAN_MEMBER|Vlan10|Ethernet0":          {"tagging_mode": "tagged"},
		"VLAN_MEMBER|Vlan100|Ethernet10":        {"tagging_mode": "tagged"},
		"VLAN_INTERFACE|Vlan10|10.0.0.1/24":     {"NULL": "NULL"},
		"VXLAN_TUNNEL_MAP|vtep|map_1010_Vlan10": {"vlan": "Vlan10", "vni": "1010"},
		"MSTP_INST|1":                           {"vlan@": "5,10,20"},
		"MSTP_INST|2":                           {"vlan@": "1-200"},
		"MSTP_INST|3":                           {"vlan@": "11-200"},
		"ACL_RULE|DATAACL|RULE_1":               {"VLAN_ID": "10", "PRIORITY": "10"},
		"ACL_RULE|DATAACL|RULE_2":               {"VLAN_ID": "110", "PRIORITY": "10"},
		"VENDOR_L2|vlan-10":                     {"enabled": "true"},
		"STP_VLAN_PORT|Vlan10|Ethernet0":        {"priority": "128"},
		"DHCP_RELAY|Vlan10":                     {"dhcpv6_servers": "fc02::1"},
		"VLAN_STACKING|Ethernet4|10":            {"s_vlanid": "200"},
		"SCHEDULER|10":                          {"weight": "10"},
		"PORT|Ethernet10":                       {"mtu": "9100", "index": "10"},
		"ACL_TABLE|DATAACL":                     {"ports@": "[VLAN|Vlan10]"},
		// Other forms of the name, also in a table name.
		"VENDOR|intfVlan10": {"a": "b"},
		"VENDOR|x1":         {"if": "vlan.10"},
		"VENDOR|x2":         {"if": "vlan:10"},
		"VENDOR|x3":         {"match": "vlan=10"},
		"VENDOR|x4":         {"if": "vlan:10:20"},
		// A name followed by a smaller number: no range, but still a name.
		"VENDOR|s1":       {"if": "Vlan10-2"},
		"VENDOR|s2":       {"if": "Vlan10:1"},
		"VENDOR|s3":       {"note": "Vlan10 - 3rd floor"},
		"VENDOR|s4":       {"if": "Vlan10-Vlan5"},
		"VENDOR|s5":       {"vlans": "10:5"},
		"VENDOR|s6":       {"vlans": "10-5"},
		"VLAN10_VENDOR|x": {"a": "b"},
		// Ranges.
		"VENDOR|r1": {"vlans": "Vlan5-Vlan20"},
		"VENDOR|r2": {"vlans": "Vlan5-20"},
		"VENDOR|r3": {"vlan_list": "[5..20]"},
		"VENDOR|r4": {"vlan_list": "5 - 20"},
		"VENDOR|r5": {"vlan_list": "5:20"},
		"VENDOR|r6": {"trunk": "vlan 1-4094"},
		// Numbers in VLAN tables and VID fields.
		"VLAN_TRANSLATION|Ethernet8": {"inner": "10"},
		"PORT|Ethernet12":            {"pvid": "10"},
		"VENDOR_PORT|Ethernet16":     {"vid": "10"},
		// Not VLAN 10.
		"VLAN_INTERFACE|Vlan20|10.0.0.1/24": {"NULL": "NULL"},
		"VLAN_MEMBER|Vlan20|Ethernet10":     {"tagging_mode": "tagged"},
		"VLAN|Vlan20":                       {"vlanid": "20", "dhcpv6_servers@": "fc02::10", "mac": "00:10:10:10:10:10"},
		"VENDOR|n1":                         {"vlans": "Vlan11-Vlan20"},
		"VENDOR|n2":                         {"port": "Ethernet0.10", "count": "10"},
		"PORT|Ethernet20":                   {"pvid": "110"},
		"VLAN|Vlan30":                       {"vlanid": "30", "mtu": "10", "admin_status": "up"},
	}
	want := []string{
		"ACL_RULE|DATAACL|RULE_1", "ACL_TABLE|DATAACL", "DHCP_RELAY|Vlan10", "MSTP_INST|1", "MSTP_INST|2",
		"PORT|Ethernet12", "STP_VLAN_PORT|Vlan10|Ethernet0",
		"VENDOR_L2|vlan-10", "VENDOR_PORT|Ethernet16",
		"VENDOR|intfVlan10", "VENDOR|r1", "VENDOR|r2", "VENDOR|r3", "VENDOR|r4", "VENDOR|r5", "VENDOR|r6",
		"VENDOR|s1", "VENDOR|s2", "VENDOR|s3", "VENDOR|s4", "VENDOR|s5", "VENDOR|s6",
		"VENDOR|x1", "VENDOR|x2", "VENDOR|x3", "VENDOR|x4",
		"VLAN10_VENDOR|x", "VLAN_INTERFACE|Vlan10|10.0.0.1/24", "VLAN_MEMBER|Vlan10|Ethernet0",
		"VLAN_STACKING|Ethernet4|10", "VLAN_TRANSLATION|Ethernet8", "VLAN|Vlan10", "VXLAN_TUNNEL_MAP|vtep|map_1010_Vlan10",
	}
	if got := vlanMentions(db, 10); !slices.Equal(got, want) {
		t.Errorf("vlanMentions = %q,\nwant %q", got, want)
	}
}

// The rows of a VLAN do not keep its VLAN interface: an L3Interface and the
// VLAN it is on can both be deleted (#204).
func TestKeyReferencesVLANInterfaceParents(t *testing.T) {
	db := vlanChangeDB{
		"VLAN|Vlan10":                       {"vlanid": "10"},
		"VLAN_MEMBER|Vlan10|Ethernet0":      {"tagging_mode": "tagged"},
		"VLAN_INTERFACE|Vlan10|10.0.0.1/24": {"NULL": "NULL"},
	}
	if got := keyReferences(db, "VLAN_INTERFACE|Vlan10"); got != "VLAN_INTERFACE|Vlan10|10.0.0.1/24" {
		t.Errorf("an address of the VLAN interface does not keep it: %q", got)
	}
	delete(db, "VLAN_INTERFACE|Vlan10|10.0.0.1/24")
	if got := keyReferences(db, "VLAN_INTERFACE|Vlan10"); got != "" {
		t.Errorf("the VLAN keeps its VLAN interface: %q", got)
	}
	db["VLAN|Vlan10"] = map[string]string{"vlanid": "10", "mtu": "9100", "admin_status": "up", "description": "x", "members@": "Ethernet0"}
	if got := keyReferences(db, "VLAN_INTERFACE|Vlan10"); got != "" {
		t.Errorf("a VLAN with layer-2 fields keeps its VLAN interface: %q", got)
	}
	for _, field := range []string{"dhcp_servers@", "dhcpv6_servers@", "proxy_arp"} {
		db["VLAN|Vlan10"] = map[string]string{"vlanid": "10", field: "x"}
		if got := keyReferences(db, "VLAN_INTERFACE|Vlan10"); got != "VLAN|Vlan10" {
			t.Errorf("a VLAN with %s does not keep its VLAN interface: %q", field, got)
		}
	}
	if got := keyReferences(vlanChangeDB{"VLAN_INTERFACE|Vlan10": {"NULL": "NULL"}}, "VLAN|Vlan10"); got != "VLAN_INTERFACE|Vlan10" {
		t.Errorf("the VLAN interface does not keep its VLAN: %q", got)
	}
}
