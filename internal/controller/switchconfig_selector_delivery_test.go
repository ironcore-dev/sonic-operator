// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// The compiler reports the mappings that a mappingSelector selected into
// the generation, without those it left out of it, so that SwitchConfig
// delivery sends them (#147).
func TestSwitchConfigCompileReportsSelectedMappings(t *testing.T) {
	r := compileSwitchConfig(1, selectorFixture(3).sources, fixtureResolver)
	want := "[subnet-00 subnet-01 subnet-02]"
	for _, id := range []string{"EVPN/evpn", "EVPNPeer/spine-evpn"} {
		if got := fmt.Sprint(r.Outcomes[id].Mappings); got != want {
			t.Fatalf("%s selected %s, want %s", id, got, want)
		}
	}
	// One explicit mapping plus 16 selected ones overflow the peer: the
	// last one is left out of the generation, also for the EVPN object
	// that selected it before.
	r = compileSwitchConfig(1, selectorFixture(16).sources, fixtureResolver)
	for _, id := range []string{"EVPN/evpn", "EVPNPeer/spine-evpn"} {
		m := r.Outcomes[id].Mappings
		if len(m) != 15 || m[14] != "subnet-14" {
			t.Fatalf("%s selected %v", id, m)
		}
	}
}

// SwitchConfig delivery sends a SwitchEVPNPeer with a mappingSelector with
// the mappings the compiler selected, as explicit references the switch
// knows, and repeats the selection before the send. The per-kind write path
// still writes nothing for it (#147).
func TestSwitchConfigDeliveryResolvesTheSelectedMappings(t *testing.T) {
	obj, sw, _, c, r := networkFixture(t, "EVPNPeer", fmt.Sprintf(`{"role":"Leaf","address":"10.1.0.0","remoteASN":65000,"localAddress":"10.1.0.1","adminState":"Up","mappingSelector":{"matchLabels":{%q:"Subnet"}}}`, api.IntentKindLabel))
	manage := api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw.Name}, ManagementPolicy: api.NetworkManagementPolicyManage}
	for i, name := range []string{"subnet-a", "subnet-b"} {
		m := &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name), Generation: 1, Labels: map[string]string{api.IntentKindLabel: "Subnet"}},
			Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage, Tunnel: "vtep", VLANID: uint32(2000 + i), VNI: uint32(200000 + i),
				RouteDistinguisher: api.RouteIdentifier(fmt.Sprintf("10.255.0.1:%d", 2000+i)), ImportRouteTargets: []api.RouteIdentifier{"65000:2000"}, ExportRouteTargets: []api.RouteIdentifier{"65000:2000"}}}
		if err := c.Create(t.Context(), m); err != nil {
			t.Fatal(err)
		}
	}
	request, _, err := networkDesired("EVPNPeer", obj)
	if err != nil {
		t.Fatal(err)
	}
	// The per-kind write path.
	if _, err := r.resolveEVPNRequest(t.Context(), obj, sw, request); !errors.Is(err, errSelectorAwaitsCompiler) {
		t.Fatalf("the per-kind write path resolved a mappingSelector: %v", err)
	}
	// The delivery, with the compiler's selection.
	d := &SwitchConfigDelivery{Network: *r}
	nr := d.network("EVPNPeer")
	nr.evpnSelection = []string{"subnet-a", "subnet-b"}
	fresh, err := nr.resolveEVPNRequest(t.Context(), obj, sw, request)
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		MappingSelector json.RawMessage              `json:"mappingSelector"`
		MappingRefs     []api.NetworkSwitchReference `json:"mappingRefs"`
		Mappings        []struct{ Name string }      `json:"mappings"`
	}
	if err := json.Unmarshal(request.Spec, &spec); err != nil {
		t.Fatal(err)
	}
	if spec.MappingSelector != nil || fmt.Sprint(spec.MappingRefs) != "[{subnet-a} {subnet-b}]" || len(spec.Mappings) != 2 || spec.Mappings[0].Name != "subnet-a" || spec.Mappings[1].Name != "subnet-b" {
		t.Fatalf("request spec: %s", request.Spec)
	}
	if err := fresh(); err != nil {
		t.Fatalf("fresh selection: %v", err)
	}
	// A mapping that is no longer selected stops the send.
	m := &api.SwitchVLANVNI{}
	if err := c.Get(t.Context(), client.ObjectKey{Name: "subnet-b"}, m); err != nil {
		t.Fatal(err)
	}
	m.Labels = nil
	if err := c.Update(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if err := fresh(); err == nil {
		t.Fatal("a mapping that the selector no longer selects was sent")
	}
	// A selector that selects nothing of the generation is not sent.
	nr.evpnSelection = []string{}
	request, _, _ = networkDesired("EVPNPeer", obj)
	if _, err := nr.resolveEVPNRequest(t.Context(), obj, sw, request); err == nil {
		t.Fatal("an EVPN peer without any mapping was resolved")
	}
}

