// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/vishvananda/netlink"
)

func breakoutFixture(t *testing.T) (*SonicAgent, *vlanChangeDB, *int, *int) {
	t.Helper()
	m, _, saves := newTestAgent(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	m.breakoutJournalDir = dir
	cap := &breakoutPlatform{Port: "Ethernet0", Lanes: "49,50,51,52", DefaultMode: "1x100G[40G]", Modes: map[string]vlanChangeDB{
		"1x100G[40G]": {"Ethernet0": {"lanes": "49,50,51,52", "speed": "100000", "alias": "Ethernet0", "index": "1", "subport": "0"}},
		"4x25G[10G]":  {},
	}}
	for i := range 4 {
		cap.Modes["4x25G[10G]"][fmt.Sprint("Ethernet", i)] = map[string]string{"lanes": fmt.Sprint(49 + i), "speed": "25000", "alias": fmt.Sprint("Ethernet", i), "index": "1", "subport": fmt.Sprint(i + 1)}
	}
	cap.NativeModes = map[string]vlanChangeDB{}
	for mode, ports := range cap.Modes {
		cap.NativeModes[mode] = cloneBreakoutDB(ports)
	}
	db := vlanChangeDB{
		"DEVICE_METADATA|localhost": {"platform": "test", "hwsku": "sku", "mac": "02:00:00:00:00:01"},
		"BREAKOUT_CFG|Ethernet0":    {"brkout_mode": "1x100G[40G]"},
		"PORT|Ethernet0":            {"lanes": "49,50,51,52", "speed": "100000", "alias": "my-port", "index": "1", "subport": "0", "admin_status": "up", "mtu": "9100", "description": "keep"},
		"PORT|Ethernet4":            {"lanes": "53,54,55,56", "speed": "100000", "admin_status": "up"},
	}
	m.resolveBreakout = func(context.Context, string, map[string]string) (*breakoutPlatform, error) { return cap, nil }
	m.breakoutSnapshot = func(context.Context) (vlanChangeDB, string, error) { return cloneBreakoutDB(db), "snapshot", nil }
	m.readSavedPortConfig = func() ([]byte, error) { return portConfigJSON(t, db), nil }
	calls := 0
	m.breakoutCAS = func(_ context.Context, _ string, before, after vlanChangeDB) (bool, error) {
		for k, v := range before {
			if !reflect.DeepEqual(db[k], v) {
				return false, nil
			}
		}
		// A transition (or its rollback) deletes PORT entries.
		for k := range before {
			if strings.HasPrefix(k, "PORT|") && after[k] == nil {
				calls++
				break
			}
		}
		db = vlanAuthorityReplaceTarget(db, before, cloneBreakoutDB(after))
		return true, nil
	}
	m.verifyBreakoutRuntime = func(context.Context, *breakoutPlatform, vlanChangeDB) error { return nil }
	m.breakoutOIDs = func(_ context.Context, names []string) map[string]string {
		out := map[string]string{}
		for _, n := range names {
			out[n] = "oid:0x1000000000" + strings.TrimPrefix(n, "Ethernet")
		}
		return out
	}
	m.breakoutRemoved = func(context.Context, []string, map[string]string) (bool, error) { return true, nil }
	m.breakoutBusy = func(context.Context, []string, map[string]string) ([]string, error) { return nil, nil }
	return m, &db, &calls, saves
}

func TestBreakoutConfigurationVerificationIndependent(t *testing.T) {
	for _, tc := range []string{"runtime absent", "wrong lanes", "wrong speed", "wrong index", "wrong subport", "extra child", "unstable"} {
		t.Run(tc, func(t *testing.T) {
			m, db, _, _ := breakoutFixture(t)
			m.verifyBreakoutRuntime = func(context.Context, *breakoutPlatform, vlanChangeDB) error {
				if tc == "unstable" {
					(*db)["PORT|Ethernet0"]["speed"] = "1"
				}
				return fmt.Errorf("runtime absent")
			}
			switch tc {
			case "wrong lanes":
				(*db)["PORT|Ethernet0"]["lanes"] = "52,51,50,49"
			case "wrong speed":
				(*db)["PORT|Ethernet0"]["speed"] = "25000"
			case "wrong index":
				(*db)["PORT|Ethernet0"]["index"] = "99"
			case "wrong subport":
				(*db)["PORT|Ethernet0"]["subport"] = "8"
			case "extra child":
				(*db)["PORT|Ethernet1"] = map[string]string{"lanes": "50", "speed": "25000"}
			}
			got, s := m.GetPortBreakout(t.Context(), "Ethernet0")
			if s != nil || got.ConfigurationVerified != (tc == "runtime absent") || got.RuntimeVerified || got.PersistenceVerified {
				t.Fatalf("config evidence: %+v %+v", got, s)
			}
		})
	}
}

func cloneBreakoutDB(db vlanChangeDB) vlanChangeDB {
	out := vlanChangeDB{}
	for k, v := range db {
		out[k] = maps.Clone(v)
	}
	return out
}

func splitRequest() *agent.PortBreakoutRequest {
	return &agent.PortBreakoutRequest{Port: "Ethernet0", Mode: "4x25G[10G]", ChildAdminState: "down"}
}

func TestBreakoutSplitAndNoop(t *testing.T) {
	m, db, calls, saves := breakoutFixture(t)
	unrelated := maps.Clone((*db)["PORT|Ethernet4"])
	got, status := m.ReconcilePortBreakout(t.Context(), splitRequest())
	if status != nil || !got.RuntimeVerified || !got.PersistenceVerified || got.Pending || len(got.Children) != 4 {
		t.Fatalf("split: %+v %+v", got, status)
	}
	for _, child := range got.Children {
		wantAdmin := "down"
		if child.Name == "Ethernet0" {
			wantAdmin = "up"
		}
		if child.AdminState != wantAdmin || child.MTU != "9100" {
			t.Fatalf("recreated child attributes: %+v", child)
		}
	}
	if (*db)["PORT|Ethernet0"]["alias"] != "my-port" || (*db)["PORT|Ethernet0"]["description"] != "keep" || !reflect.DeepEqual(unrelated, (*db)["PORT|Ethernet4"]) {
		t.Fatal("attributes lost or unrelated port modified")
	}
	(*db)["PORT|Ethernet0"]["admin_status"] = "up"
	got, status = m.ReconcilePortBreakout(t.Context(), splitRequest())
	if status != nil || *calls != 1 || *saves != 1 || !got.ConfigurationVerified || !got.RuntimeVerified || !got.PersistenceVerified || (*db)["PORT|Ethernet0"]["admin_status"] != "up" {
		t.Fatalf("confirmed no-op must freshly verify without resave/reset: %+v %+v %d %d", got, status, *calls, *saves)
	}
}

func TestBreakoutPreservesSurvivingAdmin(t *testing.T) {
	for _, tc := range []struct{ old, requested string }{{"up", "down"}, {"down", "up"}, {"", "up"}} {
		t.Run(tc.old+" to "+tc.requested, func(t *testing.T) {
			m, db, _, _ := breakoutFixture(t)
			(*db)["PORT|Ethernet0"]["admin_status"] = tc.old
			if tc.old == "" {
				delete((*db)["PORT|Ethernet0"], "admin_status")
			}
			r := splitRequest()
			r.ChildAdminState = tc.requested
			got, s := m.ReconcilePortBreakout(t.Context(), r)
			if s != nil {
				t.Fatal(s)
			}
			for _, child := range got.Children {
				want := tc.requested
				if child.Name == "Ethernet0" {
					want = tc.old
					if want == "" {
						want = "down"
					}
				}
				if child.AdminState != want {
					t.Fatalf("%s admin %s want %s", child.Name, child.AdminState, want)
				}
			}
		})
	}
}

func TestBreakoutSaveRecovery(t *testing.T) {
	m, _, calls, _ := breakoutFixture(t)
	m.saveConfig = func(context.Context) *agent.Status { return &agent.Status{Code: 500, Message: "failed"} }
	got, status := m.ReconcilePortBreakout(t.Context(), splitRequest())
	if status == nil || !got.Pending || !got.ConfigurationVerified || !got.RuntimeVerified {
		t.Fatalf("save failure: %+v %+v", got, status)
	}
	// Discard volatile state as on restart, retaining only configured dependencies.
	m.configDirty = false
	m.saveConfig = func(context.Context) *agent.Status { return nil }
	got, status = m.ReconcilePortBreakout(t.Context(), splitRequest())
	if status != nil || !got.ConfigurationVerified || !got.PersistenceVerified || got.Pending || *calls != 1 {
		t.Fatalf("recovery: %+v %+v calls %d", got, status, *calls)
	}
}

func TestBreakoutPreflight(t *testing.T) {
	for _, tc := range []struct{ name, key, field, value string }{
		{"VLAN", "VLAN_MEMBER|Vlan100|Ethernet0", "tagging_mode", "tagged"},
		{"LAG", "PORTCHANNEL_MEMBER|PortChannel1|Ethernet0", "NULL", "NULL"},
		{"routed", "INTERFACE|Ethernet0|10.0.0.1/24", "NULL", "NULL"},
		{"ACL", "ACL_TABLE|test", "ports", "Ethernet0,Ethernet4"},
		{"future child", "OTHER|Ethernet1", "x", "x"},
		{"unknown", "OTHER|test", "ports", "all"},
		{"legacy VLAN selector", "VLAN|Vlan100", "members@", "all"},
		{"opaque VLAN member", "VLAN_MEMBER|Vlan100|all", "tagging_mode", "tagged"},
		{"unknown LAG selector", "PORTCHANNEL|PortChannel1", "members", "all"},
		{"alias reference", "OTHER|test", "target", "my-port"},
		{"overlap", "PORT|Ethernet99", "lanes", "49"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, db, calls, saves := breakoutFixture(t)
			(*db)[tc.key] = map[string]string{tc.field: tc.value}
			if _, status := m.ReconcilePortBreakout(t.Context(), splitRequest()); status == nil {
				t.Fatal("dependency accepted")
			}
			if *calls != 0 || *saves != 0 {
				t.Fatal("preflight mutated")
			}
		})
	}
}

func TestBreakoutValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request *agent.PortBreakoutRequest
	}{
		{"nil", nil}, {"abstract", &agent.PortBreakoutRequest{Port: "eth0-0", Mode: "4x25G[10G]", ChildAdminState: "down"}},
		{"mode not exact", &agent.PortBreakoutRequest{Port: "Ethernet0", Mode: "4x25G", ChildAdminState: "down"}},
		{"state", &agent.PortBreakoutRequest{Port: "Ethernet0", Mode: "4x25G[10G]", ChildAdminState: "Up"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, calls, _ := breakoutFixture(t)
			if _, s := m.ReconcilePortBreakout(t.Context(), tc.request); s == nil || *calls != 0 {
				t.Fatal("invalid request accepted")
			}
		})
	}
	m, _, calls, _ := breakoutFixture(t)
	m.breakoutJournalDir = ""
	if _, s := m.ReconcilePortBreakout(t.Context(), splitRequest()); s == nil || *calls != 0 {
		t.Fatal("write without journal")
	}
}

func TestBreakoutMerge(t *testing.T) {
	m, db, calls, _ := breakoutFixture(t)
	if _, status := m.ReconcilePortBreakout(t.Context(), splitRequest()); status != nil {
		t.Fatal(status)
	}
	(*db)["PORT|Ethernet0"]["admin_status"] = "down"
	got, status := m.ReconcilePortBreakout(t.Context(), &agent.PortBreakoutRequest{Port: "Ethernet0", Mode: "1x100G[40G]", ChildAdminState: "up"})
	if status != nil || len(got.Children) != 1 || got.Children[0].AdminState != "down" || got.Children[0].MTU != "9100" || *calls != 2 {
		t.Fatalf("merge: %+v %+v", got, status)
	}
	for i := 1; i < 4; i++ {
		if (*db)[fmt.Sprint("PORT|Ethernet", i)] != nil {
			t.Fatal("merged child left behind")
		}
	}
	if (*db)["PORT|Ethernet0"]["lanes"] != "49,50,51,52" || (*db)["BREAKOUT_CFG|Ethernet0"]["brkout_mode"] != "1x100G[40G]" {
		t.Fatalf("merged layout: %v", *db)
	}
}

