// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

func readBreakoutJournalFile(t *testing.T, m *SonicAgent) breakoutRecord {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(m.breakoutJournalDir, "breakout.json"))
	if err != nil {
		t.Fatal(err)
	}
	var r breakoutRecord
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// withQoSDefaults gives every port the default PORT_QOS_MAP row, so that a
// transition removes and creates per-port defaults.
func withQoSDefaults(db *vlanChangeDB) {
	for _, port := range []string{"Ethernet0", "Ethernet4"} {
		(*db)["PORT_QOS_MAP|"+port] = map[string]string{"tc_to_queue_map": "AZURE"}
	}
}

// kubermatic-labs/sonic-operator#195 N1: a transition does not start unless
// every port it deletes has an OID; nothing is journaled or written.
func TestBreakoutRequiresEveryOID(t *testing.T) {
	m, db, calls, saves := breakoutFixture(t)
	before := cloneBreakoutDB(*db)
	m.breakoutOIDs = func(context.Context, []string) map[string]string { return map[string]string{} }
	got, status := m.ReconcilePortBreakout(t.Context(), splitRequest())
	if status == nil || got.Pending || !strings.Contains(status.Message, "has no OID for Ethernet0") || !strings.Contains(status.Message, "nothing was changed") {
		t.Fatalf("missing OID: %+v %+v", got, status)
	}
	if *calls != 0 || *saves != 0 || !reflect.DeepEqual(before, *db) {
		t.Fatal("a breakout without OIDs changed CONFIG_DB")
	}
	if _, err := os.Stat(filepath.Join(m.breakoutJournalDir, "breakout.json")); !os.IsNotExist(err) {
		t.Fatalf("a refused breakout was journaled: %v", err)
	}
	// Merge direction: one of four children without an OID.
	m2, _, calls2, _ := breakoutFixture(t)
	if _, s := m2.ReconcilePortBreakout(t.Context(), splitRequest()); s != nil {
		t.Fatal(s)
	}
	oids := m2.breakoutOIDs
	m2.breakoutOIDs = func(ctx context.Context, names []string) map[string]string {
		out := oids(ctx, names)
		delete(out, "Ethernet2")
		return out
	}
	merge := &agent.PortBreakoutRequest{Port: "Ethernet0", Mode: "1x100G[40G]", ChildAdminState: "up"}
	if _, s := m2.ReconcilePortBreakout(t.Context(), merge); s == nil || !strings.Contains(s.Message, "has no OID for Ethernet2") || *calls2 != 1 {
		t.Fatalf("merge without an OID: %+v calls=%d", s, *calls2)
	}
}

