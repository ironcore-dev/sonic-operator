// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// failVerification makes the runtime verification of mode fail, after
// calling inject once.
func failVerification(m *SonicAgent, mode string, inject func()) {
	injected := false
	m.verifyBreakoutRuntime = func(_ context.Context, _ *breakoutPlatform, target vlanChangeDB) error {
		if target["BREAKOUT_CFG|Ethernet0"]["brkout_mode"] != mode {
			return nil
		}
		if !injected && inject != nil {
			injected = true
			inject()
		}
		return fmt.Errorf("not converged")
	}
}

// kubermatic-labs/sonic-operator#210 item 1: the restore does not overwrite a
// foreign lossy priority group with the recorded lossless one.
func TestBreakoutRollbackKeepsForeignLossyPG(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, db, _, saves := breakoutFixture(t)
		for _, port := range []string{"Ethernet0", "Ethernet4"} {
			(*db)["BUFFER_PG|"+port+"|3-4"] = map[string]string{"profile": "pg_lossless_100000_5m_profile"}
		}
		if _, s := m.ReconcilePortBreakout(t.Context(), splitRequest()); s != nil {
			t.Fatal(s)
		}
		// buffermgrd writes the lossless priority groups of the new ports.
		for i := range 4 {
			(*db)[fmt.Sprintf("BUFFER_PG|Ethernet%d|3-4", i)] = map[string]string{"profile": "pg_lossless_25000_5m_profile"}
		}
		// The merge fails; while Ethernet2 is absent, someone writes a lossy PG.
		lossy := map[string]string{"profile": "ingress_lossy_profile"}
		failVerification(m, "1x100G[40G]", func() { (*db)["BUFFER_PG|Ethernet2|3-4"] = lossy })
		merge := &agent.PortBreakoutRequest{Port: "Ethernet0", Mode: "1x100G[40G]", ChildAdminState: "up"}
		got, status := m.ReconcilePortBreakout(t.Context(), merge)
		if status == nil || !got.Pending || !strings.Contains(status.Message, "rollback incomplete: BUFFER_PG|Ethernet2|3-4 hold other content") {
			t.Fatalf("rollback over a foreign lossy PG: %+v %+v", got, status)
		}
		if !reflect.DeepEqual((*db)["BUFFER_PG|Ethernet2|3-4"], lossy) || *saves != 1 {
			t.Fatalf("foreign lossy PG overwritten: %v", (*db)["BUFFER_PG|Ethernet2|3-4"])
		}
		// The manual step: remove the row; the rollback then finishes.
		delete(*db, "BUFFER_PG|Ethernet2|3-4")
		if rolledBack, err := m.RecoverBreakout(t.Context()); err != nil || !rolledBack {
			t.Fatalf("resumed rollback: %v %v", rolledBack, err)
		}
		if (*db)["BREAKOUT_CFG|Ethernet0"]["brkout_mode"] != "4x25G[10G]" || (*db)["BUFFER_PG|Ethernet2|3-4"]["profile"] != "pg_lossless_25000_5m_profile" {
			t.Fatalf("previous layout not restored: %v", *db)
		}
	})
}

// kubermatic-labs/sonic-operator#210 item 2: only a BUFFER_PG row whose only
// field is a lossless profile is buffermgrd's.
func TestBreakoutLosslessRowIsNarrow(t *testing.T) {
	for _, tc := range []struct {
		key    string
		fields map[string]string
		want   bool
	}{
		{"BUFFER_PG|Ethernet0|3-4", map[string]string{"profile": "pg_lossless_25000_5m_profile"}, true},
		{"BUFFER_PG|Ethernet0|3-4", map[string]string{"profile": "[BUFFER_PROFILE|pg_lossless_25000_5m_profile]"}, true},
		{"BUFFER_PG|Ethernet0|3-4", map[string]string{"profile": "pg_lossless_25000_5m_profile", "xoff": "1"}, false},
		{"BUFFER_PG|Ethernet0|3-4", map[string]string{"profile": "ingress_lossy_profile"}, false},
		{"BUFFER_PG|Ethernet0|3-4", map[string]string{"other": "pg_lossless_25000_5m_profile"}, false},
		{"BUFFER_QUEUE|Ethernet0|3-4", map[string]string{"profile": "pg_lossless_25000_5m_profile"}, false},
	} {
		if got := breakoutLosslessRow(tc.key, tc.fields); got != tc.want {
			t.Errorf("%s %v: %v, want %v", tc.key, tc.fields, got, tc.want)
		}
	}
}

