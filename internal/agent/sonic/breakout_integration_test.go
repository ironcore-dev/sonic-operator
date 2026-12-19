//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/redis/go-redis/v9"
	"github.com/vishvananda/netlink"
)

// breakoutRedisPool gives the agent every database it reads on the
// disposable Redis, so nothing can fall back to a host Redis.
func breakoutRedisPool(t *testing.T, rdb *redis.Client) map[string]*redis.Client {
	t.Helper()
	pool := map[string]*redis.Client{"CONFIG_DB": rdb}
	for _, name := range []string{"APPL_DB", "ASIC_DB", "COUNTERS_DB", "STATE_DB"} {
		opts := *rdb.Options()
		opts.DB = getRedisDBIDByName(name)
		c := redis.NewClient(&opts)
		t.Cleanup(func() { _ = c.Close() })
		pool[name] = c
	}
	return pool
}

// fakeOrchagent plays portsyncd and orchagent on the disposable Redis: a
// PORT entry in CONFIG_DB becomes a PORT_TABLE entry in APPL_DB and STATE_DB,
// a COUNTERS_PORT_NAME_MAP OID and an ASIC_DB port object; a deleted PORT
// entry removes all of them. Stall keeps deleted ports in place.
type fakeOrchagent struct {
	mu     sync.Mutex
	pool   map[string]*redis.Client
	names  []string
	next   int
	oids   map[string]string
	stall  bool
	kernel map[string]bool
}