func TestBreakoutRuntimeEvidence(t *testing.T) {
	for _, tc := range []string{"exact carrier down", "wrong lanes", "wrong speed", "missing APPL", "stale APPL", "stale kernel", "missing kernel", "foreign lanes", "unknown netlink error", "missing STATE"} {
		t.Run(tc, func(t *testing.T) {
			m, dbs, _ := newTestAgent(t)
			p := &breakoutPlatform{Port: "Ethernet0", Lanes: "49,50", DefaultMode: "1x50G", Modes: map[string]vlanChangeDB{
				"1x50G": {"Ethernet0": {"lanes": "49,50", "speed": "50000"}},
				"2x25G": {"Ethernet0": {"lanes": "49", "speed": "25000"}, "Ethernet1": {"lanes": "50", "speed": "25000"}},
			}}
			target := vlanChangeDB{"PORT|Ethernet0": {"lanes": "49,50", "speed": "50000", "admin_status": "up", "mtu": "9100"}}
			dbs["APPL_DB"].hashes["PORT_TABLE:Ethernet0"] = maps.Clone(target["PORT|Ethernet0"])
			dbs["APPL_DB"].hashes["PORT_TABLE:Ethernet0"]["oper_status"] = "down"
			if tc != "missing STATE" {
				dbs["STATE_DB"].hashes["PORT_TABLE|Ethernet0"] = map[string]string{"state": "ok"}
			}
			m.linkByName = func(name string) (netlink.Link, error) {
				if tc == "unknown netlink error" && name == "Ethernet1" {
					return nil, fmt.Errorf("permission denied")
				}
				if name == "Ethernet1" && tc != "stale kernel" || name == "Ethernet0" && tc == "missing kernel" {
					return nil, netlink.LinkNotFoundError{}
				}
				return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}, nil
			}
			switch tc {
			case "wrong lanes":
				dbs["APPL_DB"].hashes["PORT_TABLE:Ethernet0"]["lanes"] = "50,49"
			case "wrong speed":
				dbs["APPL_DB"].hashes["PORT_TABLE:Ethernet0"]["speed"] = "25000"
			case "missing APPL":
				delete(dbs["APPL_DB"].hashes, "PORT_TABLE:Ethernet0")
			case "stale APPL":
				dbs["APPL_DB"].hashes["PORT_TABLE:Ethernet1"] = map[string]string{"lanes": "50", "speed": "25000"}
			case "foreign lanes":
				dbs["APPL_DB"].hashes["PORT_TABLE:Ethernet99"] = map[string]string{"lanes": "49", "speed": "25000"}
			}
			err := m.checkBreakoutRuntime(t.Context(), p, target)
			if (err == nil) != (tc == "exact carrier down") {
				t.Fatalf("runtime check: %v", err)
			}
		})
	}
}

