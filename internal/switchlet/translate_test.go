// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// vlanSwitchConfig is what the manager's compiler writes for these
// SwitchVLANs (default reconcilePolicy) and one SwitchPortChannel:
//
//	VLAN 10: Ethernet8 untagged
//	VLAN 20: Ethernet0 tagged, PortChannel1 tagged
//	VLAN 21: Ethernet0 tagged, PortChannel1 untagged
//	VLAN 30: no members
//
// with the PORT keys observed and a VLAN key observed, as the compiler does
// for ports present only for their VLAN membership and for an Observe
// SwitchVLAN.
func vlanSwitchConfig() *api.SwitchConfig {
	untagged := func(id uint32) *uint32 { return &id }
	return &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "uid-1", Generation: 3}, Spec: api.SwitchConfigSpec{
		SchemaVersion: 1,
		Ports: []api.SwitchConfigPort{
			{Name: "Ethernet0", VLANs: &api.SwitchConfigVLANMembership{Tagged: []api.VLANRange{"20-21"}}},
			{Name: "Ethernet8", VLANs: &api.SwitchConfigVLANMembership{Untagged: untagged(10)}},
		},
		PortChannels: []api.SwitchConfigPortChannel{{Name: "PortChannel1", Members: []string{"Ethernet4"},
			VLANs: &api.SwitchConfigVLANMembership{Untagged: untagged(21), Tagged: []api.VLANRange{"20"}}}},
		VLANs: []api.SwitchConfigVLAN{{ID: 30}, {ID: 10}, {ID: 20}, {ID: 21}},
		Ownership: &api.SwitchConfigOwnership{Observed: []api.SwitchConfigObservedTable{
			{Table: "PORT", Keys: []api.OwnershipKey{"Ethernet0", "Ethernet8"}},
			{Table: "VLAN", Keys: []api.OwnershipKey{"Vlan99"}},
		}},
	}}
}

// pushVLANSpecs are the request specs the manager's push delivery sends for
// the SwitchVLANs of vlanSwitchConfig (controller.vlanNetworkRequest: a
// SwitchVLAN without reconcilePolicy is sent as Additive, without
// deletionPolicy, with its members in the order of the SwitchVLAN).
var pushVLANSpecs = map[string]string{
	"10": `{"vlanID":10,"reconcilePolicy":"Additive","members":[{"interfaceName":"Ethernet8","taggingMode":"untagged"}]}`,
	"20": `{"vlanID":20,"reconcilePolicy":"Additive","members":[{"interfaceName":"Ethernet0","taggingMode":"tagged"},{"interfaceName":"PortChannel1","taggingMode":"tagged"}]}`,
	"21": `{"vlanID":21,"reconcilePolicy":"Additive","members":[{"interfaceName":"Ethernet0","taggingMode":"tagged"},{"interfaceName":"PortChannel1","taggingMode":"untagged"}]}`,
	"30": `{"vlanID":30,"reconcilePolicy":"Additive","members":[]}`,
}

