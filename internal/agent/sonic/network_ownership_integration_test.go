//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// TestDeleteNetworkClaimKeepsAdoptedAndForeignFields: a record that adopted
// a pre-existing equal field owns nothing there, so its delete removes
// nothing but the record; foreign fields and keys stay.
func TestDeleteNetworkClaimKeepsAdoptedAndForeignFields(t *testing.T) {
	m, db, req, _ := networkEngineFixture(t)
	ctx := t.Context()
	for key, fields := range map[string]map[string]string{"VRF|VrfTest": {"NULL": "NULL", "foreign": "kept"}, "VRF|VrfForeign": {"NULL": "NULL"}} {
		if err := db.HSet(ctx, key, fields).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if _, st := m.EnsureNetworkResource(ctx, req); st != nil {
		t.Fatal(st)
	}
	claims, err := m.NetworkClaims(ctx)
	if err != nil || !claims["VRF/uid-1"] || len(claims) != 1 {
		t.Fatalf("claims %v %v", claims, err)
	}
	planned, err := m.NetworkPlannedKeys(ctx, req)
	if err != nil || strings.Join(planned["VRF|VrfTest"], ",") != "NULL" {
		t.Fatalf("planned %v %v", planned, err)
	}
	if err := m.DeleteNetworkClaim(ctx, "VRF", "uid-1"); err != nil {
		t.Fatal(err)
	}
	if v := db.HGetAll(ctx, "VRF|VrfTest").Val(); v["NULL"] != "NULL" || v["foreign"] != "kept" {
		t.Fatalf("adopted or foreign field deleted: %v", v)
	}
	if db.Exists(ctx, "VRF|VrfForeign").Val() != 1 {
		t.Fatal("foreign key deleted")
	}
	if claims, err := m.NetworkClaims(ctx); err != nil || len(claims) != 0 {
		t.Fatalf("record kept: %v %v", claims, err)
	}
}

func TestDeleteNetworkClaimRemovesKeysItCreated(t *testing.T) {
	m, db, req, _ := networkEngineFixture(t)
	if err := db.HSet(t.Context(), "VRF|VrfForeign", "NULL", "NULL").Err(); err != nil {
		t.Fatal(err)
	}
	if _, st := m.EnsureNetworkResource(t.Context(), req); st != nil {
		t.Fatal(st)
	}
	// Another owner's claim deletes nothing.
	if err := m.DeleteNetworkClaim(t.Context(), "VRF", "uid-other"); err != nil || db.Exists(t.Context(), "VRF|VrfTest").Val() != 1 {
		t.Fatalf("deleted for another owner: %v", err)
	}
	if err := m.DeleteNetworkClaim(t.Context(), "VRF", "uid-1"); err != nil {
		t.Fatal(err)
	}
	if db.Exists(t.Context(), "VRF|VrfTest").Val() != 0 {
		t.Fatal("created key not deleted")
	}
	if db.Exists(t.Context(), "VRF|VrfForeign").Val() != 1 {
		t.Fatal("foreign key deleted")
	}
}

func TestDeleteNetworkClaimBlocks(t *testing.T) {
	for _, tt := range []struct {
		name   string
		kind   string
		setup  func(t *testing.T, m *SonicAgent)
		reason string
	}{
		{"drifted owned field", "VRF", func(t *testing.T, m *SonicAgent) {
			if err := m.clientPool["CONFIG_DB"].HSet(t.Context(), "VRF|VrfTest", "NULL", "changed").Err(); err != nil {
				t.Fatal(err)
			}
		}, "drifted"},
		{"still referenced", "VRF", func(t *testing.T, m *SonicAgent) {
			if err := m.clientPool["CONFIG_DB"].HSet(t.Context(), "INTERFACE|Ethernet4", "vrf_name", "VrfTest").Err(); err != nil {
				t.Fatal(err)
			}
		}, "still referenced by INTERFACE|Ethernet4"},
		{"kind not deleted by the switch", "BGP", func(*testing.T, *SonicAgent) {}, "not deleted by the switch"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, db, req, _ := networkEngineFixture(t)
			if tt.kind == "BGP" {
				req.Kind = "BGP"
				req.Spec = json.RawMessage(`{}`)
				m.planNetwork = func(_ vlanChangeDB, r *agent.NetworkRequest) (*networkPlan, error) {
					return &networkPlan{Identity: "BGP|default", Desired: vlanChangeDB{"BGP_GLOBALS|default": {"local_asn": "65000"}}}, nil
				}
			}
			if _, st := m.EnsureNetworkResource(t.Context(), req); st != nil {
				t.Fatal(st)
			}
			tt.setup(t, m)
			before, _, err := m.vlanChangeSnapshot(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			err = m.DeleteNetworkClaim(t.Context(), tt.kind, "uid-1")
			if !IsDeleteBlocked(err) || !strings.Contains(err.Error(), tt.reason) {
				t.Fatalf("err = %v, want blocked: %s", err, tt.reason)
			}
			after, _, err := m.vlanChangeSnapshot(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, after) || db.DBSize(t.Context()).Val() != int64(len(before)) {
				t.Fatal("blocked delete wrote")
			}
			if claims, err := m.NetworkClaims(t.Context()); err != nil || !claims[tt.kind+"/uid-1"] {
				t.Fatalf("blocked delete dropped the record: %v %v", claims, err)
			}
		})
	}
}

// A rollback of the transaction that deleted a claim restores its fields and
// its record; foreign fields stay as they are.
func TestDeleteNetworkClaimIsRestoredByTheNetworkGroup(t *testing.T) {
	m, db, req, saves := networkEngineFixture(t)
	withSavedFile(m, saves)
	ctx := t.Context()
	if _, st := m.EnsureNetworkResource(ctx, req); st != nil {
		t.Fatal(st)
	}
	if err := db.HSet(ctx, "FOREIGN|x", "a", "1").Err(); err != nil {
		t.Fatal(err)
	}
	group, err := m.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := group.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteNetworkClaim(ctx, "VRF", "uid-1"); err != nil {
		t.Fatal(err)
	}
	if db.Exists(ctx, "VRF|VrfTest").Val() != 0 {
		t.Fatal("not deleted")
	}
	if err := db.HSet(ctx, "FOREIGN|x", "a", "2").Err(); err != nil {
		t.Fatal(err)
	}
	if err := group.Restore(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	if db.HGet(ctx, "VRF|VrfTest", "NULL").Val() != "NULL" {
		t.Fatal("deleted field not restored")
	}
	if db.HGet(ctx, "FOREIGN|x", "a").Val() != "2" {
		t.Fatal("foreign field touched by the restore")
	}
	if claims, err := m.NetworkClaims(ctx); err != nil || !claims["VRF/uid-1"] {
		t.Fatalf("record not restored: %v %v", claims, err)
	}
}