func TestBreakoutRecoveryForeignOrChangedRequest(t *testing.T) {
	for _, tc := range []string{"foreign target", "foreign unrelated", "changed mode", "changed admin", "platform changed"} {
		t.Run(tc, func(t *testing.T) {
			m, db, calls, _ := breakoutFixture(t)
			m.saveConfig = func(context.Context) *agent.Status { return &agent.Status{Code: 500} }
			if _, s := m.ReconcilePortBreakout(t.Context(), splitRequest()); s == nil {
				t.Fatal("expected pending save")
			}
			request := splitRequest()
			switch tc {
			case "foreign target":
				(*db)["PORT|Ethernet0"]["description"] = "foreign"
			case "foreign unrelated":
				(*db)["PORT|Ethernet4"]["admin_status"] = "down"
			case "changed mode":
				request.Mode = "1x100G[40G]"
			case "changed admin":
				request.ChildAdminState = "up"
			case "platform changed":
				p, _ := m.resolveBreakout(t.Context(), "Ethernet0", nil)
				p.Modes["4x25G[10G]"]["Ethernet0"]["alias"] = "different"
				p.NativeModes["4x25G[10G]"]["Ethernet0"]["alias"] = "different"
			}
			m.saveConfig = func(context.Context) *agent.Status { t.Fatal("unsafe save"); return nil }
			got, status := m.ReconcilePortBreakout(t.Context(), request)
			if status == nil || !got.Pending || *calls != 1 {
				t.Fatalf("foreign recovery: %+v %+v", got, status)
			}
		})
	}
}