// For the same spec, each VLAN request is byte for byte the one the push
// delivery sends; only the owner differs (derived instead of the SwitchVLAN
// UID).
func TestTranslateVLANsMatchPushDelivery(t *testing.T) {
	d, err := Translate(vlanSwitchConfig(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range d.Entries {
		if e.Network.Kind != "VLAN" {
			continue
		}
		id := strings.TrimPrefix(e.Source, "VLAN/")
		got = append(got, id)
		if want := pushVLANSpecs[id]; string(e.Network.Spec) != want {
			t.Errorf("VLAN %s:\n got %s\nwant %s", id, e.Network.Spec, want)
		}
		if e.Network.OwnerID != OwnerID("VLAN", id) {
			t.Errorf("VLAN %s owner %s", id, e.Network.OwnerID)
		}
		if !slices.Contains(d.Ownership.Claims, agent.ClaimID("VLAN", e.Network.OwnerID)) {
			t.Errorf("VLAN %s is not claimed: %v", id, d.Ownership.Claims)
		}
	}
	if !slices.Equal(got, []string{"10", "20", "21", "30"}) {
		t.Fatalf("VLAN entries %v", got)
	}
	// VLAN is now derived, so its kind is not claimed as a whole any more;
	// kinds the switchlet still does not write stay claimed.
	if slices.Contains(d.Ownership.Claims, agent.KindClaim("VLAN")) || !slices.Contains(d.Ownership.Claims, agent.KindClaim("VLANVNI")) {
		t.Fatalf("claims %v", d.Ownership.Claims)
	}
	// The PortChannel entry comes first, as in the push delivery's order.
	if d.Entries[0].Network.Kind != "PortChannel" {
		t.Fatalf("first entry %s", d.Entries[0].Source)
	}
	// ownershipFieldShared: observed VLAN keys are not sent (delivered
	// kinds own fields of them), observed PORT keys are.
	var tables []string
	for _, o := range d.Ownership.Observed {
		tables = append(tables, o.Table)
	}
	if !slices.Equal(tables, []string{"PORT"}) {
		t.Fatalf("observed %v", tables)
	}
	// The derivation is stable.
	again, _ := Translate(vlanSwitchConfig(), 0, nil)
	a, _ := json.Marshal(d.Entries)
	b, _ := json.Marshal(again.Entries)
	if string(a) != string(b) {
		t.Fatal("the same spec must give the same entries")
	}
}

// The switchlet never sends Authoritative or Owned, nor a deletion policy:
// every VLAN entry is Additive and removes nothing.
func TestTranslateVLANsAreAdditive(t *testing.T) {
	d, err := Translate(vlanSwitchConfig(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range d.Entries {
		if e.Network.Kind != "VLAN" {
			continue
		}
		var spec map[string]any
		if err := json.Unmarshal(e.Network.Spec, &spec); err != nil {
			t.Fatal(err)
		}
		if spec["reconcilePolicy"] != string(api.VLANReconcilePolicyAdditive) {
			t.Fatalf("%s: reconcilePolicy %v", e.Source, spec["reconcilePolicy"])
		}
		if _, ok := spec["deletionPolicy"]; ok {
			t.Fatalf("%s: deletionPolicy sent", e.Source)
		}
	}
}

func TestTranslateVLANRefusals(t *testing.T) {
	vni := &api.SwitchConfigL2VNI{}
	unsupported := []struct {
		name string
		mod  func(*api.SwitchConfigSpec)
		part string
	}{
		{"l2vni", func(s *api.SwitchConfigSpec) { s.VLANs[0].L2VNI = vni }, "vlans[30].l2vni"},
		{"dhcpRelay", func(s *api.SwitchConfigSpec) { s.VLANs[1].DHCPRelay = &api.SwitchConfigDHCPRelay{} }, "vlans[10].dhcpRelay"},
		{"port admin state", func(s *api.SwitchConfigSpec) { s.Ports[0].AdminState = api.AdminStateUp }, "ports[Ethernet0]"},
		{"port mtu", func(s *api.SwitchConfigSpec) { mtu := uint32(9100); s.Ports[1].MTU = &mtu }, "ports[Ethernet8]"},
	}
	for _, tc := range unsupported {
		t.Run(tc.name, func(t *testing.T) {
			sc := vlanSwitchConfig()
			tc.mod(&sc.Spec)
			var u *UnsupportedError
			if _, err := Translate(sc, 0, nil); !errors.As(err, &u) || !slices.Contains(u.Parts, tc.part) {
				t.Fatalf("want %s refused: %v", tc.part, err)
			}
		})
	}
	invalid := []struct {
		name string
		mod  func(*api.SwitchConfigSpec)
	}{
		{"undeclared VLAN", func(s *api.SwitchConfigSpec) { s.Ports[0].VLANs.Tagged = []api.VLANRange{"20-22"} }},
		{"tagged and untagged", func(s *api.SwitchConfigSpec) { s.Ports[0].VLANs.Untagged = ptrTo(uint32(20)) }},
		{"descending range", func(s *api.SwitchConfigSpec) { s.Ports[0].VLANs.Tagged = []api.VLANRange{"21-20"} }},
		{"bad range", func(s *api.SwitchConfigSpec) { s.Ports[0].VLANs.Tagged = []api.VLANRange{"x"} }},
		{"duplicate VLAN", func(s *api.SwitchConfigSpec) { s.VLANs = append(s.VLANs, api.SwitchConfigVLAN{ID: 10}) }},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			sc := vlanSwitchConfig()
			tc.mod(&sc.Spec)
			_, err := Translate(sc, 0, nil)
			var u *UnsupportedError
			if err == nil || errors.As(err, &u) {
				t.Fatalf("want an invalid spec: %v", err)
			}
		})
	}
}

// A switch whose network journal holds VLAN records of the push delivery
// (owned by SwitchVLAN UIDs) is not taken over now that the switchlet
// writes VLANs.
func TestPushDeliveryClaimsIncludeVLANs(t *testing.T) {
	got := PushDeliveryClaims([]string{"VLAN/7b1d-uid", "VLAN/" + OwnerID("VLAN", "10"), "VLAN/*"})
	if !slices.Equal(got, []string{"VLAN/7b1d-uid"}) {
		t.Fatalf("%v", got)
	}
}