// kubermatic-labs/sonic-operator#195 N2: the rollback journals the OIDs of
// the new ports before its first write, and a rollback resumed after it
// deleted them waits for them, and for the reused name under both OIDs.
func TestBreakoutRollbackJournalsStaleOIDs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, db, _, saves := breakoutFixture(t)
		before := cloneBreakoutDB(*db)
		// The old Ethernet0 and the new ports have different OIDs.
		m.breakoutOIDs = func(_ context.Context, names []string) map[string]string {
			out := map[string]string{}
			for _, n := range names {
				lanes := (*db)["PORT|"+n]["lanes"]
				out[n] = "oid:0x" + strings.ReplaceAll(lanes, ",", "")
			}
			return out
		}
		m.verifyBreakoutRuntime = func(_ context.Context, _ *breakoutPlatform, target vlanChangeDB) error {
			if target["BREAKOUT_CFG|Ethernet0"]["brkout_mode"] == "4x25G[10G]" {
				return fmt.Errorf("not converged")
			}
			return nil
		}
		cas := m.breakoutCAS
		rollbackWrites := 0
		m.breakoutCAS = func(ctx context.Context, raw string, b, a vlanChangeDB) (bool, error) {
			if r := readBreakoutJournalFile(t, m); r.Phase == breakoutPhaseRollingBack {
				rollbackWrites++
				if rollbackWrites == 1 {
					want := map[string]string{"Ethernet0": "oid:0x49", "Ethernet1": "oid:0x50", "Ethernet2": "oid:0x51", "Ethernet3": "oid:0x52"}
					if !reflect.DeepEqual(r.RollbackOIDs, want) {
						t.Errorf("journal before the first rollback write: %v", r.RollbackOIDs)
					}
				}
			}
			return cas(ctx, raw, b, a)
		}
		// orchagent does not remove the new ports in time: the rollback stops
		// after deleting them, as after a crash there.
		m.breakoutRemoved = func(_ context.Context, names []string, _ map[string]string) (bool, error) {
			if (*db)["PORT|Ethernet1"] == nil && slices.Contains(names, "Ethernet1") {
				return false, fmt.Errorf("ASIC_DB still has port Ethernet1")
			}
			return true, nil
		}
		got, status := m.ReconcilePortBreakout(t.Context(), splitRequest())
		if status == nil || !got.Pending || !strings.Contains(status.Message, "rollback is incomplete") || !strings.Contains(status.Message, "orchagent has not removed these ports") {
			t.Fatalf("stalled rollback: %+v %+v", got, status)
		}
		if (*db)["PORT|Ethernet0"] != nil || (*db)["PORT|Ethernet1"] != nil {
			t.Fatalf("the new ports were not deleted: %v", *db)
		}
		r := readBreakoutJournalFile(t, m)
		if !r.Pending || r.Phase != breakoutPhaseRollingBack || len(r.RollbackOIDs) != 4 || !strings.Contains(r.RollbackError, "ASIC_DB still has port Ethernet1") {
			t.Fatalf("journal after the stalled rollback: %+v", r)
		}
		obs, s := m.GetPortBreakout(t.Context(), "Ethernet0")
		if s != nil || !strings.Contains(obs.Message, "unconfirmed breakout of Ethernet0 to 4x25G[10G], rollback incomplete: ") {
			t.Fatalf("observation of a stalled rollback: %+v %+v", obs, s)
		}
		// Resumed (at agent start): the deleted ports are waited for by the
		// journaled OIDs, Ethernet0 also by its old OID.
		var mu sync.Mutex
		var waited []string
		m.breakoutRemoved = func(_ context.Context, names []string, oids map[string]string) (bool, error) {
			mu.Lock()
			defer mu.Unlock()
			for _, n := range names {
				waited = append(waited, n+"="+oids[n])
			}
			return true, nil
		}
		rolledBack, err := m.RecoverBreakout(t.Context())
		if err != nil || !rolledBack {
			t.Fatalf("resumed rollback: %v %v", rolledBack, err)
		}
		for _, w := range []string{"Ethernet0=oid:0x49", "Ethernet1=oid:0x50", "Ethernet2=oid:0x51", "Ethernet3=oid:0x52", "Ethernet0=oid:0x49505152"} {
			if !slices.Contains(waited, w) {
				t.Fatalf("resumed rollback did not wait for %s: %v", w, waited)
			}
		}
		if !reflect.DeepEqual(before, *db) || *saves != 0 {
			t.Fatalf("previous layout not restored:\n%v\n%v", before, *db)
		}
		if r := readBreakoutJournalFile(t, m); r.Pending || r.RollbackOIDs != nil || r.RollbackError != "" {
			t.Fatalf("journal after the rollback: %+v", r)
		}
	})
}

