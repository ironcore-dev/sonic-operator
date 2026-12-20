//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/redis/go-redis/v9"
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

// A VLAN the operator created is deleted only when every row that names
// it, by name or by number, is a member the claim removes (#204): anything
// else fails closed. Nothing is written and the claim stays.
func TestNetworkVLANClaimDeletionFailsClosedOnReferences(t *testing.T) {
	for name, tt := range map[string]struct {
		foreign vlanChangeDB
		changed map[string][2]string // key → field, value set after the write
	}{
		"another member":                       {foreign: vlanChangeDB{"VLAN_MEMBER|Vlan10|Ethernet8": {"tagging_mode": "tagged"}}},
		"a member whose mode somebody changed": {changed: map[string][2]string{"VLAN_MEMBER|Vlan10|Ethernet0": {"tagging_mode", "tagged"}}},
		"a VLAN interface":                     {foreign: vlanChangeDB{"VLAN_INTERFACE|Vlan10": {"NULL": "NULL"}}},
		"an L2VNI mapping":                     {foreign: vlanChangeDB{"VXLAN_TUNNEL_MAP|vtep|map_1010_Vlan10": {"vlan": "Vlan10", "vni": "1010"}}},
		"a field of somebody else":             {changed: map[string][2]string{"VLAN|Vlan10": {"mtu", "9100"}}},
		"an MSTP instance listing the number":  {foreign: vlanChangeDB{"MSTP_INST|1": {"vlan@": "5,10,20", "bridge_priority": "32768"}}},
		"an MSTP instance with a range":        {foreign: vlanChangeDB{"MSTP_INST|2": {"vlan@": "1-200"}}},
		"an ACL rule matching the VLAN ID":     {foreign: vlanChangeDB{"ACL_RULE|DATAACL|RULE_1": {"VLAN_ID": "10", "PRIORITY": "9999", "PACKET_ACTION": "DROP"}}},
		"a vendor table naming it otherwise":   {foreign: vlanChangeDB{"VENDOR_L2|vlan-10": {"enabled": "true"}}},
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
			before := networkVLANDeleteState(t, m)
			err := m.DeleteNetworkClaim(ctx, networkKindVLAN, r.OwnerID)
			if !IsDeleteBlocked(err) {
				t.Fatalf("not blocked: %v", err)
			}
			if after := networkVLANDeleteState(t, m); !reflect.DeepEqual(before, after) {
				t.Fatalf("a blocked delete wrote:\nbefore %v\nafter  %v", before, after)
			}
			if claims, err := m.NetworkClaims(t.Context()); err != nil || !claims["VLAN/"+r.OwnerID] {
				t.Fatalf("the claim of a blocked delete was dropped: %v %v", claims, err)
			}
		})
	}
}

// networkVLANDeleteState is CONFIG_DB and the network journal.
func networkVLANDeleteState(t *testing.T, m *SonicAgent) [2]string {
	t.Helper()
	db, _, err := m.vlanChangeSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	j, err := m.lockNetworkJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	state, err := loadNetworkJournal(j)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(db)
	c, _ := json.Marshal(state)
	return [2]string{string(a), string(c)}
}