// With SwitchConfig delivery, the shared BGP neighbor check counts a
// mappingSelector as an explicit EVPN policy once it selects a verified
// Subnet mapping of the switch, as the compiler does (#147). The per-kind
// write path and a selector without such a mapping still keep the neighbor
// Down.
func TestSharedNeighborCountsASelectorThatSelectsAMapping(t *testing.T) {
	_, sw, _, c, r := networkFixture(t, "BGPPeer", `{"address":"10.1.0.0","remoteASN":65000,"localAddress":"10.1.0.1","addressFamilies":["ipv4Unicast"],"adminState":"Up"}`)
	manage := api.NetworkResourceSpec{SwitchRef: api.NetworkSwitchReference{Name: sw.Name}, ManagementPolicy: api.NetworkManagementPolicyManage}
	bgp := &api.SwitchBGPPeer{}
	if err := c.Get(t.Context(), client.ObjectKey{Name: "claim"}, bgp); err != nil {
		t.Fatal(err)
	}
	evpn := &api.SwitchEVPNPeer{ObjectMeta: metav1.ObjectMeta{Name: "spine-evpn", UID: "evpn-uid", Generation: 1}, Spec: api.SwitchEVPNPeerSpec{NetworkResourceSpec: manage, Role: "Leaf",
		Address: "10.1.0.0", RemoteASN: 65000, LocalAddress: "10.1.0.1", AdminState: api.AdminStateUp,
		MappingSelector: &metav1.LabelSelector{MatchLabels: map[string]string{api.IntentKindLabel: "Subnet"}}}}
	if err := c.Create(t.Context(), evpn); err != nil {
		t.Fatal(err)
	}
	aliases := map[string]bool{sw.Name: true}
	r.DeliverThroughSwitchConfig = true
	if err := r.checkEVPNNeighborClaims(t.Context(), bgp, aliases); err == nil {
		t.Fatal("a selector that selects no mapping counted as an EVPN policy")
	}
	subnet := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "web", UID: "subnet-uid"}}
	if err := c.Create(t.Context(), subnet); err != nil {
		t.Fatal(err)
	}
	m := &api.SwitchVLANVNI{ObjectMeta: metav1.ObjectMeta{Name: "web-leaf", UID: "vni-uid", Labels: map[string]string{api.IntentKindLabel: "Subnet"},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "Subnet", Name: "web", UID: "subnet-uid", Controller: ptrTo(true)}}},
		Spec: api.SwitchVLANVNISpec{NetworkResourceSpec: manage, Tunnel: "vtep", VLANID: 2000, VNI: 200000, RouteDistinguisher: "10.255.0.1:2000",
			ImportRouteTargets: []api.RouteIdentifier{"65000:200000"}, ExportRouteTargets: []api.RouteIdentifier{"65000:200000"}}}
	if err := c.Create(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	// The mapping is not yet a verified Subnet product.
	if err := r.checkEVPNNeighborClaims(t.Context(), bgp, aliases); err == nil {
		t.Fatal("a selector that selects only an unverified mapping counted as an EVPN policy")
	}
	subnet.Status.Switches = []string{sw.Name}
	subnet.Status.VLANID, subnet.Status.VNI, subnet.Status.RouteTarget = 2000, 200000, "65000:200000"
	subnet.Status.DeviceObjects = []api.IntentDeviceObject{{Kind: "SwitchVLANVNI", Name: "web-leaf", Switch: sw.Name, UID: "vni-uid"}}
	if err := c.Update(t.Context(), subnet); err != nil {
		t.Fatal(err)
	}
	if verified, err := verifySubnetMapping(t.Context(), c, sw.Name, m); err != nil || !verified {
		t.Fatalf("fixture: the mapping is not a verified Subnet product (%v)", err)
	}
	if err := r.checkEVPNNeighborClaims(t.Context(), bgp, aliases); err != nil {
		t.Fatalf("a selector that selects a verified mapping was refused: %v", err)
	}
	r.DeliverThroughSwitchConfig = false
	if err := r.checkEVPNNeighborClaims(t.Context(), bgp, aliases); err == nil {
		t.Fatal("the per-kind write path counted a selector as an EVPN policy")
	}
}
