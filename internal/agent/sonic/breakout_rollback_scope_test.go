// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"net"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// initResolverOutsideBubble initializes the process-wide resolver
// configuration, which the Redis test clients use, outside any synctest
// bubble: the first bubble to initialize it would own it, and the next one
// would fail.
func initResolverOutsideBubble() {
	_, _ = net.LookupIP("localhost")
}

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
	initResolverOutsideBubble()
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
	initResolverOutsideBubble()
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
	initResolverOutsideBubble()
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
	if status == nil || !got.Pending || !strings.Contains(status.Message, "rollback incomplete: PORT|Ethernet0 changed since the breakout started (mtu)") {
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
	initResolverOutsideBubble()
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
