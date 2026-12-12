// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

func TestReclaimRefusal(t *testing.T) {
	const sw = "leaf1"
	subnet := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "web", UID: "subnet-uid"}}
	subnet.Status.VLANID = 1000
	members := []api.SwitchVLANMember{{InterfaceName: "Ethernet0", TaggingMode: "untagged"}, {InterfaceName: "Ethernet4", TaggingMode: "tagged"}}
	name := intentObjectName("subnet", "web", sw)
	subnet.Status.ReleasedVLANs = []api.SubnetReleasedVLAN{{Name: name, UID: "vlan-uid", Switch: sw, VLANID: 1000, Members: members}}
	released := func() *api.SwitchVLAN {
		return &api.SwitchVLAN{
			ObjectMeta: metav1.ObjectMeta{Name: name, UID: "vlan-uid", Annotations: map[string]string{IntentReleasedByAnnotation: "Subnet/web/subnet-uid"}},
			Spec: api.SwitchVLANSpec{SwitchRef: api.SwitchVLANReference{Name: sw}, VLANID: 1000, ManagementPolicy: api.VLANManagementPolicyObserve,
				Members: []api.SwitchVLANMember{members[1], members[0]}},
		}
	}
	if reason := reclaimRefusal(subnet, sw, released()); reason != "" {
		t.Fatalf("the Subnet's own, unchanged release is refused: %s", reason)
	}
	now := metav1.Now()
	for _, tc := range []struct {
		name   string
		change func(s *api.Subnet, v *api.SwitchVLAN)
		want   string
	}{
		{"annotation names another UID (a Subnet recreated under the same name)", func(_ *api.Subnet, v *api.SwitchVLAN) {
			v.Annotations[IntentReleasedByAnnotation] = "Subnet/web/other-uid"
		}, "does not name this Subnet"},
		{"annotation names another Subnet", func(_ *api.Subnet, v *api.SwitchVLAN) {
			v.Annotations[IntentReleasedByAnnotation] = "Subnet/db/subnet-uid"
		}, "does not name this Subnet"},
		{"no annotation", func(_ *api.Subnet, v *api.SwitchVLAN) { v.Annotations = nil }, "does not name this Subnet"},
		{"annotation forged on a foreign SwitchVLAN of the same name", func(_ *api.Subnet, v *api.SwitchVLAN) { v.UID = "foreign-uid" }, "records no release"},
		{"status records no release (lost or never released)", func(s *api.Subnet, _ *api.SwitchVLAN) { s.Status.ReleasedVLANs = nil }, "records no release"},
		{"different VLAN ID than the Subnet's", func(s *api.Subnet, _ *api.SwitchVLAN) { s.Status.VLANID = 1001 }, "is not the Subnet's VLAN"},
		{"different VLAN ID than released", func(_ *api.Subnet, v *api.SwitchVLAN) { v.Spec.VLANID = 1001 }, "is not the Subnet's VLAN"},
		{"another switch", func(_ *api.Subnet, v *api.SwitchVLAN) { v.Spec.SwitchRef.Name = "leaf2" }, "not on switch"},
		{"member added", func(_ *api.Subnet, v *api.SwitchVLAN) {
			v.Spec.Members = append(v.Spec.Members, api.SwitchVLANMember{InterfaceName: "Ethernet8", TaggingMode: "tagged"})
		}, "members were changed"},
		{"member removed", func(_ *api.Subnet, v *api.SwitchVLAN) { v.Spec.Members = v.Spec.Members[:1] }, "members were changed"},
		{"tagging mode changed", func(_ *api.Subnet, v *api.SwitchVLAN) { v.Spec.Members[0].TaggingMode = "untagged" }, "members were changed"},
		{"set to Manage", func(_ *api.Subnet, v *api.SwitchVLAN) { v.Spec.ManagementPolicy = api.VLANManagementPolicyManage }, "managementPolicy"},
		{"has a controller", func(_ *api.Subnet, v *api.SwitchVLAN) {
			v.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "x", UID: "y", Controller: ptrTo(true)}}
		}, "has a controller"},
		{"being deleted", func(_ *api.Subnet, v *api.SwitchVLAN) { v.DeletionTimestamp = &now }, "being deleted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, v := subnet.DeepCopy(), released()
			tc.change(s, v)
			if reason := reclaimRefusal(s, sw, v); !strings.Contains(reason, tc.want) {
				t.Fatalf("reason = %q, want it to contain %q", reason, tc.want)
			}
		})
	}
}