// A row that another claim of the operator owns does not block the delete:
// the VLAN stays for it, the members go, and so does the claim.
func TestNetworkVLANClaimDeletionKeepsAVLANTheOperatorStillUses(t *testing.T) {
	b, m, _ := networkVLANFixture(t, nil)
	ctx := txn.Within(t.Context())
	r := networkVLANDeleteRequest(10, "Ethernet0=untagged")
	if err := networkVLANEnsure(ctx, m, r); err != nil {
		t.Fatal(err)
	}
	l3 := vlanChangeDB{"VLAN_INTERFACE|Vlan10": {"NULL": "NULL"}}
	if err := b.db.HSet(ctx, "VLAN_INTERFACE|Vlan10", "NULL", "NULL").Err(); err != nil {
		t.Fatal(err)
	}
	j, err := m.lockNetworkJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	state, err := loadNetworkJournal(j)
	if err == nil {
		state.Records["L3Interface|Vlan10"] = &networkRecord{Kind: "L3Interface", OwnerID: "uid-l3", Fields: l3, Owned: l3, Fingerprint: state.Records["VLAN|10"].Fingerprint}
		err = storeNetworkJournal(j, state)
	}
	j.close()
	if err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteNetworkClaim(ctx, networkKindVLAN, r.OwnerID); err != nil {
		t.Fatal(err)
	}
	if len(b.row(t, "VLAN_MEMBER|Vlan10|Ethernet0")) != 0 {
		t.Error("the owned member stayed")
	}
	if b.row(t, "VLAN|Vlan10")["vlanid"] != "10" || len(b.row(t, "VLAN_INTERFACE|Vlan10")) == 0 {
		t.Error("a VLAN the operator still uses was deleted")
	}
	if claims, err := m.NetworkClaims(t.Context()); err != nil || claims["VLAN/"+r.OwnerID] || !claims["L3Interface/uid-l3"] {
		t.Fatalf("claims: %v %v", claims, err)
	}
}