// kubermatic-labs/sonic-operator#210 item 2: a rollback does not delete a
// lossless BUFFER_PG row that carries foreign fields; it stops instead.
func TestBreakoutRollbackKeepsExtendedLosslessPG(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, db, _, _ := breakoutFixture(t)
		before := cloneBreakoutDB(*db)
		row := map[string]string{"profile": "pg_lossless_25000_5m_profile", "xoff": "foreign"}
		failVerification(m, "4x25G[10G]", func() { (*db)["BUFFER_PG|Ethernet1|3-4"] = row })
		got, status := m.ReconcilePortBreakout(t.Context(), splitRequest())
		if status == nil || !got.Pending || !strings.Contains(status.Message, "rollback incomplete: BUFFER_PG|Ethernet1|3-4 refer to the ports") {
			t.Fatalf("rollback over an extended lossless PG: %+v %+v", got, status)
		}
		if !reflect.DeepEqual((*db)["BUFFER_PG|Ethernet1|3-4"], row) || (*db)["PORT|Ethernet1"] == nil {
			t.Fatalf("the stopped rollback changed CONFIG_DB: %v", *db)
		}
		delete(*db, "BUFFER_PG|Ethernet1|3-4")
		if rolledBack, err := m.RecoverBreakout(t.Context()); err != nil || !rolledBack {
			t.Fatalf("resumed rollback: %v %v", rolledBack, err)
		}
		if !reflect.DeepEqual(before, *db) {
			t.Fatalf("previous layout not restored:\n%v\n%v", before, *db)
		}
	})
}

// kubermatic-labs/sonic-operator#210 item 3: a foreign row outside the
// default tables that refers to a port the rollback deletes stops the
// rollback before its first write.
func TestBreakoutRollbackStopsOnForeignReference(t *testing.T) {
	for _, key := range []string{"VLAN_MEMBER|Vlan100|Ethernet1", "VLAN_SUB_INTERFACE|Eth2.10", "INTERFACE|Ethernet3"} {
		t.Run(key, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, db, calls, _ := breakoutFixture(t)
				before := cloneBreakoutDB(*db)
				failVerification(m, "4x25G[10G]", func() { (*db)[key] = map[string]string{"NULL": "NULL"} })
				got, status := m.ReconcilePortBreakout(t.Context(), splitRequest())
				if status == nil || !got.Pending || !strings.Contains(status.Message, "rollback incomplete: "+key+" refer to the ports") || !strings.Contains(status.Message, "remove them") {
					t.Fatalf("rollback over a foreign reference: %+v %+v", got, status)
				}
				if *calls != 1 || (*db)["PORT|Ethernet1"]["admin_status"] == "" || (*db)[key] == nil {
					t.Fatalf("the stopped rollback changed CONFIG_DB (calls=%d): %v", *calls, *db)
				}
				if r := readBreakoutJournalFile(t, m); !r.Pending || !strings.Contains(r.RollbackError, key) {
					t.Fatalf("journal: %+v", r)
				}
				delete(*db, key)
				if rolledBack, err := m.RecoverBreakout(t.Context()); err != nil || !rolledBack {
					t.Fatalf("resumed rollback: %v %v", rolledBack, err)
				}
				if !reflect.DeepEqual(before, *db) {
					t.Fatalf("previous layout not restored:\n%v\n%v", before, *db)
				}
			})
		})
	}
}

