//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// networkVLANDeleteRequest is networkVLANRequest with deletionPolicy Delete.
func networkVLANDeleteRequest(id uint32, members ...string) *agent.NetworkRequest {
	r := networkVLANRequest(id, "Owned", members...)
	var spec map[string]any
	_ = json.Unmarshal(r.Spec, &spec)
	spec["deletionPolicy"] = "Delete"
	r.Spec, _ = json.Marshal(spec)
	return r
}

// With deletionPolicy Delete, dropping the claim removes the members and the
// VLAN the operator added, and nothing else (#138).
func TestNetworkVLANClaimDeletionRemovesWhatItAdded(t *testing.T) {
	seed := vlanChangeDB{
		// A VLAN that was there before, with a member of somebody else.
		"VLAN|Vlan20":                  {"vlanid": "20"},
		"VLAN_MEMBER|Vlan20|Ethernet8": {"tagging_mode": "tagged"},
	}
	b, m, _ := networkVLANFixture(t, seed)
	ctx := txn.Within(t.Context())
	created := networkVLANDeleteRequest(10, "Ethernet0=untagged", "Ethernet4=tagged")
	adopted := networkVLANDeleteRequest(20, "Ethernet4=tagged", "Ethernet8=tagged")
	for _, r := range []*agent.NetworkRequest{created, adopted} {
		if err := networkVLANEnsure(ctx, m, r); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []*agent.NetworkRequest{created, adopted} {
		if err := m.DeleteNetworkClaim(ctx, networkKindVLAN, r.OwnerID); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{"VLAN|Vlan10", "VLAN_MEMBER|Vlan10|Ethernet0", "VLAN_MEMBER|Vlan10|Ethernet4", "VLAN_MEMBER|Vlan20|Ethernet4"} {
		if len(b.row(t, key)) != 0 {
			t.Errorf("%s, which the operator added, is still there", key)
		}
	}
	if b.row(t, "VLAN|Vlan20")["vlanid"] != "20" || b.row(t, "VLAN_MEMBER|Vlan20|Ethernet8")["tagging_mode"] != "tagged" {
		t.Error("a VLAN or member that was there before was removed")
	}
	if claims, err := m.NetworkClaims(t.Context()); err != nil || len(claims) != 0 {
		t.Fatalf("records left: %v %v", claims, err)
	}
}

// The VLAN stays when anything else still has a part in it.
func TestNetworkVLANClaimDeletionKeepsAVLANInUse(t *testing.T) {
	for name, tt := range map[string]struct {
		foreign   vlanChangeDB
		changed   map[string][2]string // key → field, value set after the write
		gone      []string
		remaining []string
	}{
		"another member": {
			foreign:   vlanChangeDB{"VLAN_MEMBER|Vlan10|Ethernet8": {"tagging_mode": "tagged"}},
			gone:      []string{"VLAN_MEMBER|Vlan10|Ethernet0"},
			remaining: []string{"VLAN|Vlan10", "VLAN_MEMBER|Vlan10|Ethernet8"},
		},
		"a member whose mode somebody changed": {
			changed:   map[string][2]string{"VLAN_MEMBER|Vlan10|Ethernet0": {"tagging_mode", "tagged"}},
			remaining: []string{"VLAN|Vlan10", "VLAN_MEMBER|Vlan10|Ethernet0"},
		},
		"a VLAN interface": {
			foreign:   vlanChangeDB{"VLAN_INTERFACE|Vlan10": {"NULL": "NULL"}},
			gone:      []string{"VLAN_MEMBER|Vlan10|Ethernet0"},
			remaining: []string{"VLAN|Vlan10", "VLAN_INTERFACE|Vlan10"},
		},
		"an L2VNI mapping": {
			foreign:   vlanChangeDB{"VXLAN_TUNNEL_MAP|vtep|map_1010_Vlan10": {"vlan": "Vlan10", "vni": "1010"}},
			gone:      []string{"VLAN_MEMBER|Vlan10|Ethernet0"},
			remaining: []string{"VLAN|Vlan10"},
		},
		"a field of somebody else": {
			changed:   map[string][2]string{"VLAN|Vlan10": {"mtu", "9100"}},
			gone:      []string{"VLAN_MEMBER|Vlan10|Ethernet0"},
			remaining: []string{"VLAN|Vlan10"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, m, _ := networkVLANFixture(t, nil)
			ctx := txn.Within(t.Context())
			r := networkVLANDeleteRequest(10, "Ethernet0=untagged")
			if err := networkVLANEnsure(ctx, m, r); err != nil {
				t.Fatal(err)
			}
			for key, fields := range tt.foreign {
				if err := b.db.HSet(ctx, key, fields).Err(); err != nil {
					t.Fatal(err)
				}
			}
			for key, fv := range tt.changed {
				if err := b.db.HSet(ctx, key, fv[0], fv[1]).Err(); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.DeleteNetworkClaim(ctx, networkKindVLAN, r.OwnerID); err != nil {
				t.Fatal(err)
			}
			for _, key := range tt.gone {
				if len(b.row(t, key)) != 0 {
					t.Errorf("%s is still there", key)
				}
			}
			for _, key := range tt.remaining {
				if len(b.row(t, key)) == 0 {
					t.Errorf("%s was removed", key)
				}
			}
		})
	}
}

// A rollback of the transaction that deleted the VLAN puts it back.
func TestNetworkVLANClaimDeletionIsRestoredByTheNetworkGroup(t *testing.T) {
	b, m, _ := networkVLANFixture(t, nil)
	ctx := txn.Within(t.Context())
	r := networkVLANDeleteRequest(10, "Ethernet0=untagged")
	if err := networkVLANEnsure(ctx, m, r); err != nil {
		t.Fatal(err)
	}
	if err := b.save(t.Context()); err != nil {
		t.Fatal(err)
	}
	group, err := m.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := group.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteNetworkClaim(ctx, networkKindVLAN, r.OwnerID); err != nil {
		t.Fatal(err)
	}
	if len(b.row(t, "VLAN|Vlan10")) != 0 {
		t.Fatal("not deleted")
	}
	if err := group.Restore(t.Context(), snapshot); err != nil {
		t.Fatal(err)
	}
	if b.row(t, "VLAN|Vlan10")["vlanid"] != "10" || b.row(t, "VLAN_MEMBER|Vlan10|Ethernet0")["tagging_mode"] != "untagged" {
		t.Fatal("the VLAN was not restored")
	}
	if claims, err := m.NetworkClaims(t.Context()); err != nil || !claims["VLAN/"+r.OwnerID] {
		t.Fatalf("record not restored: %v %v", claims, err)
	}
}

// The VLAN is deleted only after SONiC took its members out.
func TestNetworkVLANClaimDeletionWaitsForTheMembers(t *testing.T) {
	wait := networkVLANMoveWait
	networkVLANMoveWait = 300 * time.Millisecond
	t.Cleanup(func() { networkVLANMoveWait = wait })
	b, m, appl := networkVLANFixture(t, nil)
	ctx := txn.Within(t.Context())
	r := networkVLANDeleteRequest(10, "Ethernet0=untagged")
	if err := networkVLANEnsure(ctx, m, r); err != nil {
		t.Fatal(err)
	}
	if err := appl.HSet(ctx, "VLAN_TABLE:Vlan10", "admin_status", "up").Err(); err != nil {
		t.Fatal(err)
	}
	if err := appl.HSet(ctx, "VLAN_MEMBER_TABLE:Vlan10:Ethernet0", "tagging_mode", "untagged").Err(); err != nil {
		t.Fatal(err)
	}
	err := m.DeleteNetworkClaim(ctx, networkKindVLAN, r.OwnerID)
	if err == nil || !strings.Contains(err.Error(), "did not take Ethernet0 in Vlan10 out") {
		t.Fatalf("got %v", err)
	}
	if b.row(t, "VLAN|Vlan10")["vlanid"] != "10" {
		t.Fatal("the VLAN was deleted while SONiC still had its member")
	}
}

// Delete needs Owned: an Additive VLAN never removes anything.
func TestNetworkVLANDeletePolicyRequiresOwned(t *testing.T) {
	r := networkVLANRequest(10, "Additive")
	var spec map[string]any
	_ = json.Unmarshal(r.Spec, &spec)
	spec["deletionPolicy"] = "Delete"
	r.Spec, _ = json.Marshal(spec)
	if _, err := decodeNetworkVLAN(r); err == nil {
		t.Fatal("Additive with deletionPolicy Delete accepted")
	}
	if _, err := decodeNetworkVLAN(networkVLANDeleteRequest(10)); err != nil {
		t.Fatal(err)
	}
}

// A change of the deletion policy alone is written: the observation does
// not report the VLAN persisted while its record has another policy.
func TestNetworkVLANDeletePolicyChangeIsWritten(t *testing.T) {
	b, m, _ := networkVLANFixture(t, nil)
	ctx := txn.Within(t.Context())
	orphan := networkVLANRequest(10, "Owned", "Ethernet0=untagged")
	if err := networkVLANEnsure(ctx, m, orphan); err != nil {
		t.Fatal(err)
	}
	if err := b.save(t.Context()); err != nil {
		t.Fatal(err)
	}
	persisted := func(r *agent.NetworkRequest) bool {
		t.Helper()
		results, statuses := m.NetworkVLANs(t.Context(), []*agent.NetworkRequest{r}, false)
		if statuses[0] != nil {
			t.Fatal(statuses[0].Message)
		}
		return results[0].PersistenceVerified
	}
	remove := networkVLANDeleteRequest(10, "Ethernet0=untagged")
	if !persisted(orphan) || persisted(remove) {
		t.Fatal("the deletion policy is not part of the observation")
	}
	if err := networkVLANEnsure(ctx, m, remove); err != nil {
		t.Fatal(err)
	}
	if !persisted(remove) {
		t.Fatal("the new deletion policy is not recorded")
	}
	if err := m.DeleteNetworkClaim(ctx, networkKindVLAN, remove.OwnerID); err != nil {
		t.Fatal(err)
	}
	if len(b.row(t, "VLAN|Vlan10")) != 0 {
		t.Fatal("the VLAN stayed after its policy changed to Delete")
	}
}