func TestBreakoutJournalsBlockBothDirections(t *testing.T) {
	m, _, calls, saves := breakoutFixture(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	m.journalDir = dir
	j, err := m.lockVLANAuthorityJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	request := agent.VLANAuthorityRequest{OwnerID: "owner", VLAN: &agent.VLAN{ID: 100}}
	r := &vlanAuthorityRecord{Version: 1, VLANID: 100, OwnerID: "owner", Pending: &vlanAuthorityPending{Request: request, Before: vlanChangeDB{}, After: vlanAuthorityDesired(&request), PreHash: strings.Repeat("a", 64), PostHash: strings.Repeat("b", 64)}}
	if err := j.store(r); err != nil {
		t.Fatal(err)
	}
	j.close()
	if _, s := m.ReconcilePortBreakout(t.Context(), splitRequest()); s == nil || *calls != 0 || *saves != 0 {
		t.Fatal("breakout bypassed pending authority")
	}
	j, err = m.lockVLANAuthorityJournal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := j.remove(100); err != nil {
		t.Fatal(err)
	}
	j.close()
	m.saveConfig = func(context.Context) *agent.Status { return &agent.Status{Code: 500, Message: "failed"} }
	if _, s := m.ReconcilePortBreakout(t.Context(), splitRequest()); s == nil {
		t.Fatal("expected pending save")
	}
	if _, s := m.ReconcileVLANAuthority(t.Context(), &request); s == nil || !strings.Contains(s.Message, "pending breakout") {
		t.Fatalf("authority bypassed pending breakout: %+v", s)
	}
	if _, s := m.SetInterfaceAdminStatus(t.Context(), &agent.Interface{Name: "eth1-0", AdminStatus: agent.StatusDown}); s == nil || !strings.Contains(s.Message, "pending breakout") {
		t.Fatalf("setter bypassed pending breakout: %+v", s)
	}
}

func TestBreakoutJournalCorruptionAndDurability(t *testing.T) {
	for _, tc := range []string{"corrupt", "public", "symlink", "fsync failure", "unknown record"} {
		t.Run(tc, func(t *testing.T) {
			m, _, calls, saves := breakoutFixture(t)
			if _, s := m.ReconcilePortBreakout(t.Context(), splitRequest()); s != nil {
				t.Fatal(s)
			}
			path := filepath.Join(m.breakoutJournalDir, "breakout.json")
			switch tc {
			case "unknown record":
				if err := os.Rename(path, filepath.Join(m.breakoutJournalDir, "foreign.json")); err != nil {
					t.Fatal(err)
				}
			case "corrupt":
				if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			case "public":
				if err := os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Rename(path, path+".original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path+".original", path); err != nil {
					t.Fatal(err)
				}
			case "fsync failure":
				m.journalSync = func(*os.File) error { return fmt.Errorf("fsync failed") }
			}
			if _, s := m.ReconcilePortBreakout(t.Context(), splitRequest()); s == nil {
				t.Fatal("unsafe journal allowed writes")
			}
			if s := m.SaveConfig(t.Context()); s == nil {
				t.Fatal("unsafe journal allowed ordinary save")
			}
			if *calls != 1 || *saves != 1 {
				t.Fatal("mutation after corrupt journal")
			}
		})
	}
}

// A transition whose runtime does not converge is rolled back within the
// request: the previous layout is restored, nothing is saved, and the same
// request is latched until it changes.
func TestBreakoutConvergenceRollsBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, db, calls, saves := breakoutFixture(t)
		before := cloneBreakoutDB(*db)
		m.verifyBreakoutRuntime = func(_ context.Context, _ *breakoutPlatform, target vlanChangeDB) error {
			if target["BREAKOUT_CFG|Ethernet0"]["brkout_mode"] == "4x25G[10G]" {
				return fmt.Errorf("not converged")
			}
			return nil
		}
		start := time.Now()
		got, status := m.ReconcilePortBreakout(t.Context(), splitRequest())
		if status == nil || got.Pending || !strings.Contains(status.Message, "rolled back") || *calls != 2 || *saves != 0 || time.Since(start) != breakoutConvergenceTimeout {
			t.Fatalf("convergence rollback: %+v %+v calls=%d %s", got, status, *calls, time.Since(start))
		}
		if !reflect.DeepEqual(before, *db) {
			t.Fatalf("previous layout not restored:\n%v\n%v", before, *db)
		}
		got, status = m.ReconcilePortBreakout(t.Context(), splitRequest())
		if status == nil || !strings.Contains(status.Message, "not attempted again") || *calls != 2 {
			t.Fatalf("rolled-back request retried: %+v %+v", got, status)
		}
		if s := m.SaveConfig(t.Context()); s != nil {
			t.Fatalf("a completed rollback must not block other writes: %+v", s)
		}
		m.verifyBreakoutRuntime = func(context.Context, *breakoutPlatform, vlanChangeDB) error { return nil }
		changed := splitRequest()
		changed.ChildAdminState = "up"
		if got, status := m.ReconcilePortBreakout(t.Context(), changed); status != nil || !got.PersistenceVerified {
			t.Fatalf("changed request after rollback: %+v %+v", got, status)
		}
	})
}