// kubermatic-labs/sonic-operator#210 item 4: the restore does not revert a
// foreign change of a previous port that is still in place.
func TestBreakoutRollbackKeepsForeignPortChange(t *testing.T) {
	m, db, calls, saves := breakoutFixture(t)
	oids := m.breakoutOIDs
	changed := false
	m.breakoutOIDs = func(ctx context.Context, names []string) map[string]string {
		if !changed {
			// Lands between the snapshot and the re-read before the apply.
			changed = true
			(*db)["PORT|Ethernet0"]["mtu"] = "1500"
		}
		return oids(ctx, names)
	}
	got, status := m.ReconcilePortBreakout(t.Context(), splitRequest())
	if status == nil || !got.Pending || !strings.Contains(status.Message, "rollback incomplete: PORT|Ethernet0 changed since the breakout started (mtu)") || !strings.Contains(status.Message, `PORT|Ethernet0 mtu="9100"`) {
		t.Fatalf("rollback over a foreign MTU: %+v %+v", got, status)
	}
	if (*db)["PORT|Ethernet0"]["mtu"] != "1500" || *calls != 0 || *saves != 0 {
		t.Fatalf("foreign MTU reverted: %v", (*db)["PORT|Ethernet0"])
	}
	// The manual step: set it back; the rollback then finishes.
	(*db)["PORT|Ethernet0"]["mtu"] = "9100"
	if rolledBack, err := m.RecoverBreakout(t.Context()); err != nil || !rolledBack {
		t.Fatalf("resumed rollback: %v %v", rolledBack, err)
	}
}

// kubermatic-labs/sonic-operator#210 item 5: a rollback that needs a second
// attempt restores the dirty flag of before the transition, not the one the
// first attempt left.
func TestBreakoutRollbackRetryKeepsDirtyFlag(t *testing.T) {
	for _, dirty := range []bool{false, true} {
		for _, via := range []string{"recover", "reconcile"} {
			t.Run(fmt.Sprint("dirty=", dirty, "/", via), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					m, db, _, _ := breakoutFixture(t)
					m.configDirty = dirty
					failVerification(m, "4x25G[10G]", nil)
					m.breakoutRemoved = func(_ context.Context, names []string, _ map[string]string) (bool, error) {
						if (*db)["PORT|Ethernet1"] == nil {
							return false, fmt.Errorf("ASIC_DB still has port Ethernet1")
						}
						return true, nil
					}
					if _, status := m.ReconcilePortBreakout(t.Context(), splitRequest()); status == nil || !strings.Contains(status.Message, "rollback is incomplete") {
						t.Fatalf("expected a stalled rollback: %+v", status)
					}
					if r := readBreakoutJournalFile(t, m); r.WasDirty == nil || *r.WasDirty != dirty {
						t.Fatalf("journaled dirty flag: %+v", r.WasDirty)
					}
					m.breakoutRemoved = func(context.Context, []string, map[string]string) (bool, error) { return true, nil }
					if via == "recover" {
						if rolledBack, err := m.RecoverBreakout(t.Context()); err != nil || !rolledBack {
							t.Fatalf("resumed rollback: %v %v", rolledBack, err)
						}
					} else if _, status := m.ReconcilePortBreakout(t.Context(), splitRequest()); status == nil || !strings.Contains(status.Message, "rolled back") {
						t.Fatalf("resumed rollback: %+v", status)
					}
					if m.configDirty != dirty {
						t.Fatalf("dirty flag %v after the second attempt, want %v", m.configDirty, dirty)
					}
					if r := readBreakoutJournalFile(t, m); r.Pending || r.WasDirty != nil {
						t.Fatalf("journal after the rollback: %+v", r)
					}
				})
			})
		}
	}
}