// kubermatic-labs/sonic-operator#190 F2: the add step does not overwrite a
// default row someone else wrote while the old ports were removed.
func TestBreakoutAddKeepsForeignDefaultRow(t *testing.T) {
	m, db, _, saves := breakoutFixture(t)
	withQoSDefaults(db)
	m.breakoutRemoved = func(context.Context, []string, map[string]string) (bool, error) {
		(*db)["PORT_QOS_MAP|Ethernet2"] = map[string]string{"tc_to_queue_map": "FOREIGN"}
		return true, nil
	}
	got, status := m.ReconcilePortBreakout(t.Context(), splitRequest())
	if status == nil || !strings.Contains(status.Message, "PORT_QOS_MAP|Ethernet2 appeared with other content") || *saves != 0 {
		t.Fatalf("add over a foreign row: %+v %+v", got, status)
	}
	if (*db)["PORT_QOS_MAP|Ethernet2"]["tc_to_queue_map"] != "FOREIGN" {
		t.Fatalf("foreign row overwritten: %v", (*db)["PORT_QOS_MAP|Ethernet2"])
	}
	if (*db)["PORT|Ethernet0"]["lanes"] != "49,50,51,52" || (*db)["PORT|Ethernet1"] != nil {
		t.Fatalf("previous ports not restored: %v", *db)
	}
	// The foreign row on a name of the parent keeps the rollback from
	// verifying; the report names it.
	if !strings.Contains(status.Message, "per-port defaults differ from the recorded target: PORT_QOS_MAP|Ethernet2") {
		t.Fatalf("report does not name the row: %s", status.Message)
	}
}

// kubermatic-labs/sonic-operator#190 F2: the rollback deletes only the
// default rows the transition created; any other row of a port it deletes
// stops it before its first write, with a report, and it resumes once the
// row is gone.
func TestBreakoutRollbackKeepsForeignRows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, db, _, saves := breakoutFixture(t)
		withQoSDefaults(db)
		before := cloneBreakoutDB(*db)
		m.verifyBreakoutRuntime = func(_ context.Context, _ *breakoutPlatform, target vlanChangeDB) error {
			if target["BREAKOUT_CFG|Ethernet0"]["brkout_mode"] == "4x25G[10G]" {
				// Written out of band while the new layout was verified.
				(*db)["QUEUE|Ethernet1|3"] = map[string]string{"scheduler": "foreign"}
				(*db)["PORT_QOS_MAP|Ethernet3"] = map[string]string{"tc_to_queue_map": "CHANGED"}
				return fmt.Errorf("not converged")
			}
			return nil
		}
		got, status := m.ReconcilePortBreakout(t.Context(), splitRequest())
		if status == nil || !got.Pending || !strings.Contains(status.Message, "rollback incomplete: PORT_QOS_MAP|Ethernet3, QUEUE|Ethernet1|3 refer to the ports") {
			t.Fatalf("rollback over foreign rows: %+v %+v", got, status)
		}
		if (*db)["QUEUE|Ethernet1|3"]["scheduler"] != "foreign" || (*db)["PORT_QOS_MAP|Ethernet3"]["tc_to_queue_map"] != "CHANGED" || (*db)["PORT|Ethernet1"] == nil || (*db)["PORT_QOS_MAP|Ethernet1"] == nil {
			t.Fatalf("the stopped rollback changed CONFIG_DB: %v", *db)
		}
		delete(*db, "QUEUE|Ethernet1|3")
		(*db)["PORT_QOS_MAP|Ethernet3"]["tc_to_queue_map"] = "AZURE"
		if rolledBack, err := m.RecoverBreakout(t.Context()); err != nil || !rolledBack {
			t.Fatalf("resumed rollback: %v %v", rolledBack, err)
		}
		if !reflect.DeepEqual(before, *db) || *saves != 0 {
			t.Fatalf("previous layout not restored:\n%v\n%v", before, *db)
		}
	})
}