func TestBreakoutSaveFailureMustNotClaimStaleConfiguration(t *testing.T) {
	m, db, _, _ := breakoutFixture(t)
	m.saveConfig = func(context.Context) *agent.Status {
		(*db)["PORT|Ethernet0"]["lanes"] = "99"
		return &agent.Status{Code: 500}
	}
	got, s := m.ReconcilePortBreakout(t.Context(), splitRequest())
	if s == nil || got.ConfigurationVerified || got.RuntimeVerified || got.PersistenceVerified {
		t.Fatalf("stale evidence: %+v %+v", got, s)
	}
}

func TestBreakoutSerializationThroughSave(t *testing.T) {
	m, _, _, _ := breakoutFixture(t)
	saving := make(chan struct{})
	release := make(chan struct{})
	done := make(chan *agent.Status, 1)
	m.saveConfig = func(context.Context) *agent.Status { close(saving); <-release; return nil }
	go func() { _, s := m.ReconcilePortBreakout(t.Context(), splitRequest()); done <- s }()
	<-saving
	if m.configMutex.TryLock() {
		m.configMutex.Unlock()
		t.Fatal("mutex released before save completed")
	}
	// Another backend process cannot bypass the filesystem lock either.
	other := &SonicAgent{breakoutJournalDir: m.breakoutJournalDir}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if j, err := other.lockBreakoutJournal(ctx); err == nil {
		j.close()
		t.Fatal("journal lock released before save completed")
	}
	close(release)
	if s := <-done; s != nil {
		t.Fatal(s)
	}
}