// fullSnapshotCAS replaces the fixture's CAS mock with one that, like
// vlanChangeCASScript, writes only if all of CONFIG_DB is still the snapshot
// the plan read. beforeWrite, if set, runs first, as a write by someone else
// between the read and the CAS.
func fullSnapshotCAS(m *SonicAgent, db *vlanChangeDB, beforeWrite func(before, after vlanChangeDB)) {
	m.breakoutSnapshot = func(context.Context) (vlanChangeDB, string, error) {
		return cloneBreakoutDB(*db), vlanAuthorityHash(*db), nil
	}
	m.breakoutCAS = func(_ context.Context, raw string, before, after vlanChangeDB) (bool, error) {
		if beforeWrite != nil {
			beforeWrite(before, after)
		}
		if vlanAuthorityHash(*db) != raw {
			return false, nil
		}
		*db = vlanAuthorityReplaceTarget(*db, before, cloneBreakoutDB(after))
		return true, nil
	}
}

// withSameLanesModes adds the mode pair 2x50G and 2x25G(2)+1x50G(2) to the
// fixture platform, as on dvs: Ethernet2 keeps its lanes 51,52 but changes
// subport. CONFIG_DB starts in 2x50G.
func withSameLanesModes(t *testing.T, m *SonicAgent, db *vlanChangeDB) {
	t.Helper()
	p, err := m.resolveBreakout(t.Context(), "Ethernet0", nil)
	if err != nil {
		t.Fatal(err)
	}
	p.Modes["2x50G"] = vlanChangeDB{
		"Ethernet0": {"lanes": "49,50", "speed": "50000", "alias": "Ethernet0", "index": "1", "subport": "1"},
		"Ethernet2": {"lanes": "51,52", "speed": "50000", "alias": "Ethernet2", "index": "1", "subport": "2"},
	}
	p.Modes["2x25G(2)+1x50G(2)"] = vlanChangeDB{
		"Ethernet0": {"lanes": "49", "speed": "25000", "alias": "Ethernet0", "index": "1", "subport": "1"},
		"Ethernet1": {"lanes": "50", "speed": "25000", "alias": "Ethernet1", "index": "1", "subport": "2"},
		"Ethernet2": {"lanes": "51,52", "speed": "50000", "alias": "Ethernet2", "index": "1", "subport": "3"},
	}
	for _, mode := range []string{"2x50G", "2x25G(2)+1x50G(2)"} {
		p.NativeModes[mode] = cloneBreakoutDB(p.Modes[mode])
	}
	(*db)["BREAKOUT_CFG|Ethernet0"] = map[string]string{"brkout_mode": "2x50G"}
	for name, fields := range p.Modes["2x50G"] {
		row := maps.Clone(fields)
		row["admin_status"], row["mtu"] = "up", "9100"
		(*db)["PORT|"+name] = row
	}
}

// PR 217 review finding 1: a rollback of a transition that changes a port
// on the same lanes (here Ethernet2's subport) finishes; that port holds
// r.After, which the transition wrote, not a foreign change.
func TestBreakoutRollbackSameLanesChild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, db, _, saves := breakoutFixture(t)
		withSameLanesModes(t, m, db)
		before := cloneBreakoutDB(*db)
		failVerification(m, "2x25G(2)+1x50G(2)", nil)
		req := &agent.PortBreakoutRequest{Port: "Ethernet0", Mode: "2x25G(2)+1x50G(2)", ChildAdminState: "down"}
		got, status := m.ReconcilePortBreakout(t.Context(), req)
		if status == nil || got.Pending || !strings.Contains(status.Message, "was rolled back") {
			t.Fatalf("rollback of a same-lanes child: %+v %+v", got, status)
		}
		if !reflect.DeepEqual(before, *db) || *saves != 0 {
			t.Fatalf("previous layout not restored:\n%v\n%v", before, *db)
		}
	})
}

