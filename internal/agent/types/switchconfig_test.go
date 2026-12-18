// SPDX-License-Identifier: Apache-2.0

package types

import (
	"encoding/json"
	"testing"
)

func TestValidateSwitchConfigDelivery(t *testing.T) {
	t.Parallel()
	entry := func(source, kind, owner string) SwitchConfigEntry {
		return SwitchConfigEntry{Source: source, Network: &NetworkRequest{Kind: kind, OwnerID: owner, Spec: json.RawMessage(`{"name":"VrfA"}`)}}
	}
	valid := func() *SwitchConfigDelivery {
		return &SwitchConfigDelivery{SwitchConfigUID: "uid", Generation: 1, Entries: []SwitchConfigEntry{entry("VRF/a", "VRF", "a"), entry("BGP/b", "BGP", "b")}}
	}
	if err := ValidateSwitchConfigDelivery(valid()); err != nil {
		t.Fatal(err)
	}
	if err := ValidateSwitchConfigDelivery(&SwitchConfigDelivery{SwitchConfigUID: "uid", Generation: 1}); err != nil {
		t.Fatalf("an empty generation is valid: %v", err)
	}
	for name, mutate := range map[string]func(*SwitchConfigDelivery){
		"nil uid":          func(d *SwitchConfigDelivery) { d.SwitchConfigUID = "" },
		"zero generation":  func(d *SwitchConfigDelivery) { d.Generation = 0 },
		"empty source":     func(d *SwitchConfigDelivery) { d.Entries[0].Source = "" },
		"duplicate source": func(d *SwitchConfigDelivery) { d.Entries[1].Source = "VRF/a" },
		"duplicate owner":  func(d *SwitchConfigDelivery) { d.Entries[1] = entry("VRF/c", "VRF", "a") },
		"nil request":      func(d *SwitchConfigDelivery) { d.Entries[0].Network = nil },
		"unknown kind":     func(d *SwitchConfigDelivery) { d.Entries[0].Network.Kind = "Unknown" },
		"missing owner":    func(d *SwitchConfigDelivery) { d.Entries[0].Network.OwnerID = "" },
		"invalid spec":     func(d *SwitchConfigDelivery) { d.Entries[0].Network.Spec = json.RawMessage(`[]`) },
		"too many": func(d *SwitchConfigDelivery) {
			d.Entries = make([]SwitchConfigEntry, MaxSwitchConfigEntries+1)
		},
	} {
		d := valid()
		mutate(d)
		if err := ValidateSwitchConfigDelivery(d); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := ValidateSwitchConfigDelivery(nil); err == nil {
		t.Error("nil accepted")
	}
}

// A host entry carries the host request as a JSON object; the agent
// validates it with the host protocol's rules.
func TestValidateSwitchConfigDeliveryHostEntries(t *testing.T) {
	t.Parallel()
	host := func(kind, spec string) *SwitchConfigDelivery {
		return &SwitchConfigDelivery{SwitchConfigUID: "uid", Generation: 1, Entries: []SwitchConfigEntry{{Source: kind + "/a", Network: &NetworkRequest{Kind: kind, OwnerID: "o", Spec: json.RawMessage(spec)}}}}
	}
	for _, kind := range []string{"Management", "System"} {
		if !SwitchConfigDeliveredKind(kind) || !HostKind(kind) {
			t.Fatalf("%s is not a delivered host kind", kind)
		}
		if err := ValidateSwitchConfigDelivery(host(kind, `{"kind":"`+kind+`"}`)); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		for _, spec := range []string{`[]`, `"x"`, `{`} {
			if err := ValidateSwitchConfigDelivery(host(kind, spec)); err == nil {
				t.Fatalf("%s: spec %s accepted", kind, spec)
			}
		}
		d := host(kind, `{}`)
		d.Entries[0].Network.OwnerID = ""
		if err := ValidateSwitchConfigDelivery(d); err == nil {
			t.Fatalf("%s: missing owner accepted", kind)
		}
	}
	if HostKind("VRF") || HostKind("FRRMigration") {
		t.Fatal("a network kind is a host kind")
	}
}