func TestBreakoutObservationDoesNotSave(t *testing.T) {
	m, db, _, saves := breakoutFixture(t)
	got, status := m.GetPortBreakout(t.Context(), "Ethernet0")
	if status != nil || !got.RuntimeVerified || got.PersistenceVerified || *saves != 0 {
		t.Fatalf("unrecorded observation: %+v %+v", got, status)
	}
	if _, s := m.ReconcilePortBreakout(t.Context(), splitRequest()); s != nil {
		t.Fatal(s)
	}
	got, status = m.GetPortBreakout(t.Context(), "Ethernet0")
	if status != nil || !got.PersistenceVerified || *saves != 1 {
		t.Fatalf("recorded observation: %+v %+v", got, status)
	}
	(*db)["PORT|Ethernet4"]["admin_status"] = "down"
	got, status = m.GetPortBreakout(t.Context(), "Ethernet0")
	if status != nil || got.PersistenceVerified || *saves != 1 {
		t.Fatalf("stale persistence observation: %+v %+v", got, status)
	}
}

func TestBreakoutObservationRechecksSnapshot(t *testing.T) {
	m, db, _, _ := breakoutFixture(t)
	if _, s := m.ReconcilePortBreakout(t.Context(), splitRequest()); s != nil {
		t.Fatal(s)
	}
	m.verifyBreakoutRuntime = func(context.Context, *breakoutPlatform, vlanChangeDB) error {
		(*db)["PORT|Ethernet0"]["speed"] = "10000"
		return nil
	}
	got, s := m.GetPortBreakout(t.Context(), "Ethernet0")
	if s == nil && (got.RuntimeVerified || got.PersistenceVerified) {
		t.Fatalf("stale snapshot verified: %+v", got)
	}
}

func TestBreakoutPendingWriteFailureDoesNotDispatch(t *testing.T) {
	m, _, calls, saves := breakoutFixture(t)
	syncs := 0
	m.journalSync = func(f *os.File) error {
		syncs++
		if syncs == 2 {
			return fmt.Errorf("intent directory fsync failed")
		}
		return f.Sync()
	}
	got, s := m.ReconcilePortBreakout(t.Context(), splitRequest())
	if s == nil || !got.Pending || *calls != 0 || *saves != 0 {
		t.Fatalf("intent failure dispatched: %+v %+v", got, s)
	}
	m.journalSync = nil
	// The uncertain intent is resolved by restoring the recorded previous
	// layout (unchanged here), never by dispatching the transition.
	got, s = m.ReconcilePortBreakout(t.Context(), splitRequest())
	if s == nil || got.Pending || !strings.Contains(s.Message, "rolled back") || *calls != 0 || *saves != 0 {
		t.Fatalf("uncertain intent blindly dispatched on retry: %+v %+v", got, s)
	}
}