// PR 217 review finding 2a: a reference written between the checks and the
// delete stops the delete; the CAS covers the whole snapshot the delete
// step's plan checked. Finding 3: the same for a foreign change of a stale
// PORT row before the shutdown write.
func TestBreakoutRollbackDeleteWindowClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		inject func(db vlanChangeDB, before, after vlanChangeDB) bool
		want   []string
		down   bool
	}{
		{"reference before the delete", func(db, before, after vlanChangeDB) bool {
			if before["PORT|Ethernet1"] == nil || after["PORT|Ethernet1"] != nil {
				return false
			}
			db["VLAN_MEMBER|Vlan100|Ethernet1"] = map[string]string{"tagging_mode": "tagged"}
			return true
		}, []string{"rollback incomplete: VLAN_MEMBER|Vlan100|Ethernet1 refer to the ports", "the rollback shut Ethernet0,Ethernet1,Ethernet2,Ethernet3 down and stopped before it deleted them"}, true},
		{"port change before the shutdown", func(db, before, after vlanChangeDB) bool {
			// Ethernet0 survives the split with admin up; the shutdown sets it down.
			if before["PORT|Ethernet0"]["admin_status"] != "up" || after["PORT|Ethernet0"]["admin_status"] != "down" {
				return false
			}
			db["PORT|Ethernet0"]["mtu"] = "1500"
			return true
		}, []string{"rollback incomplete: PORT|Ethernet0 changed since the breakout started (mtu)", `PORT|Ethernet0 mtu="9100"`, "changed nothing"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, db, _, _ := breakoutFixture(t)
				failVerification(m, "4x25G[10G]", nil)
				injected := false
				fullSnapshotCAS(m, db, func(before, after vlanChangeDB) {
					if !injected && readBreakoutJournalFile(t, m).Phase == breakoutPhaseRollingBack {
						injected = tc.inject(*db, before, after)
					}
				})
				got, status := m.ReconcilePortBreakout(t.Context(), splitRequest())
				if status == nil || !got.Pending || !injected {
					t.Fatalf("rollback over a write in the window: injected=%v %+v %+v", injected, got, status)
				}
				for _, want := range tc.want {
					if !strings.Contains(status.Message, want) {
						t.Fatalf("report lacks %q: %s", want, status.Message)
					}
				}
				if (*db)["PORT|Ethernet1"] == nil || (*db)["PORT|Ethernet0"] == nil || ((*db)["PORT|Ethernet0"]["admin_status"] == "down") != tc.down {
					t.Fatalf("stale ports after the stop: %v %v", (*db)["PORT|Ethernet0"], (*db)["PORT|Ethernet1"])
				}
			})
		})
	}
}

// PR 217 review finding 2b: a resumed rollback names a reference to a port
// an earlier attempt deleted instead of waiting for a removal that
// orchagent does not do.
func TestBreakoutResumedRollbackNamesReference(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, db, _, _ := breakoutFixture(t)
		before := cloneBreakoutDB(*db)
		failVerification(m, "4x25G[10G]", nil)
		held := func(_ context.Context, names []string, _ map[string]string) (bool, error) {
			if (*db)["PORT|Ethernet1"] == nil && slices.Contains(names, "Ethernet1") {
				return false, fmt.Errorf("ASIC_DB still has port Ethernet1")
			}
			return true, nil
		}
		m.breakoutRemoved = held
		if _, status := m.ReconcilePortBreakout(t.Context(), splitRequest()); status == nil || !strings.Contains(status.Message, "orchagent has not removed these ports") {
			t.Fatalf("expected a stalled rollback: %+v", status)
		}
		(*db)["VLAN_MEMBER|Vlan100|Ethernet1"] = map[string]string{"tagging_mode": "tagged"}
		_, err := m.RecoverBreakout(t.Context())
		if err == nil || !strings.Contains(err.Error(), "rollback incomplete: VLAN_MEMBER|Vlan100|Ethernet1 refer to the ports Ethernet0,Ethernet1,Ethernet2,Ethernet3 the rollback deleted") || strings.Contains(err.Error(), "were not removed") {
			t.Fatalf("resumed rollback over a reference: %v", err)
		}
		delete(*db, "VLAN_MEMBER|Vlan100|Ethernet1")
		m.breakoutRemoved = func(context.Context, []string, map[string]string) (bool, error) { return true, nil }
		if rolledBack, err := m.RecoverBreakout(t.Context()); err != nil || !rolledBack {
			t.Fatalf("resumed rollback: %v %v", rolledBack, err)
		}
		if !reflect.DeepEqual(before, *db) {
			t.Fatalf("previous layout not restored:\n%v\n%v", before, *db)
		}
	})
}

