// SPDX-License-Identifier: Apache-2.0

package ceiling

import (
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	for _, tt := range []struct {
		in, want, err string
	}{
		{in: "observe-only", want: "observe-only"},
		{in: " network , base ", want: "base,network"},
		{in: "network,traffic-policy,redundancy,frr-migration", want: "network,traffic-policy,redundancy,frr-migration"},
		{in: "base,network,traffic-policy,redundancy,frr-migration,authoritative-vlans,breakout,host,artifacts", want: "base,network,traffic-policy,redundancy,frr-migration,authoritative-vlans,breakout,host,artifacts"},
		{in: "", err: "empty"},
		{in: "network,observe-only", err: "cannot be combined"},
		{in: "networks", err: "unknown"},
		{in: "network,network", err: "duplicate"},
		{in: "traffic-policy", err: "requires"},
		{in: "redundancy,base", err: "requires"},
		{in: "frr-migration", err: "requires"},
		{in: "network,", err: "unknown"},
	} {
		t.Run(tt.in, func(t *testing.T) {
			c, err := Parse(tt.in)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("Parse(%q) = %v, %v; want error containing %q", tt.in, c, err, tt.err)
				}
				return
			}
			if err != nil || c.String() != tt.want {
				t.Fatalf("Parse(%q) = %q, %v; want %q", tt.in, c, err, tt.want)
			}
		})
	}
}

// Every combination of the deprecated flags maps onto a ceiling that permits
// exactly what the flags permitted before.
func TestFromLegacyPermitsExactlyWhatTheFlagsDid(t *testing.T) {
	for mask := range 1 << 9 {
		bit := func(i int) bool { return mask&(1<<i) != 0 }
		l := Legacy{ReadOnly: bit(0), AuthoritativeVLANs: bit(1), Breakout: bit(2), Network: bit(3), FRRMigration: bit(4), TrafficPolicy: bit(5), Redundancy: bit(6), Host: bit(7), Artifacts: bit(8)}
		c := FromLegacy(l)
		writable := !l.ReadOnly
		// The gates as server.go, host.go and artifact.go applied them.
		want := map[Group]bool{
			Base:               writable,
			Network:            writable && l.Network,
			TrafficPolicy:      writable && l.Network && l.TrafficPolicy,
			Redundancy:         writable && l.Network && l.Redundancy,
			FRRMigration:       writable && l.Network && l.FRRMigration,
			AuthoritativeVLANs: writable && l.AuthoritativeVLANs,
			Breakout:           writable && l.Breakout,
			Host:               writable && l.Host,
			Artifacts:          writable && l.Artifacts,
		}
		for g, w := range want {
			if c.Allows(g) != w {
				t.Fatalf("%+v: Allows(%s) = %t, want %t", l, g, c.Allows(g), w)
			}
		}
		if c.ObserveOnly() != l.ReadOnly {
			t.Fatalf("%+v: ObserveOnly = %t", l, c.ObserveOnly())
		}
		// The rendered ceiling is accepted by Parse and means the same.
		parsed, err := Parse(c.String())
		if err != nil || !parsed.Equal(c) {
			t.Fatalf("%+v: round trip of %q: %v %v", l, c, parsed, err)
		}
	}
}

func TestResolveNeverWidensTheDeprecatedFlags(t *testing.T) {
	all := "base,network,traffic-policy,redundancy,frr-migration,authoritative-vlans,breakout,host,artifacts"
	for _, tt := range []struct {
		name       string
		value      string
		ceilingSet bool
		legacy     Legacy
		legacySet  bool
		want       string
		warn       bool
	}{
		{name: "defaults", legacy: Legacy{ReadOnly: true}, want: "observe-only"},
		{name: "legacy only", legacy: Legacy{Network: true, TrafficPolicy: true}, legacySet: true, want: "base,network,traffic-policy"},
		{name: "ceiling only", value: "network,redundancy", ceilingSet: true, legacy: Legacy{ReadOnly: true}, want: "network,redundancy"},
		{name: "ceiling wider than legacy", value: all, ceilingSet: true, legacy: Legacy{ReadOnly: true}, legacySet: true, want: "observe-only", warn: true},
		{name: "ceiling wider than legacy network", value: all, ceilingSet: true, legacy: Legacy{Network: true}, legacySet: true, want: "base,network", warn: true},
		{name: "ceiling narrower than legacy", value: "observe-only", ceilingSet: true, legacy: Legacy{Network: true, Breakout: true}, legacySet: true, want: "observe-only", warn: true},
		{name: "equal", value: "base,breakout", ceilingSet: true, legacy: Legacy{Breakout: true}, legacySet: true, want: "base,breakout"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, warning, err := Resolve(tt.value, tt.ceilingSet, tt.legacy, tt.legacySet)
			if err != nil || c.String() != tt.want || (warning != "") != tt.warn {
				t.Fatalf("Resolve = %q, %q, %v; want %q, warning %t", c, warning, err, tt.want, tt.warn)
			}
			if tt.legacySet {
				legacy := FromLegacy(tt.legacy)
				for _, g := range All {
					if c.Allows(g) && !legacy.Allows(g) {
						t.Fatalf("ceiling permits %s, which the deprecated flags did not", g)
					}
				}
			}
		})
	}
	if _, _, err := Resolve("bogus", true, Legacy{}, false); err == nil {
		t.Fatal("invalid ceiling accepted")
	}
}

func TestNetworkKindGroups(t *testing.T) {
	c, err := Parse("network")
	if err != nil {
		t.Fatal(err)
	}
	for kind, want := range map[string]bool{"VRF": true, "BGPPeer": true, "ACLPolicy": false, "VXLANTunnel": false, "FRRMigration": false} {
		if c.AllowsNetworkKind(kind) != want {
			t.Errorf("AllowsNetworkKind(%s) = %t", kind, !want)
		}
	}
	if (Ceiling{}).AllowsNetworkKind("VRF") {
		t.Error("observe-only permits a network kind")
	}
}

// Reboot is permitted only by naming it in --write-ceiling: no deprecated flag
// and no other group implies it, and it opens no configuration write path.
func TestRebootGroup(t *testing.T) {
	c, err := Parse("reboot")
	if err != nil || !c.Allows(Reboot) || !c.ObserveOnly() || c.String() != "reboot" {
		t.Fatalf("Parse(reboot) = %q, %v; observe-only %v", c, err, c.ObserveOnly())
	}
	all := FromLegacy(Legacy{AuthoritativeVLANs: true, Breakout: true, Network: true, FRRMigration: true, TrafficPolicy: true, Redundancy: true, Host: true, Artifacts: true})
	if all.Allows(Reboot) {
		t.Fatal("the deprecated flags permit reboot")
	}
	c, err = Parse("base,network,host")
	if err != nil || c.Allows(Reboot) {
		t.Fatalf("Parse(base,network,host) permits reboot: %v", err)
	}
	if (Ceiling{}).Allows(Reboot) {
		t.Fatal("observe-only permits reboot")
	}
}