func TestBreakoutJournalConfiguration(t *testing.T) {
	m := &SonicAgent{}
	for _, dir := range []string{"", "relative"} {
		if err := m.ConfigureBreakoutJournal(dir); err == nil {
			t.Fatal("unsafe journal configured")
		}
	}
	dir := filepath.Join(t.TempDir(), "private")
	err := m.ConfigureBreakoutJournal(dir)
	if os.Geteuid() != 0 {
		if err == nil {
			t.Fatal("non-root journal configured")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ConfigureBreakoutJournal(dir); err != nil {
		t.Fatal(err)
	}
	if err := m.ConfigureBreakoutJournal(filepath.Join(t.TempDir(), "other")); err == nil {
		t.Fatal("journal path changed")
	}
	if err := m.ConfigureVLANAuthorityJournal(dir); err == nil {
		t.Fatal("shared journal directories accepted")
	}
}

func TestBreakoutPlatformValidation(t *testing.T) {
	for _, tc := range []string{"overlap", "missing lane", "foreign lane", "speed", "missing default", "child name"} {
		t.Run(tc, func(t *testing.T) {
			m, _, _, _ := breakoutFixture(t)
			p, _ := m.resolveBreakout(t.Context(), "Ethernet0", nil)
			switch tc {
			case "overlap":
				p.Modes["4x25G[10G]"]["Ethernet1"]["lanes"] = "49"
			case "missing lane":
				delete(p.Modes["4x25G[10G]"], "Ethernet1")
			case "foreign lane":
				p.Modes["4x25G[10G]"]["Ethernet1"]["lanes"] = "99"
			case "speed":
				p.Modes["4x25G[10G]"]["Ethernet1"]["speed"] = "0"
			case "missing default":
				p.DefaultMode = "1x40G"
			case "child name":
				p.Modes["4x25G[10G]"]["eth1"] = p.Modes["4x25G[10G]"]["Ethernet1"]
				delete(p.Modes["4x25G[10G]"], "Ethernet1")
			}
			if err := validateBreakoutPlatform(p); err == nil {
				t.Fatal("unsafe platform capability accepted")
			}
		})
	}
}

func TestBreakoutWaitsForRuntimeUsers(t *testing.T) {
	m, db, calls, saves := breakoutFixture(t)
	before := cloneBreakoutDB(*db)
	m.breakoutBusy = func(_ context.Context, names []string, oids map[string]string) ([]string, error) {
		if !reflect.DeepEqual(names, []string{"Ethernet0"}) || oids["Ethernet0"] == "" {
			t.Errorf("checked %v %v", names, oids)
		}
		return []string{"APPL_DB INTF_TABLE:Ethernet0", "ASIC_DB router interface on Ethernet0"}, nil
	}
	got, status := m.ReconcilePortBreakout(t.Context(), splitRequest())
	if status == nil || got.Pending || !strings.Contains(status.Message, "orchagent still holds APPL_DB INTF_TABLE:Ethernet0, ASIC_DB router interface on Ethernet0") || *calls != 0 || *saves != 0 {
		t.Fatalf("busy ports: %+v %+v calls=%d", got, status, *calls)
	}
	if !reflect.DeepEqual(before, *db) {
		t.Fatal("a waiting breakout changed CONFIG_DB")
	}
	m.breakoutBusy = func(context.Context, []string, map[string]string) ([]string, error) { return nil, nil }
	if got, status := m.ReconcilePortBreakout(t.Context(), splitRequest()); status != nil || !got.PersistenceVerified {
		t.Fatalf("the same request once the ports are free: %+v %+v", got, status)
	}
}

// The OIDs of the ports a transition deletes are in the journal before the
// first write, so a rollback after a crash waits for ASIC_DB too.
func TestBreakoutJournalsOIDsBeforeFirstWrite(t *testing.T) {
	m, _, _, _ := breakoutFixture(t)
	cas := m.breakoutCAS
	checked := false
	m.breakoutCAS = func(ctx context.Context, raw string, before, after vlanChangeDB) (bool, error) {
		if !checked {
			checked = true
			raw, err := os.ReadFile(filepath.Join(m.breakoutJournalDir, "breakout.json"))
			if err != nil {
				t.Fatal(err)
			}
			var r breakoutRecord
			if err := json.Unmarshal(raw, &r); err != nil {
				t.Fatal(err)
			}
			if r.OIDs["Ethernet0"] != "oid:0x10000000000" || r.Phase != breakoutPhaseApplying {
				t.Errorf("journal before the first write: phase %s, OIDs %v", r.Phase, r.OIDs)
			}
		}
		return cas(ctx, raw, before, after)
	}
	if got, status := m.ReconcilePortBreakout(t.Context(), splitRequest()); status != nil || !got.PersistenceVerified || !checked {
		t.Fatalf("split: %+v %+v", got, status)
	}
}