// PR 217 review finding 3: a foreign change of a port the rollback deletes
// stops it before its first write; the report says which field to remove.
func TestBreakoutRollbackKeepsForeignStalePortChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, db, calls, _ := breakoutFixture(t)
		before := cloneBreakoutDB(*db)
		failVerification(m, "4x25G[10G]", func() { (*db)["PORT|Ethernet1"]["description"] = "foreign" })
		got, status := m.ReconcilePortBreakout(t.Context(), splitRequest())
		if status == nil || !got.Pending || !strings.Contains(status.Message, "rollback incomplete: PORT|Ethernet1 changed since the breakout started (description)") || !strings.Contains(status.Message, "PORT|Ethernet1 remove field description") || !strings.Contains(status.Message, "changed nothing") {
			t.Fatalf("rollback over a foreign stale port change: %+v %+v", got, status)
		}
		if *calls != 1 || (*db)["PORT|Ethernet1"]["description"] != "foreign" || (*db)["PORT|Ethernet1"]["admin_status"] != "down" {
			t.Fatalf("the stopped rollback changed CONFIG_DB: %v", (*db)["PORT|Ethernet1"])
		}
		delete((*db)["PORT|Ethernet1"], "description")
		if rolledBack, err := m.RecoverBreakout(t.Context()); err != nil || !rolledBack {
			t.Fatalf("resumed rollback: %v %v", rolledBack, err)
		}
		if !reflect.DeepEqual(before, *db) {
			t.Fatalf("previous layout not restored:\n%v\n%v", before, *db)
		}
	})
}

// PR 217 review finding 4: an adoption-only record does not journal
// was_dirty, so older agents can read it while it is pending.
func TestBreakoutAdoptionRecordWithoutDirtyFlag(t *testing.T) {
	m, _, _, _ := breakoutFixture(t)
	m.saveConfig = func(context.Context) *agent.Status {
		return &agent.Status{Code: agenterrors.SERVER_ERROR, Message: "save failed"}
	}
	adopt := &agent.PortBreakoutRequest{Port: "Ethernet0", Mode: "1x100G[40G]", ChildAdminState: "down"}
	if _, status := m.ReconcilePortBreakout(t.Context(), adopt); status == nil || !strings.Contains(status.Message, "persistence pending") {
		t.Fatalf("expected a pending adoption: %+v", status)
	}
	raw, err := os.ReadFile(filepath.Join(m.breakoutJournalDir, "breakout.json"))
	if err != nil {
		t.Fatal(err)
	}
	if r := readBreakoutJournalFile(t, m); !r.Pending || strings.Contains(string(raw), "was_dirty") {
		t.Fatalf("adoption record: %s", raw)
	}
}

// onRollbackRemovalWait runs inject once, on the first removal wait of the
// rollback (after it deleted the new ports, before the restore step).
func onRollbackRemovalWait(t *testing.T, m *SonicAgent, inject func()) {
	injected := false
	m.breakoutRemoved = func(context.Context, []string, map[string]string) (bool, error) {
		if !injected && readBreakoutJournalFile(t, m).Phase == breakoutPhaseRollingBack {
			injected = true
			inject()
		}
		return true, nil
	}
}