// SONiC still holding a member that CONFIG_DB no longer lists means it has
// not caught up; the VLAN is not touched until it has (#204).
func TestNetworkVLANClaimDeletionChecksAPPLDBFirst(t *testing.T) {
	_, m, appl := networkVLANFixture(t, nil)
	ctx := txn.Within(t.Context())
	r := networkVLANDeleteRequest(10, "Ethernet0=untagged")
	if err := networkVLANEnsure(ctx, m, r); err != nil {
		t.Fatal(err)
	}
	for key, mode := range map[string]string{"VLAN_MEMBER_TABLE:Vlan10:Ethernet0": "untagged", "VLAN_MEMBER_TABLE:Vlan10:Ethernet8": "tagged"} {
		if err := appl.HSet(ctx, key, "tagging_mode", mode).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if err := appl.HSet(ctx, "VLAN_TABLE:Vlan10", "admin_status", "up").Err(); err != nil {
		t.Fatal(err)
	}
	before := networkVLANDeleteState(t, m)
	if err := m.DeleteNetworkClaim(ctx, networkKindVLAN, r.OwnerID); !IsDeleteBlocked(err) {
		t.Fatalf("not blocked: %v", err)
	}
	if after := networkVLANDeleteState(t, m); !reflect.DeepEqual(before, after) {
		t.Fatal("a blocked delete wrote")
	}
}

// A reference that a writer outside the cooperating locks adds between the
// two steps fails the apply as NOT_READY; the next attempt sees it first
// and blocks without writing.
func TestNetworkVLANClaimDeletionRaceIsNotReady(t *testing.T) {
	b, m, _ := networkVLANFixture(t, nil)
	ctx := txn.Within(t.Context())
	r := networkVLANDeleteRequest(10, "Ethernet0=untagged")
	if err := networkVLANEnsure(ctx, m, r); err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(b.db.Options())
	t.Cleanup(func() { _ = client.Close() })
	var once sync.Once
	client.AddHook(&vlanRedisHook{after: func() error {
		if b.db.Exists(t.Context(), "VLAN_MEMBER|Vlan10|Ethernet0").Val() == 0 {
			once.Do(func() { b.db.HSet(t.Context(), "ACL_RULE|DATAACL|RULE_1", "VLAN_ID", "10") })
		}
		return nil
	}})
	m.clientPool["CONFIG_DB"] = client
	err := m.DeleteNetworkClaim(ctx, networkKindVLAN, r.OwnerID)
	if !errors.Is(err, txn.ErrNotReady) || IsDeleteBlocked(err) {
		t.Fatalf("got %v", err)
	}
	if b.row(t, "VLAN|Vlan10")["vlanid"] != "10" {
		t.Fatal("the VLAN was deleted under a new reference")
	}
}

// Taking the network locks past the apply time fails as NOT_READY, so the
// generation is applied again instead of being latched (#205).
func TestNetworkVLANClaimDeletionLockTimeoutIsNotReady(t *testing.T) {
	b, m, _ := networkVLANFixture(t, nil)
	ctx := txn.Within(t.Context())
	r := networkVLANDeleteRequest(10, "Ethernet0=untagged")
	if err := networkVLANEnsure(ctx, m, r); err != nil {
		t.Fatal(err)
	}
	m.configMutex.Lock()
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	err := m.DeleteNetworkClaim(short, networkKindVLAN, r.OwnerID)
	cancel()
	m.configMutex.Unlock()
	// deleteClaims wraps it like this.
	if err := fmt.Errorf("delete VLAN/%s: %w", r.OwnerID, err); !errors.Is(err, txn.ErrNotReady) {
		t.Fatalf("a lock timeout is not NOT_READY: %v", err)
	}
	if b.row(t, "VLAN|Vlan10")["vlanid"] != "10" {
		t.Fatal("written")
	}
	// Retried once the lock is free.
	if err := m.DeleteNetworkClaim(ctx, networkKindVLAN, r.OwnerID); err != nil {
		t.Fatal(err)
	}
	if len(b.row(t, "VLAN|Vlan10")) != 0 {
		t.Fatal("not deleted on the retry")
	}
}

// A VLAN and member that the operator created, that an admin deleted and
// created again, are the admin's: once the agent has seen them missing they
// are no longer owned, and the delete leaves them (#204).
func TestNetworkVLANClaimDeletionLeavesAVLANAnAdminRecreated(t *testing.T) {
	b, m, _ := networkVLANFixture(t, nil)
	ctx := txn.Within(t.Context())
	r := networkVLANDeleteRequest(10, "Ethernet0=untagged")
	if err := networkVLANEnsure(ctx, m, r); err != nil {
		t.Fatal(err)
	}
	if err := b.db.Del(ctx, "VLAN_MEMBER|Vlan10|Ethernet0", "VLAN|Vlan10").Err(); err != nil {
		t.Fatal(err)
	}
	// The agent observes the switch, as it does between generations.
	if _, statuses := m.NetworkVLANs(t.Context(), []*agent.NetworkRequest{r}, false); statuses[0] != nil {
		t.Fatal(statuses[0].Message)
	}
	if err := b.db.HSet(ctx, "VLAN|Vlan10", "vlanid", "10").Err(); err != nil {
		t.Fatal(err)
	}
	if err := b.db.HSet(ctx, "VLAN_MEMBER|Vlan10|Ethernet0", "tagging_mode", "untagged").Err(); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteNetworkClaim(ctx, networkKindVLAN, r.OwnerID); err != nil {
		t.Fatal(err)
	}
	if b.row(t, "VLAN|Vlan10")["vlanid"] != "10" || b.row(t, "VLAN_MEMBER|Vlan10|Ethernet0")["tagging_mode"] != "untagged" {
		t.Fatal("the admin's VLAN was deleted")
	}
	if claims, err := m.NetworkClaims(t.Context()); err != nil || claims["VLAN/"+r.OwnerID] {
		t.Fatalf("claims: %v %v", claims, err)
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
	metered, meter := txn.WithWaitMeter(ctx)
	err := m.DeleteNetworkClaim(metered, networkKindVLAN, r.OwnerID)
	if err == nil || !strings.Contains(err.Error(), "did not take Ethernet0 in Vlan10 out") {
		t.Fatalf("got %v", err)
	}
	// The switch's own work: NOT_READY, not latched, and not metered as
	// waiting for other writers (#205).
	if !errors.Is(err, txn.ErrNotReady) || IsDeleteBlocked(err) {
		t.Fatalf("a slow member removal is not NOT_READY: %v", err)
	}
	if meter.Waited() >= networkVLANMoveWait {
		t.Fatalf("the wait for SONiC was metered: %s", meter.Waited())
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
