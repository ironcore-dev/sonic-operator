// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// breakoutTestPlatforms are the platform files of testdata/breakout, copied
// unchanged from sonic-buildimage 202511:
//
//   - dvs: platform/vs/docker-sonic-vs/{platform,hwsku}.json, the SONiC-VS
//     files of the Force10-S6000 HwSKU the lab runs (the KVM image itself
//     ships none; the lab scenario installs these);
//   - msn2700: device/mellanox/x86_64-mlnx_msn2700-r0/platform.json and
//     ACS-MSN2700/hwsku.json (4 lanes per port);
//   - z9332: device/dell/x86_64-dellemc_z9332f_d1508-r0/platform.json and
//     DellEMC-Z9332f-O32/hwsku.json (8 lanes per port, 400G).
var breakoutTestPlatforms = map[string][2]string{
	"dvs":     {"x86_64-kvm_x86_64-r0", "Force10-S6000"},
	"msn2700": {"x86_64-mlnx_msn2700-r0", "ACS-MSN2700"},
	"z9332":   {"x86_64-dellemc_z9332f_d1508-r0", "DellEMC-Z9332f-O32"},
}

// breakoutTestDeviceRoot lays out a fixture as /usr/share/sonic/device does.
func breakoutTestDeviceRoot(t *testing.T, name string) string {
	t.Helper()
	ids := breakoutTestPlatforms[name]
	root := t.TempDir()
	for file, dir := range map[string]string{"platform.json": ids[0], "hwsku.json": filepath.Join(ids[0], ids[1])} {
		data, err := os.ReadFile(filepath.Join("testdata", "breakout", name, file))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, dir, file), data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestParseBreakoutMode(t *testing.T) {
	type entry struct {
		ports, speed, lanes int
		supported           []int
	}
	for _, tc := range []struct {
		mode string
		want []entry
	}{
		{"1x100G[40G]", []entry{{1, 100000, 4, []int{40000, 100000}}}},
		{"2x50G", []entry{{2, 50000, 4, []int{50000}}}},
		{"4x25G[10G]", []entry{{4, 25000, 4, []int{10000, 25000}}}},
		{"1x100G[50G,40G,25G,10G]", []entry{{1, 100000, 4, []int{10000, 25000, 40000, 50000, 100000}}}},
		{"2x25G(2)+1x50G(2)", []entry{{2, 25000, 2, []int{25000}}, {1, 50000, 2, []int{50000}}}},
		{"1x100G(4)", []entry{{1, 100000, 4, []int{100000}}}},
		{"4x25000", []entry{{4, 25000, 4, []int{25000}}}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			got, err := parseBreakoutMode(tc.mode, 4)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("entries: %+v", got)
			}
			for i, w := range tc.want {
				var supported []int
				for s := range got[i].supported {
					supported = append(supported, s)
				}
				slices.Sort(supported)
				if got[i].numPorts != w.ports || got[i].defaultSpeed != w.speed || got[i].assignedLanes != w.lanes || !reflect.DeepEqual(supported, w.supported) {
					t.Fatalf("entry %d: %+v want %+v", i, got[i], w)
				}
			}
		})
	}
	for _, bad := range []string{"", "x25G", "4x", "4x25G[]", "4x25G[10G,]", "4x25G[10G]junk", "4x25G+", "4xG", "4x25T"} {
		if _, err := parseBreakoutMode(bad, 4); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Equality ignores the default speed (BreakoutModeEntry.__eq__), and the
// first equal mode in file order provides the aliases.
func TestBreakoutModeEqualityAndOrder(t *testing.T) {
	port, err := parseBreakoutPlatformJSON([]byte(`{"interfaces":{"Ethernet8":{"index":"3,3","lanes":"5,6","breakout_modes":{"1x100G[40G]":["first"],"1x40G[100G]":["second"],"2x50G":["a","b"]}}}}`), "Ethernet8")
	if err != nil {
		t.Fatal(err)
	}
	got, err := breakoutChildPorts("Ethernet8", "1x40G[100G]", port)
	if err != nil {
		t.Fatal(err)
	}
	want := vlanChangeDB{"Ethernet8": {"alias": "first", "lanes": "5,6", "speed": "40000", "index": "3", "subport": "0"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	if _, err := breakoutChildPorts("Ethernet8", "2x50G[25G]", port); err == nil {
		t.Fatal("a mode with other supported speeds matched")
	}
	if _, err := breakoutChildPorts("Ethernet8", "4x25G", port); err == nil {
		t.Fatal("more ports than lanes accepted")
	}
}

func TestBreakoutChildPortsFromPlatformFiles(t *testing.T) {
	p := func(alias, lanes, speed, index, subport string, fec bool) map[string]string {
		f := map[string]string{"alias": alias, "lanes": lanes, "speed": speed, "index": index, "subport": subport}
		if fec {
			f["fec"] = "rs"
		}
		return f
	}
	for _, tc := range []struct {
		fixture, port, mode string
		want                vlanChangeDB
	}{
		{"dvs", "Ethernet0", "1x100G[40G]", vlanChangeDB{"Ethernet0": p("fortyGigE0/0", "25,26,27,28", "100000", "0", "0", false)}},
		{"dvs", "Ethernet0", "2x50G", vlanChangeDB{
			"Ethernet0": p("fortyGigE0/0", "25,26", "50000", "0", "1", false),
			"Ethernet2": p("fortyGigE0/2", "27,28", "50000", "0", "2", false)}},
		{"dvs", "Ethernet0", "4x25G[10G]", vlanChangeDB{
			"Ethernet0": p("fortyGigE0/0", "25", "25000", "0", "1", false),
			"Ethernet1": p("fortyGigE0/1", "26", "25000", "0", "2", false),
			"Ethernet2": p("fortyGigE0/2", "27", "25000", "0", "3", false),
			"Ethernet3": p("fortyGigE0/3", "28", "25000", "0", "4", false)}},
		{"dvs", "Ethernet0", "2x25G(2)+1x50G(2)", vlanChangeDB{
			"Ethernet0": p("fortyGigE0/0", "25", "25000", "0", "1", false),
			"Ethernet1": p("fortyGigE0/1", "26", "25000", "0", "2", false),
			"Ethernet2": p("fortyGigE0/2", "27,28", "50000", "0", "3", false)}},
		{"dvs", "Ethernet8", "1x50G(2)+2x25G(2)", vlanChangeDB{
			"Ethernet8":  p("fortyGigE0/8", "33,34", "50000", "2", "1", false),
			"Ethernet10": p("fortyGigE0/10", "35", "25000", "2", "2", false),
			"Ethernet11": p("fortyGigE0/11", "36", "25000", "2", "3", false)}},
		{"msn2700", "Ethernet4", "1x100G[50G,40G,25G,10G]", vlanChangeDB{"Ethernet4": p("etp2", "4,5,6,7", "100000", "2", "0", false)}},
		{"msn2700", "Ethernet4", "2x50G[25G,10G]", vlanChangeDB{
			"Ethernet4": p("etp2a", "4,5", "50000", "2", "1", false),
			"Ethernet6": p("etp2b", "6,7", "50000", "2", "2", false)}},
		{"z9332", "Ethernet0", "1x400G", vlanChangeDB{"Ethernet0": p("etp1", "33,34,35,36,37,38,39,40", "400000", "1", "0", true)}},
		{"z9332", "Ethernet0", "2x200G[100G,40G]", vlanChangeDB{
			"Ethernet0": p("etp1a", "33,34,35,36", "200000", "1", "1", true),
			"Ethernet4": p("etp1b", "37,38,39,40", "200000", "1", "2", true)}},
		{"z9332", "Ethernet0", "4x100G[50G]", vlanChangeDB{
			"Ethernet0": p("etp1a", "33,34", "100000", "1", "1", true),
			"Ethernet2": p("etp1b", "35,36", "100000", "1", "2", true),
			"Ethernet4": p("etp1c", "37,38", "100000", "1", "3", true),
			"Ethernet6": p("etp1d", "39,40", "100000", "1", "4", true)}},
		// The CLI accepts a mode on part of the lanes; get_child_ports
		// computes it, the agent does not offer it.
		{"z9332", "Ethernet0", "1x100G(4)", vlanChangeDB{"Ethernet0": p("etp1", "33,34,35,36", "100000", "1", "0", false)}},
		{"z9332", "Ethernet256", "1x10G", vlanChangeDB{"Ethernet256": p("etp33", "257", "10000", "33", "0", false)}},
	} {
		t.Run(tc.fixture+"/"+tc.port+"/"+tc.mode, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("testdata", "breakout", tc.fixture, "platform.json"))
			if err != nil {
				t.Fatal(err)
			}
			port, err := parseBreakoutPlatformJSON(data, tc.port)
			if err != nil {
				t.Fatal(err)
			}
			got, err := breakoutChildPorts(tc.port, tc.mode, port)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got  %v\nwant %v", got, tc.want)
			}
		})
	}
}