func startFakeOrchagent(t *testing.T, m *SonicAgent, names ...string) *fakeOrchagent {
	t.Helper()
	o := &fakeOrchagent{pool: m.clientPool, names: names, oids: map[string]string{}, kernel: map[string]bool{}}
	o.sync(t.Context())
	m.linkByName = func(name string) (netlink.Link, error) {
		o.mu.Lock()
		defer o.mu.Unlock()
		if !o.kernel[name] {
			return nil, netlink.LinkNotFoundError{}
		}
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			o.sync(ctx)
			time.Sleep(10 * time.Millisecond)
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	return o
}

func (o *fakeOrchagent) setStall(stall bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.stall = stall
}

func (o *fakeOrchagent) sync(ctx context.Context) {
	o.mu.Lock()
	defer o.mu.Unlock()
	cfg, appl, state, asic, counters := o.pool["CONFIG_DB"], o.pool["APPL_DB"], o.pool["STATE_DB"], o.pool["ASIC_DB"], o.pool["COUNTERS_DB"]
	for _, name := range o.names {
		fields, err := cfg.HGetAll(ctx, "PORT|"+name).Result()
		if err != nil {
			return
		}
		oid := o.oids[name]
		if len(fields) == 0 {
			if o.stall || oid == "" {
				continue
			}
			_ = appl.Del(ctx, "PORT_TABLE:"+name).Err()
			_ = state.Del(ctx, "PORT_TABLE|"+name).Err()
			_ = asic.Del(ctx, "ASIC_STATE:SAI_OBJECT_TYPE_PORT:"+oid).Err()
			_ = asic.HDel(ctx, "VIDTORID", oid).Err()
			_ = counters.HDel(ctx, "COUNTERS_PORT_NAME_MAP", name).Err()
			delete(o.oids, name)
			delete(o.kernel, name)
			continue
		}
		if oid == "" {
			// Adopt an OID seeded by the test, else allocate one.
			oid, _ = counters.HGet(ctx, "COUNTERS_PORT_NAME_MAP", name).Result()
			if oid == "" {
				o.next++
				oid = fmt.Sprintf("oid:0x2000000000%03d", o.next)
			}
			o.oids[name] = oid
		}
		if current, err := appl.HGetAll(ctx, "PORT_TABLE:"+name).Result(); err == nil && !maps.Equal(current, fields) {
			// portsyncd replaces the entry atomically.
			_, _ = appl.TxPipelined(ctx, func(p redis.Pipeliner) error {
				p.Del(ctx, "PORT_TABLE:"+name)
				p.HSet(ctx, "PORT_TABLE:"+name, fields)
				return nil
			})
		}
		_ = state.HSet(ctx, "PORT_TABLE|"+name, "state", "ok").Err()
		attrs := map[string]string{"SAI_PORT_ATTR_SPEED": fields["speed"]}
		if mtu, err := strconv.Atoi(fields["mtu"]); err == nil {
			attrs["SAI_PORT_ATTR_MTU"] = strconv.Itoa(mtu + 22)
		}
		_ = asic.HSet(ctx, "ASIC_STATE:SAI_OBJECT_TYPE_PORT:"+oid, attrs).Err()
		_ = asic.HSet(ctx, "VIDTORID", oid, "oid:0xabc"+strings.TrimPrefix(oid, "oid:0x")).Err()
		_ = counters.HSet(ctx, "COUNTERS_PORT_NAME_MAP", name, oid).Err()
		o.kernel[name] = true
	}
}

// breakoutRedisFixture loads the unit fixture into disposable Redis and
// drives it through the native path: CONFIG_DB CAS, OID lookup, removal
// wait and runtime evidence all run against Redis.
func breakoutRedisFixture(t *testing.T) (*SonicAgent, *redis.Client, *vlanChangeDB, *fakeOrchagent, *[]byte) {
	t.Helper()
	rdb := newVLANRedis(t)
	m, initial, _, _ := breakoutFixture(t)
	m.clientPool = breakoutRedisPool(t, rdb)
	m.breakoutSnapshot, m.breakoutCAS, m.verifyBreakoutRuntime, m.breakoutOIDs, m.breakoutRemoved, m.breakoutBusy = nil, nil, nil, nil, nil, nil
	for key, fields := range *initial {
		if err := rdb.HSet(t.Context(), key, fields).Err(); err != nil {
			t.Fatal(err)
		}
	}
	p, _ := m.resolveBreakout(t.Context(), "Ethernet0", nil)
	names := []string{"Ethernet4"}
	for name := range breakoutNames(p) {
		names = append(names, name)
	}
	o := startFakeOrchagent(t, m, names...)
	saved := new([]byte)
	m.saveConfig = func(ctx context.Context) *agent.Status {
		db, _, err := m.readBreakoutDB(ctx)
		if err != nil {
			return &agent.Status{Code: 500, Message: err.Error()}
		}
		*saved = portConfigJSON(t, db)
		return nil
	}
	m.readSavedPortConfig = func() ([]byte, error) { return *saved, nil }
	return m, rdb, initial, o, saved
}

func breakoutRedisDump(t *testing.T, rdb *redis.Client) vlanChangeDB {
	t.Helper()
	keys, err := rdb.Keys(t.Context(), "*").Result()
	if err != nil {
		t.Fatal(err)
	}
	out := vlanChangeDB{}
	for _, key := range keys {
		if key == "CONFIG_DB_INITIALIZED" {
			continue
		}
		fields, err := rdb.HGetAll(t.Context(), key).Result()
		if err != nil {
			t.Fatal(err)
		}
		out[key] = fields
	}
	return out
}

func breakoutRedisLoad(t *testing.T, rdb *redis.Client, db vlanChangeDB) {
	t.Helper()
	if err := rdb.FlushDB(t.Context()).Err(); err != nil {
		t.Fatal(err)
	}
	for key, fields := range db {
		if err := rdb.HSet(t.Context(), key, fields).Err(); err != nil {
			t.Fatal(err)
		}
	}
}

// Split and merge through the native path on Redis, with a save failure and
// a restarted agent that finishes the confirmed transition from the journal
// without applying it again.
func TestBreakoutRedisSplitMergeAndRecovery(t *testing.T) {
	m, rdb, initial, _, saved := breakoutRedisFixture(t)
	save := m.saveConfig
	m.saveConfig = func(context.Context) *agent.Status { return &agent.Status{Code: 500} }
	got, status := m.ReconcilePortBreakout(t.Context(), splitRequest())
	if status == nil || !got.RuntimeVerified || !got.Pending {
		t.Fatalf("save failure: %+v %+v", got, status)
	}
	split := breakoutRedisDump(t, rdb)
	want := map[string]map[string]string{
		"PORT|Ethernet0": {"lanes": "49", "speed": "25000", "alias": "my-port", "index": "1", "subport": "1", "admin_status": "up", "mtu": "9100", "description": "keep"},
		"PORT|Ethernet1": {"lanes": "50", "speed": "25000", "alias": "Ethernet1", "index": "1", "subport": "2", "admin_status": "down", "mtu": "9100"},
		"PORT|Ethernet2": {"lanes": "51", "speed": "25000", "alias": "Ethernet2", "index": "1", "subport": "3", "admin_status": "down", "mtu": "9100"},
		"PORT|Ethernet3": {"lanes": "52", "speed": "25000", "alias": "Ethernet3", "index": "1", "subport": "4", "admin_status": "down", "mtu": "9100"},
	}
	for key, fields := range want {
		if !maps.Equal(split[key], fields) {
			t.Errorf("%s: %v want %v", key, split[key], fields)
		}
	}
	if split["BREAKOUT_CFG|Ethernet0"]["brkout_mode"] != "4x25G[10G]" || !maps.Equal(split["PORT|Ethernet4"], (*initial)["PORT|Ethernet4"]) {
		t.Fatalf("split layout: %v", split)
	}
	restarted := &SonicAgent{clientPool: m.clientPool, breakoutJournalDir: m.breakoutJournalDir, resolveBreakout: m.resolveBreakout, linkByName: m.linkByName,
		saveConfig: save, readSavedPortConfig: m.readSavedPortConfig,
		breakoutCAS: func(context.Context, string, vlanChangeDB, vlanChangeDB) (bool, error) {
			t.Fatal("confirmed transition applied again after restart")
			return false, nil
		}}
	got, status = restarted.ReconcilePortBreakout(t.Context(), splitRequest())
	if status != nil || !got.PersistenceVerified || got.Pending || len(*saved) == 0 {
		t.Fatalf("restart recovery: %+v %+v", got, status)
	}
	if after := breakoutRedisDump(t, rdb); !reflect.DeepEqual(split, after) {
		t.Fatal("recovery changed CONFIG_DB")
	}
	// Merge back.
	m.saveConfig = save
	got, status = m.ReconcilePortBreakout(t.Context(), &agent.PortBreakoutRequest{Port: "Ethernet0", Mode: "1x100G[40G]", ChildAdminState: "down"})
	if status != nil || !got.PersistenceVerified {
		t.Fatalf("merge: %+v %+v", got, status)
	}
	merged := breakoutRedisDump(t, rdb)
	if !maps.Equal(merged["PORT|Ethernet0"], map[string]string{"lanes": "49,50,51,52", "speed": "100000", "alias": "my-port", "index": "1", "subport": "0", "admin_status": "up", "mtu": "9100", "description": "keep"}) {
		t.Fatalf("merged parent: %v", merged["PORT|Ethernet0"])
	}
	for _, name := range []string{"Ethernet1", "Ethernet2", "Ethernet3"} {
		if merged["PORT|"+name] != nil {
			t.Fatalf("%s left behind", name)
		}
	}
}

// A failure after the old ports are deleted rolls back within the request,
// in the same safe order, and leaves CONFIG_DB as it was.
func TestBreakoutRedisRollbackInRequest(t *testing.T) {
	m, rdb, _, o, saved := breakoutRedisFixture(t)
	before := breakoutRedisDump(t, rdb)
	// orchagent does not remove the deleted parent in time.
	o.setStall(true)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	go func() { <-ctx.Done(); o.setStall(false) }()
	got, status := m.ReconcilePortBreakout(ctx, splitRequest())
	if status == nil || !strings.Contains(status.Message, "rolled back") || got.Pending || len(*saved) != 0 {
		t.Fatalf("rollback: %+v %+v", got, status)
	}
	if after := breakoutRedisDump(t, rdb); !reflect.DeepEqual(before, after) {
		t.Fatalf("CONFIG_DB not restored:\n%v\n%v", before, after)
	}
	// The same request is not attempted again; a changed one is.
	if _, status := m.ReconcilePortBreakout(t.Context(), splitRequest()); status == nil || !strings.Contains(status.Message, "not attempted again") {
		t.Fatalf("latched request retried: %+v", status)
	}
	changed := splitRequest()
	changed.ChildAdminState = "up"
	if got, status := m.ReconcilePortBreakout(t.Context(), changed); status != nil || !got.PersistenceVerified {
		t.Fatalf("changed request: %+v %+v", got, status)
	}
}

// The agent stops after deleting the old ports and before adding the new
// ones. The restarted agent (at start or with the next request) and host
// recovery each restore the previous layout from the journal.
func TestBreakoutRedisCrashRollback(t *testing.T) {
	for _, via := range []string{"request", "agent start", "host recovery"} {
		t.Run(via, func(t *testing.T) {
			m, rdb, _, _, saved := breakoutRedisFixture(t)
			before := breakoutRedisDump(t, rdb)
			journal := filepath.Join(m.breakoutJournalDir, "breakout.json")
			var crashDB vlanChangeDB
			var crashJournal []byte
			m.breakoutRemoved = func(ctx context.Context, names []string, oids map[string]string) (bool, error) {
				if crashDB == nil {
					// The image of a crash right after the deletion.
					crashDB = breakoutRedisDump(t, rdb)
					data, err := os.ReadFile(journal)
					if err != nil {
						t.Fatal(err)
					}
					crashJournal = data
				}
				m.breakoutRemoved = nil
				return m.breakoutPortsRemoved(ctx, names, oids)
			}
			if got, status := m.ReconcilePortBreakout(t.Context(), splitRequest()); status != nil {
				t.Fatalf("split: %+v %+v", got, status)
			}
			if crashDB["PORT|Ethernet0"] != nil || crashDB["PORT|Ethernet4"] == nil {
				t.Fatalf("crash image is not between deletion and addition: %v", crashDB)
			}
			breakoutRedisLoad(t, rdb, crashDB)
			if err := os.WriteFile(journal, crashJournal, 0600); err != nil {
				t.Fatal(err)
			}
			*saved = nil
			restarted := &SonicAgent{clientPool: m.clientPool, breakoutJournalDir: m.breakoutJournalDir, resolveBreakout: m.resolveBreakout, linkByName: m.linkByName,
				saveConfig: m.saveConfig, readSavedPortConfig: m.readSavedPortConfig}
			if via == "request" {
				got, status := restarted.ReconcilePortBreakout(t.Context(), splitRequest())
				if status == nil || !strings.Contains(status.Message, "rolled back") || got.Pending {
					t.Fatalf("crash rollback: %+v %+v", got, status)
				}
			} else if via == "agent start" {
				if rolledBack, err := restarted.RecoverBreakout(t.Context()); err != nil || !rolledBack {
					t.Fatalf("recovery at start: %v %v", rolledBack, err)
				}
				if rolledBack, err := restarted.RecoverBreakout(t.Context()); err != nil || rolledBack {
					t.Fatalf("second recovery: %v %v", rolledBack, err)
				}
			} else {
				j, err := restarted.lockBreakoutJournal(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				r, err := loadBreakoutRecord(j)
				if err != nil || r == nil || !r.Pending || r.Phase != breakoutPhaseApplying {
					t.Fatalf("crash record: %+v %v", r, err)
				}
				err = restarted.rollbackBreakout(t.Context(), j, r, "the agent stopped before the transition was confirmed", false)
				j.close()
				if err != nil {
					t.Fatal(err)
				}
			}
			if after := breakoutRedisDump(t, rdb); !reflect.DeepEqual(before, after) {
				t.Fatalf("CONFIG_DB not restored:\n%v\n%v", before, after)
			}
			if len(*saved) != 0 {
				t.Fatal("rollback saved the configuration")
			}
			if _, status := restarted.ReconcilePortBreakout(t.Context(), splitRequest()); status == nil || !strings.Contains(status.Message, "not attempted again") {
				t.Fatalf("latched request retried: %+v", status)
			}
		})
	}
}

// Default per-port rows are removed with the old ports and created for the
// new ones; foreign references refuse before anything changes.
func TestBreakoutRedisDefaultsAndForeignReferences(t *testing.T) {
	m, rdb, _, _, _ := breakoutRedisFixture(t)
	ctx := t.Context()
	for key, fields := range map[string]map[string]string{
		"PORT_QOS_MAP|Ethernet0":          {"dscp_to_tc_map": "AZURE", "tc_to_queue_map": "AZURE"},
		"PORT_QOS_MAP|Ethernet4":          {"dscp_to_tc_map": "AZURE", "tc_to_queue_map": "AZURE"},
		"QUEUE|Ethernet0|3":               {"scheduler": "scheduler.0"},
		"QUEUE|Ethernet4|3":               {"scheduler": "scheduler.0"},
		"CABLE_LENGTH|AZURE":              {"Ethernet0": "5m", "Ethernet4": "5m"},
		"BGP_NEIGHBOR|10.0.0.1":           {"asn": "65001", "local_addr": "10.0.0.0"},
		"LOOPBACK_INTERFACE|Lo0":          {"NULL": "NULL"},
		"INTERFACE|Ethernet4":             {"NULL": "NULL"},
		"INTERFACE|Ethernet0":             {"NULL": "NULL"},
		"INTERFACE|Ethernet0|10.0.0.0/31": {"NULL": "NULL"},
	} {
		if err := rdb.HSet(ctx, key, fields).Err(); err != nil {
			t.Fatal(err)
		}
	}
	before := breakoutRedisDump(t, rdb)
	_, status := m.ReconcilePortBreakout(ctx, splitRequest())
	if status == nil || !strings.Contains(status.Message, "INTERFACE|Ethernet0") || strings.Contains(status.Message, "BGP_NEIGHBOR") || strings.Contains(status.Message, "LOOPBACK") || strings.Contains(status.Message, "PORT_QOS_MAP") {
		t.Fatalf("routed port: %+v", status)
	}
	if after := breakoutRedisDump(t, rdb); !reflect.DeepEqual(before, after) {
		t.Fatal("refusal changed CONFIG_DB")
	}
	for _, key := range []string{"INTERFACE|Ethernet0", "INTERFACE|Ethernet0|10.0.0.0/31"} {
		if err := rdb.Del(ctx, key).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if got, status := m.ReconcilePortBreakout(ctx, splitRequest()); status != nil || !got.PersistenceVerified {
		t.Fatalf("split with defaults: %+v %+v", got, status)
	}
	after := breakoutRedisDump(t, rdb)
	for i := range 4 {
		name := fmt.Sprint("Ethernet", i)
		if !maps.Equal(after["PORT_QOS_MAP|"+name], map[string]string{"dscp_to_tc_map": "AZURE", "tc_to_queue_map": "AZURE"}) ||
			!maps.Equal(after["QUEUE|"+name+"|3"], map[string]string{"scheduler": "scheduler.0"}) || after["CABLE_LENGTH|AZURE"][name] != "5m" {
			t.Fatalf("defaults of %s: %v", name, after)
		}
	}
	if !maps.Equal(after["BGP_NEIGHBOR|10.0.0.1"], before["BGP_NEIGHBOR|10.0.0.1"]) || after["INTERFACE|Ethernet4"] == nil {
		t.Fatal("unrelated configuration changed")
	}
}

func TestBreakoutRedisPopulatedAdoption(t *testing.T) {
	rdb := newVLANRedis(t)
	m, initial, calls, _ := populatedBreakoutFixture(t)
	m.clientPool = breakoutRedisPool(t, rdb)
	m.breakoutSnapshot, m.breakoutCAS, m.verifyBreakoutRuntime, m.breakoutOIDs, m.breakoutRemoved, m.breakoutBusy = nil, nil, nil, nil, nil, nil
	for key, fields := range *initial {
		if err := rdb.HSet(t.Context(), key, fields).Err(); err != nil {
			t.Fatal(err)
		}
	}
	p, _ := m.resolveBreakout(t.Context(), "Ethernet0", nil)
	names := []string{"Ethernet4"}
	for name := range breakoutNames(p) {
		names = append(names, name)
	}
	startFakeOrchagent(t, m, names...)
	before, _, err := m.readBreakoutDB(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var saved []byte
	m.saveConfig = func(ctx context.Context) *agent.Status {
		db, _, err := m.readBreakoutDB(ctx)
		if err != nil {
			t.Fatal(err)
		}
		saved = portConfigJSON(t, db)
		return nil
	}
	m.readSavedPortConfig = func() ([]byte, error) { return saved, nil }
	r := splitRequest()
	r.AdoptOnly = true
	got, status := m.ReconcilePortBreakout(t.Context(), r)
	after, _, err := m.readBreakoutDB(t.Context())
	if status != nil || err != nil || !got.PersistenceVerified || *calls != 0 || !reflect.DeepEqual(before, after) {
		t.Fatalf("populated Redis adoption: %+v %+v %v calls=%d", got, status, err, *calls)
	}
}

// A port that orchagent still uses (a router interface left from a removed
// IP) is not touched: the request waits, names what holds the port, and
// proceeds once it is gone.
func TestBreakoutRedisWaitsForRuntimeUsers(t *testing.T) {
	m, rdb, _, _, _ := breakoutRedisFixture(t)
	ctx := t.Context()
	before := breakoutRedisDump(t, rdb)
	oid, err := m.breakoutDB("COUNTERS_DB").HGet(ctx, "COUNTERS_PORT_NAME_MAP", "Ethernet0").Result()
	if err != nil {
		t.Fatal(err)
	}
	appl, asic := m.breakoutDB("APPL_DB"), m.breakoutDB("ASIC_DB")
	rif := "ASIC_STATE:SAI_OBJECT_TYPE_ROUTER_INTERFACE:oid:0x6000000000999"
	for _, err := range []error{
		appl.HSet(ctx, "INTF_TABLE:Ethernet0", "NULL", "NULL").Err(),
		appl.HSet(ctx, "NEIGH_TABLE:Ethernet0:10.0.0.1", "neigh", "00:00:00:00:00:01").Err(),
		asic.HSet(ctx, rif, "SAI_ROUTER_INTERFACE_ATTR_PORT_ID", oid).Err(),
		asic.HSet(ctx, "ASIC_STATE:SAI_OBJECT_TYPE_ROUTER_INTERFACE:oid:0x6000000000998", "SAI_ROUTER_INTERFACE_ATTR_PORT_ID", "oid:0x1").Err(),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	got, status := m.ReconcilePortBreakout(ctx, splitRequest())
	want := "orchagent still holds APPL_DB INTF_TABLE:Ethernet0, APPL_DB NEIGH_TABLE:Ethernet0:10.0.0.1, ASIC_DB router interface on Ethernet0"
	if status == nil || got.Pending || !strings.Contains(status.Message, want) {
		t.Fatalf("busy port: %+v %+v", got, status)
	}
	if after := breakoutRedisDump(t, rdb); !reflect.DeepEqual(before, after) {
		t.Fatal("a waiting breakout changed CONFIG_DB")
	}
	if err := appl.Del(ctx, "INTF_TABLE:Ethernet0", "NEIGH_TABLE:Ethernet0:10.0.0.1").Err(); err != nil {
		t.Fatal(err)
	}
	if err := asic.Del(ctx, rif).Err(); err != nil {
		t.Fatal(err)
	}
	if got, status := m.ReconcilePortBreakout(ctx, splitRequest()); status != nil || !got.PersistenceVerified {
		t.Fatalf("split once the port is free: %+v %+v", got, status)
	}
}

// A sub-interface of the port, by its long or short name, holds the port in
// orchagent too (kubermatic-labs/sonic-operator#190).
func TestBreakoutRedisWaitsForSubInterfaceUsers(t *testing.T) {
	m, rdb, _, _, _ := breakoutRedisFixture(t)
	ctx := t.Context()
	before := breakoutRedisDump(t, rdb)
	appl := m.breakoutDB("APPL_DB")
	keys := []string{"INTF_TABLE:Eth0.10", "INTF_TABLE:Ethernet0.20:203.0.113.190/31", "NEIGH_TABLE:Eth0.10:203.0.113.191"}
	for _, k := range keys {
		if err := appl.HSet(ctx, k, "NULL", "NULL").Err(); err != nil {
			t.Fatal(err)
		}
	}
	got, status := m.ReconcilePortBreakout(ctx, splitRequest())
	want := "orchagent still holds APPL_DB INTF_TABLE:Eth0.10, APPL_DB INTF_TABLE:Ethernet0.20:203.0.113.190/31, APPL_DB NEIGH_TABLE:Eth0.10:203.0.113.191"
	if status == nil || got.Pending || !strings.Contains(status.Message, want) {
		t.Fatalf("busy sub-interfaces: %+v %+v", got, status)
	}
	if after := breakoutRedisDump(t, rdb); !reflect.DeepEqual(before, after) {
		t.Fatal("a waiting breakout changed CONFIG_DB")
	}
}
