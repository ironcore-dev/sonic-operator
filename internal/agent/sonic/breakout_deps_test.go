// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"
)

// breakoutRoutedDB is a routed leaf as in
// https://github.com/kubermatic-labs/sonic-operator/issues/157: every port
// has an IP, BGP neighbours and a loopback, and SONiC rendered the default
// buffer and QoS rows for every port.
func breakoutRoutedDB() (vlanChangeDB, *breakoutPlatform) {
	p := &breakoutPlatform{Port: "Ethernet0", Lanes: "49,50,51,52", DefaultMode: "1x100G[40G]", Modes: map[string]vlanChangeDB{
		"1x100G[40G]": {"Ethernet0": {"lanes": "49,50,51,52", "speed": "100000", "alias": "etp1", "index": "1", "subport": "0"}},
		"4x25G[10G]":  {},
	}}
	for i := range 4 {
		p.Modes["4x25G[10G]"][fmt.Sprint("Ethernet", i)] = map[string]string{"lanes": fmt.Sprint(49 + i), "speed": "25000", "alias": fmt.Sprintf("etp1%c", 'a'+i), "index": "1", "subport": fmt.Sprint(i + 1)}
	}
	db := vlanChangeDB{
		"DEVICE_METADATA|localhost":                    {"hostname": "leaf-1", "bgp_asn": "65000"},
		"BREAKOUT_CFG|Ethernet0":                       {"brkout_mode": "1x100G[40G]"},
		"LOOPBACK_INTERFACE|Loopback0":                 {"NULL": "NULL"},
		"LOOPBACK_INTERFACE|Loopback0|10.1.0.1/32":     {"NULL": "NULL"},
		"BUFFER_PROFILE|pg_lossless_100000_5m_profile": {"pool": "ingress_lossless_pool", "size": "1000"},
		"CABLE_LENGTH|AZURE":                           {},
	}
	for i, name := range []string{"Ethernet0", "Ethernet4", "Ethernet8", "Ethernet12"} {
		db["PORT|"+name] = map[string]string{"lanes": fmt.Sprintf("%d,%d,%d,%d", 49+4*i, 50+4*i, 51+4*i, 52+4*i), "speed": "100000", "alias": fmt.Sprintf("etp%d", i+1), "admin_status": "up"}
		if name == "Ethernet0" {
			db["PORT|"+name]["index"], db["PORT|"+name]["subport"] = "1", "0"
		}
		db["INTERFACE|"+name] = map[string]string{"NULL": "NULL"}
		db[fmt.Sprintf("INTERFACE|%s|10.0.0.%d/31", name, 2*i)] = map[string]string{"NULL": "NULL"}
		db[fmt.Sprintf("BGP_NEIGHBOR|10.0.0.%d", 2*i+1)] = map[string]string{"asn": "65001", "local_addr": fmt.Sprintf("10.0.0.%d", 2*i), "name": "spine"}
		db["PORT_QOS_MAP|"+name] = map[string]string{"dscp_to_tc_map": "AZURE", "tc_to_queue_map": "AZURE", "pfc_enable": "3,4"}
		db["QUEUE|"+name+"|0-2"] = map[string]string{"scheduler": "scheduler.0"}
		db["QUEUE|"+name+"|3-4"] = map[string]string{"scheduler": "scheduler.1", "wred_profile": "AZURE_LOSSLESS"}
		db["BUFFER_PG|"+name+"|0"] = map[string]string{"profile": "ingress_lossy_profile"}
		db["BUFFER_PG|"+name+"|3-4"] = map[string]string{"profile": "pg_lossless_100000_5m_profile"}
		db["BUFFER_QUEUE|"+name+"|0-2"] = map[string]string{"profile": "egress_lossy_profile"}
		db["CABLE_LENGTH|AZURE"][name] = "5m"
	}
	return db, p
}