func TestBreakoutPlatformFromDeviceRoot(t *testing.T) {
	for _, tc := range []struct {
		fixture, port, defaultMode string
		modes                      []string
	}{
		{"dvs", "Ethernet0", "1x100G[40G]", []string{"1x100G[40G]", "1x50G(2)+2x25G(2)", "2x25G(2)+1x50G(2)", "2x50G", "4x25G[10G]"}},
		{"dvs", "Ethernet8", "1x100G[40G]", []string{"1x100G[40G]", "1x50G(2)+2x25G(2)", "2x25G(2)+1x50G(2)", "2x50G"}},
		{"msn2700", "Ethernet0", "1x100G[50G,40G,25G,10G]", []string{"1x100G[50G,40G,25G,10G]", "2x50G[25G,10G]"}},
		{"z9332", "Ethernet0", "1x400G", []string{"1x400G", "2x200G[100G,40G]", "4x100G[50G]"}},
		{"z9332", "Ethernet256", "1x10G", []string{"1x10G"}},
	} {
		t.Run(tc.fixture+"/"+tc.port, func(t *testing.T) {
			ids := breakoutTestPlatforms[tc.fixture]
			m := &SonicAgent{breakoutDeviceRoot: breakoutTestDeviceRoot(t, tc.fixture)}
			p, err := m.nativeBreakoutPlatform(t.Context(), tc.port, map[string]string{"platform": ids[0], "hwsku": ids[1]})
			if err != nil {
				t.Fatal(err)
			}
			var modes []string
			for mode := range p.Modes {
				modes = append(modes, mode)
			}
			slices.Sort(modes)
			if p.DefaultMode != tc.defaultMode || !reflect.DeepEqual(modes, tc.modes) || !reflect.DeepEqual(p.Modes, p.NativeModes) {
				t.Fatalf("platform: default %s modes %v", p.DefaultMode, modes)
			}
		})
	}
}