// kubermatic-labs/sonic-operator#190 F6: a rollback keeps the dirty flag of
// an earlier, unrelated failed save.
func TestBreakoutRollbackKeepsDirtyFlag(t *testing.T) {
	// The Redis client initializes the resolver configuration once per
	// process; do it outside the bubbles, so that two bubbles do not share
	// it.
	newTestAgent(t)
	for _, dirty := range []bool{true, false} {
		t.Run(fmt.Sprint("dirty=", dirty), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, _, _, _ := breakoutFixture(t)
				m.configDirty = dirty
				m.verifyBreakoutRuntime = func(_ context.Context, _ *breakoutPlatform, target vlanChangeDB) error {
					if target["BREAKOUT_CFG|Ethernet0"]["brkout_mode"] == "4x25G[10G]" {
						return fmt.Errorf("not converged")
					}
					return nil
				}
				if _, status := m.ReconcilePortBreakout(t.Context(), splitRequest()); status == nil || !strings.Contains(status.Message, "rolled back") {
					t.Fatalf("expected a rollback: %+v", status)
				}
				if m.configDirty != dirty {
					t.Fatalf("dirty flag %v after the rollback, want %v", m.configDirty, dirty)
				}
			})
		})
	}
}

// kubermatic-labs/sonic-operator#190 F5: an entry naming a port of the
// parent by its short sub-interface form blocks; one of another port does not.
func TestBreakoutShortSubInterfaceNames(t *testing.T) {
	for _, tc := range []struct {
		key     string
		blocked bool
	}{
		{"VLAN_SUB_INTERFACE|Eth0.10", true},
		{"VLAN_SUB_INTERFACE|Eth2.10", true},
		{"VLAN_SUB_INTERFACE|Eth4.10", false},
		{"VLAN_SUB_INTERFACE|Eth40.10", false},
	} {
		t.Run(tc.key, func(t *testing.T) {
			m, db, calls, _ := breakoutFixture(t)
			(*db)[tc.key] = map[string]string{"admin_status": "up"}
			_, status := m.ReconcilePortBreakout(t.Context(), splitRequest())
			if blocked := status != nil && strings.Contains(status.Message, tc.key); blocked != tc.blocked {
				t.Fatalf("blocked %v, want %v: %+v", blocked, tc.blocked, status)
			}
			if tc.blocked && *calls != 0 {
				t.Fatal("a blocked breakout changed CONFIG_DB")
			}
		})
	}
}

// kubermatic-labs/sonic-operator#195 N4: the refusal lists the blocking
// entries in a stable, sorted order.
func TestBreakoutRefusalOrderIsStable(t *testing.T) {
	m, db, _, _ := breakoutFixture(t)
	p, _ := m.resolveBreakout(t.Context(), "Ethernet0", nil)
	p.Modes["2x50G"] = vlanChangeDB{
		"Ethernet0": {"lanes": "49,50", "speed": "50000", "alias": "Ethernet0", "index": "1", "subport": "1"},
		"Ethernet2": {"lanes": "51,52", "speed": "50000", "alias": "Ethernet2", "index": "1", "subport": "2"},
	}
	(*db)["BREAKOUT_CFG|Ethernet0"]["brkout_mode"] = "2x50G"
	delete(*db, "PORT|Ethernet0")
	(*db)["PORT|Ethernet0"] = map[string]string{"lanes": "49,50", "speed": "50000"}
	(*db)["PORT|Ethernet2"] = map[string]string{"lanes": "51,52", "speed": "50000"}
	// Ethernet0 carries the defaults of several tables, Ethernet2 none.
	for _, table := range []string{"PORT_QOS_MAP", "PFC_WD", "QUEUE", "BUFFER_QUEUE"} {
		(*db)[table+"|Ethernet0"] = map[string]string{"x": "1"}
		(*db)[table+"|Ethernet4"] = map[string]string{"x": "1"}
	}
	var first string
	for i := range 20 {
		deps, err := breakoutDependencies(*db, p, "2x50G", "1x100G[40G]", nil)
		if err == nil {
			t.Fatalf("partial defaults accepted: %+v", deps)
		}
		if i == 0 {
			first = err.Error()
			continue
		}
		if err.Error() != first {
			t.Fatalf("unstable refusal:\n%s\n%s", first, err)
		}
	}
	i := strings.Index(first, "BUFFER_QUEUE|Ethernet0")
	j := strings.Index(first, ", QUEUE|Ethernet0 (")
	if i < 0 || j < 0 || i > j {
		t.Fatalf("refusal not sorted: %s", first)
	}
}