func TestBreakoutDependenciesRoutedSwitch(t *testing.T) {
	db, p := breakoutRoutedDB()
	_, err := breakoutDependencies(db, p, "1x100G[40G]", "4x25G[10G]", nil)
	if err == nil {
		t.Fatal("the routed port's own interface did not block")
	}
	for _, want := range []string{"INTERFACE|Ethernet0 (foreign)", "INTERFACE|Ethernet0|10.0.0.0/31 (foreign)", "nothing was changed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q lacks %q", err, want)
		}
	}
	// #157: unrelated routing configuration and defaults never block.
	for _, unwanted := range []string{"BGP_NEIGHBOR", "LOOPBACK_INTERFACE", "DEVICE_METADATA", "Ethernet4", "PORT_QOS_MAP", "QUEUE|", "BUFFER_", "CABLE_LENGTH"} {
		if strings.Contains(err.Error(), unwanted) {
			t.Errorf("refusal %q names %q", err, unwanted)
		}
	}

	delete(db, "INTERFACE|Ethernet0")
	delete(db, "INTERFACE|Ethernet0|10.0.0.0/31")
	d, err := breakoutDependencies(db, p, "1x100G[40G]", "4x25G[10G]", nil)
	if err != nil {
		t.Fatal(err)
	}
	wantRemove := vlanChangeDB{
		"PORT_QOS_MAP|Ethernet0":     db["PORT_QOS_MAP|Ethernet0"],
		"QUEUE|Ethernet0|0-2":        db["QUEUE|Ethernet0|0-2"],
		"QUEUE|Ethernet0|3-4":        db["QUEUE|Ethernet0|3-4"],
		"BUFFER_PG|Ethernet0|0":      db["BUFFER_PG|Ethernet0|0"],
		"BUFFER_PG|Ethernet0|3-4":    db["BUFFER_PG|Ethernet0|3-4"],
		"BUFFER_QUEUE|Ethernet0|0-2": db["BUFFER_QUEUE|Ethernet0|0-2"],
		"CABLE_LENGTH|AZURE":         {"Ethernet0": "5m"},
	}
	if !reflect.DeepEqual(d.Remove, wantRemove) {
		t.Errorf("remove:\n%v\nwant\n%v", d.Remove, wantRemove)
	}
	wantCreate := vlanChangeDB{"CABLE_LENGTH|AZURE": {}}
	for i := range 4 {
		name := fmt.Sprint("Ethernet", i)
		wantCreate["PORT_QOS_MAP|"+name] = db["PORT_QOS_MAP|Ethernet4"]
		wantCreate["QUEUE|"+name+"|0-2"] = db["QUEUE|Ethernet4|0-2"]
		wantCreate["QUEUE|"+name+"|3-4"] = db["QUEUE|Ethernet4|3-4"]
		wantCreate["BUFFER_PG|"+name+"|0"] = db["BUFFER_PG|Ethernet4|0"]
		// The lossless PG names a speed-specific profile that buffermgrd
		// writes for the new speed; it is not copied.
		wantCreate["BUFFER_QUEUE|"+name+"|0-2"] = db["BUFFER_QUEUE|Ethernet4|0-2"]
		wantCreate["CABLE_LENGTH|AZURE"][name] = "5m"
	}
	if !reflect.DeepEqual(d.Create, wantCreate) {
		t.Errorf("create:\n%v\nwant\n%v", d.Create, wantCreate)
	}
}

func TestBreakoutDependenciesRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(db vlanChangeDB)
		owners map[string]string
		want   string
	}{
		{"VLAN member", func(db vlanChangeDB) {
			db["VLAN_MEMBER|Vlan100|Ethernet0"] = map[string]string{"tagging_mode": "untagged"}
		}, nil, "VLAN_MEMBER|Vlan100|Ethernet0 (foreign)"},
		{"LAG member", func(db vlanChangeDB) {
			db["PORTCHANNEL_MEMBER|PortChannel1|Ethernet0"] = map[string]string{"NULL": "NULL"}
		}, nil, "PORTCHANNEL_MEMBER|PortChannel1|Ethernet0 (foreign)"},
		{"ACL ports", func(db vlanChangeDB) {
			db["ACL_TABLE|DATA"] = map[string]string{"type": "L3", "ports@": "Ethernet4,Ethernet0"}
		}, nil, "ACL_TABLE|DATA (foreign)"},
		{"ACL by alias", func(db vlanChangeDB) { db["ACL_TABLE|DATA"] = map[string]string{"type": "L3", "ports@": "etp1"} }, nil, "ACL_TABLE|DATA (foreign)"},
		{"future child", func(db vlanChangeDB) {
			db["VLAN_MEMBER|Vlan100|Ethernet2"] = map[string]string{"tagging_mode": "untagged"}
		}, nil, "VLAN_MEMBER|Vlan100|Ethernet2"},
		{"opaque selector", func(db vlanChangeDB) { db["MIRROR_SESSION|m"] = map[string]string{"src_port": "all"} }, nil, "opaque selector"},
		{"changed default", func(db vlanChangeDB) { db["PORT_QOS_MAP|Ethernet0"]["dscp_to_tc_map"] = "CUSTOM" }, nil, "PORT_QOS_MAP|Ethernet0 (foreign: not the per-port default"},
		{"owned", nil, map[string]string{"INTERFACE|Ethernet0": "Interface uid-1"}, "INTERFACE|Ethernet0 (owned by Interface uid-1)"},
		{"owned default", nil, map[string]string{"PORT_QOS_MAP|Ethernet0": "QoS uid-2"}, "PORT_QOS_MAP|Ethernet0 (owned by QoS uid-2)"},
		{"changed cable length", func(db vlanChangeDB) { db["CABLE_LENGTH|AZURE"]["Ethernet0"] = "40m" }, nil, "CABLE_LENGTH|AZURE field Ethernet0 (foreign)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, p := breakoutRoutedDB()
			if tc.name != "owned" {
				delete(db, "INTERFACE|Ethernet0")
				delete(db, "INTERFACE|Ethernet0|10.0.0.0/31")
			}
			if tc.change != nil {
				tc.change(db)
			}
			before := cloneBreakoutDB(db)
			_, err := breakoutDependencies(db, p, "1x100G[40G]", "4x25G[10G]", tc.owners)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
			if !reflect.DeepEqual(before, db) {
				t.Fatal("classification changed the database")
			}
		})
	}
}

// Without a majority template (fewer than half of the other ports carry the
// same rows), nothing counts as default and every row blocks.
func TestBreakoutDependenciesNoTemplate(t *testing.T) {
	db, p := breakoutRoutedDB()
	delete(db, "INTERFACE|Ethernet0")
	delete(db, "INTERFACE|Ethernet0|10.0.0.0/31")
	for _, name := range []string{"Ethernet4", "Ethernet8"} {
		db["PORT_QOS_MAP|"+name] = maps.Clone(db["PORT_QOS_MAP|"+name])
		db["PORT_QOS_MAP|"+name]["dscp_to_tc_map"] = "OTHER-" + name
	}
	_, err := breakoutDependencies(db, p, "1x100G[40G]", "4x25G[10G]", nil)
	if err == nil || !strings.Contains(err.Error(), "PORT_QOS_MAP|Ethernet0") {
		t.Fatalf("error %v", err)
	}
}