func TestBreakoutPlatformFilesRefused(t *testing.T) {
	ids := breakoutTestPlatforms["dvs"]
	meta := map[string]string{"platform": ids[0], "hwsku": ids[1]}
	for _, tc := range []struct {
		name, want string
		change     func(root string, meta map[string]string)
	}{
		{"no hwsku.json", "no hwsku.json", func(root string, _ map[string]string) {
			_ = os.Remove(filepath.Join(root, ids[0], ids[1], "hwsku.json"))
		}},
		{"no platform.json", "no platform.json", func(root string, _ map[string]string) {
			_ = os.Remove(filepath.Join(root, ids[0], "platform.json"))
		}},
		{"path metadata", "invalid platform/HwSKU", func(_ string, meta map[string]string) { meta["platform"] = "../escape" }},
		{"multi-ASIC", "single-ASIC", func(_ string, meta map[string]string) { meta["asic_name"] = "asic0" }},
		{"symlink out of the device tree", "platform.json", func(root string, _ map[string]string) {
			outside := filepath.Join(filepath.Dir(root), "outside.json")
			data, _ := os.ReadFile(filepath.Join(root, ids[0], "platform.json"))
			_ = os.WriteFile(outside, data, 0644)
			_ = os.Remove(filepath.Join(root, ids[0], "platform.json"))
			_ = os.Symlink(outside, filepath.Join(root, ids[0], "platform.json"))
		}},
		{"not a parent", "not a breakout parent", func(_ string, _ map[string]string) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := breakoutTestDeviceRoot(t, "dvs")
			md := map[string]string{}
			for k, v := range meta {
				md[k] = v
			}
			tc.change(root, md)
			port := "Ethernet0"
			if tc.name == "not a parent" {
				port = "Ethernet1"
			}
			m := &SonicAgent{breakoutDeviceRoot: root}
			if _, err := m.nativeBreakoutPlatform(t.Context(), port, md); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
		})
	}
}