// PR 217 re-review A: after a stop in the restore step, the pre-check of the
// next attempt reports that the new ports are already deleted, not that the
// rollback changed nothing.
func TestBreakoutRollbackRetryReportsProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, db, _, _ := breakoutFixture(t)
		withQoSDefaults(db)
		before := cloneBreakoutDB(*db)
		failVerification(m, "4x25G[10G]", nil)
		onRollbackRemovalWait(t, m, func() {
			(*db)["PORT_QOS_MAP|Ethernet0"] = map[string]string{"tc_to_queue_map": "FOREIGN"}
		})
		got, status := m.ReconcilePortBreakout(t.Context(), splitRequest())
		if status == nil || !got.Pending || !strings.Contains(status.Message, "rollback incomplete: PORT_QOS_MAP|Ethernet0 appeared with other content") || !strings.Contains(status.Message, "the new ports are already deleted and BREAKOUT_CFG|Ethernet0 is set back to 1x100G[40G]") {
			t.Fatalf("restore-step stop: %+v %+v", got, status)
		}
		if (*db)["PORT|Ethernet0"] != nil || (*db)["BREAKOUT_CFG|Ethernet0"]["brkout_mode"] != "1x100G[40G]" {
			t.Fatalf("state after the restore-step stop: %v", *db)
		}
		// The retry stops in its pre-check, on the same row.
		const progress = "an earlier attempt already deleted the new ports Ethernet0,Ethernet1,Ethernet2,Ethernet3 and set BREAKOUT_CFG|Ethernet0 back to 1x100G[40G], and the previous ports Ethernet0 are not added back yet"
		_, err := m.RecoverBreakout(t.Context())
		if err == nil || !strings.Contains(err.Error(), "rollback incomplete: PORT_QOS_MAP|Ethernet0 hold other content") || !strings.Contains(err.Error(), progress) {
			t.Fatalf("retry after a restore-step stop: %v", err)
		}
		if r := readBreakoutJournalFile(t, m); !strings.Contains(r.RollbackError, progress) {
			t.Fatalf("journaled rollback error: %q", r.RollbackError)
		}
		(*db)["PORT_QOS_MAP|Ethernet0"]["tc_to_queue_map"] = "AZURE"
		if rolledBack, err := m.RecoverBreakout(t.Context()); err != nil || !rolledBack {
			t.Fatalf("resumed rollback: %v %v", rolledBack, err)
		}
		if !reflect.DeepEqual(before, *db) {
			t.Fatalf("previous layout not restored:\n%v\n%v", before, *db)
		}
	})
}

// PR 217 re-review B: a previous-layout PORT row re-created with the content
// the transition wrote, but on other lanes, is not overwritten in place.
func TestBreakoutRollbackKeepsRecreatedOtherLanesPort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, db, _, _ := breakoutFixture(t)
		failVerification(m, "4x25G[10G]", nil)
		var recreated map[string]string
		onRollbackRemovalWait(t, m, func() {
			recreated = maps.Clone(readBreakoutJournalFile(t, m).After["PORT|Ethernet0"])
			(*db)["PORT|Ethernet0"] = maps.Clone(recreated)
		})
		got, status := m.ReconcilePortBreakout(t.Context(), splitRequest())
		if status == nil || !got.Pending || !strings.Contains(status.Message, "rollback incomplete: PORT|Ethernet0 changed since the breakout started (lanes,") || !strings.Contains(status.Message, `PORT|Ethernet0 lanes="49,50,51,52"`) {
			t.Fatalf("restore over a re-created port on other lanes: %+v %+v", got, status)
		}
		if recreated == nil || !reflect.DeepEqual((*db)["PORT|Ethernet0"], recreated) {
			t.Fatalf("re-created port overwritten: %v, want %v", (*db)["PORT|Ethernet0"], recreated)
		}
	})
}