// breakoutSplitDB is breakoutRoutedDB after a split of Ethernet0 without its
// IP; the children carry the per-port defaults named in withDefaults.
func breakoutSplitDB(withDefaults ...string) (vlanChangeDB, *breakoutPlatform) {
	db, p := breakoutRoutedDB()
	for key := range db {
		if strings.HasPrefix(key, "INTERFACE|Ethernet0") || strings.Contains(key, "|Ethernet0|") || strings.HasSuffix(key, "|Ethernet0") {
			delete(db, key)
		}
	}
	delete(db["CABLE_LENGTH|AZURE"], "Ethernet0")
	db["BREAKOUT_CFG|Ethernet0"] = map[string]string{"brkout_mode": "4x25G[10G]"}
	for name, fields := range p.Modes["4x25G[10G]"] {
		db["PORT|"+name] = maps.Clone(fields)
	}
	for _, name := range withDefaults {
		db["PORT_QOS_MAP|"+name] = maps.Clone(db["PORT_QOS_MAP|Ethernet4"])
		db["QUEUE|"+name+"|0-2"] = maps.Clone(db["QUEUE|Ethernet4|0-2"])
		db["QUEUE|"+name+"|3-4"] = maps.Clone(db["QUEUE|Ethernet4|3-4"])
		db["BUFFER_PG|"+name+"|0"] = maps.Clone(db["BUFFER_PG|Ethernet4|0"])
		db["BUFFER_PG|"+name+"|3-4"] = maps.Clone(db["BUFFER_PG|Ethernet4|3-4"])
		db["BUFFER_QUEUE|"+name+"|0-2"] = maps.Clone(db["BUFFER_QUEUE|Ethernet4|0-2"])
		db["CABLE_LENGTH|AZURE"][name] = "5m"
	}
	return db, p
}

// A merge where only some deleted children carry a per-port default must not
// remove their rows and create none for the parent: it is refused and names
// the rows and the ports without them.
func TestBreakoutDependenciesPartialDefaults(t *testing.T) {
	db, p := breakoutSplitDB("Ethernet0")
	before := cloneBreakoutDB(db)
	_, err := breakoutDependencies(db, p, "4x25G[10G]", "1x100G[40G]", nil)
	if err == nil {
		t.Fatal("a merge with defaults on only one child was not refused")
	}
	for _, want := range []string{
		"PORT_QOS_MAP|Ethernet0 (per-port default missing on Ethernet1,Ethernet2,Ethernet3",
		"QUEUE|Ethernet0|0-2 (per-port default missing on Ethernet1,Ethernet2,Ethernet3",
		"BUFFER_PG|Ethernet0|0 (per-port default missing",
		"BUFFER_QUEUE|Ethernet0|0-2 (per-port default missing",
		"CABLE_LENGTH|AZURE (per-port default missing on Ethernet1,Ethernet2,Ethernet3",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q lacks %q", err, want)
		}
	}
	if !reflect.DeepEqual(before, db) {
		t.Fatal("classification changed the database")
	}

	// Every child with the defaults: they are removed and created for the
	// parent.
	db, p = breakoutSplitDB("Ethernet0", "Ethernet1", "Ethernet2", "Ethernet3")
	d, err := breakoutDependencies(db, p, "4x25G[10G]", "1x100G[40G]", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"PORT_QOS_MAP|Ethernet0", "QUEUE|Ethernet0|0-2", "QUEUE|Ethernet0|3-4", "BUFFER_PG|Ethernet0|0", "BUFFER_QUEUE|Ethernet0|0-2"} {
		if d.Create[key] == nil {
			t.Errorf("%s not created for the parent: %v", key, d.Create)
		}
	}
	if d.Create["CABLE_LENGTH|AZURE"]["Ethernet0"] != "5m" || len(d.Remove["CABLE_LENGTH|AZURE"]) != 4 {
		t.Errorf("cable length: remove %v create %v", d.Remove["CABLE_LENGTH|AZURE"], d.Create["CABLE_LENGTH|AZURE"])
	}

	// No child with defaults: nothing to remove or create.
	db, p = breakoutSplitDB()
	if d, err = breakoutDependencies(db, p, "4x25G[10G]", "1x100G[40G]", nil); err != nil || len(d.Remove) != 0 {
		t.Fatalf("no defaults: %v %v", d, err)
	}
}
