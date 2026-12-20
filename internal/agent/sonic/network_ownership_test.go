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
	}
	want := []string{
		"ACL_RULE|DATAACL|RULE_1", "ACL_TABLE|DATAACL", "DHCP_RELAY|Vlan10", "MSTP_INST|1", "MSTP_INST|2",
		"STP_VLAN_PORT|Vlan10|Ethernet0", "VENDOR_L2|vlan-10", "VLAN_INTERFACE|Vlan10|10.0.0.1/24", "VLAN_MEMBER|Vlan10|Ethernet0",
		"VLAN_STACKING|Ethernet4|10", "VLAN|Vlan10", "VXLAN_TUNNEL_MAP|vtep|map_1010_Vlan10",
	}
	if got := vlanMentions(db, 10); !slices.Equal(got, want) {
		t.Errorf("vlanMentions = %q,\nwant %q", got, want)
	}
}
